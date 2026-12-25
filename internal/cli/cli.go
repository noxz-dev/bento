// Package cli is the command line of Bento: the client for people and pipelines,
// and the commands that set up a server.
package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"bento/internal/api/wire"
	"bento/internal/build"
	"bento/internal/core"
	"bento/internal/runner"
)

// Version is set by the linker.
var Version = "dev"

// The bodies of the three service commands are set by package main, so that this
// package does not depend on the whole program. They receive the arguments after
// the command's name.
var Serve, Runner, Gate func(ctx context.Context, args []string) error

// Local mode is set by package main too. Local receives everything after "bento
// local"; LocalMCP is the body of bento mcp --local.
var (
	Local    func(ctx context.Context, a *App, args []string) error
	LocalMCP func(ctx context.Context, a *App) error
)

// Main runs one command and returns the exit code: 0 when it did what was asked,
// 1 when it failed, 2 for a wrong command line, 3 when a wait ran out of time,
// 130 when it was interrupted.
func Main(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	dir, err := os.Getwd()
	if err != nil {
		dir = "."
	}
	configDir, err := os.UserConfigDir()
	if err != nil {
		configDir = dir
	}
	app := &App{
		In: os.Stdin, Out: os.Stdout, Err: os.Stderr, Dir: dir, ConfigDir: filepath.Join(configDir, "bento"), Root: "/",
		Getenv: os.Getenv, GOOS: runtime.GOOS, Interactive: isTerminal(os.Stdin), Terminal: isTerminal(os.Stdout),
		Exec: runCommand, Start: startCommand, OpenBrowser: openBrowser, Euid: os.Geteuid(), Docker: runner.CLI{}, Lookup: net.DefaultResolver.LookupHost,
		Settle: 5 * time.Second,
	}
	return app.Run(ctx, args)
}

// App is everything a command touches outside the API, so tests can replace it.
type App struct {
	In          io.Reader
	Out, Err    io.Writer
	Dir         string // working directory
	ConfigDir   string // the person's settings
	Root        string // where /etc and /var are, for install and doctor
	Getenv      func(string) string
	GOOS        string
	Euid        int
	Interactive bool // someone can answer questions
	Terminal    bool // output is read by a person
	Exec        func(ctx context.Context, dir, name string, args ...string) (string, error)
	Start       func(ctx context.Context, stderr io.Writer, name string, args ...string) (wait func() error, err error)
	OpenBrowser func(ctx context.Context, url string) error
	Docker      runner.Docker
	Lookup      func(ctx context.Context, host string) ([]string, error)
	Settle      time.Duration // how long a service has to stay up after its start

	ops     core.Operations   // replaces the login, see With
	program string            // how messages call the command that comes next
	advice  func(error) error // gives errors the next step of another mode; may be nil
}

// With returns an App whose commands work on ops instead of the server the
// person is signed in to. program is how people call these commands, such as
// "bento local".
func (a *App) With(ops core.Operations, program string, advice func(error) error) *App {
	b := *a
	b.ops, b.program, b.advice = ops, program, advice
	return &b
}

func (a *App) prog() string { return cmp.Or(a.program, "bento") }

// Command runs one command line, such as "wait", "shop" or "logs", "shop", "api",
// and prints its result or its error. The error it returns carries only the exit
// code. Together with With it gives other modes the ordinary commands.
func (a *App) Command(ctx context.Context, args ...string) error {
	if code := a.Run(ctx, args); code != 0 {
		return exitError(code)
	}
	return nil
}

// path places an absolute path of the server below Root.
func (a *App) path(p string) string { return filepath.Join(a.Root, p) }

// echo switches whether the terminal shows what is typed.
func echo(on bool) error {
	mode := "-echo"
	if on {
		mode = "echo"
	}
	cmd := exec.Command("stty", mode)
	cmd.Stdin = os.Stdin
	return cmd.Run()
}

func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	null, err := os.Stat(os.DevNull) // a character device too
	return err != nil || !os.SameFile(info, null)
}

// runCommand returns the trimmed output of a command. Its error output becomes the error.
func runCommand(ctx context.Context, dir, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if e, ok := errors.AsType[*exec.ExitError](err); ok && len(e.Stderr) > 0 {
		return "", fmt.Errorf("%s: %s", name, strings.TrimSpace(string(e.Stderr)))
	}
	return strings.TrimSpace(string(out)), err
}

type command struct {
	name    string // one or two words
	args    string
	summary string
	run     func(c *call) error
}

func commands() []command {
	return []command{
		{"up", "[environment]", "Create or join an environment from this checkout", (*call).up},
		{"ls", "", "List environments", (*call).ls},
		{"logs", "<environment> <component>", "Print a component's log", (*call).logs},
		{"rm", "<environment>", "Remove an environment and its data", (*call).rm},
		{"describe", "<environment>", "Show state, components, addresses and the test login", (*call).describe},
		{"wait", "<environment>", "Wait until an environment is ready or has failed", (*call).wait},
		{"pr ls", "", "List open pull requests and the environments they are in", (*call).pullList},
		{"pr up", "<pull request>...", "Create an environment from open pull requests, such as api#412 web#88", (*call).pullUp},
		{"pr leave", "<environment> <pull request>", "Take a pull request out of an environment", (*call).pullLeave},
		{"redeploy", "<environment> [component]", "Recreate one component or all", (*call).redeploy},
		{"refresh", "<environment>", "Move the baseline to the newest verified main and take the present catalog", (*call).refresh},
		{"revisions", "<environment>", "List the revisions, with what changed in each", (*call).revisions},
		{"rollback", "<environment> <revision>", "Return to an earlier revision", (*call).rollback},
		{"stop", "<environment>", "Stop the containers and keep the data", (*call).stop},
		{"move", "<environment> [host]", "Move an environment and its data to another host", (*call).move},
		{"start", "<environment>", "Start a stopped environment", (*call).start},
		{"reset-data", "<environment>", "Drop and rebuild the databases, or load saved data with --data", (*call).resetData},
		{"data ls", "", "List saved data", (*call).dataList},
		{"data save", "<environment> <name>", "Save the databases of an environment for others to start with", (*call).dataSave},
		{"data rm", "<name>", "Delete saved data", (*call).dataRemove},
		{"extend", "<environment> <duration>", "Move the expiry, for example by 24h", (*call).extend},
		{"job run", "<environment> <job>", "Run a job, such as the end-to-end tests", (*call).jobRun},
		{"job ls", "<environment>", "List job runs", (*call).jobList},
		{"job report", "<environment> <run>", "Print the report a job run left behind", (*call).jobReport},
		{"test", "<environment>", "Run the tests of the deployed revision again and wait for the verdict", (*call).test},
		{"events", "[environment]", "Print state changes as they happen", (*call).events},
		{"catalog", "", "List components and dependencies", (*call).catalog},

		{"local", "<command>", "Run an environment on this machine; bento local help lists its commands", (*call).localMode},

		{"host ls", "", "List hosts and components with their memory", (*call).hostList},
		{"host drain", "<host>", "Stop placing environments on a host", (*call).hostDrain},
		{"host update", "[host]", "Let a runner, or with --all every one, continue as the bento of the control service", (*call).hostUpdate},
		{"host rm", "<host>", "Forget a host", (*call).hostRemove},
		{"user ls", "", "List who may use Bento", (*call).userList},
		{"user invite", "<e-mail>", "Add a person and print the link to choose a password", (*call).userInvite},
		{"user link", "<e-mail>", "Print a new link to choose a password", (*call).userLink},
		{"user role", "<e-mail> <admin|member>", "Change what a person may do", (*call).userRole},
		{"user block", "<e-mail>", "Keep a person and their agents out", (*call).userBlock},
		{"user unblock", "<e-mail>", "Take that back", (*call).userUnblock},
		{"user sign-out", "<e-mail>", "End all sessions of a person", (*call).userSignOut},
		{"user rm", "<e-mail>", "Remove a person", (*call).userRemove},
		{"user access", "<invited|everyone>", "With a sign-in provider, say who may sign in", (*call).userAccess},
		{"token ls", "", "List tokens", (*call).tokenList},
		{"token create", "<agent|pipeline|runner> <name>", "Create a token and print it once", (*call).tokenCreate},
		{"token rm", "<id>", "Revoke a token", (*call).tokenRemove},
		{"secret ls", "", "List secret names and who may use them", (*call).secretList},
		{"secret set", "<name>", "Set a secret; the value is read from standard input", (*call).secretSet},
		{"secret grant", "<name> [components]", "Change which components may use a secret, separated by commas", (*call).secretGrant},
		{"secret rotate-key", "", "Encrypt the stored secrets with a new key; run it on the server", (*call).secretRotateKey},
		{"secret rm", "<name>", "Delete a secret", (*call).secretRemove},
		{"egress ls", "", "List outbound calls that were refused", (*call).egressList},
		{"egress allow", "<component|*> <host[:port]>", "Allow a component to call a host", (*call).egressAllow},
		{"egress revoke", "<component|*> <host[:port]>", "Take that back", (*call).egressRevoke},
		{"system", "", "Show versions, open alerts and what an admin should look at", (*call).showSystem},
		{"snapshot", "", "Save the database to the snapshot store now", (*call).snapshot},
		{"audit", "", "Print who did what, newest first", (*call).audit},
		{"sweep confirm", "", "Let a halted sweep remove many leftovers at once", (*call).confirmSweep},
		{"baseline verify", "", "Check the newest main now instead of tonight", (*call).verifyBaseline},

		{"login", "[server]", "Sign in through the browser", (*call).login},
		{"logout", "", "Forget the login on this machine", (*call).logout},
		{"mcp", "", "Offer the Bento tools to a coding agent over standard input and output", (*call).mcp},
		{"lint", "[directory]", "Check the .bento folder of a repository", (*call).lint},
		{"init", "", "Draft the config and catalog, or the .bento folder inside a repository", (*call).init},
		{"doctor", "", "Check the installation and name the fix for each problem", (*call).doctor},
		{"install", "", "Create the systemd units on this server", (*call).install},
		{"update", "[ssh-host]", "Put this program in the place of the installed one, on this server or through SSH", (*call).update},
		{"admin-link", "", "Print a new one-time sign-in link for the admin", (*call).adminLink},
		{"open", "<ssh-host>", "Open the dashboard of a server through SSH, without DNS or a trusted certificate", (*call).open},
		{"runner join", "<server>", "Register this machine as a host", (*call).runnerJoin},
		{"version", "", "Print the version", (*call).version},
	}
}

type call struct {
	*App
	ctx    context.Context // ends when the person interrupts the command
	cmd    command
	args   []string
	flags  *flag.FlagSet
	json   bool
	yes    bool
	server string
}

// ErrUsage ends a command whose command line was wrong, and explained as such.
var ErrUsage = errors.New("wrong command line")

// exitError ends the command with a code when everything is printed already.
type exitError int

func (e exitError) Error() string { return fmt.Sprintf("exit %d", int(e)) }

func (a *App) Run(ctx context.Context, args []string) int {
	if len(args) == 0 || slices.Contains([]string{"help", "-h", "--help"}, args[0]) {
		a.usage()
		return 0
	}
	switch args[0] {
	case "serve", "runner", "gate":
		if len(args) > 1 && args[1] == "join" {
			break
		}
		body := map[string]func(context.Context, []string) error{"serve": Serve, "runner": Runner, "gate": Gate}[args[0]]
		err := body(ctx, args[1:])
		if ctx.Err() != nil && errors.Is(err, context.Canceled) {
			return 0 // systemd asked it to stop, and would count another code as a failure
		}
		if wrong, ok := errors.AsType[roleUsage](err); ok {
			return a.explain(wrong)
		}
		return a.finish(ctx, err, false)
	}
	cmd, rest, ok := find(args)
	if !ok {
		fmt.Fprintf(a.Err, "bento: unknown command %q. Run bento help.\n", strings.Join(args[:min(2, len(args))], " "))
		return 2
	}
	c := &call{App: a, ctx: ctx, cmd: cmd, args: rest, flags: flag.NewFlagSet(cmd.name, flag.ContinueOnError)}
	c.flags.SetOutput(io.Discard)
	c.flags.BoolVar(&c.json, "json", false, "print JSON")
	c.flags.StringVar(&c.server, "server", "", "address of the Bento server")
	err := cmd.run(c)
	return a.finish(c.ctx, err, c.json) // see uninterrupted
}

// roleUsage is a command line of a server role that asks for help or is wrong.
type roleUsage struct {
	flags *flag.FlagSet
	cause error
}

func (r roleUsage) Error() string { return r.cause.Error() }

// ParseRole reads the flags of bento serve, bento runner or bento gate. The
// role returns its error, and Run prints the usage.
func ParseRole(flags *flag.FlagSet, args []string) error {
	flags.SetOutput(io.Discard)
	if err := flags.Parse(args); err != nil {
		return roleUsage{flags, err}
	}
	return nil
}

func (a *App) explain(r roleUsage) int {
	w, code := a.Out, 0
	if !errors.Is(r.cause, flag.ErrHelp) {
		w, code = a.Err, 2
		fmt.Fprintf(w, "%s: %s\n\n", r.flags.Name(), r.cause)
	}
	fmt.Fprintf(w, "Usage: %s [flags]\n\n", r.flags.Name())
	PrintFlags(w, r.flags)
	return code
}

func advise(fix string, err *core.Error) error { return wire.Advice{Err: err, Hint: fix} }

func find(args []string) (command, []string, bool) {
	for words := min(2, len(args)); words > 0; words-- {
		name := strings.Join(args[:words], " ")
		for _, c := range commands() {
			if c.name == name {
				return c, args[words:], true
			}
		}
	}
	if len(args) == 1 || strings.HasPrefix(args[1], "-") { // "bento host" is "bento host ls"
		for _, c := range commands() {
			if c.name == args[0]+" ls" {
				return c, args[1:], true
			}
		}
	}
	return command{}, nil, false
}

func (c *call) localMode() error {
	c.json = slices.Contains(c.args, "--json") // for the error, if there is one
	return Local(c.ctx, c.App, c.args)
}

func (a *App) finish(ctx context.Context, err error, asJSON bool) int {
	if err == nil {
		return 0
	}
	if code, ok := errors.AsType[exitError](err); ok {
		return int(code)
	}
	if errors.Is(err, ErrUsage) {
		return 2
	}
	if ctx.Err() != nil {
		fmt.Fprintln(a.Err, "bento: interrupted")
		return 130
	}
	if a.advice != nil {
		err = a.advice(err)
	}
	e, known := errors.AsType[*core.Error](err)
	better, advised := errors.AsType[wire.Advice](err)
	if asJSON {
		body := wire.Of(err)
		if !known {
			body.Message = err.Error()
		}
		a.printJSON(wire.ErrorBody{Error: body})
		return 1
	}
	if !known {
		fmt.Fprintln(a.Err, "bento:", clean(err.Error()))
		return 1
	}
	msg := e.Message
	if e.Component != "" && !strings.Contains(msg, e.Component) {
		msg = e.Component + ": " + msg
	}
	if e.Cause != nil {
		msg += ": " + e.Cause.Error()
	}
	fmt.Fprintf(a.Err, "bento: %s\n", clean(msg))
	printed(a.Err, e.Output)
	for _, m := range e.Missing {
		fmt.Fprintf(a.Err, "  %s\n", clean(m))
	}
	if advised {
		if better.Hint != "" {
			fmt.Fprintln(a.Err, better.Hint)
		}
	} else if e.Reason != core.ReasonInternal {
		fmt.Fprintln(a.Err, e.Reason.Info().Hint)
	}
	return 1
}

func (a *App) usage() {
	fmt.Fprint(a.Out, "Bento runs feature environments.\n\nUsage: bento <command> [flags]\n\n")
	rows := [][]string{}
	for _, c := range commands() {
		rows = append(rows, []string{"  " + strings.TrimSpace(c.name+" "+c.args), c.summary})
	}
	a.table(nil, rows)
	fmt.Fprint(a.Out, "\nServer roles: bento serve, bento runner, bento gate.\nEvery command takes --json, --server and --help.\nBENTO_SERVER and BENTO_TOKEN replace the login, for pipelines and agents.\n")
}

func (c *call) parse(least, most int) ([]string, error) {
	return ReadArguments(c.flags, c.args, least, most, func() { c.help(c.Out) }, c.wrong)
}

// ReadArguments reads flags and arguments in any order and checks how many
// arguments there are.
func ReadArguments(flags *flag.FlagSet, args []string, least, most int, help func(), wrong func(format string, a ...any) error) ([]string, error) {
	var out []string
	rest := args
	for {
		if err := flags.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				help()
				return nil, exitError(0)
			}
			return nil, wrong("%s", err)
		}
		rest = flags.Args()
		if len(rest) == 0 {
			break
		}
		if n := len(args) - len(rest); n > 0 && args[n-1] == "--" {
			out = append(out, rest...)
			break
		}
		out, rest = append(out, rest[0]), rest[1:]
	}
	switch {
	case len(out) < least:
		return nil, wrong("an argument is missing")
	case len(out) > most:
		return nil, wrong("unexpected argument %q", out[most])
	}
	return out, nil
}

// begin reads the command line and connects to the server.
func (c *call) begin(least, most int) ([]string, core.Operations, error) {
	args, err := c.parse(least, most)
	if err != nil {
		return nil, nil, err
	}
	cl, err := c.client()
	return args, cl, err
}

func (c *call) wrong(format string, a ...any) error {
	fmt.Fprintf(c.Err, "%s %s: %s\n\n", c.prog(), c.cmd.name, fmt.Sprintf(format, a...))
	c.help(c.Err)
	return ErrUsage
}

func (c *call) help(w io.Writer) {
	args := c.cmd.args
	if c.program != "" { // local mode fills in the environment
		args = strings.NewReplacer("<environment>", "[--name <environment>]", "[environment]", "[--name <environment>]").Replace(args)
	}
	fmt.Fprintf(w, "%s.\n\nUsage: %s %s [flags]\n\n", c.cmd.summary, c.prog(), strings.TrimSpace(c.cmd.name+" "+args))
	PrintFlags(w, c.flags)
}

// PrintFlags lists the flags of a command with their defaults.
func PrintFlags(w io.Writer, flags *flag.FlagSet) {
	flags.VisitAll(func(f *flag.Flag) {
		value, usage := flag.UnquoteUsage(f)
		line := "  --" + f.Name
		if value != "" {
			line += " " + value
		}
		if f.DefValue != "" && f.DefValue != "false" && f.DefValue != "0" && f.DefValue != "0s" {
			usage += " (default " + f.DefValue + ")"
		}
		fmt.Fprintf(w, "%-26s %s\n", line, usage)
	})
}

// confirmFlag adds --yes; confirm asks unless it was given.
func (c *call) confirmFlag() { c.flags.BoolVar(&c.yes, "yes", false, "do not ask") }

func (c *call) confirm(question string) error { return c.Confirm(c.ctx, question, c.yes, c.json) }

// Confirm asks before something that cannot be taken back, unless yes was given.
// Where nobody can answer, it refuses.
func (a *App) Confirm(ctx context.Context, question string, yes, asJSON bool) error {
	if yes {
		return nil
	}
	if !a.Interactive || asJSON {
		return advise("Add --yes to do it without a question.", core.Errorf(core.ReasonConfirmNeeded, "%s", question))
	}
	answer, err := a.ask(ctx, question+" [y/N]")
	if err != nil {
		return err
	}
	if answer = strings.ToLower(answer); answer != "y" && answer != "yes" {
		fmt.Fprintln(a.Err, "Nothing was changed.")
		return exitError(1)
	}
	return nil
}

// ask prints a question and returns the line that answers it.
func (a *App) ask(ctx context.Context, question string) (string, error) {
	line, err := a.prompt(ctx, question)
	if ctx.Err() != nil {
		fmt.Fprintln(a.Err)
	}
	return strings.TrimSpace(line), err
}

func (a *App) prompt(ctx context.Context, question string) (string, error) {
	fmt.Fprint(a.Err, question+" ")
	line, err := interruptible(ctx, func() (string, error) { return readLine(a.In) })
	if err != nil {
		return "", fmt.Errorf("read the answer: %w", err)
	}
	return line, nil
}

// interruptible returns when ctx ends, although a read of the terminal does not.
func interruptible(ctx context.Context, read func() (string, error)) (string, error) {
	var text string
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		text, err = read()
	}()
	select {
	case <-done:
		return text, err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// readLine reads byte by byte, because later questions and values come from the
// same input.
func readLine(in io.Reader) (string, error) {
	var line []byte
	buf := make([]byte, 1)
	for {
		n, err := in.Read(buf)
		if n == 1 {
			if buf[0] == '\n' {
				break
			}
			line = append(line, buf[0])
		}
		if errors.Is(err, io.EOF) && len(line) > 0 {
			break
		}
		if err != nil {
			return "", err
		}
	}
	return strings.TrimSuffix(string(line), "\r"), nil
}

func (a *App) printJSON(v any) {
	enc := json.NewEncoder(a.Out)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func (c *call) version() error {
	if _, err := c.parse(0, 0); err != nil {
		return err
	}
	if c.json {
		c.printJSON(map[string]string{"version": Version, "build": build.ID(), "platform": build.Platform})
		return nil
	}
	fmt.Fprintln(c.Out, "bento", Version)
	return nil
}

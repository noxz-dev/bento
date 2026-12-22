package local

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"bento/internal/cli"
	"bento/internal/core"
	"bento/internal/provider/checkout"
)

const program = "bento local"

const usage = `Runs an environment on this machine, from a checkout and the tested versions of main.

Usage: bento local <command> [flags]

  up [component...]         Build this checkout and start it with everything it needs
  ls                        List the local environments
  describe                  Show state, components, addresses and the test login
  logs <component>          Print a component's log
  wait                      Wait until the environment is ready or has failed
  redeploy [component]      Recreate one component or all
  reset-data                Drop and rebuild the databases
  stop, start               Stop the containers and keep the data; start them again
  job run <job>             Run a job, such as the end-to-end tests
  job ls, job report <run>  List job runs; print the report of one
  events                    Print state changes as they happen
  token                     Print a token for the test identity
  rm                        Remove the containers, their data and the built images
  secret set <name> <component>...    Set a named secret for components, from standard input
  secret allow <name> <component>...  Let more components have its value
  secret ls, secret rm <name>

A command works on the environment of the checkout it runs in. --name <environment>
chooses another one. bento local up --help lists the flags of up.
`

// Command is the body of bento local.
func Command(ctx context.Context, app *cli.App, args []string) error {
	m := newMachine(app)
	return m.explain(m.command(ctx, args))
}

func (m *machine) command(ctx context.Context, args []string) error {
	app := m.app
	name, rest := "help", args
	if len(args) > 0 {
		name, rest = args[0], args[1:]
	}
	if (name == "job" || name == "secret") && len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		name, rest = name+" "+rest[0], rest[1:]
	}
	switch name {
	case "help", "-h", "--help":
		fmt.Fprint(app.Out, usage)
		return nil
	case "daemon":
		return m.daemonCommand(ctx, rest)
	case "up":
		return m.upCommand(ctx, rest)
	case "rm":
		return m.rmCommand(ctx, rest)
	case "token":
		return m.tokenCommand(ctx, rest)
	case "secret set", "secret allow", "secret ls", "secret", "secret rm":
		return m.secretCommand(ctx, strings.TrimPrefix(strings.TrimPrefix(name, "secret"), " "), rest)
	case "ls":
		return app.With(m.operations(), program, m.explain).Command(ctx, append([]string{"ls"}, rest...)...)
	case "logs", "describe", "status", "wait", "redeploy", "reset-data", "stop", "start", "events", "job run", "job ls", "job", "job report":
		return m.ordinary(ctx, name, rest)
	}
	fmt.Fprintf(app.Err, "bento local: unknown command %q. Run bento local help.\n", name)
	return cli.ErrUsage
}

// arguments is how many a command takes beside the environment.
var arguments = map[string]int{"logs": 1, "job run": 1, "job report": 1, "redeploy": 1}

// ordinary runs a command of the server's command line on a local environment.
func (m *machine) ordinary(ctx context.Context, name string, args []string) error {
	named, rest := takeName(args)
	if !slices.Contains(rest, "--help") && !slices.Contains(rest, "-h") {
		// People who are used to the server name the environment first.
		if words := positional(rest); named == "" && len(words) > arguments[name] {
			if _, err := m.home.spec(words[0]); err == nil {
				named = words[0]
				i := slices.Index(rest, named)
				rest = slices.Delete(slices.Clone(rest), i, i+1)
			}
		}
		env, err := m.find(ctx, named, name == "reset-data")
		if err != nil {
			return err
		}
		rest = append([]string{env}, rest...)
	}
	line := map[string]string{"status": "describe", "job": "job ls"}[name]
	if line == "" {
		line = name
	}
	return m.app.With(m.operations(), program, m.explain).Command(ctx, append(strings.Fields(line), rest...)...)
}

// takeName removes --name from a command line.
func takeName(args []string) (name string, rest []string) {
	for i := 0; i < len(args); i++ {
		flag, value, joined := strings.Cut(args[i], "=")
		switch {
		case flag != "--name" && flag != "-name":
			rest = append(rest, args[i])
		case joined:
			name = value
		case i+1 < len(args):
			i++
			name = args[i]
		}
	}
	return name, rest
}

// positional leaves out the flags, with the value of those that take one.
func positional(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		switch a := strings.TrimLeft(args[i], "-"); {
		case a == args[i]:
			out = append(out, a)
		case strings.Contains(a, "="):
		case slices.Contains([]string{"instance", "revision", "since", "until", "tail", "timeout", "commit", "param", "report", "output"}, a):
			i++
		}
	}
	return out
}

// find returns the environment a command is about. A command that loses data is
// strict: it takes the only environment there is just when the checkout uses it.
func (m *machine) find(ctx context.Context, named string, strict bool) (string, error) {
	specs, damaged, err := m.home.specs()
	if err != nil {
		return "", err
	}
	if damaged[named] != nil {
		return named, nil
	}
	m.tellDamaged(damaged)
	names := slices.Sorted(maps.Keys(damaged))
	for _, s := range specs {
		if s.Name == named {
			return named, nil
		}
		names = append(names, s.Name)
	}
	if named != "" {
		e := core.Errorf(core.ReasonInvalidRequest, "there is no local environment %s", named)
		if len(names) > 0 {
			e.Message += "; there are: " + list(names)
		}
		return "", e
	}
	if here, err := checkout.Open(ctx, m.app.Dir); err == nil {
		if s, ok := ofCheckout(specs, here.Dir); ok {
			return s.Name, nil
		}
	}
	if len(names) == 0 {
		return "", core.Errorf(core.ReasonInvalidRequest, "there is no local environment; bento local up in a checkout creates one")
	}
	if len(specs) == 1 && !strict {
		return specs[0].Name, nil
	}
	return "", core.Errorf(core.ReasonInvalidRequest, "this directory has no environment of its own; name one with --name: %s", list(names))
}

// ---- the commands that only local mode has ---------------------------------------------

// flags is the command line of one of them.
type flags struct {
	*flag.FlagSet
	app  *cli.App
	use  string
	json *bool
}

func (m *machine) flags(use string) flags {
	f := flags{FlagSet: flag.NewFlagSet(use, flag.ContinueOnError), app: m.app, use: use}
	f.SetOutput(io.Discard)
	f.json = f.Bool("json", false, "print JSON")
	return f
}

func (f flags) help(w io.Writer) {
	fmt.Fprintf(w, "Usage: bento local %s [flags]\n\n", f.use)
	f.VisitAll(func(x *flag.Flag) {
		value, usage := flag.UnquoteUsage(x)
		fmt.Fprintf(w, "  %-24s %s\n", strings.TrimSpace("--"+x.Name+" "+value), usage)
	})
}

func (f flags) read(args []string, least, most int) ([]string, error) {
	var out []string
	for rest := args; ; {
		if err := f.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				f.help(f.app.Out)
				return nil, cli.Exit(0)
			}
			return nil, f.wrong("%s", err)
		}
		if rest = f.Args(); len(rest) == 0 {
			break
		}
		out, rest = append(out, rest[0]), rest[1:]
	}
	if len(out) < least {
		return nil, f.wrong("an argument is missing")
	}
	if len(out) > most {
		return nil, f.wrong("unexpected argument %q", out[most])
	}
	return out, nil
}

func (f flags) wrong(format string, a ...any) error {
	fmt.Fprintf(f.app.Err, "bento local: %s\n\n", fmt.Sprintf(format, a...))
	f.help(f.app.Err)
	return cli.ErrUsage
}

type words []string // a flag that may be repeated

func (w *words) String() string     { return "" }
func (w *words) Set(v string) error { *w = append(*w, v); return nil }

const manyComponents = 1000

func (m *machine) upCommand(ctx context.Context, args []string) error {
	f := m.flags("up [component...]")
	req := Request{Dir: m.app.Dir}
	var with words
	f.StringVar(&req.Name, "name", "", "`environment` to create or change; default the one of this checkout")
	f.Var(&with, "with", "also build and start the checkout in this `directory`; may be repeated")
	f.StringVar(&req.From, "from", "", "take the versions of this `environment` on the server; main returns to main")
	f.BoolVar(&req.Refresh, "refresh", false, "get the newest versions; otherwise an environment keeps the ones it has")
	f.BoolVar(&req.All, "all", false, "start everything again, after a selection")
	f.StringVar(&req.Catalog, "catalog", "", "work without a Bento server, with this central catalog `file`")
	f.StringVar(&req.Server, "server", "", "`address` of the Bento server; default the one of your login")
	noWait := f.Bool("no-wait", false, "return as soon as the images are built")
	timeout := f.Duration("timeout", 30*time.Minute, "how long to wait")
	var err error
	if req.Components, err = f.read(args, 0, manyComponents); err != nil {
		return err
	}
	req.With = with
	out, err := m.up(ctx, req)
	for _, w := range out.Warnings {
		m.app.Warn("%s", w)
	}
	if err != nil {
		return err
	}
	s := out.Spec
	if !*f.json {
		m.app.Say("%s runs %s", s.Name, list(s.Components))
		if left := m.leftOut(ctx, s); len(left) > 0 {
			m.app.Say("Left out: %s", list(left))
		}
	}
	if *noWait {
		if *f.json {
			m.app.PrintJSON(out.Result)
		}
		return nil
	}
	line := []string{"wait", s.Name, "--timeout", timeout.String()}
	if *f.json {
		line = append(line, "--json")
	}
	if err := m.app.With(m.operations(), program, m.explain).Command(ctx, line...); err != nil {
		return err
	}
	return m.tidy(ctx, s.Name)
}

func (m *machine) leftOut(ctx context.Context, s Spec) []string {
	all, err := s.platform(ctx)
	if err != nil {
		return nil
	}
	maps.DeleteFunc(all, func(name string, d core.Descriptor) bool {
		return slices.Contains(s.Components, name) || d.Kind == core.KindJob
	})
	return slices.Sorted(maps.Keys(all))
}

func (m *machine) rmCommand(ctx context.Context, args []string) error {
	f := m.flags("rm [environment]")
	named := f.String("name", "", "`environment` to remove; default the one of this checkout")
	yes := f.Bool("yes", false, "do not ask")
	words, err := f.read(args, 0, 1)
	if err != nil {
		return err
	}
	if len(words) == 1 {
		*named = words[0]
	}
	name, err := m.find(ctx, *named, true)
	if err != nil {
		return err
	}
	if !*yes {
		question := "Remove " + name + " with its containers and all its data?"
		if !m.app.Interactive || *f.json {
			return core.Errorf(core.ReasonConfirmNeeded, "%s Add --yes to do it without a question", question)
		}
		answer, err := m.app.Ask(question + " [y/N]")
		if err != nil {
			return err
		}
		if a := strings.ToLower(answer); a != "y" && a != "yes" {
			fmt.Fprintln(m.app.Err, "Nothing was changed.")
			return cli.Exit(1)
		}
	}
	res, err := m.operations().Destroy(ctx, core.Identity{}, name, core.ConfirmRequest{Confirm: true})
	if err != nil {
		return err
	}
	if *f.json {
		m.app.PrintJSON(res)
		return nil
	}
	m.app.Say("%s is removed, with its containers, data and built images.", name)
	return nil
}

func (m *machine) tokenCommand(ctx context.Context, args []string) error {
	f := m.flags("token")
	named := f.String("name", "", "`environment`; default the one of this checkout")
	if _, err := f.read(args, 0, 0); err != nil {
		return err
	}
	name, err := m.find(ctx, *named, false)
	if err != nil {
		return err
	}
	s, err := m.home.spec(name)
	if err != nil {
		return err
	}
	l, err := m.operations().token(ctx, s)
	if err != nil {
		return err
	}
	if *f.json {
		m.app.PrintJSON(l)
		return nil
	}
	fmt.Fprintln(m.app.Out, l.Token)
	return nil
}

func (m *machine) secretCommand(ctx context.Context, what string, args []string) error {
	use := map[string]string{"set": "secret set <name> <component>...", "allow": "secret allow <name> <component>...", "rm": "secret rm <name>", "ls": "secret ls", "": "secret ls"}[what]
	f := m.flags(use)
	least, most := 0, 0
	switch what {
	case "set", "allow":
		least, most = 2, manyComponents
	case "rm":
		least, most = 1, 1
	}
	words, err := f.read(args, least, most)
	if err != nil {
		return err
	}
	own, err := m.home.ownSecrets()
	if err != nil {
		return err
	}
	defer own.Close()
	switch what {
	case "set":
		value, err := m.app.ReadSecret("Value of " + words[0] + ":")
		if err != nil {
			return err
		}
		if err := own.set(ctx, words[0], value, words[1:]); err != nil {
			return err
		}
		if !*f.json {
			m.app.Say("%s is set on this machine for %s. A running environment takes it over with the next bento local up.", words[0], list(words[1:]))
		}
	case "allow":
		if err := own.allow(ctx, words[0], words[1:]); err != nil {
			return err
		}
		if !*f.json {
			m.app.Say("%s now get %s with the next bento local up.", list(words[1:]), words[0])
		}
	case "rm":
		if err := own.src.DeleteNamed(ctx, words[0]); err != nil {
			return err
		}
		if !*f.json {
			m.app.Say("%s is deleted.", words[0])
		}
	default:
		all, err := own.src.ListNamed(ctx)
		if err != nil {
			return err
		}
		if *f.json {
			m.app.PrintJSON(all)
			return nil
		}
		if len(all) == 0 {
			m.app.Say("No secret is set on this machine.")
			return nil
		}
		var rows [][]string
		for _, s := range all {
			rows = append(rows, []string{s.Name, list(s.Grants), s.UpdatedAt.Local().Format(time.DateTime)})
		}
		m.app.Table([]string{"NAME", "FOR", "CHANGED"}, rows)
	}
	return nil
}

func (m *machine) daemonCommand(ctx context.Context, args []string) error {
	f := m.flags("daemon")
	dir := f.String("home", string(m.home), "`directory` of local mode")
	if _, err := f.read(args, 0, 0); err != nil {
		return err
	}
	abs, err := filepath.Abs(*dir)
	if err != nil {
		return err
	}
	return daemon(ctx, home(abs), m.app.Docker)
}

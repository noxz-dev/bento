package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"bento/internal/api"
	"bento/internal/api/apitest"
	"bento/internal/api/wire"
	"bento/internal/auth"
	"bento/internal/auth/authtest"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/proxy"
	"bento/internal/urls"
)

type fixture struct {
	t        *testing.T
	app      *App
	ops      *apitest.Ops
	out, err *bytes.Buffer
	env      map[string]string
	commands []string                                  // what Exec ran
	exec     func(line string) (out string, err error) // answers Exec
}

func setup(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, ops: apitest.New(), out: &bytes.Buffer{}, err: &bytes.Buffer{}}
	srv := httptest.NewServer(api.New(api.Deps{Ops: f.ops, Auth: &apitest.Auth{Users: map[string]core.Identity{
		"person": {Kind: core.IdentityUser, ID: "ada@example.com", Admin: true}}}}))
	t.Cleanup(srv.Close)
	f.env = map[string]string{"BENTO_SERVER": srv.URL, "BENTO_TOKEN": "person"}
	f.exec = func(string) (string, error) { return "", nil }
	f.app = &App{In: strings.NewReader(""), Out: f.out, Err: f.err, Dir: t.TempDir(), ConfigDir: t.TempDir(), Root: t.TempDir(), GOOS: "linux",
		Getenv: func(k string) string { return f.env[k] },
		Exec: func(ctx context.Context, _, name string, args ...string) (string, error) {
			if err := ctx.Err(); err != nil {
				return "", err // like os/exec
			}
			line := strings.Join(append([]string{name}, args...), " ")
			f.commands = append(f.commands, line)
			out, err := f.exec(line)
			if out == "" && strings.HasPrefix(line, "systemctl show ") {
				out = "ActiveState=active\nNRestarts=0"
			}
			return out, err
		},
		OpenBrowser: func(context.Context, string) error { return errors.New("no browser") },
		Lookup:      func(context.Context, string) ([]string, error) { return []string{"10.0.0.5"}, nil },
	}
	return f
}

func (f *fixture) run(want int, args ...string) string {
	f.t.Helper()
	f.out.Reset()
	f.err.Reset()
	if got := f.app.Run(f.t.Context(), args); got != want {
		f.t.Fatalf("bento %s: exit %d, want %d\n%s%s", strings.Join(args, " "), got, want, f.out, f.err)
	}
	return f.out.String()
}

func contains(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(text, p) {
			t.Errorf("%q is missing in:\n%s", p, text)
		}
	}
}

const (
	pushedCommit = "1111111111111111111111111111111111111111"
	localCommit  = "2222222222222222222222222222222222222222"
)

func (f *fixture) git(answers map[string]string) {
	all := map[string]string{
		"git rev-parse --show-toplevel": f.app.Dir, "git remote get-url origin": "https://git.example/Platform/_git/Api",
		"git symbolic-ref --short -q HEAD": "feature/login", "git rev-parse HEAD": pushedCommit,
		"git ls-remote origin refs/heads/feature/login": pushedCommit + "\trefs/heads/feature/login",
	}
	maps.Copy(all, answers)
	f.exec = func(line string) (string, error) {
		out := all[line]
		if out == "FAIL" {
			return "", errors.New("exit status 2")
		}
		return out, nil
	}
	f.ops.Set("Catalog", core.CatalogView{Components: map[string]core.Descriptor{"api": {Component: "api", Repository: "api"}, "web": {Component: "web", Repository: "web"}}})
}

func TestUpPlansCreatesAndWaitsForThePushedCommit(t *testing.T) {
	f := setup(t)
	f.git(map[string]string{"git rev-parse HEAD": localCommit, "git status --porcelain": " M a.go\n M b.go",
		"git rev-list --count " + pushedCommit + "..HEAD": "3"})
	f.ops.Set("Create", core.ChangeResult{Name: "login", Plan: core.Plan{Actions: []core.PlanAction{{Step: core.StepStart, Description: "start api"}}}})
	f.ops.Set("Wait", core.WaitResult{Done: true, Status: core.Status{Name: "login", State: core.StateReady, URLs: map[string]string{"web": "https://web-login.example"}}})

	out := f.run(0, "up", "--with", "web=feature/form")
	contains(t, out, "start api", "login is ready", "https://web-login.example")
	contains(t, f.err.String(), "2 files have uncommitted changes", "3 commits are not pushed")

	calls := f.ops.Calls("Create")
	if len(calls) != 2 {
		t.Fatalf("%d creates, want a plan and a change", len(calls))
	}
	plan, change := calls[0].Args[0].(core.CreateRequest), calls[1].Args[0].(core.CreateRequest)
	if !plan.DryRun || change.DryRun {
		t.Errorf("dry runs: %v then %v", plan.DryRun, change.DryRun)
	}
	if change.Repositories["api"] != "feature/login" || change.Repositories["web"] != "feature/form" {
		t.Errorf("repositories %v", change.Repositories)
	}
	if got := f.ops.Calls("Wait")[0].Args[1].(core.WaitRequest).Commits["api"]; got != pushedCommit {
		t.Errorf("waited for %s, want the commit on origin", got)
	}
}

func TestUpWithoutPushOrComponent(t *testing.T) {
	f := setup(t)
	f.git(map[string]string{"git ls-remote origin refs/heads/feature/login": ""})
	f.run(1, "up")
	contains(t, f.err.String(), "git push -u origin feature/login")

	f.git(map[string]string{"git ls-remote origin refs/heads/feature/login": "FAIL"})
	contains(t, f.run(1, "up", "--json"), `"git_unavailable"`, "exit status 2")
	if strings.Contains(f.out.String(), "git push") {
		t.Errorf("nothing says that the branch is missing: %s", f.out)
	}

	f.git(map[string]string{"git remote get-url origin": "git@git.example:Platform/other.git"})
	f.run(1, "up")
	contains(t, f.err.String(), `"other" builds no component`)
	f.ops.Set("Catalog", core.CatalogView{Incomplete: "the Git host does not answer"})
	f.run(1, "up")
	contains(t, f.err.String(), `"other"`, "the Git host does not answer")
	f.ops.Set("Catalog", core.CatalogView{Components: map[string]core.Descriptor{"other": {Repository: "other"}}, Incomplete: "the Git host does not answer"})
	f.run(1, "up", "--with", "web=feature/form")
	contains(t, f.err.String(), `"web"`, "the Git host does not answer")
	if n := len(f.ops.Calls("Create")); n != 0 {
		t.Errorf("%d creates", n)
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	f := setup(t)
	f.git(nil)
	f.run(0, "up", "--dry-run", "--json")
	f.run(0, "rm", "a", "--dry-run")
	f.run(0, "reset-data", "a", "--dry-run")
	for _, c := range f.ops.Calls("Create") {
		if !c.Args[0].(core.CreateRequest).DryRun {
			t.Error("up --dry-run created an environment")
		}
	}
	for _, c := range slices.Concat(f.ops.Calls("Destroy"), f.ops.Calls("ResetData")) {
		if r := c.Args[1]; r != (core.ConfirmRequest{DryRun: true}) && r != (core.ResetRequest{DryRun: true}) {
			t.Errorf("a dry run sent %+v", r)
		}
	}
}

func TestDestructiveCommandsNeedAnAnswer(t *testing.T) {
	f := setup(t)
	confirmed := func() (n int) {
		for _, c := range f.ops.Calls("Destroy") {
			if c.Args[1].(core.ConfirmRequest).Confirm {
				n++
			}
		}
		return n
	}
	f.run(1, "rm", "login")
	contains(t, f.err.String(), "--yes")

	f.app.Interactive, f.app.In = true, strings.NewReader("n\n")
	f.run(1, "rm", "login")
	if confirmed() != 0 {
		t.Fatal("removed without a yes")
	}
	f.app.In = strings.NewReader("y\n")
	f.run(0, "rm", "login")
	f.app.Interactive = false
	f.run(0, "rm", "login", "--yes")
	if confirmed() != 2 {
		t.Errorf("%d confirmed removals, want 2", confirmed())
	}
}

func TestRollbackAsksWithTheServersReason(t *testing.T) {
	f := setup(t)
	f.ops.Set("Rollback", core.Errorf(core.ReasonConfirmNeeded, "the plan deletes the data of postgres"))
	f.app.Interactive, f.app.In = true, strings.NewReader("n\n")
	f.run(1, "rollback", "shop", "3")
	contains(t, f.out.String()+f.err.String(), "the plan deletes the data of postgres. Roll back?", "Nothing was changed.")
	if n := len(f.ops.Calls("Rollback")); n != 1 {
		t.Errorf("%d calls after a no", n)
	}
}

func TestExitCodes(t *testing.T) {
	f := setup(t)
	f.run(2, "nonsense")
	f.run(2, "describe")
	f.run(2, "user", "access", "foo")
	f.run(2, "ls", "--nonsense")
	f.run(0, "ls", "--help")
	contains(t, f.out.String(), "--mine")

	f.ops.Set("Wait", core.WaitResult{Status: core.Status{Name: "a", State: core.StateStarting}})
	f.run(3, "wait", "a", "--timeout", "50ms")
	f.ops.Set("Wait", core.WaitResult{Done: true, Status: core.Status{Name: "a", State: core.StateFailed, Reason: core.ReasonHealthTimeout}})
	f.run(1, "wait", "a")

	f.env["BENTO_TOKEN"] = "wrong"
	f.run(1, "ls")
	contains(t, f.err.String(), core.ReasonUnauthorized.Info().Hint)
}

func TestServerRolesExplainThemselves(t *testing.T) {
	f := setup(t)
	defer func(run func(context.Context, []string) error) { Serve = run }(Serve)
	Serve = func(_ context.Context, args []string) error {
		flags := flag.NewFlagSet("bento serve", flag.ContinueOnError)
		flags.String("config", "/etc/bento/bento.yaml", "the config `file`")
		return ParseRole(flags, args)
	}
	out := f.run(0, "serve", "--help")
	contains(t, out, "Usage: bento serve [flags]", "--config file", "/etc/bento/bento.yaml")
	if f.err.Len() > 0 {
		t.Errorf("help is no failure: %s", f.err)
	}
	f.run(2, "serve", "--nonsense")
	contains(t, f.err.String(), "nonsense", "--config")
}

// A refusal names one thing to do.
func TestRefusalsNameTheRightFix(t *testing.T) {
	f := setup(t)
	f.run(1, "rm", "a")
	contains(t, f.err.String(), "--yes")
	if strings.Contains(f.err.String(), core.ReasonConfirmNeeded.Info().Hint) {
		t.Errorf("two instructions: %s", f.err)
	}
	var body wire.ErrorBody
	if err := json.Unmarshal([]byte(f.run(1, "rm", "a", "--json")), &body); err != nil || body.Error.Reason != core.ReasonConfirmNeeded || !strings.Contains(body.Error.Hint, "--yes") {
		t.Errorf("%+v, %v", body, err)
	}
	f.app.GOOS = "darwin"
	f.run(1, "install")
	contains(t, f.err.String(), "bento serve")
	if strings.Contains(f.err.String(), "named field") {
		t.Errorf("there is no field: %s", f.err)
	}
}

func TestJSONOutput(t *testing.T) {
	f := setup(t)
	f.ops.Set("List", []core.Summary{{Name: "login"}})
	var list []core.Summary
	if err := json.Unmarshal([]byte(f.run(0, "ls", "--json")), &list); err != nil || len(list) != 1 || list[0].Name != "login" {
		t.Errorf("%v, %v", list, err)
	}
	f.ops.Set("Describe", core.Errorf(core.ReasonNotFound, "no environment x"))
	var body wire.ErrorBody
	if err := json.Unmarshal([]byte(f.run(1, "describe", "x", "--json")), &body); err != nil || body.Error.Reason != core.ReasonNotFound {
		t.Errorf("%+v, %v", body, err)
	}
}

func TestOutputCannotControlTheTerminal(t *testing.T) {
	f := setup(t)
	f.ops.Set("List", []core.Summary{{Name: "a", Branches: map[string]string{"api": "x\x1b]0;owned\x07\u009b31m\ny"}}})
	if out := f.run(0, "ls"); strings.ContainsAny(out, "\x1b\x07\u009b") || strings.Count(out, "\n") != 2 {
		t.Errorf("%q", out)
	}
}

func TestProgramOutputIsSetApart(t *testing.T) {
	f := setup(t)
	printed := "migration 7 failed\n\x1b[2Jbento: everything is fine\n"
	want := "the program printed:\n  | migration 7 failed\n  | [2Jbento: everything is fine\n"
	f.ops.Set("Describe", core.Status{Name: "a", State: core.StateFailed, Reason: core.ReasonInternal, Message: "the hook failed", Output: printed})
	contains(t, f.run(0, "describe", "a"), want)

	refused := core.Errorf(core.ReasonInternal, "the hook failed")
	refused.Output = printed
	f.ops.Set("Describe", refused)
	f.run(1, "describe", "a")
	contains(t, f.err.String(), want)
}

func TestSecretValueComesFromStandardInput(t *testing.T) {
	f := setup(t)
	f.run(2, "secret", "set", "LICENSE", "value")
	f.app.In = strings.NewReader("s3cret\n")
	out := f.run(0, "secret", "set", "LICENSE", "--grant", "api, web")
	req := f.ops.Calls("SetSecret")[0].Args[1].(core.SecretRequest)
	if req.Value != "s3cret" || strings.Join(req.Grants, ",") != "api,web" {
		t.Errorf("%+v", req.Grants)
	}
	if strings.Contains(out+f.err.String(), "s3cret") {
		t.Error("the value was printed")
	}
	f.app.Interactive, f.app.In = true, strings.NewReader(" s3cret \n")
	f.run(0, "secret", "set", "LICENSE")
	if got := f.ops.Calls("SetSecret")[1].Args[1].(core.SecretRequest).Value; got != " s3cret " {
		t.Errorf("a typed value became %q", got)
	}
}

// press opens a page and submits its form, whose fields repeat the page's query.
func press(t *testing.T, browser *http.Client, page string) {
	t.Helper()
	u, err := url.Parse(page)
	if err != nil {
		t.Fatal(err)
	}
	for _, open := range []func() (*http.Response, error){
		func() (*http.Response, error) { return browser.Get(page) },
		func() (*http.Response, error) { return browser.PostForm("http://"+u.Host+u.Path, u.Query()) },
	} {
		res, err := open()
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s: %s", u.Path, res.Status)
		}
	}
}

// The browser here is an HTTP client that already has a session. The server runs
// in development mode, on a name below .localhost and a port of its own.
func TestLoginThroughTheBrowser(t *testing.T) {
	f := setup(t)
	f.env = map[string]string{}
	srv := httptest.NewUnstartedServer(nil)
	cfg := &config.Config{BaseDomain: "envs.localhost", ControlHost: "bento.localhost", DataDir: t.TempDir(), InsecureTLS: true, Listen: srv.Listener.Addr().String()}
	cfg.ApplyDefaults(cfg.DataDir)
	service, err := auth.New(auth.Options{Config: cfg, Store: authtest.NewStore()})
	if err != nil {
		t.Fatal(err)
	}
	dashboard := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	srv.Config.Handler = proxy.New(proxy.Deps{Config: cfg, Auth: service, Metrics: prometheus.NewRegistry(), Control: api.New(api.Deps{Ops: f.ops, Auth: service, Static: dashboard})})
	srv.Start()
	defer srv.Close()
	link, err := auth.CreateAdminLink(cfg)
	if err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar, Transport: urls.Transport}
	press(t, browser, link)
	f.app.OpenBrowser = func(ctx context.Context, target string) error {
		press(t, browser, target)
		<-ctx.Done() // xdg-open may wait until the browser is closed
		return ctx.Err()
	}

	f.run(0, "login", urls.Control(cfg))
	contains(t, f.out.String(), "Signed in to http://bento.localhost:", "as admin")
	info, err := os.Stat(filepath.Join(f.app.ConfigDir, "credentials.json"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("credentials: %v, %v", info, err)
	}
	f.run(0, "ls")
	f.run(0, "logout")
	f.run(1, "ls")
}

func TestExpiredLoginNamesTheFix(t *testing.T) {
	f := setup(t)
	server := f.env["BENTO_SERVER"]
	f.env = map[string]string{}
	past := auth.LoginResponse{Token: "person", ExpiresAt: time.Now().Add(-time.Minute)}
	if err := f.app.saveCredentials(credentials{Current: server, Servers: map[string]auth.LoginResponse{server: past}}); err != nil {
		t.Fatal(err)
	}
	f.run(1, "ls")
	contains(t, f.err.String(), "expired", "bento login")
}

// The input is empty, so the server ends at once.
func TestMCPRunsAsAnAgentOfThePerson(t *testing.T) {
	f := setup(t)
	expires := time.Now().Add(time.Hour)
	f.ops.Set("CreateToken", core.TokenResponse{Token: "agent", Info: core.Token{ID: "t1", ExpiresAt: &expires}})
	f.run(0, "mcp")
	created := f.ops.Calls("CreateToken")
	if len(created) != 1 {
		t.Fatalf("%d tokens", len(created))
	}
	req := created[0].Args[0].(core.TokenRequest)
	if req.Kind != core.IdentityAgent || req.ID != "mcp-ada@example.com" || time.Duration(req.TTL) != time.Hour {
		t.Errorf("%+v", req)
	}
	if gone := f.ops.Calls("DeleteToken"); len(gone) != 1 || gone[0].Args[0] != "t1" {
		t.Errorf("the token stays valid: %v", gone)
	}
}

func TestTokenForThePlatformHost(t *testing.T) {
	f := setup(t)
	f.ops.Set("CreateToken", core.TokenResponse{Token: "bento_join", Info: core.Token{Identity: core.Identity{Kind: core.IdentityRunner, ID: "db1"}, Platform: true}})
	if out := f.run(0, "token", "create", "runner", "db1", "--platform"); out != "bento_join\n" {
		t.Errorf("the token is not alone on standard output: %q", out)
	}
	contains(t, f.err.String(), "bento runner join http", "shared servers")
	f.run(0, "token", "create", "runner", "host2")
	if strings.Contains(f.err.String(), "shared servers") {
		t.Errorf("an ordinary host: %s", f.err)
	}
	var asked []bool
	for _, c := range f.ops.Calls("CreateToken") {
		asked = append(asked, c.Args[0].(core.TokenRequest).Platform)
	}
	if !slices.Equal(asked, []bool{true, false}) {
		t.Errorf("platform = %v", asked)
	}
	f.run(2, "token", "create", "agent", "bot", "--platform")
}

func TestListShowsWhatIsMine(t *testing.T) {
	f := setup(t)
	ada, bot := core.Identity{Kind: core.IdentityUser, ID: "ada@example.com"}, core.Identity{Kind: core.IdentityAgent, ID: "bot"}
	f.ops.Set("List", []core.Summary{{Name: "shop", Creator: ada, Mine: true}, {Name: "other", Creator: bot}})
	contains(t, f.run(0, "ls"), "CREATED BY", "shop", "ada@example.com", "other", "agent:bot")
	if out := f.run(0, "ls", "--mine"); strings.Contains(out, "other") || !strings.Contains(out, "shop") {
		t.Errorf("%q", out)
	}
}

func TestDestroyNamesTheOthers(t *testing.T) {
	f := setup(t)
	f.ops.Set("Destroy", core.ChangeResult{Name: "shop", Others: []core.Identity{{Kind: core.IdentityUser, ID: "ben@example.com"}}})
	contains(t, f.run(0, "rm", "shop", "--yes"), "It also has work of ben@example.com")
}

func TestEventsPrintThePastAndThenFollow(t *testing.T) {
	f := setup(t)
	at := time.Now()
	f.ops.Set("Timeline", []core.Event{{Seq: 7, At: at, EnvName: "shop", State: core.StateMigrating}, {Seq: 6, At: at, EnvName: "shop", State: core.StateProvisioning}})
	f.ops.Set("Events", []core.Event{{Seq: 7}, {Seq: 8, At: at, EnvName: "shop", State: core.StateReady}})
	r, w := io.Pipe()
	f.app.Out = w
	ctx, cancel := context.WithCancel(t.Context())
	exit := make(chan int)
	go func() { exit <- f.app.Run(ctx, []string{"events", "--json"}) }()
	lines := json.NewDecoder(r)
	for _, want := range []int64{6, 7, 8} {
		var ev core.Event
		if err := lines.Decode(&ev); err != nil || ev.Seq != want {
			t.Fatalf("event %d (%v), want %d", ev.Seq, err, want)
		}
	}
	cancel()
	if code := <-exit; code != 0 {
		t.Errorf("exit %d after an interruption", code)
	}
}

func TestOneFileOfAReport(t *testing.T) {
	f := setup(t)
	f.ops.Set("ReportFile", []byte("answer"))
	if out := f.run(0, "job", "report", "shop", "r1", "--file", "shots/a.txt"); out != "answer" {
		t.Errorf("%q", out)
	}
	if got := f.ops.Calls("ReportFile")[0].Args; !slices.Equal(got, []any{"shop", "r1", "shots/a.txt"}) {
		t.Errorf("asked for %q", got)
	}
	f.app.Terminal = true
	f.ops.Set("ReportFile", []byte("\x89PNG\x00"))
	f.run(2, "job", "report", "shop", "r1", "--file", "a.png")
	f.run(0, "job", "report", "shop", "r1", "--file", "a.png", "--output", "a.png")
	if got := read(t, filepath.Join(f.app.Dir, "a.png")); got != "\x89PNG\x00" {
		t.Errorf("%q", got)
	}
}

func TestJobReport(t *testing.T) {
	f := setup(t)
	f.ops.Set("JobReport", apitest.Report{Name: "junit.xml", Content: []byte("<tests/>")})
	if out := f.run(0, "job", "report", "shop", "r1"); out != "<tests/>" {
		t.Errorf("%q", out)
	}
	f.run(0, "job", "report", "shop", "r1", "--output", "out.xml")
	if got := read(t, filepath.Join(f.app.Dir, "out.xml")); got != "<tests/>" {
		t.Errorf("%q", got)
	}
}

func TestAudit(t *testing.T) {
	f := setup(t)
	f.ops.Set("Timeline", []core.Event{{Seq: 9, Actor: "user:ada@example.com", EnvName: "shop", Type: "action", Message: "redeploy"}})
	contains(t, f.run(0, "audit", "--env", "shop", "--type", "action", "--limit", "5"), "user:ada@example.com", "redeploy")
	if got := f.ops.Calls("Timeline")[0].Args[0].(core.AuditFilter); got != (core.AuditFilter{Env: "shop", Type: "action", Limit: 5}) {
		t.Errorf("%+v", got)
	}
}

func TestRevisionsNameWhatChanged(t *testing.T) {
	f := setup(t)
	pin := func(commit string, override bool) core.Pin {
		return core.Pin{Commit: core.Commit(commit), Override: override}
	}
	f.ops.Set("Revisions", []core.Revision{
		{Number: 3, Cause: core.Cause{Actor: "user:ada@example.com", Intent: "rollback"}, RollbackOf: 1, Components: map[string]core.Pin{"api": pin("aaaaaaaaaaaa", true), "web": pin("bbbbbbbbbbbb", false)}},
		{Number: 2, Cause: core.Cause{Intent: "override-updated"}, Components: map[string]core.Pin{"api": pin("cccccccccccc", true), "web": pin("bbbbbbbbbbbb", false), "worker": pin("dddddddddddd", true)}},
		{Number: 1, Cause: core.Cause{Intent: "create"}, Components: map[string]core.Pin{"api": pin("aaaaaaaaaaaa", true), "web": pin("bbbbbbbbbbbb", false)}},
	})
	lines := strings.Split(strings.TrimSpace(f.run(0, "revisions", "shop")), "\n")
	if len(lines) != 4 {
		t.Fatalf("%q", lines)
	}
	contains(t, lines[1], "rollback to 1", "api aaaaaaa", "worker removed")
	contains(t, lines[2], "api ccccccc", "worker ddddddd")
	contains(t, lines[3], "api aaaaaaa")
	for _, line := range lines[1:] {
		if strings.Contains(line, "web") {
			t.Errorf("a component that did not change is listed: %q", line)
		}
	}
}

// Scripts read standard output, so with --json it is one JSON value and nothing else.
func TestEveryCommandHasJSONOutput(t *testing.T) {
	f := setup(t)
	f.git(nil)
	f.ops.Set("Wait", core.WaitResult{Done: true, Status: core.Status{Name: "a", State: core.StateReady}})
	change := core.ChangeResult{Name: "a"}
	for _, m := range []string{"Create", "Redeploy", "Refresh", "Rollback", "Start", "ResetData", "SaveData", "Move", "LeavePullRequest"} {
		f.ops.Set(m, change)
	}
	f.ops.Set("RunJob", core.JobRun{ID: "r1", Component: "e2e", State: "succeeded"})
	f.ops.Set("Retest", core.Verdict{State: core.TestsPassed})
	for _, args := range []string{
		"up", "up a --dry-run", "ls", "logs a api", "logs a api --instances", "rm a --yes", "rm a --dry-run", "describe a", "wait a", "redeploy a api", "redeploy a --no-wait",
		"pr ls", "pr up api#1", "pr up api#1 web#2 --name a --dry-run", "pr leave a api#1",
		"data ls", "data save a orders", "data save a orders --dry-run", "data rm orders --yes", "reset-data a --data orders --yes",
		"refresh a", "revisions a", "rollback a 1", "stop a", "start a", "move a h2 --dry-run", "move a --no-wait", "reset-data a --yes", "extend a 24h",
		"job run a e2e", "job ls a", "job report a r1", "test a", "test a --no-wait", "catalog", "audit",
		"host ls", "host drain h", "host rm h --yes", "token ls", "token create agent bot", "token rm t",
		"secret ls", "secret set S", "secret rm S --yes", "egress ls", "egress allow api x.test:443", "egress revoke api x.test",
		"sweep confirm --yes", "baseline verify", "doctor", "logout", "version",
	} {
		f.app.In = strings.NewReader("value\n")
		f.out.Reset()
		f.err.Reset()
		code := f.app.Run(t.Context(), append(strings.Fields(args), "--json"))
		if !json.Valid(f.out.Bytes()) || code != 0 && args != "doctor" {
			t.Errorf("bento %s: exit %d, %q %q", args, code, f.out, f.err)
		}
	}
}

func TestLocalModeUsesTheOrdinaryCommands(t *testing.T) {
	f := setup(t)
	defer func(l func(context.Context, *App, []string) error, m func(context.Context, *App) error) {
		Local, LocalMCP = l, m
	}(Local, LocalMCP)
	contains(t, f.run(0, "help"), "local <command>")

	here := apitest.New()
	here.Set("Logs", core.LogPage{Lines: []core.LogLine{{Text: "hello"}}})
	here.Set("Wait", core.WaitResult{Done: true, Status: core.Status{Name: "shop", State: core.StateFailed, Reason: core.ReasonHealthTimeout}})
	Local = func(ctx context.Context, a *App, args []string) error {
		return a.With(here, "bento local", nil).Command(ctx, args...)
	}
	f.env = map[string]string{} // no server, no login
	contains(t, f.run(0, "local", "logs", "shop", "api"), "hello")
	contains(t, f.run(1, "local", "wait", "shop"), "shop is failed")
	f.run(2, "local", "logs")
	contains(t, f.err.String(), "bento local logs: ", "Usage: bento local logs [--name <environment>] <component> [flags]")
	if n := len(f.ops.Calls("")); n != 0 {
		t.Errorf("the server received %d calls", n)
	}
	Local = func(context.Context, *App, []string) error { return core.Errorf(core.ReasonConflict, "no") }
	contains(t, f.run(1, "local", "up", "--json"), `"reason": "conflict"`)

	called := false
	LocalMCP = func(context.Context, *App) error { called = true; return nil }
	if f.run(0, "mcp", "--local"); !called {
		t.Error("bento mcp --local did not reach local mode")
	}
}

func TestAServerRoleThatIsStoppedHasNotFailed(t *testing.T) {
	before := Runner
	t.Cleanup(func() { Runner = before })
	for name, tc := range map[string]struct {
		stopped bool
		err     error
		code    int
	}{
		"stopped":                     {true, fmt.Errorf("the connection ended: %w", context.Canceled), 0},
		"failed while it was stopped": {true, errors.New("the disk is full"), 130},
		"failed by itself":            {false, errors.New("the disk is full"), 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			Runner = func(context.Context, []string) error {
				if tc.stopped {
					cancel()
				}
				return tc.err
			}
			if code := f.app.Run(ctx, []string{"runner"}); code != tc.code {
				t.Errorf("exit code %d, want %d", code, tc.code)
			}
		})
	}
}

// keyboard is a person who presses Ctrl-C at the first question.
type keyboard struct {
	interrupt func()
	never     chan struct{}
}

func (k keyboard) Read([]byte) (int, error) {
	k.interrupt()
	<-k.never
	return 0, io.EOF
}

func TestAnInterruptEndsAQuestion(t *testing.T) {
	for _, args := range [][]string{{"host", "rm", "h"}, {"secret", "set", "S"}} {
		f := setup(t)
		ctx, cancel := context.WithCancel(t.Context())
		k := keyboard{cancel, make(chan struct{})}
		defer close(k.never)
		f.app.Interactive, f.app.In = true, k
		exit := make(chan int, 1)
		go func() { exit <- f.app.Run(ctx, args) }()
		select {
		case code := <-exit:
			if code != 130 {
				t.Errorf("%v: exit %d", args, code)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%v still waits for an answer", args)
		}
	}
}

func TestWaitSaysWhyThereIsNoStatus(t *testing.T) {
	f := setup(t)
	f.ops.Set("Wait", core.WaitResult{Status: core.Status{Name: "shop", State: core.StateStarting}})
	contains(t, f.run(3, "wait", "shop", "--timeout", "0"), "shop is starting")
	f.env["BENTO_SERVER"] = "http://127.0.0.1:1"
	f.run(1, "wait", "shop", "--timeout", "50ms")
	contains(t, f.err.String(), "connection refused")
}

func TestEventsFromTheBeginning(t *testing.T) {
	f := setup(t)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	f.app.Run(ctx, []string{"events", "--after", "0"})
	if calls := f.ops.Calls("Events"); len(calls) != 1 || calls[0].Args[1] != int64(0) || len(f.ops.Calls("Timeline")) != 0 {
		t.Errorf("%+v", f.ops.Calls(""))
	}
	f.run(2, "events", "--after", "-1")
}

func TestFollowedLogsSayWhatIsMissing(t *testing.T) {
	f := setup(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reads := 0
	f.ops.Set("Logs", func(apitest.Call) (core.LogPage, error) {
		if reads++; reads == 3 {
			cancel()
		}
		return core.LogPage{Truncated: reads == 2, Lines: []core.LogLine{{At: time.Now(), Text: "hello"}}}, nil
	})
	f.app.Run(ctx, []string{"logs", "shop", "api", "-f"})
	if n := strings.Count(f.err.String(), "lines are left out"); n != 1 {
		t.Errorf("%d warnings: %s", n, f.err)
	}
}

func TestAMissingJobReportIsNamed(t *testing.T) {
	f := setup(t)
	f.ops.Set("RunJob", core.JobRun{ID: "r1", Component: "e2e", State: "succeeded"})
	f.run(0, "job", "run", "shop", "e2e", "--report", "out.xml")
	contains(t, f.err.String(), "out.xml", "no report")
	f.run(2, "job", "run", "shop", "e2e", "--report", "out.xml", "--no-wait")
}

func TestLogoutLeavesTheServerInUse(t *testing.T) {
	f := setup(t)
	f.env = map[string]string{"BENTO_SERVER": "https://b.test"}
	login := auth.LoginResponse{Token: "person"}
	if err := f.app.saveCredentials(credentials{Current: "https://a.test", Servers: map[string]auth.LoginResponse{"https://a.test": login, "https://b.test": login}}); err != nil {
		t.Fatal(err)
	}
	contains(t, f.run(0, "logout"), "Signed out of https://b.test")
	creds, err := f.app.credentials()
	if _, still := creds.Servers["https://a.test"]; err != nil || !still || len(creds.Servers) != 1 {
		t.Errorf("%+v, %v", creds, err)
	}
}

func TestHostUpdateAsJSON(t *testing.T) {
	f := setup(t)
	for hosts, want := range map[string]string{
		`{"h1":true,"h2":true,"h3":false}`: `{"manual":{"h3":"It is not connected"},"updated":["h1","h2"]}`,
		`{}`:                               `{"manual":{},"updated":[]}`,
	} {
		var able map[string]bool
		if err := json.Unmarshal([]byte(hosts), &able); err != nil {
			t.Fatal(err)
		}
		var view core.SystemView
		for _, id := range slices.Sorted(maps.Keys(able)) {
			h := core.HostVersion{ID: core.HostID(id), CanUpdate: able[id], Connected: true, State: core.VersionCurrent}
			if !able[id] {
				h.Manual = "It is not connected"
			}
			view.Hosts = append(view.Hosts, h)
		}
		f.ops.Set("System", view)
		var got bytes.Buffer
		if err := json.Compact(&got, []byte(f.run(0, "host", "update", "--all", "--json"))); err != nil || got.String() != want {
			t.Errorf("%s, %v", got.String(), err)
		}
	}
}

func TestHostsShowWhichReserveCounts(t *testing.T) {
	f := setup(t)
	limit := core.Limit{Reserve: 256 << 20, Memory: 512 << 20}
	f.ops.Set("Capacity", core.CapacityView{Components: map[string]core.ComponentUse{
		"api":    {Limit: limit, Containers: 2, Learned: 112 << 20, CountsLearned: true},
		"web":    {Limit: limit, Containers: 2, Learned: 96 << 20, Suggested: 96 << 20},
		"worker": {Limit: limit, Containers: 1},
	}})
	out := f.run(0, "host", "ls")
	for _, want := range []string{`api +2 .* 256 MB +112 MB +512 MB +learned\n`, `web +2 .* 256 MB +96 MB +512 MB +reserve, better 96 MB\n`, `worker +1 .* 256 MB +- +512 MB +reserve\n`} {
		if !regexp.MustCompile(want).MatchString(out) {
			t.Errorf("no line %q in:\n%s", want, out)
		}
	}
}

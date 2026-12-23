package e2e_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"bento/internal/client"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/lab"
	"bento/internal/render"
	"bento/internal/urls"
)

const (
	platformHost core.HostID = "host1" // also runs the shared servers
	secondHost   core.HostID = "host2"

	// grace is how long an environment outlives its last pull request.
	grace = 4 * time.Second
)

// stack is one installation: a lab, a control process and two runners.
type stack struct {
	web     *http.Client    // signed in to the dashboard
	ctx     context.Context // ends when the run is interrupted or its time is nearly over
	dir     string
	bento   string // binary for this machine
	version string
	home    string // of the person at the command line
	server  string // http://bento.localhost:port
	metrics string // address for a monitoring system
	lab     *lab.Lab
	docker  dockerHost
	admin   *client.Client // signed in as ada, who is an admin

	control *process
	runners map[core.HostID]*process

	// The environment whose last pull request was abandoned, and when.
	abandoned   core.Status
	abandonedAt time.Time
}

// start builds Bento and brings up an empty installation. ctx ends early enough
// before the test's deadline to clean up.
func start(t *testing.T, ctx context.Context) *stack {
	t.Helper()
	began := time.Now()
	step := func(what string) { t.Logf("%5.1fs %s", time.Since(began).Seconds(), what) }
	reapDeadStacks(t)

	dir, err := os.MkdirTemp("", stackDirs)
	if err != nil {
		t.Fatal(err)
	}
	s := &stack{ctx: ctx, dir: dir, bento: filepath.Join(dir, "bento"), home: filepath.Join(dir, "home"), runners: map[core.HostID]*process{}}
	// First in, last out: the folder goes when everything that uses it is gone.
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	if err := os.WriteFile(filepath.Join(dir, "owner"), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		t.Fatal(err)
	}
	s.docker = newDocker(t, ctx)

	s.version = versionOf(dir)
	built := make(chan error, 2)
	go func() { built <- buildBento(ctx, s.bento, s.version) }()
	go func() { built <- buildBento(ctx, s.linux(), s.version, "GOOS=linux", "GOARCH="+s.docker.arch) }()

	ports, err := lab.FreePorts(1)
	if err != nil {
		t.Fatal(err)
	}
	s.metrics = fmt.Sprint("127.0.0.1:", ports[0])
	s.lab, err = lab.New(ctx, lab.Options{Dir: filepath.Join(dir, "lab"), Edit: func(c *config.Config) {
		c.Lifetime.Grace = core.Duration(grace)
		c.Quotas.Agents.Environments = 1
		c.Quotas.People.Environments = 20
		// Its environment would appear at 02:00 in the middle of a run.
		c.Baseline.Verify = new(bool)
		c.Limits.Components = map[string]config.LimitEntry{hog: s.docker.hogLimit()}
		c.MetricsListen = s.metrics
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.close(t) })
	step("the lab runs, prefix " + s.lab.Prefix)
	if err := errors.Join(<-built, <-built); err != nil {
		t.Fatal(err)
	}
	step("bento is built")

	s.server = "http://" + s.lab.Loaded().ControlHost + ":" + port(s.lab.BentoAddr)
	s.startControl(t)
	s.signIn(t)
	step("signed in")
	s.metricsAreGuarded(t)
	pools := s.docker.freePools(t, 2)
	for i, host := range []core.HostID{platformHost, secondHost} {
		s.join(t, host, pools[i])
		s.startRunner(t, host)
	}
	step("both runners joined")
	if err := s.lab.WaitBuilds(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.lab.Connect(ctx, s.token(t)); err != nil {
		t.Fatal(err)
	}
	step("every image of main is built")
	s.eventually(t, "the shared servers are up", 2*time.Minute, func() error {
		view, err := s.admin.Capacity(ctx, core.Identity{})
		if err != nil {
			return err
		}
		for _, name := range []string{"postgres", "mongodb", "clickhouse", "rabbitmq", "auth"} {
			if h := view.Shared[name]; !h.OK {
				return fmt.Errorf("%s: %s", name, h.Message)
			}
		}
		if len(view.Hosts) != 2 {
			return fmt.Errorf("%d hosts", len(view.Hosts))
		}
		return nil
	})
	step("the shared servers are up")
	return s
}

// versionOf keeps the gate image of a stack apart from those of other installations.
func versionOf(dir string) string {
	return "0.1.0-" + strings.TrimPrefix(filepath.Base(dir), "bento-e2e-")
}

func buildBento(ctx context.Context, out, version string, env ...string) error {
	cmd := exec.CommandContext(ctx, "go", "build", "-trimpath", "-ldflags", "-s -w -X bento/internal/cli.Version="+version, "-o", out, "bento/cmd/bento")
	cmd.Env = append(append(cmd.Environ(), "CGO_ENABLED=0"), env...)
	if raw, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("build bento: %w\n%s", err, raw)
	}
	return nil
}

// linux is the build that the gate runs.
func (s *stack) linux() string { return filepath.Join(s.dir, "bento-linux") }

func port(addr string) string { return addr[strings.LastIndexByte(addr, ':')+1:] }

// close stops the processes and removes everything on Docker. Bento goes first,
// or it creates things again.
func (s *stack) close(t *testing.T) {
	for _, p := range s.runners {
		p.stop()
	}
	if s.control != nil {
		s.control.stop()
	}
	killGroups(s.dir)
	if t.Failed() {
		t.Log(s.log("control", 60, " ERROR ", " WARN "))
	}
	s.keepLogs(t)
	if err := s.lab.Close(); err != nil {
		t.Error(err)
	}
	s.docker.removeGateImage(t, render.GateImage+":"+s.version)
	if left := s.docker.leftovers(t, s.lab.Prefix, s.lab.ID, s.lab.Registry); len(left) > 0 {
		t.Errorf("left on Docker: %s", strings.Join(left, ", "))
	}
}

// keepLogs copies the logs of the processes to the folder in BENTO_E2E_LOGS.
func (s *stack) keepLogs(t *testing.T) {
	to := os.Getenv("BENTO_E2E_LOGS")
	if to == "" {
		return
	}
	for _, name := range []string{"control", string(platformHost), string(secondHost)} {
		raw, err := os.ReadFile(s.logPath(name))
		if err == nil {
			err = os.WriteFile(filepath.Join(to, name+".log"), raw, 0o600)
		}
		if err != nil {
			t.Log(err)
		}
	}
}

// ---- processes ------------------------------------------------------------------

// process is a bento process in a group of its own, so that what it started can
// be ended after it was killed.
type process struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func (s *stack) logPath(name string) string { return filepath.Join(s.dir, name+".log") }

func (s *stack) spawn(t *testing.T, name string, env []string, args ...string) *process {
	t.Helper()
	out, err := os.OpenFile(s.logPath(name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	cmd := exec.Command(s.bento, args...)
	cmd.Env = append(cleanEnv(), env...)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	rememberGroup(t, s.dir, cmd.Process.Pid)
	p := &process{cmd: cmd, done: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(p.done) }()
	return p
}

// kill is kill -9 of this process only. What it has started goes on.
func (p *process) kill() {
	_ = p.cmd.Process.Kill()
	<-p.done
}

func (p *process) stop() {
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(20 * time.Second):
		p.kill()
	}
}

func (p *process) running() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// cleanEnv is this process's environment without settings of another Bento.
func cleanEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "BENTO_") {
			out = append(out, kv)
		}
	}
	return out
}

func (s *stack) startControl(t *testing.T) {
	t.Helper()
	s.control = s.spawn(t, "control", nil, "serve", "--config", s.lab.Config)
	s.eventually(t, "control answers", 30*time.Second, func() error {
		if !s.control.running() {
			t.Fatalf("control ended:\n%s", s.log("control", 30))
		}
		res, err := browser(nil).Get(s.server + "/healthz")
		if err != nil {
			return err
		}
		res.Body.Close()
		if res.StatusCode >= 500 {
			return fmt.Errorf("status %d", res.StatusCode)
		}
		return nil
	})
}

// metricsAreGuarded: they name environments, repositories and hosts.
func (s *stack) metricsAreGuarded(t *testing.T) {
	t.Helper()
	for address, want := range map[string]int{s.server + "/metrics": http.StatusUnauthorized, "http://" + s.metrics + "/metrics": http.StatusOK} {
		res, err := browser(nil).Get(address)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("%s answers %d, want %d", address, res.StatusCode, want)
		}
	}
}

// personal: this host uses the default folders of a person's machine. On Linux
// the defaults are those of a server, which a test must not touch.
func (s *stack) personal(host core.HostID) bool {
	return host == platformHost && runtime.GOOS != "linux"
}

func (s *stack) runnerFile(host core.HostID) string {
	return filepath.Join(s.dir, string(host), "runner.yaml")
}

// join registers a host the way an operator does, with a one-time token.
func (s *stack) join(t *testing.T, host core.HostID, pool string) {
	t.Helper()
	var join core.TokenResponse
	create := []string{"token", "create", "runner", string(host)}
	if host == platformHost {
		create = append(create, "--platform")
	}
	s.cliJSON(t, &join, create...)
	args := []string{"runner", "join", s.server, "--network-pool", pool} // the pool, because tests share a Docker
	if !s.personal(host) {
		args = append(args, "--config", s.runnerFile(host), "--data-dir", filepath.Join(s.dir, string(host), "data"))
	}
	if out := s.run(t, join.Token, nil, args...); out.code != 0 {
		t.Fatalf("join %s: %s", host, out)
	}
}

func (s *stack) startRunner(t *testing.T, host core.HostID) {
	t.Helper()
	args, env := []string{"runner"}, []string(nil)
	if s.personal(host) {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		// The settings of the test's person, with the Docker of whoever runs it.
		env = []string{"HOME=" + s.home, "DOCKER_CONFIG=" + cmp.Or(os.Getenv("DOCKER_CONFIG"), filepath.Join(home, ".docker"))}
	} else {
		args = append(args, "--config", s.runnerFile(host))
	}
	s.runners[host] = s.spawn(t, string(host), env, args...) // it finds the gate's build beside its own
}

// ---- command line ---------------------------------------------------------------

type output struct {
	args           []string
	stdout, stderr string
	code           int
}

func (o output) String() string {
	return fmt.Sprintf("bento %s: exit %d\n%s%s", strings.Join(o.args, " "), o.code, o.stdout, o.stderr)
}

// personEnv makes the command line use the settings of the person of this test,
// not those of whoever runs it.
func (s *stack) personEnv() []string {
	return append(cleanEnv(), "HOME="+s.home, "XDG_CONFIG_HOME="+filepath.Join(s.home, ".config"))
}

func (s *stack) command(ctx context.Context, env []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, s.bento, args...)
	cmd.Env = append(s.personEnv(), env...)
	return cmd
}

func (s *stack) run(t *testing.T, stdin string, env []string, args ...string) output {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := s.command(s.ctx, env, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(stdin), &stdout, &stderr
	err := cmd.Run()
	if exit := new(exec.ExitError); err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return output{args, stdout.String(), stderr.String(), cmd.ProcessState.ExitCode()}
}

// cli runs a command that has to succeed.
func (s *stack) cli(t *testing.T, args ...string) string {
	t.Helper()
	out := s.run(t, "", nil, args...)
	if out.code != 0 {
		t.Fatal(out)
	}
	return out.stdout
}

func (s *stack) cliJSON(t *testing.T, into any, args ...string) {
	t.Helper()
	raw := s.cli(t, append(args, "--json")...)
	if err := json.Unmarshal([]byte(raw), into); err != nil {
		t.Fatalf("bento %s printed no JSON: %v\n%s", strings.Join(args, " "), err, raw)
	}
}

// ---- signing in -----------------------------------------------------------------

// browser keeps cookies and finds names below .localhost, like a real one.
func browser(jar http.CookieJar) *http.Client {
	return &http.Client{Timeout: 30 * time.Second, Transport: urls.Transport, Jar: jar}
}

var (
	urlRE    = regexp.MustCompile(`http://\S+`)
	actionRE = regexp.MustCompile(`<form[^>]*action="([^"]+)"`)
	inputRE  = regexp.MustCompile(`<input[^>]*>`)
	nameRE   = regexp.MustCompile(`\bname="([^"]*)"`)
	valueRE  = regexp.MustCompile(`\bvalue="([^"]*)"`)
)

// signIn opens the admin link in a browser and signs the command line in there.
func (s *stack) signIn(t *testing.T) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	web := browser(jar)
	s.web = web
	link := urlRE.FindString(s.cli(t, "admin-link", "--config", s.lab.Config))
	s.submit(t, web, link)

	cmd := s.command(s.ctx, nil, "login", s.server, "--no-browser")
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var said bytes.Buffer
	buf := make([]byte, 4096)
	for urlRE.FindString(said.String()) == "" || !strings.HasSuffix(said.String(), "\n") {
		n, err := stderr.Read(buf)
		said.Write(buf[:n])
		if err != nil {
			t.Fatalf("bento login printed no address: %v", err)
		}
	}
	s.submit(t, web, urlRE.FindString(said.String()))
	if err := cmd.Wait(); err != nil {
		t.Fatalf("bento login: %v", err)
	}
	s.admin = client.New(s.server, client.Static(s.token(t)))
	me, err := s.admin.Me(s.ctx)
	if err != nil || me.Identity.ID != lab.Email("ada") {
		t.Fatalf("signed in as %+v, %v", me.Identity, err)
	}
}

// submit opens a page and sends its form, as a person who presses the button.
func (s *stack) submit(t *testing.T, web *http.Client, address string) {
	t.Helper()
	res, err := web.Get(address)
	if err != nil {
		t.Fatal(err)
	}
	page, err := io.ReadAll(res.Body)
	res.Body.Close()
	action := actionRE.FindSubmatch(page)
	if err != nil || action == nil {
		t.Fatalf("no form on the page of a sign-in link (status %d, %v)", res.StatusCode, err)
	}
	target, err := res.Request.URL.Parse(html.UnescapeString(string(action[1])))
	if err != nil {
		t.Fatal(err)
	}
	form := url.Values{}
	for _, tag := range inputRE.FindAll(page, -1) {
		if name := nameRE.FindSubmatch(tag); name != nil {
			value := ""
			if v := valueRE.FindSubmatch(tag); v != nil {
				value = html.UnescapeString(string(v[1]))
			}
			form.Set(string(name[1]), value)
		}
	}
	req, err := http.NewRequestWithContext(s.ctx, http.MethodPost, target.String(), strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", s.server)
	if res, err = web.Do(req); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("the sign-in form was answered with status %d", res.StatusCode)
	}
}

// visit opens an address as a person without a session: it is sent to the shop's
// sign-in page, picks Ada there, and has to end up where it wanted to go.
func (s *stack) visit(t *testing.T, address string) string {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	web := browser(jar)
	res, err := web.Get(address)
	if err != nil {
		t.Fatal(err)
	}
	page, err := io.ReadAll(res.Body)
	res.Body.Close()
	action := actionRE.FindSubmatch(page)
	if err != nil || action == nil {
		t.Fatalf("%s did not lead to a sign-in form (status %d, %v):\n%s", address, res.StatusCode, err, page)
	}
	target, err := res.Request.URL.Parse(html.UnescapeString(string(action[1])))
	if err != nil {
		t.Fatal(err)
	}
	form := url.Values{"email": {lab.Email("ada")}, "return_to": {res.Request.URL.Query().Get("return_to")}}
	if res, err = web.PostForm(target.String(), form); err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	page, err = io.ReadAll(res.Body)
	if err != nil || res.StatusCode != http.StatusOK || res.Request.URL.String() != address {
		t.Fatalf("the sign-in ended at %s with status %d, %v, want %s", res.Request.URL, res.StatusCode, err, address)
	}
	return string(page)
}

// token is what bento login stored for the person.
func (s *stack) token(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(s.home, ".config")
	if runtime.GOOS == "darwin" {
		dir = filepath.Join(s.home, "Library", "Application Support")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "bento", "credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Servers map[string]struct {
			Token string `json:"token"`
		} `json:"servers"`
	}
	if err := json.Unmarshal(raw, &c); err != nil || c.Servers[s.server].Token == "" {
		t.Fatalf("bento login stored no token (%v)", err)
	}
	return c.Servers[s.server].Token
}

// ---- stacks of test processes that died -----------------------------------------

const stackDirs = "bento-e2e-*"

var groupsMu sync.Mutex

func rememberGroup(t *testing.T, dir string, pid int) {
	t.Helper()
	groupsMu.Lock()
	defer groupsMu.Unlock()
	f, err := os.OpenFile(filepath.Join(dir, "groups"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fmt.Fprintln(f, pid)
}

// killGroups ends every process that a stack's processes left behind, such as a
// docker compose whose runner was killed.
func killGroups(dir string) {
	raw, _ := os.ReadFile(filepath.Join(dir, "groups"))
	for line := range strings.FieldsSeq(string(raw)) {
		pid, err := strconv.Atoi(line)
		if err != nil || pid <= 1 {
			continue
		}
		// The number may belong to a stranger by now. Members of our groups name our folder.
		if exec.Command("pgrep", "-g", line, "-f", dir).Run() == nil {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	}
}

// reapDeadStacks cleans up after a run that was killed before it could.
func reapDeadStacks(t *testing.T) {
	t.Helper()
	dirs, err := filepath.Glob(filepath.Join(os.TempDir(), stackDirs))
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range dirs {
		raw, err := os.ReadFile(filepath.Join(dir, "owner"))
		if err != nil {
			continue
		}
		pid, err := strconv.Atoi(string(raw))
		if err != nil || syscall.Kill(pid, 0) == nil {
			continue
		}
		t.Logf("cleaning up after the dead run in %s", dir)
		killGroups(dir)
		if err := lab.Clean(filepath.Join(dir, "lab")); err != nil {
			t.Logf("not everything is gone: %v", err)
			continue
		}
		_, _ = docker(context.Background(), "rmi", render.GateImage+":"+versionOf(dir))
		if err := os.RemoveAll(dir); err != nil {
			t.Log(err)
		}
	}
}

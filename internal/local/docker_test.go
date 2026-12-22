package local_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/cookiejar"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"bento/internal/client"
	"bento/internal/core"
	"bento/internal/lab"
	"bento/internal/render"
	"bento/internal/runner"
	"bento/internal/urls"
)

// TestLocalMode plays a developer's day on real Docker: a lab with a Bento
// server, two checkouts, and bento local as a program.
func TestLocalMode(t *testing.T) {
	if testing.Short() {
		t.Skip("starts containers; skipped with -short")
	}
	if out, err := exec.CommandContext(t.Context(), "docker", "version").CombinedOutput(); err != nil {
		t.Skipf("Docker is not available: %s", out)
	}
	w := newWorld(t)
	for _, step := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"nothing is needed to look", w.looksWithoutAnything},
		{"a login is asked for", w.asksForALogin},
		{"the server is there", w.startServer},
		{"a missing secret has a command", w.missingSecret},
		{"one component with what it needs", w.oneComponent},
		{"left-out services answer", w.leftOutAnswers},
		{"a second checkout", w.secondCheckout},
		{"the address and the test token work", w.addressWorks},
		{"only what changed is built", w.rebuildsOne},
		{"logs and jobs", w.logsAndJobs},
		{"an agent works", w.agentWorks},
		{"the background process dies", w.daemonDies},
		{"a background process without Docker", w.wrongDocker},
		{"versions of an environment on the server", w.fromEnvironment},
		{"the server is gone", w.serverGone},
		{"rm leaves nothing", w.removes},
		{"a catalog file replaces the server", w.catalogFile},
	} {
		if !t.Run(step.name, step.run) {
			break // every step builds on the one before
		}
	}
}

// world is one machine of one developer, beside a lab.
type world struct {
	ctx     context.Context
	began   time.Time
	dir     string
	bento   string
	home    string // of the developer
	prefix  string // of local mode
	pools   []string
	docker  []string // settings that let docker work with another home
	lab     *lab.Lab
	server  string
	control *process
	host    *process
}

const (
	worldDirs = "bento-local-test-"
	secret    = "greeting-key"
	upTime    = "3m"
)

// env has a name of its own in each run, because built images are found by it.
var env = fmt.Sprintf("shop%05d", rand.IntN(100000))

func newWorld(t *testing.T) *world {
	t.Helper()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	t.Cleanup(stop)
	if end, ok := t.Deadline(); ok { // leave time to clean up
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, end.Add(-time.Minute))
		t.Cleanup(cancel)
	}
	dir, err := os.MkdirTemp("", worldDirs)
	if err != nil {
		t.Fatal(err)
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		t.Fatal(err)
	}
	id := strings.TrimPrefix(filepath.Base(dir), worldDirs)
	w := &world{ctx: ctx, began: time.Now(), dir: dir, bento: filepath.Join(dir, "bento"), home: filepath.Join(dir, "home"), prefix: "lt" + id[:min(6, len(id))]}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	w.pools = freePools(t, 2)
	w.docker = dockerSettings(t, dir)
	put(t, filepath.Join(w.local(), "config.yaml"), fmt.Sprintf("prefix: %s\nnetwork_pool: %s\n", w.prefix, w.pools[0]))

	built := make(chan error, 2)
	arch := docker(t, "version", "--format", "{{.Server.Arch}}")
	go func() { built <- buildBento(ctx, w.bento) }()
	go func() { built <- buildBento(ctx, w.bento+"-linux", "GOOS=linux", "GOARCH="+arch) }()
	t.Cleanup(func() { w.cleanUp(t) })
	w.lab, err = lab.New(ctx, lab.Options{Dir: filepath.Join(dir, "lab")})
	if err := errors.Join(err, <-built, <-built); err != nil {
		t.Fatal(err)
	}
	w.server = "http://" + w.lab.Loaded().ControlHost + w.lab.BentoAddr[strings.LastIndexByte(w.lab.BentoAddr, ':'):]
	for _, repo := range []core.RepoName{"api", "frontend"} {
		if err := w.lab.WriteCheckout(ctx, repo, "main", w.checkout(string(repo))); err != nil {
			t.Fatal(err)
		}
	}
	w.say(t, "the lab runs")
	return w
}

func (w *world) say(t *testing.T, what string) {
	t.Helper()
	t.Logf("%5.1fs %s", time.Since(w.began).Seconds(), what)
}

func (w *world) checkout(repo string) string { return filepath.Join(w.dir, "work", repo) }

func (w *world) config() string {
	if runtime.GOOS == "darwin" {
		return filepath.Join(w.home, "Library", "Application Support", "bento")
	}
	return filepath.Join(w.home, ".config", "bento")
}

func (w *world) local() string { return filepath.Join(w.config(), "local") }

func buildBento(ctx context.Context, out string, env ...string) error {
	cmd := exec.CommandContext(ctx, "go", "build", "-trimpath", "-ldflags", "-s -w -X bento/internal/cli.Version="+versionOf(out), "-o", out, "bento/cmd/bento")
	cmd.Env = append(append(cmd.Environ(), "CGO_ENABLED=0"), env...)
	if raw, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("build bento: %w\n%s", err, raw)
	}
	return nil
}

// versionOf names the gate image, which must not be the one of another Bento here.
func versionOf(binary string) string {
	return "0.1.0-" + strings.TrimPrefix(filepath.Base(filepath.Dir(binary)), worldDirs)
}

// dockerSettings makes docker work with another home directory, with its
// plugins and its address but without any login of the person who runs the test.
func dockerSettings(t *testing.T, dir string) []string {
	t.Helper()
	at := os.Getenv("DOCKER_HOST")
	if at == "" {
		at = docker(t, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
	}
	config := filepath.Join(dir, "docker")
	put(t, filepath.Join(config, "config.json"), "{}")
	from := os.Getenv("DOCKER_CONFIG")
	if from == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		from = filepath.Join(home, ".docker")
	}
	if _, err := os.Stat(filepath.Join(from, "cli-plugins")); err == nil {
		if err := os.Symlink(filepath.Join(from, "cli-plugins"), filepath.Join(config, "cli-plugins")); err != nil {
			t.Fatal(err)
		}
	}
	return []string{"DOCKER_HOST=" + at, "DOCKER_CONFIG=" + config}
}

// freePools finds address ranges that no network on this machine uses.
func freePools(t *testing.T, n int) []string {
	t.Helper()
	used := []netip.Prefix{netip.MustParsePrefix(runner.DefaultNetworkPool), netip.MustParsePrefix("10.232.0.0/16")} // of an ordinary Bento and of the shop
	ids := strings.Fields(docker(t, "network", "ls", "-q"))
	for f := range strings.FieldsSeq(docker(t, append([]string{"network", "inspect", "--format", "{{range .IPAM.Config}}{{.Subnet}} {{end}}"}, ids...)...)) {
		if p, err := netip.ParsePrefix(f); err == nil {
			used = append(used, p)
		}
	}
	var pools []string
	for range 1000 {
		p := netip.PrefixFrom(netip.AddrFrom4([4]byte{10, byte(210 + rand.IntN(20)), byte(rand.IntN(16) * 16), 0}), 20)
		if !slices.ContainsFunc(used, p.Overlaps) {
			pools, used = append(pools, p.String()), append(used, p)
		}
		if len(pools) == n {
			return pools
		}
	}
	t.Fatal("no free address range for project networks")
	return nil
}

// ---- processes ------------------------------------------------------------------

type process struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func (w *world) spawn(t *testing.T, name string, env []string, args ...string) *process {
	t.Helper()
	out, err := os.Create(filepath.Join(w.dir, name+".log"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	cmd := exec.Command(w.bento, args...)
	cmd.Env = append(cleanEnv(), env...)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &process{cmd: cmd, done: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(p.done) }()
	return p
}

func (p *process) stop() {
	if p == nil {
		return
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(20 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

func cleanEnv() []string {
	return slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "BENTO_") || strings.HasPrefix(kv, "XDG_")
	})
}

type result struct {
	args           []string
	stdout, stderr string
	code           int
}

func (r result) String() string {
	return fmt.Sprintf("bento %s: exit %d\n%s%s", strings.Join(r.args, " "), r.code, r.stdout, r.stderr)
}

func (w *world) command(dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(w.ctx, w.bento, args...)
	cmd.Dir = dir
	cmd.Env = append(append(cleanEnv(), "HOME="+w.home, "XDG_CONFIG_HOME="+filepath.Join(w.home, ".config")), w.docker...)
	return cmd
}

func (w *world) run(t *testing.T, dir, stdin string, args ...string) result {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := w.command(dir, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(stdin), &stdout, &stderr
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	if exit := new(exec.ExitError); err != nil && !errors.As(err, &exit) {
		t.Fatalf("bento %s: %v\n%s", strings.Join(args, " "), err, &stderr)
	}
	return result{args, stdout.String(), stderr.String(), cmd.ProcessState.ExitCode()}
}

// here runs bento local in the api's checkout.
func (w *world) here(t *testing.T, args ...string) result {
	t.Helper()
	return w.run(t, w.checkout("api"), "", append([]string{"local"}, args...)...)
}

func (w *world) must(t *testing.T, args ...string) result {
	t.Helper()
	r := w.here(t, args...)
	if r.code != 0 {
		t.Fatalf("%s\n%s", r, w.daemonLog())
	}
	return r
}

func (w *world) refused(t *testing.T, want string, args ...string) {
	t.Helper()
	if r := w.here(t, args...); r.code == 0 || !strings.Contains(r.stderr, want) {
		t.Fatalf("want a refusal with %q, got %s", want, r)
	}
}

func (w *world) status(t *testing.T, args ...string) core.Status {
	t.Helper()
	var st core.Status
	r := w.must(t, append([]string{"describe", "--json"}, args...)...)
	if err := json.Unmarshal([]byte(r.stdout), &st); err != nil {
		t.Fatalf("%v\n%s", err, r)
	}
	return st
}

func (w *world) daemonLog() string {
	raw, _ := os.ReadFile(filepath.Join(w.local(), "daemon.log"))
	return "the log of the background process:\n" + string(raw[max(0, len(raw)-6000):])
}

// daemonPID asks nobody: it is the process that names the directory of this test.
func (w *world) daemonPID(t *testing.T) int {
	t.Helper()
	out, _ := exec.Command("pgrep", "-f", "local daemon --home "+w.local()).Output()
	pids := strings.Fields(string(out))
	if len(pids) > 1 {
		t.Fatalf("%d background processes run", len(pids))
	}
	if len(pids) == 0 {
		return 0
	}
	pid, err := strconv.Atoi(pids[0])
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := dockerRun(args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func dockerRun(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var out, problem bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdout, cmd.Stderr = &out, &problem
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("docker %s: %w\n%s", args[0], err, strings.TrimSpace(problem.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// containers are the IDs of the running service containers.
func (w *world) containers(t *testing.T) map[string]string {
	t.Helper()
	out := docker(t, "ps", "--no-trunc", "--filter", "label=bento.prefix="+w.prefix, "--filter", "label=com.docker.compose.oneoff=False",
		"--format", `{{.Label "com.docker.compose.service"}} {{.ID}}`)
	found := map[string]string{}
	for line := range strings.Lines(out) {
		service, id, _ := strings.Cut(strings.TrimSpace(line), " ")
		found[service] = id
	}
	return found
}

// built are the images that this test's local mode has made.
func (w *world) built(t *testing.T) []string {
	t.Helper()
	var out []string
	for line := range strings.Lines(docker(t, "image", "ls", "--all", "--no-trunc", "--filter", "label=bento.local", "--format", "{{.ID}}")) {
		id := strings.TrimSpace(line)
		if strings.HasPrefix(docker(t, "image", "inspect", "--format", `{{index .Config.Labels "bento.local"}}`, id), env+"-") && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// leftovers names everything on Docker with this test's prefix.
func (w *world) leftovers(t *testing.T) []string {
	t.Helper()
	var left []string
	for kind, list := range map[string][]string{
		"container": {"ps", "-a", "--format", "{{.Names}}"},
		"network":   {"network", "ls", "--format", "{{.Name}}"},
		"volume":    {"volume", "ls", "-q"},
	} {
		for name := range strings.FieldsSeq(docker(t, list...)) {
			if strings.HasPrefix(name, w.prefix+"-") || strings.HasPrefix(name, w.prefix+"_") {
				left = append(left, kind+" "+name)
			}
		}
	}
	for _, id := range w.built(t) {
		left = append(left, "image "+id)
	}
	slices.Sort(left)
	return left
}

// cleanUp ends everything, also after a failure in the middle.
func (w *world) cleanUp(t *testing.T) {
	if t.Failed() {
		t.Log(w.daemonLog())
		for _, name := range []string{"control", "host1"} {
			raw, _ := os.ReadFile(filepath.Join(w.dir, name+".log"))
			t.Logf("the log of %s:\n%s", name, raw[max(0, len(raw)-4000):])
		}
		if w.lab != nil {
			raw, _ := exec.Command("docker", "logs", "--tail", "20", w.lab.Prefix+"-"+core.PlatformProject+"-auth-1").CombinedOutput()
			t.Logf("the sign-in service: %s", raw)
		}
	}
	if pid := w.daemonPID(t); pid != 0 {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	if at, err := os.ReadFile(filepath.Join(w.local(), "daemon.addr")); err == nil && !strings.HasPrefix(string(at), w.dir) {
		_ = os.RemoveAll(filepath.Dir(string(at))) // the socket of the one that was just killed
	}
	w.host.stop()
	w.control.stop()
	for _, left := range w.leftovers(t) {
		kind, name, _ := strings.Cut(left, " ")
		if !t.Failed() {
			t.Errorf("left on Docker: %s", left)
		}
		args := map[string][]string{"container": {"rm", "-f", "-v"}, "network": {"network", "rm"}, "volume": {"volume", "rm"}, "image": {"image", "rm", "-f"}}[kind]
		if _, err := dockerRun(append(args, name)...); err != nil {
			t.Log(err)
		}
	}
	if w.lab != nil {
		if err := w.lab.Close(); err != nil {
			t.Error(err)
		}
	}
	image := render.GateImage + ":" + versionOf(w.bento)
	if out, err := dockerRun("images", "-q", image); err == nil && out != "" {
		if _, err := dockerRun("rmi", image); err != nil {
			t.Error(err)
		}
	}
	w.say(t, "everything is cleaned up")
}

func put(t *testing.T, file, content string) {
	t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o755), os.WriteFile(file, []byte(content), 0o600)); err != nil {
		t.Fatal(err)
	}
}

// eventually repeats try until it succeeds.
func (w *world) eventually(t *testing.T, what string, limit time.Duration, try func() error) {
	t.Helper()
	deadline, tick := time.After(limit), time.NewTicker(200*time.Millisecond)
	defer tick.Stop()
	for {
		err := try()
		if err == nil {
			return
		}
		select {
		case <-tick.C:
		case <-deadline:
			t.Fatalf("%s: %v\n%s", what, err, w.daemonLog())
		case <-w.ctx.Done():
			t.Fatalf("%s: %v (%v)", what, err, w.ctx.Err())
		}
	}
}

// ---- the server -----------------------------------------------------------------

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

// submit opens a page and sends its form, as a person who presses the button.
func (w *world) submit(t *testing.T, web *http.Client, address string) {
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
	req, err := http.NewRequestWithContext(w.ctx, http.MethodPost, target.String(), strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", w.server)
	if res, err = web.Do(req); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("the sign-in form was answered with status %d", res.StatusCode)
	}
}

func (w *world) startServer(t *testing.T) {
	w.control = w.spawn(t, "control", nil, "serve", "--config", w.lab.Config)
	w.eventually(t, "the server answers", 30*time.Second, func() error {
		res, err := browser(nil).Get(w.server + "/healthz")
		if err == nil {
			res.Body.Close()
		}
		return err
	})
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	web := browser(jar)
	link := w.run(t, w.dir, "", "admin-link", "--config", w.lab.Config)
	w.submit(t, web, urlRE.FindString(link.stdout))

	login := w.command(w.dir, "login", w.server, "--no-browser")
	stderr, err := login.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := login.Start(); err != nil {
		t.Fatal(err)
	}
	var said bytes.Buffer
	for buf := make([]byte, 4096); urlRE.FindString(said.String()) == "" || !strings.HasSuffix(said.String(), "\n"); {
		n, err := stderr.Read(buf)
		said.Write(buf[:n])
		if err != nil {
			t.Fatalf("bento login printed no address: %v\n%s", err, &said)
		}
	}
	w.submit(t, web, urlRE.FindString(said.String()))
	if err := login.Wait(); err != nil {
		t.Fatalf("bento login: %v", err)
	}
	w.say(t, "signed in")

	if err := w.lab.WaitBuilds(w.ctx); err != nil {
		t.Fatal(err)
	}
	w.say(t, "every image of main is built")

	// One host with the shared servers, for the sign-in service.
	var join core.TokenResponse
	made := w.run(t, w.dir, "", "token", "create", "runner", "host1", "--platform", "--json")
	if err := json.Unmarshal([]byte(made.stdout), &join); err != nil {
		t.Fatalf("%v\n%s", err, made)
	}
	reg, file := w.lab.Loaded().Registry, filepath.Join(w.dir, "host1", "runner.yaml")
	joined := w.run(t, w.dir, join.Token, "runner", "join", w.server, "--host", "host1", "--platform", "--insecure-http", "--prefix", w.lab.Prefix,
		"--registry", reg.URL, "--registry-user", reg.User, "--registry-token-file", reg.TokenFile, "--registry-insecure",
		"--config", file, "--data-dir", filepath.Join(w.dir, "host1", "data"), "--network-pool", w.pools[1])
	if joined.code != 0 {
		t.Fatal(joined)
	}
	w.host = w.spawn(t, "host1", append([]string{"BENTO_GATE_BINARY=" + w.bento + "-linux"}, w.docker...), "runner", "--config", file)
	w.eventually(t, "the sign-in service is up", 3*time.Minute, func() error {
		r := w.run(t, w.dir, "", "host", "ls", "--json")
		var view core.CapacityView
		if err := json.Unmarshal([]byte(r.stdout), &view); err != nil {
			return fmt.Errorf("%w\n%s", err, r)
		}
		if h := view.Shared["auth"]; !h.OK {
			return errors.New("auth: " + h.Message)
		}
		return nil
	})
	w.say(t, "the sign-in service runs")
}

// ---- the day --------------------------------------------------------------------

func (w *world) looksWithoutAnything(t *testing.T) {
	r := w.must(t, "ls", "--json")
	if strings.TrimSpace(r.stdout) != "[]" {
		t.Errorf("want no environments, got %s", r)
	}
	w.refused(t, "bento local up", "describe")
	if pid := w.daemonPID(t); pid != 0 {
		t.Errorf("looking started the background process %d", pid)
	}
}

func (w *world) asksForALogin(t *testing.T) { w.refused(t, "--catalog", "up", "api") }

func (w *world) missingSecret(t *testing.T) {
	file := filepath.Join(w.checkout("api"), ".bento", "api.yaml")
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	put(t, file, strings.Replace(string(raw), "config:\n", "config:\n  GREETING_KEY: \"{{ secret."+secret+" }}\"\n", 1))
	schema, err := os.ReadFile(filepath.Join(w.checkout("api"), ".env.schema"))
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(w.checkout("api"), ".env.schema"), string(schema)+"\n# @sensitive\nGREETING_KEY=\n")
	w.refused(t, "bento local secret set "+secret, "up", "api", "--name", env)
	if pid := w.daemonPID(t); pid != 0 {
		t.Errorf("a refused up started the background process %d", pid)
	}
	if r := w.run(t, w.dir, "my own value\n", "local", "secret", "set", secret, "api"); r.code != 0 {
		t.Fatal(r)
	}
	if r := w.must(t, "secret", "ls"); !strings.Contains(r.stdout, secret) || strings.Contains(r.stdout, "my own value") {
		t.Error(r)
	}
}

func (w *world) oneComponent(t *testing.T) {
	r := w.must(t, "up", "api", "--name", env, "--timeout", upTime)
	w.say(t, "the api is up")
	t.Log(r)
	st := w.status(t)
	if st.Name != env || st.State != core.StateReady {
		t.Fatalf("got %s in state %s", st.Name, st.State)
	}
	running := w.containers(t)
	for _, name := range []string{"api", "worker", "postgres", "mongodb", "clickhouse", "rabbitmq", render.StandIn} {
		if running[name] == "" {
			t.Errorf("%s does not run", name)
		}
	}
	for _, name := range []string{"frontend", "gateway", "gate", "auth"} {
		if running[name] != "" {
			t.Errorf("%s runs without need", name)
		}
	}
	if n := len(w.built(t)); n != 1 {
		t.Errorf("want one built image, got %d", n)
	}
	if out := docker(t, "inspect", "--format", "{{json .Config.Env}}", running["api"]); !strings.Contains(out, "GREETING_KEY=my own value") || strings.Contains(out, "HTTP_PROXY") {
		t.Errorf("the settings of the api: %s", out)
	}
	if out := docker(t, "ps", "--filter", "label=bento.prefix="+w.prefix, "--format", "{{.Ports}}"); strings.Contains(out, "0.0.0.0") || strings.Contains(out, "[::]") {
		t.Errorf("a port is open to the network: %s", out)
	}
}

type answer struct {
	status int
	header http.Header
	body   string
}

func (w *world) ask(method, address, token, body string, edit ...func(*http.Request)) (answer, error) {
	req, err := http.NewRequestWithContext(w.ctx, method, address, strings.NewReader(body))
	if err != nil {
		return answer{}, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for _, e := range edit {
		e(req)
	}
	c := browser(nil)
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := c.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	return answer{res.StatusCode, res.Header, string(raw)}, err
}

func (w *world) leftOutAnswers(t *testing.T) {
	at := "http://" + docker(t, "port", w.containers(t)[render.StandIn], "80") + "/"
	a, err := w.ask("GET", at, "", "", func(r *http.Request) { r.Host = "frontend" })
	if err != nil || a.status != http.StatusServiceUnavailable || !strings.Contains(a.body, "bento local up frontend") {
		t.Errorf("a left-out service answers %+v, %v", a, err)
	}
	a, err = w.ask("GET", at, "", "", func(r *http.Request) { r.Host = "frontend"; r.Header.Set("Accept", "application/json") })
	if err != nil || !strings.Contains(a.body, `"service":"frontend"`) || !json.Valid([]byte(a.body)) {
		t.Errorf("a left-out service answers a program with %+v, %v", a, err)
	}
	a, err = w.ask("GET", at+"healthz", "", "", func(r *http.Request) { r.Host = "auth" })
	if err != nil || a.status != http.StatusOK {
		t.Errorf("the shared service is not forwarded: %+v, %v", a, err)
	}
}

func (w *world) secondCheckout(t *testing.T) {
	before := w.containers(t)
	r := w.must(t, "up", "gateway", "--with", "../frontend", "--timeout", upTime)
	t.Log(r)
	w.say(t, "gateway and frontend are up")
	after := w.containers(t)
	for _, name := range []string{"api", "worker", "postgres", "mongodb", "clickhouse", "rabbitmq"} {
		if before[name] != after[name] {
			t.Errorf("%s was replaced", name)
		}
	}
	if after["frontend"] == "" || after["gateway"] == "" {
		t.Errorf("frontend and gateway do not run: %v", after)
	}
	if n := len(w.built(t)); n != 2 {
		t.Errorf("want two built images, got %d", n)
	}
}

func (w *world) token(t *testing.T) string {
	t.Helper()
	return strings.TrimSpace(w.must(t, "token").stdout)
}

func (w *world) addressWorks(t *testing.T) {
	st := w.status(t)
	app := st.URLs["app"]
	if !strings.HasPrefix(app, "http://app-"+env+".localhost:") {
		t.Fatalf("the address is %q", app)
	}
	if a, err := w.ask("GET", app+"/", "", ""); err != nil || a.status != http.StatusFound || !strings.Contains(a.header.Get("Location"), "/sign-in") {
		t.Errorf("without a session: %+v, %v", a, err)
	}
	if st.Login == nil || st.Login.Token == "" {
		t.Fatal("describe has no test login")
	}
	if a, err := w.ask("GET", app+"/", st.Login.Token, ""); err != nil || a.status != http.StatusOK {
		t.Errorf("the page: %+v, %v", a, err)
	}
	w.order(t, app, w.token(t))
}

// order goes through the gateway, the api, RabbitMQ and the worker.
func (w *world) order(t *testing.T, app, token string) string {
	t.Helper()
	a, err := w.ask("POST", app+"/api/orders", token, `{"product":"teapot","quantity":2}`, func(r *http.Request) { r.Header.Set("Content-Type", "application/json") })
	var made struct {
		ID any `json:"id"`
	}
	if err == nil {
		err = json.Unmarshal([]byte(a.body), &made)
	}
	if err != nil || a.status/100 != 2 || made.ID == nil {
		t.Fatalf("an order: %+v, %v", a, err)
	}
	at := fmt.Sprintf("%s/api/orders/%v", app, made.ID)
	w.eventually(t, "the worker does the order", 30*time.Second, func() error {
		a, err := w.ask("GET", at, token, "")
		if err == nil && !strings.Contains(a.body, "processed") {
			err = fmt.Errorf("status %d: %s", a.status, a.body)
		}
		return err
	})
	return at
}

func (w *world) rebuildsOne(t *testing.T) {
	before, images := w.containers(t), w.built(t)
	put(t, filepath.Join(w.checkout("frontend"), "VERSION"), "7.0.0-mine")
	r := w.must(t, "up", "--timeout", upTime)
	w.say(t, "one file changed")
	after := w.containers(t)
	for name, id := range before {
		if changed := after[name] != id; changed != (name == "frontend") {
			t.Errorf("%s: replaced is %v", name, changed)
		}
	}
	st := w.status(t)
	if a, err := w.ask("GET", st.URLs["app"]+"/", st.Login.Token, ""); err != nil || !strings.Contains(a.body, "7.0.0-mine") {
		t.Errorf("the page does not show the change: %+v, %v\n%s", a, err, r)
	}
	if now := w.built(t); len(now) != 2 || slices.Equal(now, images) {
		t.Errorf("want the old image replaced by one, got %v after %v", now, images)
	}
	file := filepath.Join(w.checkout("frontend"), "main.go")
	source, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	put(t, file, "package main\n\nfunc main() { broken }\n")
	w.refused(t, "frontend", "up")
	w.refused(t, "frontend", "up", "--name", env+"-other", "api", "frontend", "--with", "../frontend")
	if now := w.built(t); len(now) != 2 {
		t.Errorf("an environment that never came to be left images: %v", now)
	}
	put(t, file, string(source))
	if again := w.containers(t); !mapsEqual(again, after) {
		t.Errorf("a build that failed replaced something: %v, then %v", after, again)
	}
	start := time.Now()
	w.must(t, "up", "--timeout", upTime)
	w.say(t, fmt.Sprintf("an up without a change took %.1fs", time.Since(start).Seconds()))
	if again := w.containers(t); !mapsEqual(again, after) {
		t.Errorf("an up without a change replaced something: %v, then %v", after, again)
	}
}

// fromEnvironment tries a branch that a colleague has on the server.
func (w *world) fromEnvironment(t *testing.T) {
	commit, err := w.lab.PushText("worker", "theirs", "VERSION", "5.0.0-theirs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.lab.WaitBuild(w.ctx, "worker", commit); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(w.config(), "credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	var logins struct {
		Servers map[string]struct{ Token string }
	}
	if err := json.Unmarshal(raw, &logins); err != nil {
		t.Fatal(err)
	}
	server := client.New(w.server, client.Static(logins.Servers[w.server].Token))
	if _, err := server.Create(w.ctx, core.Identity{}, core.CreateRequest{Name: "theirs", Repositories: map[core.RepoName]string{"worker": "theirs"}, Overrides: map[string]core.Override{}}); err != nil {
		t.Fatal(err)
	}
	runs := func() string {
		t.Helper()
		return docker(t, "inspect", "--format", `{{index .Config.Labels "bento.commit"}}`, w.containers(t)["worker"])
	}
	before := w.containers(t)
	w.must(t, "up", "--from", "theirs", "--timeout", upTime)
	if got := runs(); got != string(commit) {
		t.Errorf("the worker runs %s, want %s", got, commit)
	}
	after := w.containers(t)
	for _, name := range []string{"postgres", "mongodb", "api", "frontend"} {
		if before[name] != after[name] {
			t.Errorf("%s was replaced", name)
		}
	}
	w.must(t, "up", "--from", "main", "--timeout", upTime)
	if got := runs(); got == string(commit) {
		t.Error("--from main does not return to main")
	}
	if r := w.run(t, w.dir, "", "rm", "theirs", "--yes"); r.code != 0 {
		t.Error(r)
	}
	w.say(t, "the versions of another environment ran")
}

func mapsEqual(a, b map[string]string) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

func (w *world) logsAndJobs(t *testing.T) {
	if r := w.must(t, "logs", "frontend"); !strings.Contains(r.stdout, "7.0.0-mine") {
		t.Errorf("the log of the frontend: %s", r)
	}
	if r := w.run(t, w.dir, "", "local", "logs", env, "api", "--tail", "5"); r.code != 0 || r.stdout == "" {
		t.Errorf("logs with the environment's name: %s", r)
	}
	t.Log(w.must(t, "job", "run", "e2e"))
	w.say(t, "the end-to-end tests passed")
}

func (w *world) agentWorks(t *testing.T) {
	bento := w.command(w.checkout("api"), "mcp", "--local")
	var problems strings.Builder
	bento.Stderr = &problems
	session, err := mcp.NewClient(&mcp.Implementation{Name: "local", Version: "1"}, nil).Connect(w.ctx, &mcp.CommandTransport{Command: bento}, nil)
	if err != nil {
		t.Fatalf("%v\n%s", err, &problems)
	}
	defer session.Close()
	call := func(tool string, args map[string]any) (string, bool) {
		t.Helper()
		res, err := session.CallTool(w.ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v\n%s", tool, err, &problems)
		}
		text := ""
		for _, c := range res.Content {
			if part, ok := c.(*mcp.TextContent); ok {
				text += part.Text
			}
		}
		return text, res.IsError
	}
	tools, err := session.ListTools(w.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	t.Log("tools: ", names)
	if slices.Contains(names, "extend_environment") || !slices.Contains(names, "start_environment") {
		t.Errorf("the tools are %v", names)
	}

	put(t, filepath.Join(w.checkout("frontend"), "VERSION"), "8.0.0-agent")
	text, failed := call("start_environment", nil)
	if failed {
		t.Fatal(text)
	}
	type state struct {
		State   core.State        `json:"state"`
		Settled bool              `json:"settled"`
		URLs    map[string]string `json:"urls"`
		Login   *core.Login       `json:"login"`
	}
	var started struct{ Status *state }
	if err := json.Unmarshal([]byte(text), &started); err != nil || started.Status == nil {
		t.Fatalf("%v\n%s", err, text)
	}
	st := *started.Status
	for !st.Settled && w.ctx.Err() == nil {
		if text, failed = call("get_environment", map[string]any{"name": env, "wait_seconds": 30}); failed {
			t.Fatal(text)
		}
		if err := json.Unmarshal([]byte(text), &st); err != nil {
			t.Fatal(err)
		}
	}
	if st.State != core.StateReady || st.Login == nil {
		t.Fatalf("the environment is %s: %s", st.State, text)
	}
	if a, err := w.ask("GET", st.URLs["app"]+"/", st.Login.Token, ""); err != nil || !strings.Contains(a.body, "8.0.0-agent") {
		t.Errorf("the page does not show the agent's change: %+v, %v", a, err)
	}
	if text, failed := call("read_logs", map[string]any{"name": env, "component": "frontend"}); failed || !strings.Contains(text, "8.0.0-agent") {
		t.Errorf("read_logs: %s", text)
	}
	if text, failed := call("list_components", nil); failed || !strings.Contains(text, `"gateway"`) {
		t.Errorf("list_components: %s", text)
	}
	if text, failed := call("start_environment", map[string]any{"components": []string{"nonsense"}}); !failed || !strings.Contains(text, "nonsense") {
		t.Errorf("an unknown component: %s", text)
	}
	w.say(t, "the agent is done")
}

func (w *world) daemonDies(t *testing.T) {
	st := w.status(t)
	order := w.order(t, st.URLs["app"], st.Login.Token)
	before, pid := w.containers(t), w.daemonPID(t)
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	w.eventually(t, "it is gone", 10*time.Second, func() error {
		if w.daemonPID(t) != 0 {
			return errors.New("it still runs")
		}
		return nil
	})
	if after := w.containers(t); !mapsEqual(before, after) {
		t.Errorf("containers changed with the death: %v, then %v", before, after)
	}
	w.must(t, "wait", "--timeout", "2m")
	if now := w.daemonPID(t); now == 0 || now == pid {
		t.Errorf("no new background process: %d", now)
	}
	if after := w.containers(t); !mapsEqual(before, after) {
		t.Errorf("the restart replaced containers: %v, then %v", before, after)
	}
	if again := w.status(t); again.URLs["app"] != st.URLs["app"] {
		t.Errorf("the address changed from %s to %s", st.URLs["app"], again.URLs["app"])
	}
	if a, err := w.ask("GET", order, st.Login.Token, ""); err != nil || a.status != http.StatusOK {
		t.Errorf("the order is gone: %+v, %v", a, err)
	}
}

func (w *world) killDaemon(t *testing.T) {
	t.Helper()
	if pid := w.daemonPID(t); pid != 0 {
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
	}
	w.eventually(t, "it is gone", 10*time.Second, func() error {
		if w.daemonPID(t) != 0 {
			return errors.New("it still runs")
		}
		return nil
	})
}

// wrongDocker starts the background process in a terminal with other settings.
func (w *world) wrongDocker(t *testing.T) {
	before := w.containers(t)
	w.killDaemon(t)
	right := w.docker
	w.docker = []string{"DOCKER_HOST=unix://" + filepath.Join(w.dir, "no.sock"), right[1]}
	began := time.Now()
	r := w.must(t, "ls")
	if took := time.Since(began); took > 8*time.Second || !strings.Contains(r.stdout, "degraded") {
		t.Errorf("after %s: %s", took, r)
	}
	w.refused(t, "Docker does not answer", "describe")
	w.refused(t, "Docker does not answer", "up")
	w.docker = right
	w.refused(t, "Docker does not answer", "describe") // it is the process that has the wrong one
	pid := w.daemonPID(t)
	w.must(t, "up", "--timeout", upTime)
	if now := w.daemonPID(t); now == pid {
		t.Error("the background process was not replaced")
	}
	if after := w.containers(t); !mapsEqual(before, after) {
		t.Errorf("containers changed: %v, then %v", before, after)
	}
	w.say(t, "it is back on the right Docker")
}

func (w *world) serverGone(t *testing.T) {
	st := w.status(t)
	w.control.stop()
	put(t, filepath.Join(w.checkout("frontend"), "VERSION"), "9.0.0-alone")
	r := w.must(t, "up", "--timeout", upTime)
	t.Log(r)
	if a, err := w.ask("GET", st.URLs["app"]+"/", st.Login.Token, ""); err != nil || !strings.Contains(a.body, "9.0.0-alone") {
		t.Errorf("the page does not show the change: %+v, %v", a, err)
	}
	if st := w.status(t); st.State != core.StateReady {
		t.Errorf("without the server the environment is %s", st.State)
	}
	if r := w.here(t, "token"); r.code == 0 {
		t.Errorf("a token without a server: %s", r)
	}
	w.must(t, "stop")
	w.say(t, "stopped")
	w.must(t, "start")
	w.say(t, "started again")
	w.must(t, "reset-data", "--yes")
	w.say(t, "the data is new")
	if a, err := w.ask("GET", st.URLs["app"]+"/", st.Login.Token, ""); err != nil || a.status != http.StatusOK {
		t.Errorf("after stop, start and reset-data: %+v, %v", a, err)
	}
	w.say(t, "it works without the server")
}

func (w *world) removes(t *testing.T) {
	w.refused(t, "--yes", "rm")
	// A power cut has emptied the description, and one image has a name of the person.
	mine := "bento-local-test/" + env + ":mine"
	docker(t, "tag", w.built(t)[0], mine)
	t.Cleanup(func() { _, _ = dockerRun("image", "rm", mine) })
	w.killDaemon(t)
	put(t, filepath.Join(w.local(), "envs", env, "spec.json"), "")
	w.refused(t, "bento local rm "+env, "rm", "--yes", "--name", "unknown")
	w.must(t, "rm", "--yes", "--name", env)
	if _, err := dockerRun("image", "inspect", mine); err != nil {
		t.Errorf("the person's image is gone: %v", err)
	}
	docker(t, "image", "rm", mine)
	if left := w.leftovers(t); len(left) > 0 {
		t.Errorf("left on Docker: %s", strings.Join(left, ", "))
	}
	if entries, err := os.ReadDir(filepath.Join(w.local(), "envs")); err != nil || len(entries) > 0 {
		t.Errorf("left on disk: %v, %v", entries, err)
	}
	w.eventually(t, "the background process ends", 15*time.Second, func() error {
		if pid := w.daemonPID(t); pid != 0 {
			return fmt.Errorf("process %d runs", pid)
		}
		return nil
	})
	w.say(t, "removed")
}

// catalogFile works with a Git host, a registry and a catalog, without Bento.
func (w *world) catalogFile(t *testing.T) {
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(w.ctx, "git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	remotes := filepath.Join(w.dir, "remotes")
	for _, repo := range w.lab.Repositories() {
		dir := filepath.Join(w.dir, "main", string(repo))
		if err := w.lab.WriteCheckout(w.ctx, repo, "main", dir); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(remotes, 0o755); err != nil {
			t.Fatal(err)
		}
		git(w.dir, "clone", "--quiet", "--bare", dir, filepath.Join(remotes, string(repo)))
		// The images carry the commits of the lab's own Git host.
		head, err := w.lab.Host.Head(repo, "main")
		if err != nil {
			t.Fatal(err)
		}
		image := string(repo)
		if repo != "gateway" {
			w.retag(t, image, string(head), git(dir, "rev-parse", "HEAD"))
		}
	}
	mine := filepath.Join(w.dir, "alone", "frontend")
	git(w.dir, "clone", "--quiet", filepath.Join(remotes, "frontend"), mine)
	put(t, filepath.Join(mine, "VERSION"), "1.2.3-catalog")
	cat := filepath.Join(w.dir, "alone", "catalog.yaml")
	raw, err := os.ReadFile(filepath.Join(w.lab.Dir, "catalog.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	put(t, cat, string(raw))
	if err := os.Remove(filepath.Join(w.config(), "credentials.json")); err != nil {
		t.Fatal(err)
	}
	r := w.run(t, mine, "", "local", "up", "frontend", "worker", "--catalog", cat, "--name", env, "--timeout", upTime)
	if r.code != 0 {
		t.Fatalf("%s\n%s", r, w.daemonLog())
	}
	if !strings.Contains(r.stderr, "Left out: gateway") || !strings.Contains(r.stderr, "nginx_image") {
		t.Errorf("nothing says why the gateway is left out: %s", r)
	}
	running := w.containers(t)
	for _, name := range []string{"frontend", "worker", "mongodb", "clickhouse", "rabbitmq"} {
		if running[name] == "" {
			t.Errorf("%s does not run", name)
		}
	}
	if running["api"] != "" {
		t.Error("the api runs without need")
	}
	if r := w.run(t, mine, "", "local", "logs", "frontend"); !strings.Contains(r.stdout, "1.2.3-catalog") {
		t.Errorf("the log of the frontend: %s", r)
	}
	if r := w.run(t, mine, "", "local", "rm", "--yes"); r.code != 0 {
		t.Fatal(r)
	}
	if left := w.leftovers(t); len(left) > 0 {
		t.Errorf("left on Docker: %s", strings.Join(left, ", "))
	}
	w.say(t, "it works without any server")
}

// retag gives an image in the lab's registry a second tag.
func (w *world) retag(t *testing.T, name, from, to string) {
	t.Helper()
	at := "http://" + w.lab.Loaded().Registry.URL
	at = strings.Replace(at, w.lab.Registry+"/", w.lab.Registry+"/v2/", 1) + "/" + name + "/manifests/"
	kinds := "application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json"
	got, err := w.ask("GET", at+from, "", "", func(r *http.Request) { r.Header.Set("Accept", kinds) })
	if err != nil || got.status != http.StatusOK {
		t.Fatalf("read the manifest of %s: %+v, %v", name, got, err)
	}
	set, err := w.ask("PUT", at+to, "", got.body, func(r *http.Request) { r.Header.Set("Content-Type", got.header.Get("Content-Type")) })
	if err != nil || set.status != http.StatusCreated {
		t.Fatalf("tag %s: %+v, %v", name, set, err)
	}
}

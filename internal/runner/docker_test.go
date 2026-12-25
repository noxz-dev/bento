package runner_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"bento/internal/core"
	"bento/internal/gate"
	"bento/internal/pool"
	"bento/internal/protocol"
	"bento/internal/runner"
	"bento/internal/secret"
)

func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})))
	code := m.Run()
	if gateDir != "" {
		// Two runners that built the same tag leave one image without a name.
		if raw, err := os.ReadFile(filepath.Join(gateDir, "gate")); err == nil {
			ids, _ := docker("image", "ls", "-q", "--no-trunc", "--filter", "dangling=true", "--filter", fmt.Sprintf("label=bento.sha256=%x", sha256.Sum256(raw)))
			for _, id := range strings.Fields(ids) {
				docker("image", "rm", id)
			}
		}
		os.RemoveAll(gateDir)
	}
	os.Exit(code)
}

func newRedactor(values []string) runner.Redactor { return secret.NewRedactor(values) }

// archive is the control side: it keeps the log lines each host sent.
type archive struct {
	mu        sync.Mutex
	lines     map[string][]core.LogLine // by instance
	instances map[string]core.LogInstance
	states    []core.StateReport
	hosts     []core.HostInfo
	news      chan struct{}
	refuse    bool
	refuseOf  string // one instance
}

func newArchive() *archive {
	return &archive{lines: map[string][]core.LogLine{}, instances: map[string]core.LogInstance{}, news: make(chan struct{}, 1)}
}

func (a *archive) note(f func()) {
	a.mu.Lock()
	f()
	a.mu.Unlock()
	select {
	case a.news <- struct{}{}:
	default:
	}
}
func (a *archive) HostConnected(h core.HostInfo) { a.note(func() { a.hosts = append(a.hosts, h) }) }
func (a *archive) HostHeartbeat(core.HostInfo)   {}
func (a *archive) HostDisconnected(core.HostID)  {}
func (a *archive) StateReported(r core.StateReport) {
	a.note(func() { a.states = append(a.states, r) })
}
func (a *archive) LogChunk(_ context.Context, _ core.HostID, i core.LogInstance, l []core.LogLine) error {
	a.mu.Lock()
	refuse := a.refuse || i.ID == a.refuseOf
	a.mu.Unlock()
	if refuse {
		return core.Errorf(core.ReasonInternal, "the archive is down")
	}
	a.note(func() {
		a.lines[i.ID] = append(a.lines[i.ID], l...)
		a.instances[i.ID] = i
	})
	return nil
}

// eventually waits until ok, which runs under the archive's lock, is true.
func (a *archive) eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	timeout := time.After(60 * time.Second)
	for {
		a.mu.Lock()
		done := ok()
		a.mu.Unlock()
		if done {
			return
		}
		select {
		case <-a.news:
		case <-timeout:
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (a *archive) text(instance string) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return texts(a.lines[instance])
}

// printed is what a program said about its failure.
func printed(err error) string {
	if e, ok := errors.AsType[*core.Error](err); ok {
		return e.Output
	}
	return ""
}

func texts(lines []core.LogLine) []string {
	out := []string{}
	for _, l := range lines {
		out = append(out, l.Text)
	}
	return out
}

// host is a real runner that talks to a real pool over pipes.
type host struct {
	t       *testing.T
	prefix  string
	opts    runner.Options
	archive *archive
	pool    *pool.Pool
	stop    func()
}

func docker(args ...string) (string, error) {
	out, err := exec.Command("docker", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func mustDocker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := docker(args...)
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

var gateDir string

var gateBinary = sync.OnceValues(func() (string, error) {
	arch, err := docker("version", "--format", "{{.Server.Arch}}")
	if err != nil {
		return "", err
	}
	if gateDir, err = os.MkdirTemp("", "bento-gate-test-*"); err != nil {
		return "", err
	}
	path := filepath.Join(gateDir, "gate")
	cmd := exec.Command("go", "build", "-o", path, "./testdata/gate")
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("%w: %s", err, out)
	}
	return path, nil
})

func newHost(t *testing.T, change ...func(*runner.Options)) *host {
	t.Helper()
	if testing.Short() {
		t.Skip("needs docker")
	}
	if _, err := docker("version"); err != nil {
		t.Skip("docker is not available")
	}
	for _, image := range []string{"alpine:3", "caddy:2-alpine"} {
		if _, err := docker("image", "inspect", image); err != nil {
			t.Skipf("image %s is not on this machine, and tests do not pull", image)
		}
	}
	t.Parallel() // each test has a prefix of its own
	binary, err := gateBinary()
	if err != nil {
		t.Fatal(err)
	}
	h := &host{t: t, prefix: "bdt" + strings.ToLower(rand.Text()[:6]), archive: newArchive()}
	h.opts = runner.Options{
		DataDir: t.TempDir(), HostID: "h1", Version: "test-" + h.prefix, Prefix: h.prefix,
		NewRedactor: newRedactor, GateBinary: binary, SkipChecks: true,
	}
	for _, c := range change {
		c(&h.opts)
	}
	return h.launch()
}

func (h *host) launch() *host {
	h.pool = pool.New(nil, h.archive, protocol.DevVersion, nil)
	h.start()
	h.t.Cleanup(h.cleanup)
	return h
}

func (h *host) start() {
	h.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var serving sync.WaitGroup
	h.opts.Dial = func(_ context.Context, kind string) (net.Conn, error) {
		a, b := net.Pipe()
		serving.Go(func() { h.pool.Serve(ctx, h.opts.HostID, kind, b) })
		return a, nil
	}
	h.archive.mu.Lock()
	seen := len(h.archive.hosts)
	h.archive.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		err := runner.Run(ctx, h.opts)
		if ctx.Err() == nil {
			h.t.Errorf("the runner ended: %v", err)
		}
		done <- err
	}()
	h.stop = sync.OnceFunc(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			h.t.Error("the runner did not stop with its context")
		}
		serving.Wait()
	})
	h.archive.eventually(h.t, "the runner to connect", func() bool { return len(h.archive.hosts) > seen })
}

// second is another runner on the same daemon, of the same installation.
func (h *host) second(id core.HostID) *host {
	h.t.Helper()
	o := &host{t: h.t, prefix: h.prefix, archive: newArchive(), opts: h.opts}
	o.opts.HostID, o.opts.DataDir = id, h.t.TempDir()
	o.pool = pool.New(nil, o.archive, protocol.DevVersion, nil)
	o.start()
	h.t.Cleanup(func() { o.stop() })
	return o
}

// cleanup removes what this test created, found by its random prefix.
func (h *host) cleanup() {
	h.stop()
	list := func(args ...string) []string {
		out, _ := docker(args...)
		return strings.Fields(out)
	}
	if ids := list("ps", "-aq", "--filter", "label=bento.prefix="+h.prefix); len(ids) > 0 {
		docker(append([]string{"rm", "-f", "-v"}, ids...)...)
	}
	for _, kind := range []string{"network", "volume"} {
		if names := list(kind, "ls", "--format", "{{.Name}}", "--filter", "name="+h.prefix); len(names) > 0 {
			docker(append([]string{kind, "rm"}, names...)...)
		}
	}
	if refs := list("image", "ls", "--format", "{{.Repository}}:{{.Tag}}", "--filter", "reference=bento-gate:test-"+h.prefix+"*"); len(refs) > 0 {
		docker(append([]string{"image", "rm"}, refs...)...)
	}
}

func (h *host) runner() core.Runner {
	h.t.Helper()
	r, ok := h.pool.Runner(h.opts.HostID)
	if !ok {
		h.t.Fatal("the runner is not connected")
	}
	return r
}

type m = map[string]any

// project writes a project the way the renderer does.
type project struct {
	core.Project
	values   core.Values
	services m
	volumes  m
	networks m
}

func (h *host) project(name string, env core.EnvID) *project {
	return &project{
		Project: core.Project{Name: h.prefix + "-" + name + "-" + string(env), Env: env, EnvName: name, Revision: 1},
		values:  core.Values{}, services: m{}, volumes: m{},
		networks: m{"inside": m{"internal": true, "driver_opts": m{"com.docker.network.bridge.gateway_mode_ipv4": "isolated"}}, "outside": m{}},
	}
}

func (p *project) add(prefix, name string, fields m, env map[string]core.Value) *core.ProjectEntry {
	s := m{
		"image": "alpine:3", "init": true, "networks": []string{"inside"}, "stop_grace_period": "3s",
		"labels":   m{"bento.prefix": prefix, "bento.env": string(p.Env), "bento.name": p.EnvName, "bento.component": name, "bento.commit": "c0ffee"},
		"cap_drop": []string{"ALL"}, "security_opt": []string{"no-new-privileges:true"}, "read_only": true, "tmpfs": []string{"/tmp:mode=1777"},
		"logging": m{"driver": "json-file", "options": m{"max-size": "10m", "max-file": "3"}},
	}
	for k, v := range fields {
		s[k] = v
	}
	vars := m{}
	for k := range env {
		vars[k] = "${" + core.ComposeVar(name, k) + "}"
	}
	s["environment"] = vars
	p.services[name] = s
	p.values[name] = env
	p.Services = slices.DeleteFunc(p.Services, func(e core.ProjectEntry) bool { return e.Service == name })
	p.Services = append(p.Services, core.ProjectEntry{Service: name, Kind: core.KindService, Commit: "c0ffee"})
	return &p.Services[len(p.Services)-1]
}

func (p *project) gate(prefix string, cfg gate.Config) {
	raw, _ := json.Marshal(cfg)
	p.add(prefix, core.GateService, m{
		"image": "bento-gate:test-" + prefix, "networks": []string{"inside", "outside"}, "ports": []string{"127.0.0.1::19000"},
		"extra_hosts": []string{"host.docker.internal:host-gateway"},
	}, map[string]core.Value{gate.ConfigEnv: {V: string(raw)}})
}

func (p *project) request() core.ApplyRequest {
	raw, err := json.Marshal(m{"name": p.Name, "services": p.services, "volumes": p.volumes, "networks": p.networks})
	if err != nil {
		panic(err)
	}
	p.Compose = raw // JSON is YAML
	return core.ApplyRequest{Project: p.Project, Values: p.values}
}

func (h *host) apply(p *project) core.ApplyResult {
	h.t.Helper()
	res, err := h.runner().Apply(h.t.Context(), p.request())
	if err != nil {
		h.t.Fatalf("apply: %v", err)
	}
	return res
}

// subnets are the address ranges of the project's networks as Docker has them.
func (p *project) subnets(t *testing.T) map[string]netip.Prefix {
	t.Helper()
	out := map[string]netip.Prefix{}
	ids := strings.Fields(mustDocker(t, "network", "ls", "-q", "--filter", "label=com.docker.compose.project="+p.Name))
	for _, id := range ids {
		name, subnet, _ := strings.Cut(mustDocker(t, "network", "inspect", id, "--format", `{{index .Labels "com.docker.compose.network"}} {{(index .IPAM.Config 0).Subnet}}`), " ")
		out[name] = netip.MustParsePrefix(subnet)
	}
	return out
}

func (p *project) container(service string) string { return p.Name + "-" + service + "-1" }

func shell(script string) m {
	return m{"command": []string{"sh", "-c", strings.ReplaceAll(script, "$", "$$")}}
}

func TestSandbox(t *testing.T) {
	h := newHost(t)
	// Something on this machine that a container with a normal network reaches.
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "host") }))
	port := l.Addr().(*net.TCPAddr).Port
	build := func(name string, env core.EnvID) *project {
		p := h.project(name, env)
		web := p.add(h.prefix, "web", m{"image": "caddy:2-alpine", "command": []string{"caddy", "respond", "--listen", ":3000", "hello from " + name},
			"cap_add": []string{"NET_BIND_SERVICE"}, // the image's binary carries this capability
			"tmpfs":   []string{"/tmp:mode=1777", "/config:mode=1777", "/data:mode=1777"}}, nil)
		web.Health = &core.Health{HTTP: "/", Port: 3000, Timeout: core.Duration(30 * time.Second)}
		p.add(h.prefix, "box", shell("sleep 1000"), nil)
		p.gate(h.prefix, gate.Config{Env: name, Ingress: []gate.Target{{Service: "web", Port: 3000}, {Service: "box", Port: 9}},
			Egress:   []gate.Allow{{Host: "host.docker.internal", Port: port, Private: true}},
			Forwards: []gate.Forward{{Name: "server", Port: 7000, Upstream: fmt.Sprint("host.docker.internal:", port), Private: true}}})
		return p
	}
	a, b := build("one", "aaaaaa"), build("two", "bbbbbb")
	h.apply(a)
	if got := h.apply(b).Recreated; !slices.Equal(got, []string{"box", "gate", "web"}) {
		t.Errorf("first apply created %v", got)
	}

	address := func(container, network string) string {
		return mustDocker(t, "inspect", "--format", `{{(index .NetworkSettings.Networks "`+network+`").IPAddress}}`, container)
	}
	hostIP := mustDocker(t, "run", "--rm", "--label", "bento.prefix="+h.prefix, "--add-host", "host.docker.internal:host-gateway", "alpine:3",
		"sh", "-c", "getent hosts host.docker.internal | cut -d' ' -f1")
	subnetGateway := a.subnets(t)["inside"].Addr().Next().String()
	daemonPort := strings.TrimPrefix(mustDocker(t, "port", b.container("gate"), "19000/tcp"), "127.0.0.1:")

	reach := func(container, ip string, port any) bool {
		_, err := docker("exec", container, "nc", "-z", "-w", "2", ip, fmt.Sprint(port))
		return err == nil
	}
	if !reach(a.container("box"), "web", 3000) || !reach(a.container("box"), address(a.container("web"), a.Name+"_inside"), 3000) {
		t.Fatal("a service does not reach its own environment, so the refusals below would mean nothing")
	}
	if out, err := docker("exec", a.container("box"), "wget", "-qO-", "http://gate:7000/"); err != nil || out != "host" {
		t.Errorf("the forward of the gate answered %q, %v", out, err)
	}
	proxied := func(url string) (string, error) {
		return docker("exec", "-e", "http_proxy=http://gate:3128", a.container("box"), "wget", "-qO-", url)
	}
	if out, err := proxied(fmt.Sprintf("http://host.docker.internal:%d/", port)); err != nil || out != "host" {
		t.Errorf("an allowed call through the proxy answered %q, %v", out, err)
	}
	if out, err := proxied("http://example.com/"); err == nil {
		t.Errorf("the proxy let a call out that nobody allowed: %q", out)
	}
	h.archive.eventually(t, "the refused call in the gate's log", func() bool {
		for id, i := range h.archive.instances {
			if i.Component == "gate" && i.Env == a.Env && slices.Contains(texts(h.archive.lines[id]), `{"bento":"refused","host":"example.com","port":80}`) {
				return true
			}
		}
		return false
	})
	free := func(ip string, port any) bool {
		_, err := docker("run", "--rm", "--label", "bento.prefix="+h.prefix, "alpine:3", "nc", "-z", "-w", "2", ip, fmt.Sprint(port))
		return err == nil
	}
	if !free(hostIP, port) {
		t.Log("the host cannot be reached from a normal container either; that refusal is not proven")
	}
	for _, target := range []struct {
		name, ip string
		port     any
	}{
		{"the host", hostIP, port},
		{"the host through the bridge address", subnetGateway, port},
		{"a port of the docker host through the bridge address", subnetGateway, daemonPort},
		{"the internet", "1.1.1.1", 443},
		{"the metadata address", "169.254.169.254", 80},
		{"another environment", address(b.container("web"), b.Name+"_inside"), 3000},
		{"another environment's gate from outside", address(b.container("gate"), b.Name+"_outside"), 19000},
	} {
		if reach(a.container("box"), target.ip, target.port) {
			t.Errorf("a service reached %s at %s:%v", target.name, target.ip, target.port)
		}
	}

	for _, p := range []*project{a, b} {
		c, err := h.runner().OpenStream(t.Context(), p.Env, "web", 3000)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprint(c, "GET / HTTP/1.0\r\n\r\n")
		raw, _ := io.ReadAll(c)
		c.Close()
		if want := "hello from " + p.EnvName; !strings.HasSuffix(string(raw), want) {
			t.Errorf("the stream to %s answered %q", p.EnvName, raw)
		}
	}
	for name, open := range map[core.Reason]func() (net.Conn, error){
		core.ReasonServiceUnhealthy: func() (net.Conn, error) { return h.runner().OpenStream(t.Context(), "aaaaaa", "box", 9) },
		core.ReasonGateDown:         func() (net.Conn, error) { return h.runner().OpenStream(t.Context(), "cccccc", "web", 3000) },
	} {
		if _, err := open(); !core.IsReason(err, name) {
			t.Errorf("got %v, want %s", err, name)
		}
	}

	h.archive.eventually(t, "every container to be healthy", func() bool {
		if len(h.archive.states) == 0 {
			return false
		}
		n := 0
		for _, p := range h.archive.states[len(h.archive.states)-1].Projects {
			for _, c := range p.Containers {
				if c.Health == "healthy" && c.State == "running" && p.Revision == 1 {
					n++
				}
			}
		}
		return n == 6
	})

	if err := h.runner().Remove(t.Context(), b.Name); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"network", "volume"} {
		if out := mustDocker(t, kind, "ls", "-q", "--filter", "label=com.docker.compose.project="+b.Name); out != "" {
			t.Errorf("%s left after remove: %s", kind, out)
		}
	}
	// The directory is lost, only the name is known.
	if err := os.RemoveAll(filepath.Join(h.opts.DataDir, "projects", a.Name)); err != nil {
		t.Fatal(err)
	}
	h.stop()
	h.start()
	if err := h.runner().Remove(t.Context(), a.Name); err != nil {
		t.Fatal(err)
	}
	left, err := h.runner().Projects(t.Context())
	if err != nil || len(left) != 0 {
		t.Errorf("projects left: %v %v", left, err)
	}
}

func TestApplyChangesOnlyWhatDiffers(t *testing.T) {
	h := newHost(t)
	p := h.project("diff", "dddddd")
	p.add(h.prefix, "keep", shell("sleep 1000"), nil)
	front := p.add(h.prefix, "front", shell("touch /tmp/up; sleep 1000"), nil)
	front.ReloadAfter, front.Reload = []string{"back"}, []string{"touch", "/tmp/reloaded"}
	// The last words come after the stop signal, just before the container is replaced.
	talk := `i=0; while [ $i -lt 3000 ]; do echo line $i; i=$((i+1)); done
		trap 'i=0; while [ $i -lt 3000 ]; do echo bye $i; i=$((i+1)); done; exit 0' TERM
		while :; do sleep 0.1; done`
	p.add(h.prefix, "back", shell(talk), map[string]core.Value{"V": {V: "1"}})
	h.apply(p)
	id := func(s string) string { return mustDocker(t, "inspect", "--format", "{{.Id}}", p.container(s))[:12] }
	keep, back := id("keep"), id("back")

	if got := h.apply(p).Recreated; len(got) != 0 {
		t.Errorf("a repeated apply recreated %v", got)
	}
	p.values["back"]["V"] = core.Value{V: "2"}
	p.Revision = 2
	if got := h.apply(p).Recreated; !slices.Equal(got, []string{"back"}) {
		t.Errorf("recreated %v, want back only", got)
	}
	if id("keep") != keep || id("back") == back {
		t.Error("the wrong container was replaced")
	}
	if _, err := docker("exec", p.container("front"), "ls", "/tmp/reloaded"); err != nil {
		t.Error("the service in front was not reloaded")
	}

	var want []string
	for _, word := range []string{"line", "bye"} {
		for i := range 3000 {
			want = append(want, fmt.Sprint(word, " ", i))
		}
	}
	h.archive.eventually(t, "the end of the replaced instance", func() bool { return h.archive.instances[back].EndedAt != nil })
	if got := h.archive.text(back); !slices.Equal(got, want) {
		t.Errorf("the archived log of the replaced container has %d lines, want %d", len(got), len(want))
	}
	page, err := h.runner().Logs(t.Context(), core.LogQuery{Env: p.Env, Component: "back", Revision: 1, Tail: 5000})
	if err != nil || page.Instance.ID != back || !page.Truncated || !slices.Equal(texts(page.Lines), want[1000:]) {
		t.Errorf("log of revision 1: instance %s, %d lines, %v", page.Instance.ID, len(page.Lines), err)
	}

	p.Revision = 1
	if _, err := h.runner().Apply(t.Context(), p.request()); !core.IsReason(err, core.ReasonConflict) {
		t.Errorf("an older revision: %v", err)
	}
	p.Revision = 3

	// A failing check leaves the running one alone.
	front = p.add(h.prefix, "front", shell("echo changed; sleep 1000"), nil)
	front.Precheck = []string{"sh", "-c", "echo bad config >&2; exit 1"}
	was := id("front")
	_, err = h.runner().Apply(t.Context(), p.request())
	if !core.IsReason(err, core.ReasonApplyFailed) || !strings.Contains(printed(err), "bad config") {
		t.Errorf("failing check: %v", err)
	}
	if id("front") != was || mustDocker(t, "inspect", "--format", "{{.State.Running}}", p.container("front")) != "true" {
		t.Error("a failing check touched the running container")
	}

	// A service that is gone from the project is removed, one started by hand again.
	delete(p.services, "front")
	mustDocker(t, "rm", "-f", p.container("back"))
	if got := h.apply(p).Recreated; !slices.Equal(got, []string{"back"}) {
		t.Errorf("recreated %v, want back only", got)
	}
	if _, err := docker("inspect", p.container("front")); err == nil {
		t.Error("a service that left the project still runs")
	}

	if err := h.runner().Stop(t.Context(), p.Name); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"keep", "back"} {
		if mustDocker(t, "inspect", "--format", "{{.State.Running}}", p.container(s)) != "false" {
			t.Errorf("%s runs after a stop", s)
		}
	}
	if got := h.apply(p).Recreated; len(got) != 0 || id("keep") != keep {
		t.Errorf("starting again recreated %v", got)
	}
	if mustDocker(t, "inspect", "--format", "{{.State.Running}}", p.container("keep")) != "true" {
		t.Error("the stopped project did not start again")
	}
	req := p.request()
	req.Recreate = []string{"keep"}
	if res, err := h.runner().Apply(t.Context(), req); err != nil || !slices.Equal(res.Recreated, []string{"keep"}) {
		t.Errorf("forced recreate: %v %v", res, err)
	}

	info, err := os.Stat(filepath.Join(h.opts.DataDir, "projects", p.Name, "compose.yaml"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("compose file: %v %v", info.Mode(), err)
	}
}

func jobRequest(p *project, run, component string, timeout time.Duration) core.JobRequest {
	r := p.request()
	return core.JobRequest{RunID: run, Project: r.Project, Component: component, Values: r.Values, Timeout: core.Duration(timeout)}
}

func TestJobs(t *testing.T) {
	h := newHost(t)
	p := h.project("jobs", "jjjjjj")
	job := func(name, script string, env map[string]core.Value) {
		s := shell(script)
		s["profiles"] = []string{"job"}
		s["volumes"] = []m{{"type": "volume", "source": "report_" + name, "target": "/bento/report"}}
		p.volumes["report_"+name] = m{}
		p.add(h.prefix, name, s, env)
	}
	p.add(h.prefix, "web", shell("sleep 1000"), nil)
	job("migrate", `echo "start $(date +%s%N)"; echo "url is $URL" >&2; echo "pw $URL" > /bento/report/junit.xml; exit 3`,
		map[string]core.Value{"URL": {V: "postgres://u:hunter2hunter2@db/app", Sensitive: true}})
	job("slow", `echo working; sleep 600`, nil)
	job("user", `id -u; ls -A /bento/report; echo ok > /bento/report/result.txt`, nil)
	p.services["user"].(m)["user"] = "1000:1000"
	job("many", `echo a > /bento/report/a; echo b > /bento/report/b`, nil)
	h.apply(p)

	res, err := h.runner().RunJob(t.Context(), jobRequest(p, "run-1", "migrate", time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 3 || res.TimedOut || res.FinishedAt.Before(res.StartedAt) {
		t.Errorf("result %+v", res)
	}
	if res.ReportName != "junit.xml" || !strings.HasPrefix(string(res.Report), "pw ") || strings.Contains(string(res.Report), "hunter2") {
		t.Errorf("report %s: %q", res.ReportName, res.Report)
	}
	page, err := h.runner().Logs(t.Context(), core.LogQuery{Env: p.Env, Component: "migrate", Instance: res.Instance})
	if err != nil || len(page.Lines) != 2 {
		t.Fatalf("job log: %v %v", page, err)
	}
	for _, l := range page.Lines {
		if strings.Contains(l.Text, "hunter2") {
			t.Errorf("a secret is in the log: %q", l.Text)
		}
	}
	if again, err := h.runner().RunJob(t.Context(), jobRequest(p, "run-1", "migrate", time.Minute)); err != nil || again.Instance != res.Instance {
		t.Errorf("a repeated run is a new one: %+v %v", again, err)
	}
	if other, err := h.runner().RunJob(t.Context(), jobRequest(p, "run-2", "migrate", time.Minute)); err != nil || other.Instance == res.Instance {
		t.Errorf("a new run returned the old result: %+v %v", other, err)
	}
	if many, err := h.runner().RunJob(t.Context(), jobRequest(p, "run-3", "many", time.Minute)); err != nil || many.ReportName != "report.tar" || many.ExitCode != 0 {
		t.Errorf("several report files: %+v %v", many.ReportName, err)
	}

	for _, run := range []string{"run-u1", "run-u2"} {
		user, err := h.runner().RunJob(t.Context(), jobRequest(p, run, "user", time.Minute))
		if err != nil || user.ExitCode != 0 || user.ReportName != "result.txt" || string(user.Report) != "ok\n" {
			t.Errorf("a job without root: %+v %v", user, err)
		}
		h.archive.eventually(t, "the job's log", func() bool { return h.archive.instances[user.Instance].EndedAt != nil })
		if got := h.archive.text(user.Instance); !slices.Equal(got, []string{"1000"}) {
			t.Errorf("the job ran as another user or found an old report: %q", got)
		}
	}

	start := time.Now()
	res, err = h.runner().RunJob(t.Context(), jobRequest(p, "run-4", "slow", 2*time.Second))
	if err != nil || !res.TimedOut || res.ExitCode == 0 {
		t.Errorf("timeout: %+v %v", res, err)
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Errorf("a job with a timeout of 2 s ended after %v", d)
	}

	// The runner restarts while a job runs. The container goes on and the
	// repeated call gets its result.
	job("long", `i=0; while [ $i -lt 40 ]; do echo tick $i; i=$((i+1)); sleep 0.1; done; exit 7`, nil)
	p.Revision = 2
	lost := make(chan error, 1)
	r := h.runner()
	go func() {
		_, err := r.RunJob(t.Context(), jobRequest(p, "run-5", "long", time.Minute))
		lost <- err
	}()
	h.archive.eventually(t, "the job to print", func() bool {
		for id, i := range h.archive.instances {
			if i.Component == "long" && len(h.archive.lines[id]) > 0 {
				return true
			}
		}
		return false
	})
	h.stop()
	if err := <-lost; err == nil {
		t.Fatal("the first call survived the restart; the test shows nothing")
	}
	h.start()
	res, err = h.runner().RunJob(t.Context(), jobRequest(p, "run-5", "long", time.Minute))
	if err != nil || res.ExitCode != 7 {
		t.Fatalf("the run after a restart: %+v %v", res, err)
	}
	h.archive.eventually(t, "the job's instance to end", func() bool { return h.archive.instances[res.Instance].EndedAt != nil })
	var want []string
	for i := range 40 {
		want = append(want, fmt.Sprint("tick ", i))
	}
	if got := h.archive.text(res.Instance); !slices.Equal(got, want) {
		t.Errorf("log over a restart: %v", got)
	}
	if i := h.archive.instances[res.Instance]; i.Revision != 2 {
		t.Errorf("the job's instance has revision %d", i.Revision)
	}
	if out := mustDocker(t, "ps", "-aq", "--filter", "label=bento.run", "--filter", "label=bento.prefix="+h.prefix); out != "" {
		t.Errorf("job containers left: %s", out)
	}
	if out := mustDocker(t, "volume", "ls", "-q", "--filter", "label=com.docker.compose.project="+p.Name); out != "" {
		t.Errorf("report volumes left: %s", out)
	}
}

func TestLogsOverARestartAndAnOutage(t *testing.T) {
	h := newHost(t)
	p := h.project("logs", "llllll")
	const password = "correct-horse-battery"
	// Long lines cross the 16 KiB at which docker cuts, with the secret on the cut.
	p.add(h.prefix, "talker", shell(`echo first $PASSWORD
		head -c 16370 /dev/zero | tr '\0' x; echo $PASSWORD end
		i=0; while :; do echo n $i; echo e $i >&2; i=$((i+1)); sleep 0.02; done`),
		map[string]core.Value{"PASSWORD": {V: password, Sensitive: true}})
	h.apply(p)
	id := mustDocker(t, "inspect", "--format", "{{.Id}}", p.container("talker"))[:12]
	received := func(n int) func() bool {
		return func() bool { return len(h.archive.lines[id]) > n }
	}
	h.archive.eventually(t, "lines", received(50))

	h.stop()
	time.Sleep(time.Second) // the container goes on while no runner runs
	h.start()
	h.archive.mu.Lock()
	h.archive.refuse = true
	n := len(h.archive.lines[id])
	h.archive.mu.Unlock()
	time.Sleep(time.Second) // and while control does not take the logs
	h.archive.mu.Lock()
	h.archive.refuse = false
	h.archive.mu.Unlock()
	h.archive.eventually(t, "lines after the outage", received(n+150))
	if err := h.runner().Stop(t.Context(), p.Name); err != nil {
		t.Fatal(err)
	}

	page, err := h.runner().Logs(t.Context(), core.LogQuery{Env: p.Env, Component: "talker", Tail: 5000})
	if err != nil {
		t.Fatal(err)
	}
	h.archive.eventually(t, "the archive to catch up", func() bool { return len(h.archive.lines[id]) >= len(page.Lines) })
	for name, lines := range map[string][]core.LogLine{"local": page.Lines, "archive": h.archive.lines[id]} {
		next := map[string]int{}
		for _, l := range lines {
			if strings.Contains(l.Text, password) || strings.Contains(l.Text, "horse") {
				t.Fatalf("%s: the secret is in the log: %.100q", name, l.Text)
			}
			var word string
			var i int
			if _, err := fmt.Sscanf(l.Text, "%s %d", &word, &i); err != nil {
				continue
			}
			if i != next[word] {
				t.Fatalf("%s: %s %d follows %s %d", name, word, i, word, next[word]-1)
			}
			next[word]++
			if want := map[string]string{"n": "stdout", "e": "stderr"}[word]; l.Stream != want {
				t.Fatalf("%s: %q came on %s", name, l.Text, l.Stream)
			}
		}
		if next["n"] < 100 || next["e"] < 100 {
			t.Errorf("%s: only %v lines", name, next)
		}
	}
	if !slices.ContainsFunc(texts(page.Lines), func(l string) bool { return len(l) > 16370 && strings.HasSuffix(l, "x[redacted] end") }) {
		t.Error("the line longer than docker's limit did not arrive in one piece")
	}

	err = filepath.WalkDir(h.opts.DataDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		if bytes.Contains(raw, []byte(password)) {
			t.Errorf("the secret is in %s", path)
		}
		return err
	})
	if err != nil {
		t.Error(err)
	}
}

func TestHostChecks(t *testing.T) {
	if _, err := docker("version"); err != nil || testing.Short() {
		t.Skip("needs docker")
	}
	for _, c := range runner.Check(t.Context(), runner.CLI{}, runner.CheckOptions{}) {
		t.Logf("%s ok=%v required=%v: %s", c.Name, c.OK, c.Required, c.Message)
		if !c.OK && c.Fix == "" {
			t.Errorf("%s fails without a fix", c.Name)
		}
		if c.Name != "userns-remap" && !c.OK {
			t.Error("this docker is too old for the other tests to mean anything")
		}
	}
}

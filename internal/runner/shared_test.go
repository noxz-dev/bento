package runner_test

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"bento/internal/catalog"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/gate"
	"bento/internal/render"
	"bento/internal/runner"
)

// health is the newest reported health by service.
func (h *host) health(env core.EnvID) map[string]string {
	out := map[string]string{}
	if len(h.archive.states) == 0 {
		return out
	}
	for _, p := range h.archive.states[len(h.archive.states)-1].Projects {
		if p.Env == env {
			for _, c := range p.Containers {
				out[c.Service] = c.Health
			}
		}
	}
	return out
}

func (h *host) get(env core.EnvID, service string, port int) string {
	h.t.Helper()
	c, err := h.runner().OpenStream(h.t.Context(), env, service, port)
	if err != nil {
		h.t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprint(c, "GET / HTTP/1.0\r\n\r\n")
	raw, _ := io.ReadAll(c)
	_, body, _ := strings.Cut(string(raw), "\r\n\r\n")
	return body
}

func names(list []core.ProjectState) []string {
	out := []string{}
	for _, p := range list {
		out = append(out, p.Name)
	}
	return out
}

func TestTwoRunnersOnOneDaemon(t *testing.T) {
	// A pool so small that the two get into each other's way.
	h1 := newHost(t, func(o *runner.Options) { o.NetworkPool, o.HostRoutes = "10.231.248.0/24", noRoutes })
	h2 := h1.second("h2")
	build := func(name string, env core.EnvID) *project {
		p := h1.project(name, env)
		p.add(h1.prefix, "talk", shell("echo I am "+name+"; echo kept > /data/file; sleep 1000"), nil)
		p.services["talk"].(m)["volumes"] = []string{"data:/data"}
		p.volumes["data"] = m{}
		p.gate(h1.prefix, gate.Config{Env: name})
		return p
	}
	a, b := build("one", "aaaaaa"), build("two", "bbbbbb")
	var both sync.WaitGroup
	for h, p := range map[*host]*project{h1: a, h2: b} {
		both.Go(func() {
			if _, err := h.runner().Apply(t.Context(), p.request()); err != nil {
				t.Errorf("apply on %s: %v", h.opts.HostID, err)
			}
		})
	}
	both.Wait()
	if t.Failed() {
		return
	}
	used := map[netip.Prefix]bool{}
	for _, p := range []*project{a, b} {
		for _, s := range p.subnets(t) {
			used[s] = true
		}
	}
	if len(used) != 4 {
		t.Errorf("subnets in use: %v", used)
	}

	for h, p := range map[*host]*project{h1: a, h2: b} {
		list, err := h.runner().Projects(t.Context())
		if err != nil || !slices.Equal(names(list), []string{p.Name}) {
			t.Errorf("%s reports %v, %v", h.opts.HostID, names(list), err)
		}
		h.archive.eventually(t, "the log of "+p.Name, func() bool {
			return slices.ContainsFunc(slices.Concat(slices.Collect(maps.Values(h.archive.lines))...), func(l core.LogLine) bool { return l.Text == "I am "+p.envName })
		})
	}
	running := func(p *project) bool {
		out, err := docker("inspect", "--format", "{{.State.Running}}", p.container("talk"), p.container("gate"))
		return err == nil && out == "true\ntrue"
	}
	// Control asks the wrong one.
	for _, call := range []func() error{
		func() error { return h1.runner().Stop(t.Context(), b.Name) },
		func() error { return h1.runner().Remove(t.Context(), b.Name) },
	} {
		if err := call(); err != nil {
			t.Error(err)
		}
		if !running(b) || len(b.subnets(t)) != 2 {
			t.Fatal("a runner touched a project of the other one")
		}
	}
	h1.stop()
	h1.start()
	for _, h := range []*host{h1, h2} {
		h.archive.mu.Lock()
		for _, i := range h.archive.instances {
			if (i.Env == a.Env) != (h == h1) {
				t.Errorf("%s captured a log of %s", h.opts.HostID, i.Env)
			}
		}
		h.archive.mu.Unlock()
	}

	// Environment a moves to the other runner. The first one is told late.
	if _, err := h2.runner().Apply(t.Context(), a.request()); err != nil {
		t.Fatal(err)
	}
	if err := h1.runner().Remove(t.Context(), a.Name); err != nil {
		t.Fatal(err)
	}
	if !running(a) || len(a.subnets(t)) != 2 {
		t.Error("the late remove hit the copy on the new runner")
	}
	if out, err := docker("exec", a.container("talk"), "cat", "/data/file"); err != nil || out != "kept" {
		t.Errorf("the volume was lost: %q %v", out, err)
	}
	if list, err := h1.runner().Projects(t.Context()); err != nil || len(list) != 0 {
		t.Errorf("the first runner still reports %v, %v", names(list), err)
	}
	if list, err := h2.runner().Projects(t.Context()); err != nil || len(list) != 2 {
		t.Errorf("the second runner reports %v, %v", names(list), err)
	}
	for _, p := range []*project{a, b} {
		if err := h2.runner().Remove(t.Context(), p.Name); err != nil {
			t.Error(err)
		}
		for _, kind := range []string{"network", "volume"} {
			if out := mustDocker(t, kind, "ls", "-q", "--filter", "label=com.docker.compose.project="+p.Name); out != "" {
				t.Errorf("%s left after remove: %s", kind, out)
			}
		}
	}
}

// The platform project has no gate and no environment, but data to lose.
func TestPlatformProject(t *testing.T) {
	h := newHost(t)
	p := h.project("", "")
	p.Name, p.envName, p.Revision = h.prefix+"-platform", "platform", 0
	p.networks = m{"platform": m{}}
	server := func(name, script string, health *core.Health) {
		s := shell(script)
		s["networks"], s["ports"] = m{"platform": m{}}, []string{"127.0.0.1::5432"}
		s["volumes"] = []m{{"type": "volume", "source": name + "-data", "target": "/data"}}
		p.volumes[name+"-data"] = m{}
		p.add(h.prefix, name, s, map[string]core.Value{"V": {V: "1"}}).Health = health
	}
	probe := &core.Health{Port: 5432, Timeout: core.Duration(3 * time.Second)}
	server("db", "echo start $V >> /data/starts; nc -lk -p 5432 -e cat", probe)
	server("silent", "sleep 1000", probe) // Docker answers on its port, it does not
	server("plain", "sleep 1000", nil)
	h.apply(p)
	want := func(when string) {
		t.Helper()
		h.archive.eventually(t, "health "+when, func() bool {
			got := h.health("")
			return got["db"] == "healthy" && got["silent"] == "unhealthy" && got["plain"] == "healthy"
		})
	}
	want("after the start")
	if s := p.subnets(t)["platform"]; !netip.MustParsePrefix(config.DefaultNetworkPool).Contains(s.Addr()) {
		t.Errorf("the platform's network has %s", s)
	}
	if err := h.runner().Stop(t.Context(), p.Name); err != nil {
		t.Fatal(err)
	}
	h.apply(p)
	want("after a stop")
	p.values["db"]["V"] = core.Value{V: "2"}
	if got := h.apply(p).Recreated; !slices.Equal(got, []string{"db"}) {
		t.Errorf("recreated %v", got)
	}
	want("after an upgrade")
	if got := mustDocker(t, "exec", p.container("db"), "cat", "/data/starts"); got != "start 1\nstart 1\nstart 2" {
		t.Errorf("the server's data: %q", got)
	}
}

func digest(t *testing.T, image string) core.Digest {
	t.Helper()
	name, _, _ := strings.Cut(image, ":")
	out, _ := docker("image", "inspect", "--format", "{{join .RepoDigests \"\\n\"}}", image)
	for line := range strings.Lines(out) {
		if d, ok := strings.CutPrefix(strings.TrimSpace(line), name+"@"); ok {
			return core.Digest(d)
		}
	}
	t.Skipf("image %s is not on this machine, and tests do not pull", image)
	return ""
}

// TestSleep lets a service sleep behind its door and interrupts the runner at
// every point.
func TestSleep(t *testing.T) {
	h := newHost(t)
	cfg := &config.Config{BaseDomain: "envs.test", Prefix: h.prefix, Registry: config.Registry{URL: "docker.io/library"}}
	cfg.ApplyDefaults(t.TempDir())
	cat, err := catalog.ParseCentral([]byte(`
components:
  api:
    repository: api
    image: docker.io/library/caddy
    compose: { command: [caddy, respond, --listen, ":3000", awake] }
    capabilities: [NET_BIND_SERVICE]
    writable: [/config, /data]
    health: { http: /, port: 3000 }
    sleep: { after: 10s }
`))
	if err != nil {
		t.Fatal(err)
	}
	const env = "ssssss"
	out, err := render.Render(render.Input{
		Config: cfg, Catalog: cat, GateImage: core.GateImage + ":" + h.opts.Version, CanSleep: true,
		Env:      core.Environment{ID: env, Name: "quiet"},
		Digests:  map[string]core.Digest{"api": digest(t, "caddy:2-alpine")},
		Revision: core.Revision{Number: 1, Components: map[string]core.Pin{"api": {Commit: "c0ffee"}}, Descriptors: cat.Components},
	})
	if err != nil {
		t.Fatal(err)
	}
	door := out.Values["api"][gate.DoorEnv]
	door.V = strings.Replace(door.V, `"after":"10s"`, `"after":"1s"`, 1) // less than anybody may ask for
	out.Values["api"][gate.DoorEnv] = door
	req := core.ApplyRequest{Project: out.Project, Values: out.Values}
	container := out.Project.Name + "-api-sleeper-1"
	apply := func() []string {
		t.Helper()
		res, err := h.runner().Apply(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		return res.Recreated
	}
	state := func() core.ContainerState {
		if n := len(h.archive.states); n > 0 {
			for _, p := range h.archive.states[n-1].Projects {
				for _, c := range p.Containers {
					if c.Service == "api" {
						return c
					}
				}
			}
		}
		return core.ContainerState{}
	}
	running := func() string { return mustDocker(t, "inspect", "--format", "{{.State.Running}}", container) }
	asleep := func(when string) {
		t.Helper()
		h.archive.eventually(t, "api to sleep "+when, func() bool { return state().State == core.Asleep })
		for range 100 { // it is reported as asleep while it stops, too
			if running() == "false" {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("%s: the container still runs", when)
	}
	answers := func(when string) {
		t.Helper()
		if got := h.get(env, "api", 3000); got != "awake" {
			t.Fatalf("%s: the answer is %q", when, got)
		}
	}

	if got := apply(); !slices.Equal(got, []string{"api", "api-sleeper", "gate"}) {
		t.Errorf("the first apply created %v", got)
	}
	answers("at the start")
	h.archive.eventually(t, "api to be healthy", func() bool { s := state(); return s.State == "running" && s.Health == core.Healthy })
	instance := mustDocker(t, "inspect", "--format", "{{.Id}}", container)[:12]
	asleep("when nobody uses it")
	if page, err := h.runner().Logs(t.Context(), core.LogQuery{Env: env, Component: "api"}); err != nil || len(page.Lines) == 0 || page.Instance.ID != instance {
		t.Errorf("the log of the one that sleeps: %+v, %v", page, err)
	}

	answers("after a sleep")
	h.archive.eventually(t, "api to be awake", func() bool {
		s := state()
		return s.State == "running" && s.Health == core.Healthy && s.Instance == instance
	})
	asleep("again")

	h.stop()
	h.start()
	answers("after the runner started again")
	asleep("under the new runner")

	// The runner ends after it had noted that it stops the container, and before it did.
	h.stop()
	mustDocker(t, "start", container)
	run := instance + "@" + mustDocker(t, "inspect", "--format", "{{.State.StartedAt}}", container)
	record := filepath.Join(h.opts.DataDir, "projects", out.Project.Name, "project.json")
	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	fields["asleep"] = map[string]string{"api-sleeper": run}
	if raw, err = json.Marshal(fields); err == nil {
		err = os.WriteFile(record, raw, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
	h.start()
	answers("in the middle of a stop")
	if got := mustDocker(t, "inspect", "--format", "{{.State.StartedAt}}", container); instance+"@"+got == run {
		t.Error("the run that was being ended answered")
	}
	asleep("after that")

	if got := apply(); len(got) > 0 {
		t.Errorf("the same project again recreated %v", got)
	}
	answers("after an apply")
	req.Recreate = []string{"api"}
	if got := apply(); !slices.Equal(got, []string{"api-sleeper"}) {
		t.Errorf("a redeploy recreated %v", got)
	}
	req.Recreate = nil
	answers("after a redeploy")

	asleep("before the environment stops")
	if err := h.runner().Stop(t.Context(), out.Project.Name); err != nil {
		t.Fatal(err)
	}
	apply()
	answers("after the environment started again")

	// Callers that come at any moment around falling asleep.
	starts := map[string]bool{}
	for round := range 12 {
		var callers sync.WaitGroup
		for i := range 4 {
			callers.Go(func() {
				time.Sleep(950*time.Millisecond + time.Duration(round*25+i*120)*time.Millisecond)
				if got := h.get(env, "api", 3000); got != "awake" {
					t.Errorf("round %d, caller %d: the answer is %q", round, i, got)
				}
			})
		}
		callers.Wait()
		starts[mustDocker(t, "inspect", "--format", "{{.State.StartedAt}}", container)] = true
	}
	if len(starts) < 4 {
		t.Errorf("only %d runs in 12 rounds", len(starts))
	}
}

// TestNginx runs what the renderer writes for an nginx: component.
func TestNginx(t *testing.T) {
	h := newHost(t)
	cfg := &config.Config{BaseDomain: "envs.test", Prefix: h.prefix, Registry: config.Registry{URL: "docker.io/library"}, Nginx: "docker.io/library/nginx:stable-alpine"}
	cfg.ApplyDefaults(t.TempDir())
	revision := 0
	request := func(greeting, conf string) core.ApplyRequest {
		t.Helper()
		revision++
		cat, err := catalog.ParseCentral(fmt.Appendf(nil, `
components:
  api:
    repository: api
    image: docker.io/library/caddy
    compose: { command: [caddy, respond, --listen, ":3000", %q] }
    capabilities: [NET_BIND_SERVICE]
    writable: [/config, /data]
    health: { http: /, port: 3000 }
  gateway:
    repository: gateway
    nginx: nginx.conf
    expose: { name: app }
    health: { http: /, port: 8080 }
`, greeting))
		if err != nil {
			t.Fatal(err)
		}
		gw := cat.Components["gateway"]
		gw.NginxConf = conf
		cat.Components["gateway"] = gw
		rev := core.Revision{Number: revision, Components: map[string]core.Pin{}, Descriptors: map[string]core.Descriptor{}}
		for name := range cat.Components {
			rev.Components[name] = core.Pin{Commit: "c0ffee"}
			rev.Descriptors[name] = cat.Components[name]
		}
		out, err := render.Render(render.Input{
			Config: cfg, Catalog: cat, GateImage: core.GateImage + ":" + h.opts.Version, Revision: rev,
			Env:     core.Environment{ID: "gggggg", Name: "front"},
			Digests: map[string]core.Digest{"api": digest(t, "caddy:2-alpine"), "gateway": digest(t, "nginx:stable-alpine")},
			Secrets: func(string, string) (string, error) { return "", nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		return core.ApplyRequest{Project: out.Project, Values: out.Values}
	}
	apply := func(req core.ApplyRequest) []string {
		t.Helper()
		res, err := h.runner().Apply(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		return res.Recreated
	}
	healthy := func() {
		t.Helper()
		h.archive.eventually(t, "the services to be healthy", func() bool {
			got := h.health("gggggg")
			return got["api"] == "healthy" && got["gateway"] == "healthy" && got["gate"] == "healthy"
		})
	}
	const conf = `server { listen 8080; location / { proxy_pass http://api:3000; } }`

	if got := apply(request("first", conf)); !slices.Equal(got, []string{"api", "gate", "gateway"}) {
		t.Errorf("first apply created %v", got)
	}
	healthy()
	if got := h.get("gggggg", "gateway", 8080); got != "first" {
		t.Errorf("nginx answers %q", got)
	}

	// The service behind it is replaced. Something else takes its address, so
	// only a reload finds the new one.
	project := (core.Naming{Prefix: h.prefix}).Project("front", "gggggg")
	mustDocker(t, "rm", "-f", project+"-api-1")
	mustDocker(t, "run", "-d", "--label", "bento.prefix="+h.prefix, "--network", project+"_inside", "alpine:3", "sleep", "1000")
	if got := apply(request("second", conf)); !slices.Equal(got, []string{"api"}) {
		t.Errorf("a new api recreated %v", got)
	}
	healthy()
	if got := h.get("gggggg", "gateway", 8080); got != "second" {
		t.Errorf("after the reload nginx answers %q", got)
	}

	_, err := h.runner().Apply(t.Context(), request("second", `server { listen 8080; location / { proxy_pass http://api:3000; no_such_directive on; } }`))
	if !core.IsReason(err, core.ReasonApplyFailed) || !strings.Contains(core.OutputOf(err), "no_such_directive") {
		t.Errorf("a broken config: %v", err)
	}
	if got := h.get("gggggg", "gateway", 8080); got != "second" {
		t.Errorf("after a broken config nginx answers %q", got)
	}
	if got := apply(request("second", `server { listen 8080; location / { return 200 changed; } }`)); !slices.Equal(got, []string{"gateway"}) {
		t.Errorf("a new config recreated %v", got)
	}
	healthy()
	if got := h.get("gggggg", "gateway", 8080); got != "changed" {
		t.Errorf("the new config answers %q", got)
	}
	if _, err := os.Stat(filepath.Join(h.opts.DataDir, "projects", project, "compose.yaml")); err != nil {
		t.Error(err)
	}
}

// A local environment has no gate; its services publish the ports people need.
func TestProjectWithoutAGate(t *testing.T) {
	h := newHost(t)
	p := h.project("local", "oooooo")
	p.networks = m{"inside": m{}}
	id := mustDocker(t, "image", "inspect", "--format", "{{.Id}}", "alpine:3")
	serve := shell(`echo listening; nc -lk -p 3000 -e sh -c 'read line; printf "HTTP/1.0 200 OK\r\n\r\n$V"'`)
	serve["ports"], serve["image"] = []string{"127.0.0.1::3000"}, id // built here, so it has no name
	p.add(h.prefix, "web", serve, map[string]core.Value{"V": {V: "one"}}).Health = &core.Health{HTTP: "/", Port: 3000}
	p.add(h.prefix, "worker", shell("sleep 1000"), nil)
	h.apply(p)
	h.archive.eventually(t, "the services to be healthy", func() bool {
		got := h.health(p.Env)
		return got["web"] == "healthy" && got["worker"] == "healthy"
	})
	if got := h.get(p.Env, "web", 3000); got != "one" {
		t.Errorf("the stream answered %q", got)
	}

	// Docker publishes the port of the new container somewhere else.
	mustDocker(t, "rm", "-f", p.container("web"))
	p.values["web"]["V"] = core.Value{V: "two"}
	h.apply(p)
	h.archive.eventually(t, "the new container to be healthy", func() bool { return h.health(p.Env)["web"] == "healthy" })
	if got := h.get(p.Env, "web", 3000); got != "two" {
		t.Errorf("after an update the stream answered %q", got)
	}
	for name, port := range map[string]int{"web": 9, "worker": 3000, "nobody": 3000} {
		if _, err := h.runner().OpenStream(t.Context(), p.Env, name, port); !core.IsReason(err, core.ReasonServiceUnhealthy) {
			t.Errorf("a stream to %s:%d: %v", name, port, err)
		}
	}
	if err := h.runner().Stop(t.Context(), p.Name); err != nil {
		t.Fatal(err)
	}
	if _, err := h.runner().OpenStream(t.Context(), p.Env, "web", 3000); !core.IsReason(err, core.ReasonServiceUnhealthy) {
		t.Errorf("a stream to a stopped service: %v", err)
	}
}

// A stopped project starts again and one service is replaced. The one in front
// was only started, and cannot take a reload in its first moments.
func TestReloadOfAServiceThatJustStarted(t *testing.T) {
	h := newHost(t)
	p := h.project("reload", "rrrrrr")
	front := p.add(h.prefix, "front", shell("sleep 1; touch /tmp/up; sleep 1000"), nil)
	front.ReloadAfter = []string{"back"}
	front.Reload = []string{"sh", "-c", "test -f /tmp/up || { echo no pid file >&2; exit 1; }; touch /tmp/reloaded"}
	p.add(h.prefix, "back", shell("sleep 1000"), map[string]core.Value{"V": {V: "1"}})
	h.apply(p)
	if err := h.runner().Stop(t.Context(), p.Name); err != nil {
		t.Fatal(err)
	}
	p.values["back"]["V"] = core.Value{V: "2"}
	if got := h.apply(p).Recreated; !slices.Equal(got, []string{"back"}) {
		t.Errorf("recreated %v", got)
	}
	if _, err := docker("exec", p.container("front"), "ls", "/tmp/reloaded"); err != nil {
		t.Error("the service in front was not reloaded")
	}

	// One that refuses for good is still an error.
	i := slices.IndexFunc(p.Services, func(e core.ProjectEntry) bool { return e.Service == "front" })
	p.Services[i].Reload = []string{"sh", "-c", "echo bad config >&2; exit 1"}
	p.values["back"]["V"] = core.Value{V: "3"}
	if _, err := h.runner().Apply(t.Context(), p.request()); !core.IsReason(err, core.ReasonApplyFailed) || !strings.Contains(core.OutputOf(err), "bad config") {
		t.Errorf("a reload that never works: %v", err)
	}
	// The repeated apply replaces nothing, and still owes the reload.
	p.Services[i].Reload = []string{"touch", "/tmp/owed"}
	if got := h.apply(p).Recreated; len(got) != 0 {
		t.Errorf("recreated %v", got)
	}
	if _, err := docker("exec", p.container("front"), "ls", "/tmp/owed"); err != nil {
		t.Error("the reload that failed was forgotten")
	}
}

// A container whose start failed keeps its configuration but loses its
// networks, and Compose would start it like that.
func TestApplyRepairsAContainerWithoutItsNetwork(t *testing.T) {
	h := newHost(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	published := fmt.Sprintf("127.0.0.1:%d:3000", port)
	other := mustDocker(t, "run", "-d", "--label", "bento.prefix="+h.prefix, "-p", published, "alpine:3", "sleep", "1000")

	p := h.project("repair", "eeeeee")
	p.networks = m{"inside": m{}}
	serve := shell("nc -lk -p 3000 -e echo here")
	serve["ports"] = []string{published}
	p.add(h.prefix, "web", serve, nil).Health = &core.Health{Port: 3000}
	p.add(h.prefix, "worker", shell("sleep 1000"), nil)
	if _, err := h.runner().Apply(t.Context(), p.request()); !core.IsReason(err, core.ReasonApplyFailed) {
		t.Fatalf("an apply whose port is taken: %v", err)
	}
	mustDocker(t, "rm", "-f", other)
	answers := func(when string) {
		t.Helper()
		h.archive.eventually(t, "web to be healthy "+when, func() bool { return h.health(p.Env)["web"] == "healthy" })
		c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(10 * time.Second))
		if raw, _ := io.ReadAll(c); string(raw) != "here\n" {
			t.Errorf("%s the port answers %q", when, raw)
		}
	}
	h.apply(p)
	answers("after the failed start")
	if got := h.apply(p).Recreated; len(got) != 0 {
		t.Errorf("a repeated apply recreated %v", got)
	}

	mustDocker(t, "network", "disconnect", p.Name+"_inside", p.container("web"))
	if got := h.apply(p).Recreated; !slices.Equal(got, []string{"web"}) {
		t.Errorf("a container without its network: recreated %v", got)
	}
	answers("after it lost its network")
}

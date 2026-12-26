package platform_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/catalog"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/platform"
	"bento/internal/reconciler"
	"bento/internal/reconciler/reconcilertest"
)

const auth = `
components:
  login:
    kind: service
    repository: login
    image: reg.test/p/login
    scope: shared
    health: { http: /health, port: 8090 }
    shared: { port: 8090 }
    config: { KEY: "{{ secret.LOGIN_KEY }}" }
`

type fixture struct {
	*reconcilertest.World
	host    *reconcilertest.Host
	p       *platform.Platform
	probed  map[string]error // by component
	asked   string           // the health path and the address of the last probe
	file    string           // the Compose file that runs
	applies int
}

// Runner makes the fixture the pool, to see the images that are applied.
func (f *fixture) Runner(id core.HostID) (core.Runner, bool) {
	r, ok := f.World.Runner(id)
	return recorder{r, f}, ok
}

type recorder struct {
	core.Runner
	f *fixture
}

func (r recorder) Apply(ctx context.Context, req core.ApplyRequest) (core.ApplyResult, error) {
	res, err := r.Runner.Apply(ctx, req)
	if err == nil {
		r.f.applies++
		r.f.file = string(req.Project.Compose)
	}
	return res, err
}

func (f *fixture) runsLogin(t *testing.T, at core.Commit) bool {
	t.Helper()
	d, found, err := f.Registry.Resolve(t.Context(), "reg.test/p/login", string(at))
	if err != nil || !found {
		t.Fatal(found, err)
	}
	return strings.Contains(f.file, "reg.test/p/login@"+string(d)) && f.host.Instances("")["login"] != ""
}

func bubble(t *testing.T, test func(t *testing.T, f *fixture)) {
	t.Helper()
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := &fixture{World: reconcilertest.New(t), probed: map[string]error{}}
		f.connect(t, "h1")
		f.p = f.start()
		test(t, f)
	})
}

func (f *fixture) connect(t *testing.T, id core.HostID) {
	t.Helper()
	f.host = f.AddHost(id, 16<<30)
	f.host.Info.Platform = true
	if err := f.Store.SaveHost(t.Context(), core.Host{HostInfo: f.host.Info, LastHeartbeat: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) start() *platform.Platform {
	cfg := func() *config.Config { return f.Config }
	return platform.New(platform.Deps{
		Store: f.Store, Pool: f, Resolver: f.Resolver, Loader: f.Loader, Secrets: f.Secrets, Config: cfg, Central: f.Central, Log: f.Logger(),
		Drivers: &reconciler.Drivers{Factory: f.Servers, Config: cfg, Secrets: f.Secrets},
		Probe: func(_ context.Context, d core.Descriptor, address string) error {
			f.asked = d.Health.HTTP + " at " + address
			return f.probed[d.Component]
		},
	})
}

// withLogin adds a shared service with one commit on main.
func (f *fixture) withLogin(t *testing.T) core.Commit {
	t.Helper()
	extra, err := catalog.ParseCentral([]byte(auth))
	if err != nil {
		t.Fatal(err)
	}
	f.SetComponent("login", extra.Components["login"])
	return f.Push("login", "main", nil)
}

func (f *fixture) setKey(t *testing.T, value string) {
	t.Helper()
	if err := f.Secrets.SetNamed(t.Context(), "LOGIN_KEY", value, []string{"login"}, "admin"); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) verify(t *testing.T, component string, c core.Commit) {
	t.Helper()
	b := f.Baseline()
	b.Commits[component] = c
	if err := f.Store.SaveVerifiedBaseline(t.Context(), b, nil); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) once(t *testing.T) {
	t.Helper()
	if err := f.p.Once(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) wantLog(t *testing.T, want ...string) {
	t.Helper()
	if got := f.Log(); !slices.Equal(got, want) {
		t.Errorf("done %q, want %q", got, want)
	}
}

func TestStartsServersOnce(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		f.once(t)
		f.wantLog(t, "apply postgres rabbitmq")
		h := f.p.Health()
		if len(h) != 2 || !h["postgres"].OK || !h["rabbitmq"].OK {
			t.Errorf("health %+v", h)
		}
		f.once(t)
		f.wantLog(t)
	})
}

func TestWaitsUntilServersAnswer(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		f.Servers.Server("postgres").SetDown(true)
		time.AfterFunc(90*time.Second, func() { f.Servers.Server("postgres").SetDown(false) })
		began := time.Now()
		f.once(t)
		if took := time.Since(began); took < 90*time.Second || took > 100*time.Second {
			t.Errorf("returned after %s", took)
		}
	})
}

func TestReportsTheServerThatFails(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		f.once(t)
		f.Servers.Server("postgres").SetDown(true)
		if err := f.p.Once(t.Context()); err == nil || !strings.Contains(err.Error(), "postgres") {
			t.Errorf("error %v", err)
		}
		if h := f.p.Health(); h["postgres"].OK || h["postgres"].Message == "" || !h["rabbitmq"].OK {
			t.Errorf("health %+v", h)
		}
	})
}

// A container can run and still not be reachable. Only the runner sees why, and only an apply repairs it.
func TestAppliesAgainWhileAServerDoesNotAnswer(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		f.once(t)
		f.Servers.Server("postgres").SetDown(true)
		if err := f.p.Once(t.Context()); err == nil {
			t.Fatal("no error")
		}
		applies := f.applies
		began := time.Now()
		if err := f.p.Once(t.Context()); err == nil {
			t.Fatal("no error")
		}
		if f.applies != applies+1 {
			t.Errorf("%d applies after a failed check", f.applies-applies)
		}
		if took := time.Since(began); took > time.Minute {
			t.Errorf("waited %s although nothing was started", took)
		}
		f.Servers.Server("postgres").SetDown(false)
		f.once(t)
		applies = f.applies
		f.once(t)
		if f.applies != applies {
			t.Error("applied again although every server answers")
		}
	})
}

func TestWithoutRunner(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		f.host.SetConnected(false)
		if err := f.p.Once(t.Context()); !strings.Contains(err.Error(), "not connected") {
			t.Errorf("error %v", err)
		}
		f.wantLog(t)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error)
		go func() { done <- f.p.Run(ctx) }()
		time.Sleep(time.Minute)
		f.host.SetConnected(true)
		time.Sleep(time.Minute)
		f.wantLog(t, "apply postgres rabbitmq")
		cancel()
		<-done
	})
}

func TestAppliesAgainAfterAChange(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		f.once(t)
		f.Log()

		pg := f.Cat.Dependencies["postgres"]
		pg.Command = []string{"postgres", "-c", "max_connections=500"}
		f.SetDependency("postgres", pg)
		f.once(t)
		f.wantLog(t, "apply postgres")

		f.host.Kill("", "rabbitmq")
		f.once(t)
		f.wantLog(t, "apply rabbitmq")

		f.host.SetConnected(false)
		f.connect(t, "h2")
		f.once(t)
		f.wantLog(t, "apply postgres rabbitmq")
	})
}

func TestRestartedControlChangesNothing(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		f.once(t)
		before := f.host.Instances("")
		f.p = f.start()
		f.once(t)
		if after := f.host.Instances(""); after["postgres"] != before["postgres"] || after["rabbitmq"] != before["rabbitmq"] {
			t.Errorf("containers %v, before %v", after, before)
		}
	})
}

// On a new installation the servers start before main has an image of the sign-in service.
func TestDoesNotWaitForAServiceWithoutAnImage(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		extra, err := catalog.ParseCentral([]byte(auth))
		if err != nil {
			t.Fatal(err)
		}
		f.SetComponent("login", extra.Components["login"])
		f.setKey(t, "a-long-enough-key")
		f.probed = map[string]error{"login": errors.New("connection refused")}
		began := time.Now()
		if err := f.p.Once(t.Context()); err == nil {
			t.Error("the missing service is not reported")
		}
		if took := time.Since(began); took > time.Minute {
			t.Errorf("waited %s for a service that was not started", took)
		}
		if h := f.p.Health(); !h["postgres"].OK || h["login"].OK {
			t.Errorf("health %+v", h)
		}
		f.Push("login", "main", nil)
		delete(f.probed, "login")
		f.once(t)
		if h := f.p.Health(); !h["login"].OK {
			t.Errorf("health %+v", h)
		}
	})
}

func TestSharedServiceFollowsTheVerifiedBaseline(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		first := f.withLogin(t)
		f.setKey(t, "a-long-enough-key")
		f.once(t)
		if !f.runsLogin(t, first) {
			t.Fatal("does not run the newest main")
		}
		f.verify(t, "login", first)
		second := f.Push("login", "main", nil)
		if err := f.Resolver.TrackMain(t.Context(), "login"); err != nil {
			t.Fatal(err)
		}
		f.once(t)
		if !f.runsLogin(t, first) {
			t.Error("moved before the new commit was verified")
		}
		f.verify(t, "login", second)
		f.once(t)
		if !f.runsLogin(t, second) {
			t.Error("does not run the verified commit")
		}
		f.Log()
		f.setKey(t, "another-long-key")
		f.once(t)
		f.wantLog(t, "apply login")
	})
}

// A .bento folder replaces the central entry, also what it says about the health check.
func TestSharedServiceIsProbedAsItRuns(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		f.withLogin(t)
		f.setKey(t, "a-long-enough-key")
		folder := func(port string) map[string]string {
			return map[string]string{".bento/login.yaml": "kind: service\nimage: reg.test/p/login\nscope: shared\nhealth: { http: /healthz, port: " + port + " }\nshared: { port: " + port + " }\n"}
		}
		running := f.Push("login", "main", folder("8090"))
		f.once(t)
		if want := "/healthz at http://" + f.Config.Shared.BindAddress() + ":8090"; f.asked != want {
			t.Errorf("asked for %s, want %s", f.asked, want)
		}
		f.p = f.start()
		f.Git.SetDown(true)
		_ = f.p.Once(t.Context())
		if !strings.HasPrefix(f.asked, "/healthz ") {
			t.Errorf("asked for %s while the Git host is down", f.asked)
		}
		f.Git.SetDown(false)

		// Environments and the edge reach it at the port of the central catalog.
		f.verify(t, "login", f.Push("login", "main", folder("9000")))
		if err := f.p.Once(t.Context()); err == nil || !strings.Contains(err.Error(), "shared.port") {
			t.Errorf("error %v", err)
		}
		if !f.runsLogin(t, running) {
			t.Error("a version that nobody can reach replaced the running one")
		}
	})
}

// flaky is a store that cannot write the versions of the shared services.
type flaky struct {
	core.Store
	down bool
}

func (s *flaky) SetKV(ctx context.Context, key string, value []byte) error {
	if s.down && key == platform.Key {
		return errors.New("disk full")
	}
	return s.Store.SetKV(ctx, key, value)
}

func TestVersionsAreStoredAfterAFailedWrite(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		first := f.withLogin(t)
		f.setKey(t, "a-long-enough-key")
		st := &flaky{Store: f.Store, down: true}
		f.Store = st
		f.p = f.start()
		if err := f.p.Once(t.Context()); err == nil {
			t.Error("the failed write is not reported")
		}
		st.down = false
		f.once(t)
		f.verify(t, "login", f.Git.Commit("login", "main", nil)) // no image
		if err := f.p.Once(t.Context()); err == nil {
			t.Error("the missing image is not reported")
		}
		if !f.runsLogin(t, first) {
			t.Error("the running service is gone")
		}
	})
}

func TestServersStartBeforeTheSharedServiceCan(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		f.withLogin(t)
		if err := f.p.Once(t.Context()); !core.IsReason(unwrapFirst(err), core.ReasonSecretMissing) {
			t.Errorf("error %v", err)
		}
		f.wantLog(t, "apply postgres rabbitmq")
		f.setKey(t, "a-long-enough-key")
		f.once(t)
		f.wantLog(t, "apply login")
	})
}

func unwrapFirst(err error) error {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		return unwrapFirst(j.Unwrap()[0])
	}
	return err
}

// An outage or a removed secret must not end the sign-in of every environment.
func TestRunningSharedServiceStays(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		first := f.withLogin(t)
		f.setKey(t, "a-long-enough-key")
		f.once(t)
		f.p = f.start()

		next := f.Git.Commit("login", "main", nil) // no image
		f.verify(t, "login", next)
		if err := f.p.Once(t.Context()); err == nil {
			t.Error("the missing image is not reported")
		}
		f.Registry.SetDown(true)
		f.Git.SetDown(true)
		if err := f.p.Once(t.Context()); err == nil {
			t.Error("the outage is not reported")
		}
		if err := f.Secrets.DeleteNamed(t.Context(), "LOGIN_KEY"); err != nil {
			t.Fatal(err)
		}
		if err := f.p.Once(t.Context()); err == nil {
			t.Error("the missing secret is not reported")
		}
		f.Registry.SetDown(false)
		if !f.runsLogin(t, first) {
			t.Error("the running version was replaced")
		}
	})
}

func TestExternalServersAreOnlyChecked(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		for name, dep := range f.Cat.Dependencies {
			dep.Server = &core.SharedServer{Host: "db.test", AdminUser: "root", AdminFile: "/does/not/exist"}
			f.SetDependency(name, dep)
		}
		f.withLogin(t)
		login := f.Cat.Components["login"]
		login.Shared = &core.SharedSpec{URL: "https://login.test"}
		f.SetComponent("login", login)
		f.host.SetConnected(false)
		_ = f.p.Once(t.Context())
		f.wantLog(t)
		if h := f.p.Health(); h["postgres"].OK || !h["login"].OK {
			t.Errorf("health %+v", h)
		}
	})
}

func TestProbeOverHTTP(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/base/health" {
			status = http.StatusNotFound
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	w := reconcilertest.New(t)
	w.Cat = core.Catalog{Components: map[string]core.Descriptor{"login": {
		Component: "login", Scope: core.ScopeShared, Health: &core.Health{HTTP: "/health"}, Shared: &core.SharedSpec{URL: srv.URL + "/base/"},
	}}}
	p := platform.New(platform.Deps{Store: w.Store, Pool: w, Resolver: w.Resolver, Loader: w.Loader, Secrets: w.Secrets,
		Config: func() *config.Config { return w.Config }, Central: w.Central, Log: w.Logger()})
	_ = p.Once(t.Context())
	if h := p.Health()["login"]; !h.OK {
		t.Errorf("health %+v", h)
	}
	status = http.StatusServiceUnavailable
	_ = p.Once(t.Context())
	if h := p.Health()["login"]; h.OK {
		t.Errorf("health %+v", h)
	}
}

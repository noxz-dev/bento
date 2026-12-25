// Package reconcilertest is a small world for tests of the control plane: the
// real store, catalog, resolver, renderer and secret source, with in-memory Git
// host, registry, database servers and Docker hosts. It has to be used inside a
// testing/synctest bubble.
package reconcilertest

import (
	"context"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/blob"
	"bento/internal/catalog"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/driver/fake"
	"bento/internal/reconciler"
	"bento/internal/render"
	"bento/internal/resolver"
	"bento/internal/secret"
	"bento/internal/store"
)

// Central is the platform of the tests: three services, the three job stages,
// an on-demand job and two servers.
const Central = `
components:
  api:
    kind: service
    repository: api
    image: reg.test/p/api
    health: { http: /health, port: 8080, timeout: 60s }
    expose: { name: api, port: 8080 }
    needs: { postgres: { databases: [app] }, rabbitmq: {} }
    config: { POSTGRES_DB_URL: "{{ postgres.app.url }}", RABBIT: "{{ rabbitmq.url }}" }
  worker:
    kind: service
    repository: worker
    image: reg.test/p/worker
    health: { port: 8080, timeout: 60s }
    needs: { rabbitmq: {} }
    config: { RABBIT: "{{ rabbitmq.url }}" }
  web:
    kind: service
    repository: web
    image: reg.test/p/web
    health: { port: 80, timeout: 60s }
    expose: { name: app, port: 80 }
    config: { API: "{{ expose.api.url }}" }
  migrator:
    kind: job
    repository: migrator
    image: reg.test/p/migrator
    stage: migrate
    migrations: [db]
    needs: { postgres: { databases: [app] } }
    config: { POSTGRES_DB_URL: "{{ postgres.app.url }}" }
  bootstrap:
    kind: job
    repository: jobs
    image: reg.test/p/bootstrap
    stage: bootstrap
    needs: { postgres: { databases: [app] } }
    config: { POSTGRES_DB_URL: "{{ postgres.app.url }}", ADMIN: "{{ bootstrap.password }}" }
  seed:
    kind: job
    repository: jobs
    image: reg.test/p/seed
    stage: seed
    config: { SET: "{{ seed }}" }
  e2e:
    kind: job
    repository: jobs
    image: reg.test/p/e2e
    stage: on-demand
    timeout: 20m
    needs: { services: [api] }
    config: { API: "{{ services.api.host }}" }
dependencies:
  postgres: { engine: postgres, image: "postgres:17" }
  rabbitmq: { engine: rabbitmq, image: "rabbitmq:4", modes: [shared] }
`

type World struct {
	OnStep func(reconciler.StepResult) // called inside the run, set before Start; may be nil
	Hooks                              // set before Start

	T      testing.TB
	Config *config.Config
	// Cat is read by a running control process: change it with SetComponent and SetDependency.
	Cat      core.Catalog
	catalog  sync.Mutex
	Git      *Git
	Provider core.Provider // what the control process reads; Git unless Options say otherwise
	Registry *Registry
	Servers  *fake.Factory
	Store    core.Store
	Secrets  *secret.Source
	Resolver *resolver.Resolver
	Loader   *catalog.Loader
	Blobs    core.BlobStore
	Hosts    map[core.HostID]*Host
	Rand     io.Reader

	life sync.WaitGroup // hosts and their jobs
	end  chan struct{}

	mu           sync.Mutex
	manager      *reconciler.Manager
	cancel       context.CancelFunc
	stopped      chan struct{}
	broken       map[string]bool
	took         map[string]time.Duration
	pulling      map[string]time.Duration // by repository of the image
	log          []string
	steps        []string
	calls        int
	crashAt      int
	breakVolumes int
	// down holds the shared services that fail their check.
	down map[string]bool

	opts     Options
	file     *crashing
	failJobs map[string]int
	marks    map[string]map[string]map[string]string // by server and incarnation of a database
}

func New(t testing.TB) *World { return NewWith(t, Options{}) }

// NewWith builds a world that differs from the one of New as the options say.
func NewWith(t testing.TB, o Options) *World {
	w := &World{
		T: t, Git: newGit(), Registry: &Registry{have: map[string]bool{}}, Hosts: map[core.HostID]*Host{},
		end: make(chan struct{}), broken: map[string]bool{}, down: map[string]bool{}, took: map[string]time.Duration{}, pulling: map[string]time.Duration{},
		opts: o, failJobs: map[string]int{}, marks: map[string]map[string]map[string]string{},
	}
	w.Provider = w.Git
	if o.Provider != nil {
		w.Provider = o.Provider
	}
	w.Config = &config.Config{BaseDomain: "envs.test", Registry: config.Registry{URL: "reg.test/p"}}
	w.Config.ApplyDefaults("/tmp")
	if o.Config != nil {
		o.Config(w.Config)
	}
	var err error
	if w.Cat, err = catalog.ParseCentral([]byte(Central)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "bento.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	w.file = &crashing{Store: st, w: w, path: path}
	w.Store = w.file
	seed := o.Seed
	if seed == ([32]byte{}) {
		seed = [32]byte{1}
	}
	w.Rand = &random{r: rand.NewChaCha8(seed)}
	w.Secrets = secret.New(w.Store, make([]byte, 32), w.Rand)
	w.Blobs = blob.NewDir(t.TempDir())
	w.Servers = fake.New(w.Config.Naming())
	w.Servers.ServerName = serverName
	w.Loader = &catalog.Loader{Provider: w.Provider, Store: w.Store, Central: w.Central}
	w.Resolver = resolver.New(resolver.Deps{Provider: w.Provider, Registry: w.Registry, Store: w.Store, Loader: w.Loader, Central: w.Central, Config: w.Config})
	if o.Provider == nil {
		for _, repo := range []core.RepoName{"api", "worker", "web", "migrator", "jobs"} {
			w.Push(repo, "main", map[string]string{"db/001.sql": "create"})
		}
	}
	t.Cleanup(func() {
		w.Stop()
		close(w.end)
		w.life.Wait()
		w.file.Store.Close()
	})
	return w
}

type random struct {
	mu sync.Mutex
	r  *rand.ChaCha8
}

func (r *random) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.r.Read(p)
}

func (w *World) Central() core.Catalog {
	w.catalog.Lock()
	defer w.catalog.Unlock()
	return w.Cat
}

// SetComponent changes the central catalog as an edit of its file does: whoever
// holds the previous one keeps it unchanged.
func (w *World) SetComponent(name string, d core.Descriptor) {
	w.catalog.Lock()
	defer w.catalog.Unlock()
	w.Cat.Components = maps.Clone(w.Cat.Components)
	w.Cat.Components[name] = d
}

// NeedAccounts adds the shared service accounts, which api needs.
func (w *World) NeedAccounts(spec core.SharedSpec) {
	api := w.Cat.Components["api"]
	w.SetComponent("accounts", core.Descriptor{
		Component: "accounts", Kind: core.KindService, Scope: core.ScopeShared, Origin: core.OriginCentral,
		Repository: api.Repository, Image: api.Image, Shared: &spec,
	})
	api.Needs.Shared = []string{"accounts"}
	w.SetComponent("api", api)
}

// SetDependency is SetComponent for a dependency.
func (w *World) SetDependency(name string, d core.Dependency) {
	w.catalog.Lock()
	defer w.catalog.Unlock()
	w.Cat.Dependencies = maps.Clone(w.Cat.Dependencies)
	w.Cat.Dependencies[name] = d
}

// SetDown makes a shared service fail its check.
func (w *World) SetDown(service string, down bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.down[service] = down
}

func (w *World) services() map[string]core.SharedHealth {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := map[string]core.SharedHealth{}
	for name := range w.Central().Shared() {
		out[name] = core.SharedHealth{OK: !w.down[name], At: time.Now()}
	}
	return out
}

// Push commits to a branch and builds the images of the repository.
func (w *World) Push(repo core.RepoName, branch string, files map[string]string) core.Commit {
	c := w.Git.Commit(repo, branch, files)
	w.Build(repo, c)
	return c
}

func (w *World) Build(repo core.RepoName, c core.Commit) {
	for name, d := range w.Cat.Components {
		if d.Repository == repo && d.Image != "" {
			w.Registry.Push(w.Cat.Components[name].Image, c)
		}
	}
}

// Break makes a component's service unhealthy, or its job fail, at a commit.
func (w *World) Break(component string, c core.Commit, broken bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.broken[component+"@"+string(c)] = broken
}

func (w *World) isBroken(component string, c core.Commit) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.broken[component+"@"+string(c)]
}

// JobTakes sets how long a job runs.
func (w *World) JobTakes(component string, d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.took[component] = d
}

func (w *World) jobDuration(component string) time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	if d, ok := w.took[component]; ok {
		return d
	}
	return jobTime
}

// AddHost connects a new host with this much memory for environments.
func (w *World) AddHost(id core.HostID, memory int64) *Host {
	h := &Host{w: w, Info: core.HostInfo{ID: id, MemoryTotal: memory + int64(w.Config.Capacity.SystemReserve), Sleeps: true}, slept: map[string]time.Time{}, projects: map[string]*project{}, jobs: map[string]*job{}}
	w.mu.Lock()
	w.Hosts[id] = h
	w.mu.Unlock()
	w.life.Go(h.beat)
	h.SetConnected(true)
	return h
}

func (w *World) host(id core.HostID) *Host {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.Hosts[id]
}

func (w *World) Runner(id core.HostID) (core.Runner, bool) {
	h := w.host(id)
	if h == nil {
		return nil, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h, h.connected
}

func (w *World) Observed(id core.HostID, env core.EnvID) (core.ProjectState, bool) {
	if h := w.host(id); h != nil {
		for _, p := range h.Report().Projects {
			if p.Env == env {
				return p, true
			}
		}
	}
	return core.ProjectState{}, false
}

// Manager is the one that runs now.
func (w *World) Manager() *reconciler.Manager {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.manager
}

// NewManager builds a manager over the world without starting it.
func (w *World) NewManager() *reconciler.Manager {
	return reconciler.New(reconciler.Deps{
		Store: w.Store, Pool: w, Resolver: w.Resolver, Render: render.Render, GateImage: "bento-gate:dev",
		Drivers: w.Drivers(),
		Secrets: w.Secrets, Prober: prober{w}, Hook: hook{w}, Blobs: w.Blobs,
		Config: func() *config.Config { return w.Config }, Central: w.Central, Rand: w.Rand, SharedServices: w.services,
		Log: w.Logger(),
		Observe: func(r reconciler.StepResult) {
			if w.OnStep != nil {
				w.OnStep(r)
			}
			w.mu.Lock()
			defer w.mu.Unlock()
			if r.Err == nil {
				w.steps = append(w.steps, string(r.Key))
			}
		},
	})
}

// Start runs a new manager, as a restarted control process would.
func (w *World) Start() *reconciler.Manager {
	ctx, cancel := context.WithCancel(context.Background())
	m, stopped := w.NewManager(), make(chan struct{})
	parts := []func(context.Context) error{m.Run}
	if w.Process != nil {
		parts = append(parts, w.Process(ctx, m)...)
	}
	w.mu.Lock()
	w.manager, w.cancel, w.stopped = m, cancel, stopped
	w.mu.Unlock()
	var running sync.WaitGroup
	for _, run := range parts {
		running.Go(func() {
			if err := run(ctx); ctx.Err() == nil {
				w.T.Errorf("a part of the control process ended: %v", err)
			}
		})
	}
	go func() {
		running.Wait()
		close(stopped)
	}()
	w.mu.Lock()
	hosts := slices.Collect(maps.Values(w.Hosts))
	w.mu.Unlock()
	for _, h := range hosts {
		if !h.remote && h.available(ctx) == nil {
			m.HostConnected(h.info())
			m.StateReported(h.Report())
		}
	}
	return m
}

// Stop ends the manager and waits for all of its goroutines.
func (w *World) Stop() {
	w.mu.Lock()
	cancel, stopped := w.cancel, w.stopped
	w.manager, w.cancel, w.stopped = nil, nil, nil
	w.mu.Unlock()
	if cancel != nil {
		cancel()
		<-stopped
	}
}

// CrashAt makes the control process die at the n-th change it makes to
// anything outside of it, before or after the change takes effect.
func (w *World) CrashAt(n int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls, w.crashAt = 0, n
}

// Crashed reports whether the planned crash happened.
func (w *World) Crashed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.crashAt > 0 && w.calls >= w.crashAt
}

// call counts a change. done has to be returned after it took effect.
func (w *World) call(ctx context.Context, op string) (done func() error, err error) {
	if err := w.point(ctx, "before "+op); err != nil {
		return nil, err
	}
	return func() error { return w.point(ctx, "after "+op) }, nil
}

func (w *World) point(ctx context.Context, what string) error {
	w.mu.Lock()
	w.calls++
	crash := w.calls == w.crashAt
	cancel := w.cancel
	w.mu.Unlock()
	if !crash || cancel == nil {
		return nil
	}
	w.T.Logf("crash %s", what)
	cancel()
	<-ctx.Done()
	return ctx.Err()
}

type crashing struct {
	core.Store
	w    *World
	path string
}

func (s *crashing) UpdateEnvironment(ctx context.Context, id core.EnvID, fn func(*core.Environment) (*core.Revision, []core.Event, error)) (core.Environment, error) {
	if ctx.Value(outside{}) != nil {
		return s.Store.UpdateEnvironment(ctx, id, fn)
	}
	done, err := s.w.call(ctx, "store")
	if err != nil {
		return core.Environment{}, err
	}
	var was core.Environment
	e, err := s.Store.UpdateEnvironment(ctx, id, func(e *core.Environment) (*core.Revision, []core.Event, error) {
		was = *e
		return fn(e)
	})
	if err != nil {
		return e, err
	}
	if s.w.Placed != nil && e.Host != "" && (e.Host != was.Host && e.Reserved > 0 || e.Reserved > was.Reserved || e.Limits > was.Limits) {
		s.w.Placed(was, e)
	}
	return e, done()
}

type outside struct{}

// Outside marks calls of the test itself, which do not count for CrashAt.
func Outside() context.Context { return context.WithValue(context.Background(), outside{}, true) }

type counted struct{ w *World }

func (c counted) Open(ctx context.Context, dep core.Dependency, target core.ServerTarget) (core.Driver, error) {
	d, err := c.w.Servers.Open(ctx, dep, target)
	return countedDriver{d, c.w}, err
}

type countedDriver struct {
	core.Driver
	w *World
}

func (d countedDriver) count(ctx context.Context, op string, env core.EnvID, do func() error) error {
	done, err := d.w.call(ctx, "driver "+op)
	if err != nil {
		return err
	}
	c := Call{Op: op, Env: env}
	if d.w.before(&c) {
		return done()
	}
	if c.Err = do(); c.Err != nil {
		d.w.after(c)
		return c.Err
	}
	d.w.note(op)
	d.w.after(c)
	return done()
}

func (d countedDriver) Create(ctx context.Context, t core.Tenant) error {
	return d.count(ctx, "create", t.Env, func() error { return d.Driver.Create(ctx, t) })
}
func (d countedDriver) Reset(ctx context.Context, t core.Tenant) error {
	return d.count(ctx, "reset", t.Env, func() error { return d.Driver.Reset(ctx, t) })
}
func (d countedDriver) Rotate(ctx context.Context, t core.Tenant) error {
	return d.count(ctx, "rotate", t.Env, func() error { return d.Driver.Rotate(ctx, t) })
}
func (d countedDriver) Copy(ctx context.Context, from core.EnvID, to core.Tenant) error {
	return d.count(ctx, "copy", to.Env, func() error { return d.Driver.(core.Copier).Copy(ctx, from, to) })
}
func (d countedDriver) Remove(ctx context.Context, env core.EnvID) error {
	return d.count(ctx, "drop", env, func() error { return d.Driver.Remove(ctx, env) })
}

type prober struct{ w *World }

func (p prober) Probe(ctx context.Context, e core.Environment, component string, _ core.Expose) error {
	h := p.w.host(e.Host)
	if h == nil || h.Running(e.ID)[component] == "" {
		return core.Errorf(core.ReasonRouteFailed, "%s does not answer", component)
	}
	return ctx.Err()
}

type hook struct{ w *World }

func (h hook) Call(ctx context.Context, d core.Descriptor, n reconciler.HookNotice) error {
	done, err := h.w.call(ctx, "hook")
	if err != nil {
		return err
	}
	if h.w.isBroken(d.Component, "") {
		return core.Errorf(core.ReasonSharedHookFailed, "refused")
	}
	h.w.after(Call{Op: "hook " + n.Event, Env: n.ID})
	return done()
}

// serverName tells the dedicated server of an environment from the shared one.
func serverName(dep core.Dependency, target core.ServerTarget) string {
	if target.AdminPass == "" || !strings.HasPrefix(target.Addr(1), dep.Name+":") {
		return dep.Name
	}
	conn, err := target.Dial(context.Background(), "tcp", target.Addr(1))
	if err != nil {
		return "unreachable"
	}
	defer conn.Close()
	if direct, ok := conn.(stream); ok {
		return dedicatedServer(direct.env, dep.Name, direct.host)
	}
	conn.SetReadDeadline(time.Now().Add(time.Minute))
	at, err := io.ReadAll(conn)
	env, host, ok := strings.Cut(string(at), " ")
	if err != nil || !ok {
		return "unreachable"
	}
	return dedicatedServer(core.EnvID(env), dep.Name, core.HostID(host))
}

// dedicatedServer names the server, and so the volume, that an environment has
// on one host. A copy on another host is another server.
func dedicatedServer(env core.EnvID, dep string, host core.HostID) string {
	return string(env) + "/" + dep + "@" + string(host)
}

// Dedicated is the server of an environment on a host.
func (w *World) Dedicated(env core.EnvID, dep string, host core.HostID) *fake.Server {
	return w.Servers.Server(dedicatedServer(env, dep, host))
}

func (w *World) server(env core.EnvID, dep string, p *project) *fake.Server {
	return w.Servers.Server(w.serverOf(env, dep, p))
}

func (w *World) note(op string, what ...string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.log = append(w.log, strings.TrimSpace(op+" "+strings.Join(what, " ")))
}

// Log returns what was done to the outside since the last call.
func (w *World) Log() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := w.log
	w.log = nil
	return out
}

// Steps returns the rows that succeeded since the last call. A state is stored
// a moment before its row counts, so it lets the run finish first.
func (w *World) Steps() []string {
	synctest.Wait()
	w.mu.Lock()
	defer w.mu.Unlock()
	out := w.steps
	w.steps = nil
	return out
}

// Baseline returns the newest main commit of every component.
func (w *World) Baseline() core.Baseline {
	b := core.Baseline{Ref: "main", PinnedAt: time.Now().UTC(), Commits: map[string]core.Commit{}}
	for name, d := range w.Cat.Components {
		if d.Repository != "" {
			b.Commits[name] = w.Git.Head(d.Repository, "main")
		}
	}
	return b
}

// Create stores a new environment.
func (w *World) Create(name string, change ...func(*core.Environment)) core.EnvID {
	id, err := core.NewEnvID(w.Rand)
	if err != nil {
		w.T.Fatal(err)
	}
	now := time.Now()
	e := core.Environment{
		ID: id, Name: name, Creator: core.Identity{Kind: core.IdentityUser, ID: "anna@test"}, Goal: core.GoalRunning, State: core.StateRequested,
		CreatedAt: now, LastUsed: now,
		Layers: core.Layers{Baseline: w.Baseline(), Policy: core.Policy{AutoUpdate: true, IdleStopAfter: core.Duration(4 * time.Hour), OnSchemaConflict: "ask", SeedSet: core.NoSeed}},
	}
	for _, c := range change {
		c(&e)
	}
	rev := w.compose(e)
	if err := w.Store.CreateEnvironment(Outside(), e, rev, core.Event{Type: "revision", Message: "created"}); err != nil {
		w.T.Fatal(err)
	}
	w.notify(id)
	return id
}

func (w *World) compose(e core.Environment) core.Revision {
	rev, err := w.Resolver.Compose(Outside(), e, core.Cause{Actor: "test", Intent: "change"})
	if err != nil {
		w.T.Fatal(err)
	}
	return rev
}

func (w *World) notify(id core.EnvID) {
	if m := w.Manager(); m != nil {
		m.Notify(id)
	}
}

// Change stores a new intent. A change of the layers makes a new revision.
func (w *World) Change(id core.EnvID, change func(*core.Environment)) {
	e := w.Env(id)
	before := fmt.Sprint(e.Layers)
	change(&e)
	var rev *core.Revision
	if fmt.Sprint(e.Layers) != before {
		r := w.compose(e)
		rev = &r
	}
	_, err := w.Store.UpdateEnvironment(Outside(), id, func(now *core.Environment) (*core.Revision, []core.Event, error) {
		change(now)
		now.Problem = nil
		switch now.Goal {
		case core.GoalRunning:
			now.State = core.StateRequested
		case core.GoalDestroyed:
			now.State = core.StateDestroying
		}
		return rev, nil, nil
	})
	if err != nil {
		w.T.Fatal(err)
	}
	w.notify(id)
}

// Edit changes only the record of an environment: it makes no revision and tells
// nobody.
func (w *World) Edit(id core.EnvID, change func(*core.Environment)) {
	w.T.Helper()
	_, err := w.Store.UpdateEnvironment(Outside(), id, func(e *core.Environment) (*core.Revision, []core.Event, error) {
		change(e)
		return nil, nil, nil
	})
	if err != nil {
		w.T.Fatal(err)
	}
}

// Override points a component at a commit.
func Override(component string, c core.Commit) func(*core.Environment) {
	return func(e *core.Environment) {
		overrides := map[string]core.Override{}
		maps.Copy(overrides, e.Layers.Overrides)
		overrides[component] = core.Override{Ref: "feature", Commit: c, Source: "user:anna@test"}
		e.Layers.Overrides = overrides
	}
}

func (w *World) Env(id core.EnvID) core.Environment {
	e, err := w.Store.Environment(Outside(), id)
	if err != nil {
		w.T.Fatal(err)
	}
	return e
}

// Await lets time pass until the environment is in one of the states, at its
// newest revision. It fails the test after the given time.
func (w *World) Await(id core.EnvID, within time.Duration, states ...core.State) core.Environment {
	w.T.Helper()
	ctx, cancel := context.WithTimeout(Outside(), within)
	defer cancel()
	events := w.Store.Subscribe(ctx)
	for {
		e := w.Env(id)
		if slices.Contains(states, e.State) {
			return e
		}
		if _, ok := <-events; !ok {
			w.T.Fatalf("%s is %s after %s, want %v; problem %+v, activity %+v", e.Name, e.State, within, states, e.Problem, w.activity(id))
		}
	}
}

func (w *World) activity(id core.EnvID) reconciler.Activity {
	if m := w.Manager(); m != nil {
		return m.Activity(id)
	}
	return reconciler.Activity{}
}

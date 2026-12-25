// Package reconciler brings every environment to its goal: one goroutine per
// environment compares the store with what is known about containers and data,
// takes a plan from package plan, and executes it row by row.
package reconciler

import (
	"cmp"
	"context"
	"encoding/hex"
	"io"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/reconciler/plan"
)

const (
	checkEvery = 60 * time.Second // per environment, and for the shared servers
	atOnce     = 4                // environments that work at the same time
	hostLost   = 3 * time.Minute  // without a heartbeat, while this process is up
)

var actor = core.SystemIdentity.String()

// DriverOpener opens the server of a dependency. Opening does not connect.
type DriverOpener interface {
	plan.Outputs
	Shared(ctx context.Context, dep core.Dependency) (core.Driver, error)
	// Dedicated reaches the server inside an environment through its host's runner.
	Dedicated(ctx context.Context, env core.EnvID, dep core.Dependency, r core.Runner) (core.Driver, error)
}

// Prober checks that a route answers through the edge proxy. Any answer of the
// component counts; an error page of the proxy does not.
type Prober interface {
	Probe(ctx context.Context, e core.Environment, component string, expose core.Expose) error
}

// Hook tells a shared service about an environment.
type Hook interface {
	Call(ctx context.Context, service core.Descriptor, n HookNotice) error
}

type HookNotice struct {
	Event     string            `json:"event"` // "created" or "destroyed"; "created" may repeat with other hostnames
	Name      string            `json:"name"`
	ID        core.EnvID        `json:"id"`
	Hostnames map[string]string `json:"hostnames"` // expose name -> hostname
}

const (
	HookCreated   = "created"
	HookDestroyed = "destroyed"
)

// StepResult is one executed row, for metrics.
type StepResult struct {
	Env      core.EnvID
	Key      plan.Key
	Step     core.Step
	Duration time.Duration
	Err      error
}

type Deps struct {
	Store    core.Store
	Pool     core.RunnerPool // may be set later with UsePool, because the pool needs the manager too
	Resolver plan.Resolver
	Render   plan.Renderer
	// GateImage is the full reference of the gate image on the runners.
	GateImage string
	// GateService is the container that every project has beside its components
	// and servers, and that starts first. Default core.GateService.
	GateService string
	Drivers     DriverOpener
	Secrets     core.SecretSource
	Prober      Prober
	Hook        Hook
	Blobs       core.BlobStore
	Config      func() *config.Config
	Central     func() core.Catalog
	Rand        io.Reader
	Log         *slog.Logger     // nil: the default logger
	Observe     func(StepResult) // may be nil
	// SharedServices is the last check of the shared services, by name:
	// platform.Platform.Health. nil: their health is not known.
	SharedServices func() map[string]core.SharedHealth
}

type Manager struct {
	Deps
	planner     *plan.Planner
	credentials plan.Credentials

	slots   chan struct{} // capacity atOnce
	placing chan struct{} // capacity 1: held while a reservation is decided or stored
	saving  chan struct{} // capacity 1: held while a host record is written
	started time.Time
	wg      sync.WaitGroup

	lastPass atomic.Int64 // Unix nanoseconds, 0 before the first

	mu       sync.Mutex
	ctx      context.Context // of Run; nil before
	open     bool            // the jobs are resumed, so environments may change
	workers  map[core.EnvID]*worker
	hosts    map[core.HostID]*host
	granted  map[core.EnvID]grant     // reserved, not stored yet
	queue    map[core.EnvID]demand    // environments that asked for room
	stuck    map[core.EnvID]time.Time // environments whose data could not be carried, and when
	draining core.EnvID               // the one environment that leaves a draining host now
	shared   map[string]core.SharedHealth
}

func New(d Deps) *Manager {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	d.GateService = cmp.Or(d.GateService, core.GateService)
	m := &Manager{
		Deps:        d,
		credentials: plan.Credentials{Secrets: d.Secrets},
		slots:       make(chan struct{}, atOnce),
		placing:     make(chan struct{}, 1),
		saving:      make(chan struct{}, 1),
		workers:     map[core.EnvID]*worker{},
		hosts:       map[core.HostID]*host{},
		granted:     map[core.EnvID]grant{},
		queue:       map[core.EnvID]demand{},
		stuck:       map[core.EnvID]time.Time{},
		shared:      map[string]core.SharedHealth{},
	}
	m.planner = &plan.Planner{
		Config: d.Config, Central: d.Central, Resolver: d.Resolver, Render: d.Render, GateImage: d.GateImage,
		Outputs: d.Drivers, Secrets: d.Secrets, Settings: d.Store, Remote: m.remote,
	}
	return m
}

// Planner is what dry runs have to use, so that they show what Run would do.
func (m *Manager) Planner() *plan.Planner { return m.planner }

// UsePool sets the runner pool. Call it before Run.
func (m *Manager) UsePool(p core.RunnerPool) { m.Pool = p }

// Run reconciles until ctx ends, and returns when every goroutine has ended.
func (m *Manager) Run(ctx context.Context) error {
	envs, err := m.Store.Environments(ctx, false)
	if err != nil {
		return err
	}
	hosts, err := m.Store.Hosts(ctx)
	if err != nil {
		return err
	}
	m.started = time.Now()
	m.mu.Lock()
	var early []core.HostID // connected before their records were read
	for _, h := range hosts {
		if known := m.hosts[h.ID]; known != nil {
			known.Draining, known.JoinedAt = h.Draining, h.JoinedAt
			continue
		}
		h.Connected = false
		m.hosts[h.ID] = &host{Host: h, seen: m.started}
	}
	for id, h := range m.hosts {
		if h.saved.IsZero() && h.Connected {
			early = append(early, id)
		}
	}
	m.ctx = ctx
	m.mu.Unlock()
	for _, id := range early {
		if err := m.saveHost(ctx, id); err != nil {
			return err
		}
	}
	defer func() {
		m.mu.Lock() // no worker starts after this
		m.ctx, m.open = nil, false
		m.mu.Unlock()
		m.wg.Wait()
	}()

	for _, e := range envs {
		m.resumeJobs(ctx, e)
	}
	m.mu.Lock()
	m.open = true
	m.mu.Unlock()
	// Listed again, because an environment that was created since the first list
	// was not notified.
	if envs, err = m.Store.Environments(ctx, false); err != nil {
		return err
	}
	for _, e := range envs {
		m.Notify(e.ID)
	}
	m.wg.Go(func() { m.watchHosts(ctx) })
	m.wg.Go(func() { m.watchShared(ctx) })
	m.wg.Go(func() { m.watchBalance(ctx) })
	<-ctx.Done()
	return ctx.Err()
}

// LastPass is when the loop over the hosts last went round, for the liveness
// check. It takes no lock, because a lock that is never released is what the
// check has to find.
func (m *Manager) LastPass() time.Time {
	if at := m.lastPass.Load(); at != 0 {
		return time.Unix(0, at)
	}
	return time.Time{}
}

// Notify makes the manager look at an environment now. Before Run has resumed
// the jobs it does nothing, because Run looks at every environment then.
func (m *Manager) Notify(id core.EnvID) {
	m.mu.Lock()
	open := m.open
	m.mu.Unlock()
	if !open {
		return
	}
	if w := m.worker(id); w != nil {
		w.poke()
	}
}

// worker returns the environment's worker and starts it when needed. It is nil
// while the manager does not run.
func (m *Manager) worker(id core.EnvID) *worker {
	m.mu.Lock()
	defer m.mu.Unlock()
	w := m.workers[id]
	if w == nil && m.ctx != nil && m.ctx.Err() == nil {
		w = newWorker(m, id)
		m.workers[id] = w
		ctx := m.ctx
		m.wg.Go(func() { w.run(ctx) })
	}
	return w
}

// retire removes a worker that has nothing left to do, unless it was poked meanwhile.
func (m *Manager) retire(w *worker) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(w.wake) > 0 {
		return false
	}
	delete(m.workers, w.id)
	delete(m.queue, w.id)
	delete(m.stuck, w.id)
	return true
}

func (m *Manager) pokeAll(match func(core.EnvID) bool) {
	m.mu.Lock()
	var found []*worker
	for id, w := range m.workers {
		if match == nil || match(id) {
			found = append(found, w)
		}
	}
	m.mu.Unlock()
	for _, w := range found {
		w.poke()
	}
}

// Activity is what an environment is doing right now, beyond its stored state.
type Activity struct {
	Step       core.Step
	WaitingFor []string // images
	Message    string
}

func (m *Manager) Activity(id core.EnvID) Activity {
	m.mu.Lock()
	w := m.workers[id]
	m.mu.Unlock()
	if w == nil {
		return Activity{}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	a := w.activity
	a.WaitingFor = slices.Clone(a.WaitingFor)
	return a
}

// newID draws an identifier for a job run.
func (m *Manager) newID() (string, error) {
	var b [8]byte
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := io.ReadFull(m.Rand, b[:]); err != nil {
		return "", core.Wrap(core.ReasonInternal, err, "draw an identifier")
	}
	return hex.EncodeToString(b[:]), nil
}

func (m *Manager) log(e core.Environment) *slog.Logger {
	return m.Log.With("env", e.Name, "revision", e.Revision)
}

func (m *Manager) project(e core.Environment) string {
	return m.Config().Naming().Project(e.Name, e.ID)
}

// hold takes a channel used as a lock.
func hold(ctx context.Context, lock chan struct{}) (release func(), err error) {
	select {
	case lock <- struct{}{}:
		return func() { <-lock }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// rest waits for d unless ctx ends or one of the channels fires first.
func rest(ctx context.Context, d time.Duration, early, earlier <-chan struct{}) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
	case <-early:
	case <-earlier:
	}
	return nil
}

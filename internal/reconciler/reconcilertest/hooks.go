package reconcilertest

import (
	"context"
	"log/slog"
	"time"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/reconciler"
	"bento/internal/store"
)

// Options change the world before anything is built on it.
type Options struct {
	// Provider replaces the built-in Git host. The caller makes the first commits then.
	Provider core.Provider
	Seed     [32]byte // of Rand; zero is the seed of New
	Config   func(*config.Config)
	Log      *slog.Logger // of the control process; nil: warnings go to the test log
	// EveryWrite lets CrashAt also count new environments, pull request records,
	// claimed commands and job runs.
	EveryWrite bool
}

// Hooks let a test watch the world, add to the control process and break the
// world on purpose.
type Hooks struct {
	// Process is called by Start with the context of this life of the control
	// process. What it returns runs beside the manager and ends with it.
	Process func(ctx context.Context, m *reconciler.Manager) []func(context.Context) error
	// Before sees a call before it takes effect and may change its request.
	// Returning true makes the call succeed without doing anything.
	Before func(c *Call) (skip bool)
	// After sees a call that took effect or failed. A job is seen when it ends.
	After func(c Call)
	// Migrations lists the migration files in the image of a component, path to
	// hash. nil: read from the built-in Git host.
	Migrations func(component string, at core.Commit) map[string]string
}

// Call is one thing the control process does to the outside.
type Call struct {
	Op     string      // apply, job, stop, remove, create, reset, rotate, drop, "hook created", "hook destroyed"
	Env    core.EnvID  // "" when a project name is all that is known
	Host   core.HostID // of a call to a runner
	Server string      // of a call to a driver
	Name   string      // project of stop and remove
	Apply  *core.ApplyRequest
	Job    *core.JobRequest

	// Set for After.
	Err       error
	Recreated []string
	Result    core.JobResult
}

func (w *World) before(c *Call) bool { return w.Before != nil && w.Before(c) }

func (w *World) after(c Call) {
	if w.After != nil {
		w.After(c)
	}
}

func (w *World) Logger() *slog.Logger {
	if w.opts.Log != nil {
		return w.opts.Log
	}
	return slog.New(slog.NewTextHandler(w.T.Output(), &slog.HandlerOptions{Level: slog.LevelWarn}))
}

// Effect counts a change to the outside that the world does not make itself,
// so that CrashAt can hit it. done has to be called after it took effect.
func (w *World) Effect(ctx context.Context, op string) (done func() error, err error) {
	return w.call(ctx, op)
}

// Up reports whether a control process runs.
func (w *World) Up() bool { return w.current() != nil && !w.ended() }

func (w *World) ended() bool {
	w.mu.Lock()
	stopped := w.stopped
	w.mu.Unlock()
	if stopped == nil {
		return true
	}
	select {
	case <-stopped:
		return true
	default:
		return false
	}
}

// Ended is closed when the control process that runs now has ended, by Stop
// or by a crash. It is nil when none was started.
func (w *World) Ended() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stopped
}

// Reopen closes the store, lets change rewrite its file, and opens it again:
// a restore from a snapshot, or a total loss. The control process must not run.
func (w *World) Reopen(change func(path string) error) {
	w.T.Helper()
	if err := w.file.Store.Close(); err != nil {
		w.T.Fatal(err)
	}
	if err := change(w.file.path); err != nil {
		w.T.Fatal(err)
	}
	st, err := store.Open(w.file.path)
	if err != nil {
		w.T.Fatal(err)
	}
	w.file.Store = st
}

// FailJobs makes the next n runs of a job component exit with code 1.
func (w *World) FailJobs(component string, n int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.failJobs[component] = n
}

func (w *World) jobFails(component string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failJobs[component] <= 0 {
		return false
	}
	w.failJobs[component]--
	return true
}

// ---- writes that CrashAt counts with Options.EveryWrite ----------------------

func (s *crashing) counted(ctx context.Context, op string, do func() error) error {
	if !s.w.opts.EveryWrite || ctx.Value(outside{}) != nil {
		return do()
	}
	done, err := s.w.call(ctx, op)
	if err != nil {
		return err
	}
	if err := do(); err != nil {
		return err
	}
	return done()
}

func (s *crashing) CreateEnvironment(ctx context.Context, e core.Environment, first core.Revision, ev core.Event) error {
	return s.counted(ctx, "store create", func() error { return s.Store.CreateEnvironment(ctx, e, first, ev) })
}

func (s *crashing) UpdatePRRecord(ctx context.Context, key core.PRKey, fn func(*core.PRRecord)) (r core.PRRecord, err error) {
	err = s.counted(ctx, "store record", func() error {
		r, err = s.Store.UpdatePRRecord(ctx, key, fn)
		return err
	})
	return r, err
}

func (s *crashing) ClaimCommand(ctx context.Context, key core.PRKey, commentID string) (first bool, err error) {
	err = s.counted(ctx, "store command", func() error {
		first, err = s.Store.ClaimCommand(ctx, key, commentID)
		return err
	})
	return first, err
}

func (s *crashing) SaveJobRun(ctx context.Context, j core.JobRun) error {
	return s.counted(ctx, "store job", func() error { return s.Store.SaveJobRun(ctx, j) })
}

// ---- hosts that something else connects ---------------------------------------

// AddRemoteHost adds a host that never talks to the manager by itself. The
// caller carries its calls and reports, for example over the runner protocol.
func (w *World) AddRemoteHost(id core.HostID, memory int64) *Host {
	h := &Host{
		w: w, Info: core.HostInfo{ID: id, MemoryTotal: memory + int64(w.Config.Capacity.SystemReserve)},
		projects: map[string]*project{}, jobs: map[string]*job{}, remote: true, connected: true,
	}
	w.mu.Lock()
	w.Hosts[id] = h
	w.mu.Unlock()
	return h
}

// Report is what the runner of the host would report now.
func (h *Host) Report() core.StateReport { return h.report() }

// Lose ends the host for good: its containers are gone and it answers nothing.
func (h *Host) Lose() {
	h.mu.Lock()
	for _, p := range h.projects {
		h.w.forgetServer(string(p.env) + "/postgres")
	}
	h.projects, h.connected, h.lost = map[string]*project{}, false, true
	h.mu.Unlock()
	if m := h.w.current(); m != nil && !h.remote {
		m.HostDisconnected(h.Info.ID)
	}
}

// Lost reports whether Lose was called.
func (h *Host) Lost() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lost
}

// Crash makes a container restart again and again, or lets it recover.
func (h *Host) Crash(env core.EnvID, service string, crashing bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range h.projects {
		if c := p.containers[service]; c != nil && p.env == env {
			c.crashing = crashing
			if crashing {
				c.restarts++
			} else {
				c.started = time.Now()
			}
		}
	}
}

// Recover ends every crash loop on the host.
func (h *Host) Recover() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range h.projects {
		for _, c := range p.containers {
			if c.crashing {
				c.crashing, c.started = false, time.Now()
			}
		}
	}
}

// Startup is how long a new container needs until it is healthy.
func (h *Host) Startup() time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.startup > 0 {
		return h.startup
	}
	return startup
}

// StartTakes sets how long a new container needs until it is healthy.
func (h *Host) StartTakes(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.startup = d
}

// Container is what really runs, whatever the runner reports.
type Container struct {
	Service  string
	Commit   core.Commit
	Instance string
	Values   map[string]core.Value
	Stopped  bool
	// LoggedIn: every database login the container was started with still works.
	LoggedIn bool
}

// Project is one Compose project on a host.
type Project struct {
	Name       string
	Env        core.EnvID
	Revision   int
	Containers []Container
}

// Truth lists what is on the host, connected or not.
func (h *Host) Truth() []Project {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []Project
	for _, name := range sortedKeys(h.projects) {
		p := h.projects[name]
		t := Project{Name: name, Env: p.env, Revision: p.revision}
		for _, service := range sortedKeys(p.containers) {
			c := p.containers[service]
			t.Containers = append(t.Containers, Container{
				Service: c.service, Commit: c.commit, Instance: c.instance, Values: c.values, Stopped: c.stopped,
				LoggedIn: h.loggedIn(p, c.values),
			})
		}
		out = append(out, t)
	}
	return out
}

// Plant puts a project on the host that the control process never asked for.
// Its one container holds the values given.
func (h *Host) Plant(name string, env core.EnvID, values map[string]core.Value) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.projects[name] = &project{env: env, containers: map[string]*container{
		"app": {service: "app", instance: "planted", started: time.Now(), values: values},
	}}
}

// Drivers opens the servers of the world. Its calls are seen by the hooks and
// counted by CrashAt, like those of the manager.
func (w *World) Drivers() *reconciler.Drivers {
	return &reconciler.Drivers{Factory: counted{w}, Config: func() *config.Config { return w.Config }, Secrets: w.Secrets}
}

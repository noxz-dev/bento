// Package observe tells operators and people how the control process is doing:
// health endpoints, metrics, built-in alerts and their delivery.
package observe

import (
	"context"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/hygiene"
	"bento/internal/intake"
)

const (
	every          = time.Minute // alerts and the heartbeat
	probeTimeout   = 15 * time.Second
	deliverTimeout = 30 * time.Second
)

// Deps are the sources of everything that is reported. Hosts is
// reconciler.Manager.Hosts, Shared is platform.Platform.Health, Snapshot is
// blob.Snapshotter.Last, Git is intake.Intake.Health, Baseline and Sweep are
// hygiene's LastBaselineCheck and LastSweep.
type Deps struct {
	Store    core.Store
	Hosts    func(ctx context.Context) ([]core.HostView, error)
	Shared   func() map[string]core.SharedHealth
	Snapshot func() time.Time
	Git      func() intake.Health
	Registry core.Registry // best the one from CountRegistryFailures, set before Run
	Baseline func(ctx context.Context) (hygiene.BaselineCheck, error)
	Sweep    func(ctx context.Context) (core.SweepReport, error)
	Notifier core.Notifier
	Config   func() *config.Config
	// CertificateEnds is the end of the certificate in use. nil, or a zero time: there is none.
	CertificateEnds func() time.Time
	Central         func() core.Catalog

	// Loops have to make progress for the process to count as alive.
	Loops []Loop
	// Client sends the heartbeat. nil: http.DefaultClient.
	Client *http.Client
	Log    *slog.Logger // nil: the default logger
}

// Loop is one of the main loops.
type Loop struct {
	Name string
	Last func() time.Time // end of its last pass, zero before the first
	Max  time.Duration    // longest time that a pass and the pause after it may take
}

type Observer struct {
	Deps
	started  time.Time
	registry *prometheus.Registry
	metrics  metrics
	alerting chan struct{} // capacity 1: one evaluation at a time

	mu       sync.Mutex
	readable map[core.RepoName]time.Time // when a repository was last known to answer
}

func New(d Deps) *Observer {
	if d.Client == nil {
		d.Client = http.DefaultClient
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	o := &Observer{Deps: d, started: time.Now(), registry: prometheus.NewRegistry(), alerting: make(chan struct{}, 1), readable: map[core.RepoName]time.Time{}}
	o.metrics = newMetrics()
	o.metrics.register(o)
	return o
}

// Run evaluates the alerts and sends the heartbeat every minute until ctx ends.
func (o *Observer) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	wg.Go(func() {
		tick(ctx, func() {
			if err := o.Evaluate(ctx); err != nil && ctx.Err() == nil {
				o.Log.Error("alerts", "error", err)
			}
		})
	})
	wg.Go(func() {
		tick(ctx, func() {
			if err := o.Heartbeat(ctx); err != nil && ctx.Err() == nil {
				o.Log.Warn("heartbeat not sent", "error", err)
			}
		})
	})
	wg.Wait()
	return ctx.Err()
}

func tick(ctx context.Context, do func()) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		do()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ---- facts ----------------------------------------------------------------------

// Facts is one look at the whole installation. An error beside a part means
// that nothing is known about it.
type Facts struct {
	Now     time.Time
	Started time.Time // of this process: what happened before it is not held against anyone

	Environments    []core.Environment // without bento's own
	EnvironmentsErr error
	Hosts           []core.HostView
	HostsErr        error
	Shared          map[string]core.SharedHealth
	Snapshot        time.Time // zero for never
	Git             intake.Health
	TokenExpires    time.Time // zero when not configured
	CertificateEnds time.Time // zero without a certificate
	RegistryErr     error     // why the registry does not answer
	Baseline        hygiene.BaselineCheck
	BaselineErr     error
	Sweep           core.SweepReport
	SweepErr        error
}

func (o *Observer) facts(ctx context.Context) Facts {
	f := Facts{Now: time.Now(), Started: o.started, Shared: o.Shared(), Snapshot: o.Snapshot(), Git: o.Git()}
	f.Environments, f.EnvironmentsErr = o.Store.Environments(ctx, false)
	f.Environments = slices.DeleteFunc(f.Environments, func(e core.Environment) bool { return e.Name == core.MainEnvName })
	f.Hosts, f.HostsErr = o.Hosts(ctx)
	f.Baseline, f.BaselineErr = o.Baseline(ctx)
	f.Sweep, f.SweepErr = o.Sweep(ctx)
	if at, err := time.ParseInLocation(time.DateOnly, o.Config().Git.TokenExpires, time.Local); err == nil {
		f.TokenExpires = at
	}
	if o.CertificateEnds != nil {
		f.CertificateEnds = o.CertificateEnds()
	}
	return f
}

// probeRegistry asks for one image. Any answer will do, also that there is none.
func (o *Observer) probeRegistry(ctx context.Context) error {
	components := o.Central().Components
	for _, name := range slices.Sorted(maps.Keys(components)) {
		image := components[name].Image
		if image == "" {
			continue
		}
		tag := "latest"
		if newest, err := o.Store.NewestMain(ctx); err == nil && newest[name] != "" {
			tag = string(newest[name])
		}
		ctx, cancel := context.WithTimeout(ctx, probeTimeout)
		defer cancel()
		_, _, err := o.Registry.Resolve(ctx, image, tag)
		return err
	}
	return nil
}

// repositories updates when each repository was last known to answer.
func (o *Observer) repositories(git intake.Health, now time.Time) map[core.RepoName]time.Time {
	o.mu.Lock()
	defer o.mu.Unlock()
	for repo := range o.Central().Repositories() {
		if git.Failing[repo] != "" || git.LastPoll.IsZero() && len(git.Failing) == 0 {
			continue // failing, or not polled yet
		}
		o.readable[repo] = now
		if len(git.Failing) == 0 {
			o.readable[repo] = git.LastPoll
		}
	}
	return maps.Clone(o.readable)
}

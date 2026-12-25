// Package hygiene ends what nobody needs any more: it stops idle environments,
// destroys expired ones, removes orphans, prunes history and logs. It also
// proves every night that the newest main images run together, and has the hosts
// keep the images that new environments start from.
//
// Each duty is one method that does its work once. Run calls them on time.
package hygiene

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/reconciler"
	"bento/internal/reconciler/plan"
)

const (
	lifetimesEvery = time.Minute
	sweepEvery     = time.Hour
	dailyEvery     = 24 * time.Hour
	startDelay     = 5 * time.Minute  // before the first sweep and the first daily work, so that runners are back
	failedAgain    = 10 * time.Minute // before the daily work or the images are repeated after a failure
	imagesEvery    = time.Minute
)

// Operations is the part of control.Service used here.
type Operations interface {
	// End stops or destroys an environment if due still holds when that is written.
	End(ctx context.Context, id core.EnvID, goal core.Goal, due func(core.Environment) bool) error
	Refresh(ctx context.Context, actor core.Identity, env string, dryRun bool) (core.ChangeResult, error)
}

// Reconciler is the part of reconciler.Manager used here.
type Reconciler interface {
	Notify(id core.EnvID)
	Activity(id core.EnvID) reconciler.Activity
	JobRunning(id core.EnvID) bool
	RunJob(ctx context.Context, id core.EnvID, req core.RunJobRequest, by string) (core.JobRun, error)
	Planner() *plan.Planner
}

// Resolver is the part of resolver.Resolver used here.
type Resolver interface {
	NewestMain(ctx context.Context) (core.Baseline, error)
	Compose(ctx context.Context, e core.Environment, cause core.Cause) (core.Revision, error)
}

// Drivers opens servers. reconciler.Drivers implements it.
type Drivers interface {
	Shared(ctx context.Context, dep core.Dependency) (core.Driver, error)
	Dedicated(ctx context.Context, env core.EnvID, dep core.Dependency, r core.Runner) (core.Driver, error)
}

type Deps struct {
	Store      core.Store
	Pool       core.RunnerPool
	Control    Operations
	Reconciler Reconciler
	Resolver   Resolver
	Drivers    Drivers
	Blobs      core.BlobStore
	Notifier   core.Notifier
	Config     func() *config.Config
	Central    func() core.Catalog
	Rand       io.Reader
	Log        *slog.Logger
}

type Hygiene struct {
	Deps
	sweeping chan struct{} // capacity 1: held during a sweep
	checks   chan struct{} // capacity 1: held while the record of the check changes
	wake     chan struct{} // capacity 1: a baseline check was requested

	unsent map[core.EnvID]core.Notification // warnings that could not be delivered yet; only Lifetimes uses it

	keeping sync.Map // core.HostID -> kept: what the host was told last

	mu   sync.Mutex
	last time.Time
}

func New(d Deps) *Hygiene {
	return &Hygiene{
		Deps: d, sweeping: make(chan struct{}, 1), checks: make(chan struct{}, 1), wake: make(chan struct{}, 1),
		unsent: map[core.EnvID]core.Notification{},
	}
}

// Run does every duty on time until ctx ends.
func (h *Hygiene) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	wg.Go(func() {
		loop(ctx, 0, func() time.Duration {
			h.report("lifetimes", h.Lifetimes(ctx))
			h.mu.Lock()
			h.last = time.Now()
			h.mu.Unlock()
			return lifetimesEvery
		})
	})
	wg.Go(func() {
		loop(ctx, h.untilNext(ctx, h.lastSweep, sweepEvery), func() time.Duration {
			_, err := h.Sweep(ctx)
			h.report("sweep", err)
			return sweepEvery
		})
	})
	wg.Go(func() {
		loop(ctx, h.untilNext(ctx, h.lastDaily, dailyEvery), func() time.Duration {
			err := h.Daily(ctx)
			h.report("daily work", err)
			if err != nil {
				return failedAgain
			}
			return dailyEvery
		})
	})
	wg.Go(func() { h.watchBaseline(ctx) })
	wg.Go(func() {
		loop(ctx, 0, func() time.Duration {
			err := h.KeepImages(ctx)
			h.report("images of main", err)
			if err != nil {
				return failedAgain
			}
			return imagesEvery
		})
	})
	wg.Wait()
	return ctx.Err()
}

// LastPass is when the environments were last looked at, for the liveness check.
func (h *Hygiene) LastPass() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.last
}

func (h *Hygiene) report(what string, err error) {
	if err != nil && !errors.Is(err, context.Canceled) {
		h.Log.Error("hygiene: "+what, "error", err)
	}
}

// loop calls do after the first delay, and then after each delay that do returns.
func loop(ctx context.Context, first time.Duration, do func() time.Duration) {
	t := time.NewTimer(first)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		t.Reset(do())
	}
}

// untilNext keeps the rhythm over restarts.
func (h *Hygiene) untilNext(ctx context.Context, last func(context.Context) (time.Time, error), every time.Duration) time.Duration {
	at, err := last(ctx)
	if err != nil {
		return startDelay
	}
	return min(max(time.Until(at.Add(every)), startDelay), every)
}

// Recipients are the e-mail addresses of the people whose work is in an
// environment. For an agent that is the person behind it.
func Recipients(e core.Environment) []string {
	var out []string
	for _, id := range e.People() {
		if strings.Contains(id.ID, "@") {
			out = append(out, id.ID)
		}
	}
	return out
}

// Package hygiene ends what nobody needs any more: it stops idle environments,
// destroys expired ones, removes orphans, prunes history and logs. It also
// proves every night that the newest main images run together.
//
// Each duty is one method that does its work once. Run calls them on time.
package hygiene

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/reconciler"
)

const (
	lifetimesEvery = time.Minute
	sweepEvery     = time.Hour
	dailyEvery     = 24 * time.Hour
	startDelay     = 5 * time.Minute  // before the first sweep and the first daily work, so that runners are back
	failedAgain    = 10 * time.Minute // before the daily work is repeated after a failure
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
	Log        *slog.Logger // nil: the default logger
}

type Hygiene struct {
	Deps
	sweeping  chan struct{} // capacity 1: held during a sweep
	verifying chan struct{} // capacity 1: held during a baseline check
	checks    chan struct{} // capacity 1: held while the record of the check changes
	wake      chan struct{} // capacity 1: a baseline check was requested

	mu     sync.Mutex
	unsent map[core.EnvID]core.Notification // warnings that could not be delivered yet
	last   time.Time
}

func New(d Deps) *Hygiene {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	return &Hygiene{
		Deps: d, sweeping: make(chan struct{}, 1), verifying: make(chan struct{}, 1), checks: make(chan struct{}, 1), wake: make(chan struct{}, 1),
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

// ---- records ------------------------------------------------------------------

type keyValue interface {
	KV(ctx context.Context, key string) ([]byte, bool, error)
}

// load reads a JSON record. ok is false when there is none.
func load[T any](ctx context.Context, s keyValue, key string) (v T, ok bool, err error) {
	raw, ok, err := s.KV(ctx, key)
	if err != nil || !ok || len(raw) == 0 {
		return v, false, err
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, false, core.Wrap(core.ReasonInternal, err, "read the record %s", key)
	}
	return v, true, nil
}

func save(ctx context.Context, s core.Store, key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return core.Wrap(core.ReasonInternal, err, "write the record %s", key)
	}
	return s.SetKV(ctx, key, raw)
}

// Recipients are the e-mail addresses of an environment's owners. For an agent
// that is the person behind it.
func Recipients(e core.Environment) []string {
	var out []string
	seen := map[string]bool{}
	for _, o := range e.Owners {
		address := o.ID
		if o.Kind == core.IdentityAgent {
			address = o.Responsible
		}
		if strings.Contains(address, "@") && !seen[address] {
			seen[address] = true
			out = append(out, address)
		}
	}
	return out
}

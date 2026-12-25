package reconciler

import (
	"context"
	"errors"
	"sync"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler/plan"
)

// worker is the one goroutine that acts on an environment.
type worker struct {
	m    *Manager
	id   core.EnvID
	wake chan struct{} // capacity 1

	host core.HostID // where it is placed; guarded by Manager.mu

	mu          sync.Mutex
	activity    Activity
	jobs        map[string]context.CancelCauseFunc // on-demand runs, and holds for those that start
	holds       int                                // drawn so far; makes the keys of holds differ
	changing    bool                               // containers or data are being changed
	skipJobWait bool

	// The rest belongs to the goroutine.
	retryAt   time.Time
	outages   int // consecutive failures that are always retried
	imageWait struct {
		revision int
		since    time.Time
	}
	rested    int       // the newest revision when the environment was last seen stopped
	appliedAt time.Time // end of the last apply; older reports say nothing about it
}

func newWorker(m *Manager, id core.EnvID) *worker {
	return &worker{m: m, id: id, wake: make(chan struct{}, 1), jobs: map[string]context.CancelCauseFunc{}}
}

func (w *worker) poke() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *worker) run(ctx context.Context) {
	timer := time.NewTimer(checkEvery)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.wake:
		case <-timer.C:
		}
		next := w.pass(ctx)
		if next < 0 {
			if w.m.retire(w) {
				return
			}
			next = checkEvery
		}
		timer.Reset(next)
	}
}

const again, finished = time.Duration(0), time.Duration(-1)

// pass looks at the environment once. It returns when to look again, or
// finished when there is nothing left of it.
func (w *worker) pass(ctx context.Context) time.Duration {
	e, err := w.m.Store.Environment(ctx, w.id)
	if core.IsReason(err, core.ReasonNotFound) {
		return finished
	}
	if err != nil {
		w.m.Log.Error("read environment", "env", w.id, "error", err)
		return backoffMin
	}
	if unsettled(e) {
		found, err := w.findData(ctx, e)
		if err != nil {
			w.m.log(e).Error("look for the data", "error", err)
			return backoffMin
		}
		if !found {
			return backoffMin
		}
		if e, err = w.m.Store.Environment(ctx, w.id); err != nil {
			w.m.Log.Error("read environment", "env", w.id, "error", err)
			return backoffMin
		}
	}
	w.placedOn(e.Host)
	if e.State == core.StateStopped {
		w.rested = e.Revision
	}
	if adrift(e) {
		if _, known := w.m.whereabouts(e); !known {
			return backoffMin
		}
	}
	strays := w.removeStrays(ctx, e)
	if adrift(e) && (strays || w.m.outOfSight()) {
		if e, err = w.disown(ctx, e); err != nil {
			w.m.log(e).Error("replace the credentials of a copy that cannot be reached", "error", err)
			return backoffMin
		}
	}
	if e.State == core.StateDestroyed {
		w.m.nextDraining(e.ID)
		if strays {
			return checkEvery
		}
		return finished
	}
	var move leaving
	if e.Goal == core.GoalRunning && !exhausted(e) {
		if move, err = w.m.mustLeave(ctx, e); err != nil {
			w.m.log(e).Error("decide on the host", "error", err)
			return backoffMin
		}
	}
	if !w.due(e, move) {
		w.m.nextDraining(e.ID)
		return w.observe(ctx, e)
	}
	if left := time.Until(w.retryAt); left > 0 && current(e) {
		return min(left, checkEvery)
	}
	return w.work(ctx, e, move)
}

// unsettled reports whether the store was restored from a snapshot and has yet
// to find out on which host the data of the environment is.
func unsettled(e core.Environment) bool {
	return e.Goal != core.GoalDestroyed && e.Applied.StartedRev == 0 && !plan.ResetPending(e) && plan.StaleOnHost(e)
}

// adrift reports whether containers of the environment may run on a host that
// the store does not name: it was restored from before a move. They hold
// credentials that work, so nothing starts before they are found.
func adrift(e core.Environment) bool {
	return e.Goal == core.GoalRunning && e.Host != "" && e.Applied.StartedRev == 0 && plan.AnyStale(e)
}

// disown makes the credentials of every present copy useless. Provisioning,
// which has to run again for all of them, gives the servers the new ones.
func (w *worker) disown(ctx context.Context, e core.Environment) (core.Environment, error) {
	now, err := w.m.Store.UpdateEnvironment(ctx, e.ID, func(e *core.Environment) (*core.Revision, []core.Event, error) {
		if !adrift(*e) {
			return nil, nil, core.ErrNoChange
		}
		e.Applied.Provisioned = plan.Stale(e.Applied.Provisioned)
		return nil, nil, nil
	})
	if err != nil || !adrift(now) {
		return now, err
	}
	return now, w.m.credentials.Rotate(ctx, e.ID)
}

// findData moves the placement to the host that has the environment's project
// when the one in the store has none: a reset since the snapshot may have moved
// it. Otherwise the only copy of the data would be removed as a stray. It
// reports false while a host that could have it has not reported yet.
func (w *worker) findData(ctx context.Context, e core.Environment) (known bool, err error) {
	at, known := w.m.whereabouts(e)
	if !known || at == e.Host {
		return known, nil
	}
	_, err = w.m.Store.UpdateEnvironment(ctx, e.ID, func(e *core.Environment) (*core.Revision, []core.Event, error) {
		if !unsettled(*e) || e.Host == at {
			return nil, nil, core.ErrNoChange
		}
		e.Host = at
		return nil, []core.Event{{Type: "state", Actor: actor, State: e.State, Step: core.StepPlace, Message: "Its data was found on host " + string(at)}}, nil
	})
	return err == nil, err
}

// due reports whether there is work, as opposed to watching.
func (w *worker) due(e core.Environment, move leaving) bool {
	switch e.Goal {
	case core.GoalDestroyed:
		return true
	case core.GoalStopped:
		return e.State != core.StateStopped
	}
	if exhausted(e) {
		return false
	}
	return move.now || !plan.Settled(e, target(e))
}

// work holds one of the slots for one run.
func (w *worker) work(ctx context.Context, e core.Environment, move leaving) time.Duration {
	release, err := core.Hold(ctx, w.m.slots)
	if err != nil {
		return checkEvery
	}
	r := newRun(w, e, move)
	err = r.execute(ctx)
	release()
	w.setActivity(Activity{})
	if ctx.Err() != nil {
		return checkEvery
	}
	next, err := w.conclude(ctx, r, err)
	if err != nil {
		w.m.log(r.e).Error("store the outcome", "error", err)
		return backoffMin
	}
	return next
}

func (w *worker) conclude(ctx context.Context, r *run, err error) (time.Duration, error) {
	if err == nil {
		w.retryAt, w.outages, w.imageWait.since = time.Time{}, 0, time.Time{}
		return again, nil
	}
	if errors.Is(err, errSuperseded) {
		return again, nil
	}
	if wait, ok := errors.AsType[*waiting](err); ok {
		w.m.unqueue(w.id)
		w.m.nextDraining(w.id) // others can move while this one waits
		w.setActivity(Activity{Step: core.StepResolve, WaitingFor: wait.images, Message: wait.message})
		return wait.every, nil
	}
	f, ok := errors.AsType[*failure](err)
	if !ok {
		f = &failure{plan.Resolve, core.StepResolve, err}
	}
	if !core.ReasonOf(err).Queues() {
		w.m.unqueue(w.id)
	}
	if retries[f.problem().Reason] == retryAlways {
		w.m.nextDraining(w.id)
		return w.outage(ctx, r, f)
	}
	return w.fail(ctx, r, f)
}

// outage records what the environment waits for. It leaves the state alone.
func (w *worker) outage(ctx context.Context, r *run, f *failure) (time.Duration, error) {
	p := f.problem()
	w.setActivity(Activity{Step: f.step, Message: p.Message})
	next := checkEvery
	if !p.Reason.Queues() && p.Reason != core.ReasonRunnerUnavailable {
		w.outages++
		next = backoff(w.outages)
		w.retryAt = time.Now().Add(next)
	}
	fallback := r.goal == core.GoalRunning && r.e.Revision != r.rev.Number && r.rev.Number != 0
	err := r.transition(ctx, func(e *core.Environment) ([]core.Event, error) {
		queues := p.Reason.Queues() && e.QueuedAt == nil
		if queues {
			now := time.Now()
			e.QueuedAt = &now
		}
		p.Revision = e.Revision
		old := e.Problem
		// The reason why the newest revision does not run matters more than what holds up the last good one.
		if fallback || (current(*e) && old.Reason == p.Reason && old.Message == p.Message) {
			if queues {
				return nil, nil
			}
			return nil, core.ErrNoChange
		}
		e.Problem = &p
		return []core.Event{r.event(p)}, nil
	})
	if errors.Is(err, errSuperseded) {
		return again, nil
	}
	if err == nil && p.Reason.Queues() {
		err = w.m.makeRoom(ctx, r.e, r.demand())
	}
	return next, err
}

// fail counts the failure and decides whether the environment has failed.
func (w *worker) fail(ctx context.Context, r *run, f *failure) (time.Duration, error) {
	p := f.problem()
	w.m.log(r.e).Warn("step failed", "step", f.step, "reason", p.Reason, "error", f.err)
	next := checkEvery
	err := r.transition(ctx, func(e *core.Environment) ([]core.Event, error) {
		p.Revision, p.Attempts = e.Revision, 1
		if old := e.Problem; old != nil && old.Step == p.Step && old.Revision == p.Revision {
			p.Attempts = old.Attempts + 1
			if old.Reason == p.Reason {
				p.Since = old.Since
			}
		}
		if r.goal == core.GoalRunning && r.rev.Number != 0 && r.rev.Number != e.Revision {
			p.Attempts = maxAttempts // the last good revision does not run either
		}
		e.Problem = &p
		switch {
		case !exhausted(*e) && schemaReason(p.Reason) && r.goal == core.GoalRunning:
			next = again // the last good revision
			if plan.Settled(*e, e.Applied.Revision) {
				e.State, next = core.StateReady, checkEvery
			}
		case exhausted(*e):
			e.State, e.QueuedAt, e.MoveTo = core.StateFailed, nil, ""
		default:
			next = backoff(p.Attempts)
			w.retryAt = time.Now().Add(next)
		}
		ev := r.event(p)
		ev.State = e.State
		return []core.Event{ev}, nil
	})
	if errors.Is(err, errSuperseded) {
		return again, nil
	}
	w.m.nextDraining(w.id)
	return next, err
}

func (w *worker) setActivity(a Activity) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.activity = a
}

func (w *worker) placedOn(h core.HostID) {
	w.m.mu.Lock()
	defer w.m.mu.Unlock()
	w.host = h
}

// removeStrays deletes copies of the environment on hosts where it is not
// placed. It reports whether one is left.
func (w *worker) removeStrays(ctx context.Context, e core.Environment) (left bool) {
	for _, id := range w.m.strays(e) {
		r, err := w.m.runner(id)
		if err == nil {
			err = r.Remove(ctx, w.m.project(e))
		}
		if err != nil {
			w.m.log(e).Warn("remove a stray copy", "host", id, "error", err)
			left = true
			continue
		}
		w.m.removedStray(id, e.ID)
	}
	return left
}

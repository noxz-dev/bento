package reconciler

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler/plan"
	"bento/internal/render"
)

// run executes one plan. It keeps what the intent was when it began: as soon
// as the store says something else, the run ends and the next one starts over.
type run struct {
	w    *worker
	m    *Manager
	move bool
	// to is the only host that a move may lead to; "" for any. The move is then a
	// wish, and the environment stays where it is when it cannot be granted.
	to core.HostID

	goal     core.Goal
	revision int // newest when the run began
	reset    int

	e    core.Environment // as last read or written
	rev  core.Revision    // the one to run; not always the newest
	plan plan.Plan
	out  render.Output

	nudge   chan struct{} // capacity 1: something changed, look again
	changed chan struct{} // closed when the intent changed
	stopJob context.CancelCauseFunc
	jobCtx  context.Context
}

func newRun(w *worker, e core.Environment, l leaving) *run {
	return &run{
		w: w, m: w.m, move: l.now, to: l.to, goal: e.Goal, revision: e.Revision, reset: e.ResetWanted, e: e,
		nudge: make(chan struct{}, 1), changed: make(chan struct{}),
	}
}

// row is how one kind of work is done. The plan decides which rows run.
type row struct {
	state core.State // shown while it runs; "" leaves the state
	do    func(*run, context.Context, plan.Item) error
}

var rows = map[plan.Key]row{
	plan.Resolve:   {core.StateResolving, (*run).resolve},
	plan.Place:     {core.StateProvisioning, (*run).place},
	plan.Save:      {core.StateProvisioning, (*run).saveData},
	plan.Reset:     {core.StateProvisioning, (*run).resetData},
	plan.Provision: {core.StateProvisioning, (*run).provision},
	plan.Render:    {core.StateProvisioning, (*run).render},
	plan.Prepare:   {core.StateProvisioning, (*run).prepare},
	plan.Migrate:   {core.StateMigrating, (*run).migrate},
	plan.Bootstrap: {core.StateMigrating, (*run).jobs},
	plan.Start:     {core.StateStarting, (*run).start},
	plan.Seed:      {core.StateStarting, (*run).jobs},
	plan.Expose:    {core.StateStarting, (*run).expose},
	plan.Cleanup:   {core.StateStarting, (*run).cleanup},
	plan.Report:    {core.StateStarting, (*run).report},

	plan.Stop: {"", (*run).stop},

	plan.Unhook:  {core.StateDestroying, (*run).unhook},
	plan.Remove:  {core.StateDestroying, (*run).remove},
	plan.Drop:    {core.StateDestroying, (*run).drop},
	plan.Release: {core.StateDestroying, (*run).release},
}

func (r *run) execute(ctx context.Context) error {
	defer r.watch(ctx)()
	defer r.w.endChange()
	var err error
	if r.rev, err = r.m.Store.Revision(ctx, r.e.ID, target(r.e)); err != nil {
		return err
	}
	if err := r.stillAway(); err != nil {
		return err
	}
	if r.goal == core.GoalRunning {
		if err := r.enter(ctx, core.StateResolving, core.StepResolve); err != nil {
			return err
		}
	}
	if r.goal == core.GoalRunning && !r.move {
		if err := r.finishStageJobs(ctx); err != nil {
			return err
		}
	}
	if r.plan, err = r.m.planner.Plan(ctx, r.e, r.rev, r.move); err != nil {
		if o, ok := asObstacle(err); ok {
			return &failure{plan.Resolve, o.Step, o.Err}
		}
		return err
	}
	for _, item := range r.plan.Items {
		row := rows[item.Key]
		if row.state != "" {
			if err := r.enter(ctx, row.state, item.Step); err != nil {
				return err
			}
		}
		r.w.setActivity(Activity{Step: item.Step})
		began := time.Now()
		err := row.do(r, ctx, item)
		if r.m.Observe != nil && ctx.Err() == nil {
			r.m.Observe(StepResult{Env: r.e.ID, Key: item.Key, Step: item.Step, Duration: time.Since(began), Err: err})
		}
		if err != nil {
			return wrap(item, err)
		}
		if err := r.stillWanted(ctx); err != nil {
			return err
		}
	}
	return nil
}

// stillAway ends a repeated run at once while the host that stopped the last one
// does not answer. Otherwise every repetition would go through the states again
// and fill the history for as long as the host is away.
func (r *run) stillAway() error {
	p := r.e.Problem
	if r.goal != core.GoalRunning || r.move || r.e.Host == "" || !current(r.e) || p.Reason != core.ReasonRunnerUnavailable {
		return nil
	}
	if _, err := r.m.runner(r.e.Host); err != nil {
		return &failure{plan.Resolve, p.Step, err}
	}
	return nil
}

// ---- intent -----------------------------------------------------------------

func (r *run) same(e core.Environment) bool {
	return e.Goal == r.goal && e.Revision == r.revision && e.ResetWanted == r.reset
}

func (r *run) stillWanted(ctx context.Context) error {
	e, err := r.m.Store.Environment(ctx, r.e.ID)
	if err != nil {
		return err
	}
	if !r.same(e) {
		return errSuperseded
	}
	r.e = e
	return nil
}

// watch takes over the worker's wake-ups during the run. A new intent ends the
// waits; ending the environment also ends the job that runs.
func (r *run) watch(ctx context.Context) (stop func()) {
	r.jobCtx, r.stopJob = context.WithCancelCause(ctx)
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		announced := false
		for {
			select {
			case <-ctx.Done():
				return
			case <-r.w.wake:
			}
			e, err := r.m.Store.Environment(ctx, r.w.id)
			if err == nil && !r.same(e) && !announced {
				close(r.changed)
				announced = true
			}
			if err == nil && e.Goal == core.GoalDestroyed && r.goal != core.GoalDestroyed {
				r.stopJob(errSuperseded)
			}
			select {
			case r.nudge <- struct{}{}:
			default:
			}
		}
	})
	return func() {
		cancel()
		wg.Wait()
		r.stopJob(nil)
		// Whatever woke the run may not have been seen by its last step.
		if len(r.nudge) > 0 {
			r.w.poke()
		}
	}
}

// wait pauses a loop that checks something, until news arrive or d passes.
func (r *run) wait(ctx context.Context, d time.Duration) error {
	if err := rest(ctx, d, r.nudge, r.changed); err != nil {
		return err
	}
	select {
	case <-r.changed:
		return errSuperseded
	default:
		return nil
	}
}

// ---- writing ----------------------------------------------------------------

// record stores something that became true. It is written whatever the intent
// is now, because it is about containers and data.
func (r *run) record(ctx context.Context, fn func(e *core.Environment) []core.Event) error {
	e, err := r.m.Store.UpdateEnvironment(ctx, r.e.ID, func(e *core.Environment) (*core.Revision, []core.Event, error) {
		return nil, fn(e), nil
	})
	if err != nil {
		return err
	}
	r.e = e
	return nil
}

// transition changes what users see of the environment's progress, unless the
// intent changed meanwhile.
func (r *run) transition(ctx context.Context, fn func(e *core.Environment) ([]core.Event, error)) error {
	e, err := r.m.Store.UpdateEnvironment(ctx, r.e.ID, func(e *core.Environment) (*core.Revision, []core.Event, error) {
		if !r.same(*e) {
			return nil, nil, errSuperseded
		}
		events, err := fn(e)
		return nil, events, err
	})
	if err != nil {
		return err
	}
	r.e = e
	return nil
}

func (r *run) enter(ctx context.Context, s core.State, step core.Step) error {
	if r.e.State == s {
		return nil
	}
	return r.transition(ctx, func(e *core.Environment) ([]core.Event, error) {
		if e.State == s {
			return nil, core.ErrNoChange
		}
		e.State = s
		return []core.Event{{Type: "state", Actor: actor, State: s, Step: step, Revision: r.rev.Number, Message: "The environment is " + string(s)}}, nil
	})
}

func (r *run) event(p core.Problem) core.Event {
	return core.Event{Type: "state", Actor: actor, State: r.e.State, Step: p.Step, Reason: p.Reason, Revision: p.Revision, Message: p.Message}
}

func (r *run) demand() demand { return demand{reserve: r.plan.Reserve, limit: r.plan.Limit} }

// containers updates the record of what runs.
func (r *run) containers(ctx context.Context, change func(*plan.Containers)) error {
	var c plan.Containers
	key := plan.ContainersKey(r.e.ID)
	raw, ok, err := r.m.Store.KV(ctx, key)
	if err != nil {
		return err
	}
	if ok && len(raw) > 0 {
		if err := json.Unmarshal(raw, &c); err != nil {
			return core.Wrap(core.ReasonInternal, err, "read the container record")
		}
	}
	change(&c)
	if raw, err = json.Marshal(c); err != nil {
		return err
	}
	return r.m.Store.SetKV(ctx, key, raw)
}

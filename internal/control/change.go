package control

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler/plan"
)

// change is one intent for an environment that exists.
type change struct {
	actor core.Identity // who is checked and whose use it counts as
	cause core.Cause
	say   string // for the timeline
	// prepare looks at the environment and everything outside, and returns what
	// to do to it. It runs again when the environment changed meanwhile, so the
	// edit itself has to be pure. Without an edit nothing at all happens.
	prepare func(ctx context.Context, e core.Environment, rev core.Revision) (edit, error)
	// revision replaces composing from the layers. A rollback uses it.
	revision func(next core.Environment) core.Revision
	// guard may refuse the revision before anything is stored.
	guard func(ctx context.Context, next core.Environment, rev core.Revision) error
	// due is asked inside the transaction. When it says no, nothing is stored.
	due func(core.Environment) bool

	// recompose makes the revision again although the layers stay the same, because
	// the descriptions may differ: a refresh takes over an edited central catalog,
	// and a rollback returns to the old one.
	recompose bool

	again  bool // run the plan once more, also without a difference
	dryRun bool
	noPlan bool // nobody reads the plan
	// asks refuses the change when it deletes data, and says what does. The plan
	// then also tells what a stopped environment loses with its next start.
	asks      string
	confirmed bool
}

type edit func(e *core.Environment)

// attempts bounds how often a change starts over because another one came first.
const attempts = 8

var (
	errChanged = errors.New("the environment changed meanwhile")
	errBusy    = core.Errorf(core.ReasonConflict, "the environment changes too often; repeat the request")
)

// change carries out an intent. What it stores was composed and planned from
// exactly the layers that are in the store at the commit.
func (s *Service) change(ctx context.Context, id core.EnvID, c change) (core.ChangeResult, error) {
	for range attempts {
		e, err := s.Store.Environment(ctx, id)
		if err != nil {
			return core.ChangeResult{}, err
		}
		if !e.Alive() {
			return core.ChangeResult{}, core.Errorf(core.ReasonConflict, "environment %s is being destroyed", e.Name)
		}
		if err := need(e, c.actor); err != nil {
			return core.ChangeResult{}, err
		}
		p, err := s.propose(ctx, e, c)
		if err != nil {
			return core.ChangeResult{}, err
		}
		if c.dryRun || !p.changed {
			return p.result, nil
		}
		err = s.commit(ctx, e, p, c)
		if errors.Is(err, errChanged) {
			continue
		}
		if err != nil {
			return core.ChangeResult{}, err
		}
		s.Manager.Notify(id)
		return p.result, nil
	}
	return core.ChangeResult{}, errBusy
}

// proposal is a change worked out against one state of the environment.
type proposal struct {
	edit    edit
	rev     *core.Revision // nil: the newest one stays
	behind  []string       // set together with rev
	changed bool
	deploys bool // the reconciler has to run
	result  core.ChangeResult
}

func (s *Service) propose(ctx context.Context, e core.Environment, c change) (proposal, error) {
	newest, err := s.Store.Revision(ctx, e.ID, e.Revision)
	if err != nil {
		return proposal{}, err
	}
	var p proposal
	if p.edit, err = c.prepare(ctx, e, newest); err != nil {
		return p, err
	}
	if p.edit == nil {
		p.edit, c.recompose = func(*core.Environment) {}, false
	}
	next := clone(e)
	p.edit(&next)
	rev := newest
	if c.recompose || !same(layers(e), layers(next)) {
		var composed core.Revision
		if c.revision != nil {
			composed = c.revision(next)
		} else if composed, err = s.Resolver.Compose(ctx, next, c.cause); err != nil {
			return p, err
		}
		if !same(content(composed), content(newest)) {
			composed.Env, composed.Number, composed.Cause = e.ID, e.Revision+1, c.cause
			rev, p.rev = composed, &composed
		}
	}
	if c.guard != nil && p.rev != nil {
		if err := c.guard(ctx, next, rev); err != nil {
			return p, err
		}
	}
	p.deploys = next.Goal == core.GoalRunning && (c.again || p.rev != nil || e.Goal != next.Goal ||
		e.ResetWanted != next.ResetWanted || e.Saving != next.Saving || !maps.Equal(e.Redeploy, next.Redeploy))
	p.changed = p.deploys || p.rev != nil || !same(clone(e), next)
	if p.deploys {
		next.Problem, next.State = nil, core.StateRequested
	}
	next.Revision = rev.Number
	p.result = core.ChangeResult{Name: e.Name, ID: e.ID, Revision: rev.Number, Changed: p.changed, DryRun: c.dryRun, Others: others(e, c.actor), Plan: core.Plan{Actions: []core.PlanAction{}, Recreates: []string{}, MemoryBytes: e.Reserved}}
	if p.changed && !c.noPlan {
		if p.result.Plan, err = s.plan(ctx, next, rev); err != nil {
			return p, err
		}
		if c.asks != "" {
			if err := s.ask(ctx, next, rev, c, &p.result.Plan); err != nil {
				return p, err
			}
		}
	}
	if p.rev != nil {
		p.behind = s.behind(ctx, next, rev)
	}
	return p, nil
}

func (s *Service) ask(ctx context.Context, next core.Environment, rev core.Revision, c change, view *core.Plan) error {
	if next.Goal == core.GoalStopped {
		next.Goal, next.State = core.GoalRunning, core.StateRequested
		started, _ := s.Manager.Planner().Plan(ctx, next, rev, false) // usable up to an obstacle
		if err := ctx.Err(); err != nil {
			return err
		}
		if effect := started.View().DataEffect; effect != "" {
			view.Destructive, view.DataEffect = true, "With the next start: "+effect
		}
	}
	if view.DataEffect == "" || c.confirmed || c.dryRun {
		return nil
	}
	return core.Errorf(core.ReasonConfirmNeeded, "%s deletes data. %s%s", c.asks, strings.TrimSuffix(view.DataEffect, "."), hits(next, c.actor))
}

func (s *Service) commit(ctx context.Context, seen core.Environment, p proposal, c change) error {
	_, err := s.Store.UpdateEnvironment(ctx, seen.ID, func(e *core.Environment) (*core.Revision, []core.Event, error) {
		if !e.Alive() || !same(intent(seen), intent(*e)) {
			return nil, nil, errChanged
		}
		if c.due != nil && !c.due(*e) {
			return nil, nil, core.ErrNoChange
		}
		p.edit(e)
		if len(seen.Layers.Members) > 0 && len(e.Layers.Members) == 0 && e.OrphanedAt == nil {
			now := time.Now() // hygiene no longer sees that a pull request kept it alive
			e.OrphanedAt = &now
		}
		switch {
		case p.deploys:
			e.Problem, e.State, e.StoppedAt = nil, core.StateRequested, nil
		case seen.Goal != e.Goal: // stopped
			e.Problem, e.QueuedAt = nil, nil
		}
		if p.rev != nil {
			e.Behind = p.behind
		}
		if c.actor.Kind != core.IdentitySystem {
			e.LastUsed = time.Now()
		}
		ev := core.Event{Type: "action", Actor: c.cause.Actor, State: e.State, Message: c.say}
		if p.rev != nil {
			ev.Type = "revision"
		}
		return p.rev, []core.Event{ev}, nil
	})
	return err
}

// plan is what the reconciler would do now. A plan that cannot be carried out
// is an answer too: the obstacle is in Problems, and the environment shows the
// same reason after the change.
func (s *Service) plan(ctx context.Context, e core.Environment, rev core.Revision) (core.Plan, error) {
	moves := e.MoveTo != "" // it has its room there already
	p, err := s.Manager.Planner().Plan(ctx, e, rev, moves)
	if ctx.Err() != nil {
		return core.Plan{}, ctx.Err()
	}
	out := p.View()
	if err != nil {
		out.Problems = plan.Problems(err)
		return out, nil
	}
	if e.Goal == core.GoalRunning && len(p.Items) == 0 {
		out.MemoryBytes = e.Reserved
	}
	if p.Has(plan.Place) && !moves {
		reason, err := s.Manager.WouldQueue(ctx, e, p.Reserve, p.Limit)
		if err != nil {
			return out, err
		}
		if reason != "" {
			message := "there is no room now; the environment waits in the queue"
			if reason == core.ReasonNoHost {
				message = "no host takes environments now; the environment waits in the queue"
			}
			out.Problems = append(out.Problems, core.Problem{Step: core.StepPlace, Reason: reason, Message: message})
		}
	}
	return out, nil
}

// refreshSkipped in Environment.Behind says that the baseline could not move.
const refreshSkipped = "baseline"

// behind lists the overrides that lack commits of the baseline. It is a hint,
// so an unreachable Git host only keeps the old answer.
func (s *Service) behind(ctx context.Context, e core.Environment, rev core.Revision) []string {
	counts, err := s.Resolver.Behind(ctx, rev)
	if err != nil {
		s.Log.Warn("compare with the baseline", "env", e.Name, "error", err)
		return e.Behind
	}
	out := slices.Sorted(maps.Keys(counts))
	if slices.Contains(e.Behind, refreshSkipped) {
		out = append(out, refreshSkipped)
	}
	return out
}

// intent is everything that intents write and that a change is worked out from.
// The reconciler writes the rest.
func intent(e core.Environment) any {
	return []any{layers(e), e.Goal, e.Revision, e.ResetWanted, e.Data, e.Saving, e.ExpiresAt, e.Conflict, e.Applied.DataEpoch}
}

func layers(e core.Environment) core.Layers {
	l := e.Layers
	filled(&l.Members)
	filled(&l.Overrides)
	filled(&l.Dependencies)
	filled(&l.Baseline.Commits)
	return l
}

func filled[K comparable, V any](m *map[K]V) {
	if *m == nil {
		*m = map[K]V{}
	}
}

// content is the part of a revision that decides what runs.
func content(r core.Revision) any {
	return []any{r.Baseline.Commits, r.Components, r.Descriptors, r.Dependencies, r.Policy}
}

// same compares by value as the store would write it.
func same(a, b any) bool {
	x, errX := json.Marshal(a)
	y, errY := json.Marshal(b)
	return errX == nil && errY == nil && string(x) == string(y)
}

// clone makes a copy that can be edited without touching the original.
func clone(e core.Environment) core.Environment {
	out := e
	out.Layers = layers(e)
	out.Layers.Members = maps.Clone(out.Layers.Members)
	out.Layers.Overrides = maps.Clone(out.Layers.Overrides)
	out.Layers.Dependencies = maps.Clone(out.Layers.Dependencies)
	out.Layers.Baseline.Commits = maps.Clone(out.Layers.Baseline.Commits)
	out.Redeploy = maps.Clone(e.Redeploy)
	out.Behind = slices.Clone(e.Behind)
	return out
}

func bump(e *core.Environment, name string) {
	filled(&e.Redeploy)
	e.Redeploy[name]++
}

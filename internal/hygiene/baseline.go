package hygiene

import (
	"context"
	"errors"
	"fmt"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler"
)

const (
	baselineKey = "baseline-check"

	baselinePoll    = 5 * time.Second
	baselineTimeout = 2 * time.Hour // to become ready, and once more for the test job
	jobRetry        = time.Minute   // the run that made main ready may still hold it
)

// BaselineCheck is the state of the check of the newest main images.
type BaselineCheck struct {
	// Pending is why a check has to run, and Running why one runs; "" when none
	// does. A request during a check becomes the next one, because the check may
	// have missed the newest images. A restart starts a running check over.
	Pending pending `json:"pending,omitempty"`
	Running pending `json:"running,omitempty"`
	// The last finished check.
	FinishedAt time.Time `json:"finished_at,omitzero"`
	OK         bool      `json:"ok"`
	Message    string    `json:"message,omitempty"`
}

type pending string

const (
	pendingNight   pending = "night"   // refreshes the environments afterwards
	pendingRequest pending = "request" // an admin asked; nobody's environment changes
)

// LastBaselineCheck is the state of the check, for alerts and the dashboard.
func (h *Hygiene) LastBaselineCheck(ctx context.Context) (BaselineCheck, error) {
	c, _, err := load[BaselineCheck](ctx, h.Store, baselineKey)
	return c, err
}

// RequestBaselineCheck makes Run check the newest main images now. It returns
// at once.
func (h *Hygiene) RequestBaselineCheck(ctx context.Context) error {
	if err := h.pend(ctx, pendingRequest); err != nil {
		return err
	}
	select {
	case h.wake <- struct{}{}:
	default:
	}
	return nil
}

func (h *Hygiene) pend(ctx context.Context, why pending) error {
	return h.editCheck(ctx, func(c *BaselineCheck) { c.Pending = stronger(c.Pending, why) })
}

// stronger: a night check also does what a request asks for.
func stronger(a, b pending) pending {
	if a == pendingNight || b == "" {
		return a
	}
	return b
}

// editCheck changes the record. Requests and the running check both do.
func (h *Hygiene) editCheck(ctx context.Context, edit func(*BaselineCheck)) error {
	select {
	case h.checks <- struct{}{}:
		defer func() { <-h.checks }()
	case <-ctx.Done():
		return ctx.Err()
	}
	c, err := h.LastBaselineCheck(ctx)
	if err != nil {
		return err
	}
	before := c
	if edit(&c); c == before {
		return nil
	}
	return save(ctx, h.Store, baselineKey, c)
}

func (h *Hygiene) watchBaseline(ctx context.Context) {
	h.report("baseline check", h.runPending(ctx))
	for {
		night := time.NewTimer(time.Until(nextNight(h.Config().Baseline.At, time.Now())))
		select {
		case <-ctx.Done():
			night.Stop()
			return
		case <-h.wake:
			night.Stop()
			h.report("baseline check", h.runPending(ctx))
		case <-night.C:
			h.report("nightly work", h.Nightly(ctx))
		}
	}
}

// nextNight is the next time the clock shows at, in local time.
func nextNight(at string, now time.Time) time.Time {
	clock, err := time.Parse("15:04", at)
	if err != nil {
		clock = time.Date(0, 1, 1, 2, 0, 0, 0, time.UTC)
	}
	y, m, d := now.Date()
	for {
		if t := time.Date(y, m, d, clock.Hour(), clock.Minute(), 0, 0, now.Location()); t.After(now) {
			return t
		}
		d++
	}
}

// Nightly checks the newest main images and, when they pass, moves the running
// environments to them.
func (h *Hygiene) Nightly(ctx context.Context) error {
	if v := h.Config().Baseline.Verify; v != nil && !*v {
		return h.RefreshAll(ctx)
	}
	if err := h.pend(ctx, pendingNight); err != nil {
		return err
	}
	return h.runPending(ctx)
}

func (h *Hygiene) runPending(ctx context.Context) error {
	var why pending
	err := h.editCheck(ctx, func(c *BaselineCheck) {
		why = stronger(c.Pending, c.Running)
		c.Pending, c.Running = "", why
	})
	if err != nil || why == "" {
		return err
	}
	err = h.VerifyBaseline(ctx)
	if err == nil && why == pendingNight {
		err = h.RefreshAll(ctx)
	}
	if ctx.Err() != nil {
		return ctx.Err() // it stays running, so the next process starts it over
	}
	return errors.Join(err, h.editCheck(ctx, func(c *BaselineCheck) { c.Running = "" }))
}

// VerifyBaseline runs the newest main images together in bento's own
// environment. When they become ready, and the test job passes, they are the
// new verified baseline. Otherwise the previous one stays.
func (h *Hygiene) VerifyBaseline(ctx context.Context) error {
	select {
	case h.verifying <- struct{}{}:
		defer func() { <-h.verifying }()
	case <-ctx.Done():
		return ctx.Err()
	}
	id, err := h.verify(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if id != "" {
		err = errors.Join(err, h.stopMain(ctx, id))
	}
	why, message := "", "The newest main images run together and are the new baseline"
	if err != nil {
		why = err.Error()
		message = "The newest main images do not pass as a baseline: " + why
	}
	saved := h.editCheck(ctx, func(c *BaselineCheck) { c.FinishedAt, c.OK, c.Message = time.Now(), err == nil, why })
	return errors.Join(err, saved, h.Store.AppendEvent(ctx, core.Event{Type: "baseline", Actor: actor, Message: message}))
}

func (h *Hygiene) verify(ctx context.Context) (core.EnvID, error) {
	newest, err := h.Resolver.NewestMain(ctx)
	if err != nil {
		return "", err
	}
	if len(newest.Commits) == 0 {
		return "", core.Errorf(core.ReasonImageTimeout, "no component has an image of main yet")
	}
	e, err := h.moveMain(ctx, newest)
	if err != nil {
		return e.ID, err
	}
	h.Log.Info("checking the newest main images", "env", e.Name, "revision", e.Revision)
	if err := h.awaitMain(ctx, e); err != nil {
		return e.ID, err
	}
	if job := h.Config().Baseline.TestJob; job != "" {
		if err := h.testMain(ctx, e, job); err != nil {
			return e.ID, err
		}
	}
	return e.ID, h.Store.SaveVerifiedBaseline(ctx, newest)
}

// moveMain brings bento's own environment to a baseline and starts it. The
// reserved name keeps everybody else from changing it, so nothing is lost by
// writing the layers here.
func (h *Hygiene) moveMain(ctx context.Context, b core.Baseline) (core.Environment, error) {
	cause := core.Cause{Actor: actor, Intent: "check the newest main images"}
	e, err := h.Store.EnvironmentByName(ctx, core.MainEnvName)
	if core.IsReason(err, core.ReasonNotFound) || err == nil && e.Goal == core.GoalDestroyed {
		return h.createMain(ctx, b, cause)
	}
	if err != nil {
		return core.Environment{}, err
	}
	next := mainLayers(b)
	e.Layers = next
	rev, err := h.Resolver.Compose(ctx, e, cause)
	if err != nil {
		return e, err
	}
	e, err = h.Store.UpdateEnvironment(ctx, e.ID, func(e *core.Environment) (*core.Revision, []core.Event, error) {
		e.Layers, e.Goal, e.State, e.Problem, e.LastUsed = next, core.GoalRunning, core.StateRequested, nil, time.Now()
		return &rev, []core.Event{{Type: "revision", Actor: actor, State: e.State, Message: "Moved to the newest main images"}}, nil
	})
	if err != nil {
		return core.Environment{}, err
	}
	h.Reconciler.Notify(e.ID)
	return e, nil
}

func (h *Hygiene) createMain(ctx context.Context, b core.Baseline, cause core.Cause) (core.Environment, error) {
	id, err := core.NewEnvID(h.Rand)
	if err != nil {
		return core.Environment{}, core.Wrap(core.ReasonInternal, err, "create the baseline environment")
	}
	now := time.Now()
	e := core.Environment{
		ID: id, Name: core.MainEnvName, Owners: []core.Identity{core.SystemIdentity},
		Goal: core.GoalRunning, State: core.StateRequested, Layers: mainLayers(b), CreatedAt: now, LastUsed: now,
	}
	rev, err := h.Resolver.Compose(ctx, e, cause)
	if err != nil {
		return core.Environment{}, err
	}
	err = h.Store.CreateEnvironment(ctx, e, rev, core.Event{Type: "revision", Actor: actor, State: e.State, Message: "Created to check the newest main images"})
	if err != nil {
		return core.Environment{}, err
	}
	h.Reconciler.Notify(id)
	return h.Store.Environment(ctx, id)
}

// mainLayers: its data is worth nothing, so a changed migration resets it.
func mainLayers(b core.Baseline) core.Layers {
	return core.Layers{
		Members: map[string]core.Member{}, Overrides: map[string]core.Override{}, Dependencies: map[string]core.Mode{},
		Policy: core.Policy{OnSchemaConflict: "reset", SeedSet: "none"}, Baseline: b,
	}
}

func (h *Hygiene) awaitMain(ctx context.Context, wanted core.Environment) error {
	deadline := time.Now().Add(baselineTimeout)
	for {
		e, err := h.Store.Environment(ctx, wanted.ID)
		if err != nil {
			return err
		}
		switch p := e.Problem; {
		case e.Goal != core.GoalRunning || e.Revision != wanted.Revision:
			return core.Errorf(core.ReasonConflict, "the environment %s was changed during the check", e.Name)
		case e.State == core.StateReady && e.Applied.Revision == wanted.Revision:
			return nil
		case p != nil && e.State.Settled() && e.Applied.Revision != wanted.Revision, p != nil && e.State == core.StateFailed, p != nil && time.Now().After(deadline):
			return &core.Error{Reason: p.Reason, Component: p.Component, Message: p.Message}
		case time.Now().After(deadline):
			return core.Errorf(core.ReasonHealthTimeout, "the environment %s is still %s after %s", e.Name, e.State, baselineTimeout)
		}
		if err := sleep(ctx, baselinePoll); err != nil {
			return err
		}
	}
}

func (h *Hygiene) testMain(ctx context.Context, e core.Environment, component string) error {
	run, err := h.Reconciler.RunJob(ctx, e.ID, core.RunJobRequest{Component: component}, actor)
	for giveUp := time.Now().Add(jobRetry); core.IsReason(err, core.ReasonConflict) && time.Now().Before(giveUp); {
		if err := sleep(ctx, baselinePoll); err != nil {
			return err
		}
		run, err = h.Reconciler.RunJob(ctx, e.ID, core.RunJobRequest{Component: component}, actor)
	}
	if err != nil {
		return fmt.Errorf("start the test job: %w", err)
	}
	for deadline := time.Now().Add(baselineTimeout); run.State == reconciler.JobRunning; {
		if time.Now().After(deadline) {
			return core.Errorf(core.ReasonJobTimeout, "the test job %s still runs after %s", component, baselineTimeout)
		}
		if err := sleep(ctx, baselinePoll); err != nil {
			return err
		}
		if run, err = h.Store.JobRun(ctx, run.ID); err != nil {
			return err
		}
	}
	if run.State != reconciler.JobSucceeded {
		e := core.Errorf(core.ReasonJobExitNonzero, "the test job %s %s", component, run.State)
		e.Component = component
		return e
	}
	return nil
}

func (h *Hygiene) stopMain(ctx context.Context, id core.EnvID) error {
	_, err := h.Store.UpdateEnvironment(ctx, id, func(e *core.Environment) (*core.Revision, []core.Event, error) {
		if e.Goal != core.GoalRunning {
			return nil, nil, core.ErrNoChange
		}
		e.Goal, e.Asleep, e.Problem = core.GoalStopped, false, nil
		return nil, []core.Event{{Type: "action", Actor: actor, Message: "Stopped after the check of the baseline"}}, nil
	})
	h.Reconciler.Notify(id)
	return err
}

// RefreshAll moves the running environments to the verified baseline. It leaves
// alone those that run a job, and does not wake stopped ones.
func (h *Hygiene) RefreshAll(ctx context.Context) error {
	envs, err := h.Store.Environments(ctx, false)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range envs {
		if e.Name == core.MainEnvName || e.Goal != core.GoalRunning {
			continue
		}
		if h.Reconciler.JobRunning(e.ID) {
			h.Log.Info("the nightly refresh skips an environment that runs a job", "env", e.Name)
			continue
		}
		if _, err := h.Control.Refresh(ctx, core.SystemIdentity, string(e.ID), false); err != nil {
			errs = append(errs, fmt.Errorf("refresh %s: %w", e.Name, err))
		}
	}
	return errors.Join(errs...)
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

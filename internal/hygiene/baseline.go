package hygiene

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"bento/internal/core"
	"bento/internal/verdict"
)

const (
	baselineKey = "baseline-check"

	baselinePoll    = 5 * time.Second
	baselineTimeout = 2 * time.Hour // to become ready, and once more for the test job
	jobRetry        = time.Minute   // the run that made main ready may still hold it
	testTries       = 3             // runs of a job without an exit code before its results are given up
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
	c, _, err := core.LoadKV[BaselineCheck](ctx, h.Store, baselineKey)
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
	release, err := core.Hold(ctx, h.checks)
	if err != nil {
		return err
	}
	defer release()
	c, err := h.LastBaselineCheck(ctx)
	if err != nil {
		return err
	}
	before := c
	if edit(&c); c == before {
		return nil
	}
	return core.SaveKV(ctx, h.Store, baselineKey, c)
}

func (h *Hygiene) watchBaseline(ctx context.Context) {
	from := time.Now() // a night that comes during another check is done right after it
	h.report("baseline check", h.runPending(ctx))
	for {
		due := nextNight(h.Config().Baseline.At, from)
		night := time.NewTimer(time.Until(due))
		select {
		case <-ctx.Done():
			night.Stop()
			return
		case <-h.wake:
			night.Stop()
			if now := time.Now(); now.Before(due) {
				from = now
			}
			h.report("baseline check", h.runPending(ctx))
		case <-night.C:
			from = time.Now()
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
	if !*h.Config().Baseline.Verify {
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
	tests, err := h.testMain(ctx, e)
	if err != nil {
		return e.ID, err
	}
	return e.ID, h.Store.SaveVerifiedBaseline(ctx, newest, tests)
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
		ID: id, Name: core.MainEnvName, Creator: core.SystemIdentity,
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
		Policy: core.Policy{OnSchemaConflict: "reset", SeedSet: core.NoSeed}, Baseline: b,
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

// testMain runs the test job of the config, which alone can refuse the baseline,
// and every job that checks pull requests. It returns which of their cases pass
// here, for comparison.
func (h *Hygiene) testMain(ctx context.Context, e core.Environment) (core.MainTests, error) {
	decides := h.Config().Baseline.TestJob
	var first core.JobRun
	if decides != "" {
		var err error
		if first, err = h.runJob(ctx, e, decides); err != nil {
			return nil, err
		}
		if first.State != core.JobSucceeded {
			e := core.Errorf(core.ReasonJobExitNonzero, "the test job %s %s", decides, first.State)
			e.Component = decides
			return nil, e
		}
	}
	rev, err := h.Store.Revision(ctx, e.ID, e.Revision)
	if err != nil {
		return nil, err
	}
	out := core.MainTests{}
	for _, name := range slices.Sorted(maps.Keys(rev.Descriptors)) {
		if rev.Descriptors[name].Verify == nil {
			continue
		}
		var had []core.JobRun
		if name == decides {
			had = append(had, first)
		}
		results, err := h.resultsOf(ctx, e, name, had...)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			h.Log.Warn("a test job gave no results of main; its cases will count as new in every pull request", "job", name, "error", err)
			continue
		}
		out[name] = results
	}
	return out, nil
}

// resultsOf runs a job until it has results, and once more when a case failed.
func (h *Hygiene) resultsOf(ctx context.Context, e core.Environment, name string, runs ...core.JobRun) (core.MainJob, error) {
	var reports []verdict.Report
	for tries := 0; ; {
		for _, run := range runs {
			if run.ExitCode == nil && tries >= testTries {
				return core.MainJob{}, core.Errorf(core.ReasonApplyFailed, "%s could not run: %s", name, run.Problem)
			}
			if run.ExitCode == nil {
				continue
			}
			report, err := verdict.Fetch(ctx, h.Blobs, run)
			if err != nil {
				return core.MainJob{}, err
			}
			reports = append(reports, report)
		}
		if len(reports) > 1 || len(reports) == 1 && !verdict.Again(reports[0], nil) {
			results := verdict.Main(reports...)
			results.At = time.Now()
			return results, nil
		}
		run, err := h.runJob(ctx, e, name)
		if err != nil {
			return core.MainJob{}, err
		}
		if run.ExitCode == nil {
			tries++
		}
		runs = []core.JobRun{run}
	}
}

// runJob runs a job in bento's own environment to its end.
func (h *Hygiene) runJob(ctx context.Context, e core.Environment, component string) (core.JobRun, error) {
	run, err := h.Reconciler.RunJob(ctx, e.ID, core.RunJobRequest{Component: component}, actor)
	for giveUp := time.Now().Add(jobRetry); core.IsReason(err, core.ReasonConflict) && time.Now().Before(giveUp); {
		if err := sleep(ctx, baselinePoll); err != nil {
			return run, err
		}
		run, err = h.Reconciler.RunJob(ctx, e.ID, core.RunJobRequest{Component: component}, actor)
	}
	if err != nil {
		return run, fmt.Errorf("start the test job: %w", err)
	}
	for deadline := time.Now().Add(baselineTimeout); run.State == core.JobRunning; {
		if time.Now().After(deadline) {
			return run, core.Errorf(core.ReasonJobTimeout, "the test job %s still runs after %s", component, baselineTimeout)
		}
		if err := sleep(ctx, baselinePoll); err != nil {
			return run, err
		}
		if run, err = h.Store.JobRun(ctx, run.ID); err != nil {
			return run, err
		}
	}
	return run, nil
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

// kept is what a host was told to keep, and when its runner had started then.
type kept struct {
	since  int64
	images string
}

// KeepImages tells every host to keep the images that a new environment starts
// from, so that it downloads only what its branches change. A host hears about
// them once, and again when they changed or its runner started again.
func (h *Hygiene) KeepImages(ctx context.Context) error {
	hosts, err := h.Store.Hosts(ctx)
	if err != nil {
		return err
	}
	hosts = slices.DeleteFunc(hosts, func(host core.Host) bool {
		_, connected := h.Pool.Runner(host.ID)
		return !connected || host.Draining || float64(host.DiskFree) < core.MinDiskFree*float64(host.DiskTotal)
	})
	if len(hosts) == 0 {
		return nil
	}
	images, err := h.newImages(ctx)
	if err != nil {
		return err
	}
	var g errgroup.Group
	for _, host := range hosts {
		now := kept{host.StartedAt.UnixNano(), strings.Join(images, " ")}
		if told, _ := h.keeping.Load(host.ID); told == now {
			continue
		}
		g.Go(func() error {
			r, _ := h.Pool.Runner(host.ID)
			err := r.Fetch(ctx, core.FetchRequest{Images: images, Keep: true})
			if err != nil && !core.Unsupported(err) {
				return fmt.Errorf("host %s: %w", host.ID, err)
			}
			h.keeping.Store(host.ID, now)
			return nil
		})
	}
	return g.Wait()
}

// newImages are the images of an environment that is created now. It starts from
// the verified baseline, or from the newest main while there is none.
func (h *Hygiene) newImages(ctx context.Context) ([]string, error) {
	b, _, err := h.Store.VerifiedBaseline(ctx)
	if err == nil && len(b.Commits) == 0 {
		b, err = h.Resolver.NewestMain(ctx)
	}
	if err != nil {
		return nil, err
	}
	e := core.Environment{Name: core.MainEnvName, Goal: core.GoalRunning, Layers: mainLayers(b), Revision: 1}
	rev, err := h.Resolver.Compose(ctx, e, core.Cause{Actor: actor})
	if err != nil {
		return nil, err
	}
	rev.Number = e.Revision
	p, err := h.Reconciler.Planner().Plan(ctx, e, rev, false)
	return p.Images(), err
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

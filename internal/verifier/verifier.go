// Package verifier runs the test jobs of every environment after each
// deployment, compares them with main and keeps one verdict for the newest
// revision.
//
// What it does next follows from the store alone: the revision, the runs that
// belong to its verdict, and the verdict so far. So a restart goes on where the
// process before ended, and at worst repeats a run.
package verifier

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler/plan"
	"bento/internal/verdict"
)

const (
	every    = 5 * time.Second
	perHost  = 2   // environments that are tested at once on one host
	runsRead = 200 // the newest runs of an environment, looked through for those of the verdict
)

// retries is how long a job waits after a run that had no result. After the last
// one it is given up.
var retries = []time.Duration{time.Minute, 5 * time.Minute}

const actor = "bento"

// Reconciler is the part of reconciler.Manager used here.
type Reconciler interface {
	RunTest(ctx context.Context, id core.EnvID, revision, attempt int, component string) (core.JobRun, error)
	CancelTest(id core.EnvID, run string)
}

type Deps struct {
	Store      core.Store
	Blobs      core.BlobStore
	Reconciler Reconciler
	Log        *slog.Logger
}

type Verifier struct {
	Deps
	working chan struct{} // capacity 1: a pass and a request to test again exclude each other
	wake    chan struct{} // capacity 1

	revisions map[core.EnvID]core.Revision // the newest of each environment; only a pass uses it
	lastPass  atomic.Int64                 // Unix nanoseconds, 0 before the first
}

func New(d Deps) *Verifier {
	return &Verifier{Deps: d, working: make(chan struct{}, 1), wake: make(chan struct{}, 1), revisions: map[core.EnvID]core.Revision{}}
}

// Run works until ctx ends.
func (v *Verifier) Run(ctx context.Context) error {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		if err := v.Pass(ctx); err != nil && ctx.Err() == nil {
			v.Log.Error("check the tests of the environments", "error", err)
		}
		v.lastPass.Store(time.Now().UnixNano())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		case <-v.wake:
		}
	}
}

// LastPass is when the environments were last looked at, for the liveness check.
func (v *Verifier) LastPass() time.Time {
	if at := v.lastPass.Load(); at != 0 {
		return time.Unix(0, at)
	}
	return time.Time{}
}

// check is the work on one environment in one pass.
type check struct {
	env  core.Environment
	rev  core.Revision
	rec  core.Verdict
	open bool   // a run of any verdict is not over yet
	next string // the job that has to run now
}

// Pass looks at every environment once.
func (v *Verifier) Pass(ctx context.Context) error {
	release, err := core.Hold(ctx, v.working)
	if err != nil {
		return err
	}
	defer release()
	envs, err := v.Store.Environments(ctx, false)
	if err != nil {
		return err
	}
	var errs []error
	var checks []*check
	busy := map[core.HostID]int{}
	living := map[core.EnvID]bool{}
	for _, e := range envs {
		living[e.ID] = true
		c, err := v.look(ctx, e)
		if err != nil {
			errs = append(errs, fmt.Errorf("the tests of %s: %w", e.Name, err))
		}
		if c == nil {
			continue
		}
		if c.open {
			busy[e.Host]++
		}
		if c.next != "" {
			checks = append(checks, c)
		}
	}
	for id := range v.revisions {
		if !living[id] {
			delete(v.revisions, id)
		}
	}
	// Those that have begun come first, then the revision that waits longest.
	slices.SortStableFunc(checks, func(a, b *check) int {
		return cmp.Or(cmp.Compare(begun(b), begun(a)), a.rev.CreatedAt.Compare(b.rev.CreatedAt))
	})
	for _, c := range checks {
		if busy[c.env.Host] >= perHost {
			continue
		}
		started, err := v.start(ctx, c)
		if err != nil {
			errs = append(errs, fmt.Errorf("start %s in %s: %w", c.next, c.env.Name, err))
		}
		if started {
			busy[c.env.Host]++
		}
	}
	return errors.Join(append(errs, ctx.Err())...)
}

func begun(c *check) int {
	if c.rec.StartedAt != nil {
		return 1
	}
	return 0
}

func key(id core.EnvID) string { return core.KVVerdict + string(id) }

// Stored is the last verdict on an environment, whatever its revision, or nil.
func (v *Verifier) Stored(ctx context.Context, id core.EnvID) (*core.Verdict, error) {
	rec, ok, err := core.LoadKV[core.Verdict](ctx, v.Store, key(id))
	if err != nil || !ok {
		return nil, err
	}
	return &rec, nil
}

// look brings the verdict on an environment up to date with its runs and finds
// out what has to run next. It returns nil when there is nothing to test.
func (v *Verifier) look(ctx context.Context, e core.Environment) (*check, error) {
	if e.Name == core.MainEnvName || !e.Alive() {
		return nil, nil
	}
	rec, err := v.Stored(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	if rec != nil && rec.Revision == e.Revision && rec.Final() {
		return nil, nil
	}
	rev, err := v.revision(ctx, e)
	if err != nil || len(verdict.Jobs(rev)) == 0 {
		return nil, err
	}
	c := &check{env: e, rev: rev, rec: verdict.Begin(rev, 1)}
	if rec != nil && rec.Revision == e.Revision {
		c.rec = *rec
	}
	runs, err := v.Store.JobRuns(ctx, e.ID, runsRead)
	if err != nil {
		return c, err
	}
	var mine []core.JobRun // oldest first
	for _, j := range slices.Backward(runs) {
		if !j.Automatic {
			continue
		}
		ours := j.Revision == c.rec.Revision && j.Attempt == c.rec.Attempt
		if j.State == core.JobRunning {
			c.open = true
			if !ours {
				v.Reconciler.CancelTest(e.ID, j.ID)
			}
		}
		if ours {
			mine = append(mine, j)
		}
	}
	before, err := json.Marshal(c.rec)
	if err != nil {
		return c, err
	}
	err = v.judge(ctx, c, mine)
	if err == nil {
		err = v.saveIfNew(ctx, c, before)
	}
	if err != nil || c.open || !settled(e) {
		c.next = "" // later
	}
	return c, err
}

func (v *Verifier) revision(ctx context.Context, e core.Environment) (core.Revision, error) {
	if rev, ok := v.revisions[e.ID]; ok && rev.Number == e.Revision {
		return rev, nil
	}
	rev, err := v.Store.Revision(ctx, e.ID, e.Revision)
	if err == nil {
		v.revisions[e.ID] = rev
	}
	return rev, err
}

// settled: the newest revision runs, and nothing is about to change it.
func settled(e core.Environment) bool {
	return e.Goal == core.GoalRunning && e.State == core.StateReady && e.Applied.Revision == e.Revision && e.Applied.StartedRev == e.Revision &&
		len(e.Redeploy) == 0 && !plan.ResetPending(e)
}

// judge goes through the jobs one after another, up to the first that is not over.
func (v *Verifier) judge(ctx context.Context, c *check, runs []core.JobRun) error {
	for i := range c.rec.Jobs {
		j := &c.rec.Jobs[i]
		if j.State != core.TestsWaiting && j.State != core.TestsRunning {
			continue
		}
		over, err := v.judgeJob(ctx, c, j, slices.DeleteFunc(slices.Clone(runs), func(r core.JobRun) bool { return r.Component != j.Job }))
		if err != nil {
			return err
		}
		if !over {
			if j.State == core.TestsRunning {
				c.rec.State, c.rec.Summary = core.TestsRunning, "Running "+j.Job
				if len(j.Runs) > 0 {
					c.rec.Summary += " a second time, because a test failed"
				}
			} else if c.rec.State == core.TestsRunning {
				c.rec.Summary = j.Job + " waits for its turn"
				if j.Reason != "" {
					c.rec.Summary = j.Job + " waits: " + j.Reason
				}
			}
			return nil
		}
	}
	if c.rec.StartedAt == nil && !settled(c.env) {
		return nil // no job has to run, but the revision is not there yet
	}
	now := time.Now()
	c.rec.FinishedAt = &now
	verdict.Conclude(&c.rec)
	return nil
}

// judgeJob looks at the runs of one job, oldest first. over is false while the job
// runs or has to run; then c.next names it when that is now.
func (v *Verifier) judgeJob(ctx context.Context, c *check, j *core.TestJob, runs []core.JobRun) (over bool, err error) {
	var done, failed []core.JobRun // failed are those that could not run
	running := false
	for _, r := range runs {
		switch {
		case r.State == core.JobRunning:
			running = true
		case verdict.Counts(r):
			done = append(done, r)
		case r.State == core.JobCancelled: // no result
		default:
			failed = append(failed, r)
		}
	}
	givenUp := len(failed) > len(retries)
	// A single run whose ID is in the verdict was looked at, and is not enough.
	if len(done) > 1 || len(done) == 1 && (givenUp || !slices.Contains(j.Runs, done[0].ID)) {
		enough, judged, err := v.compare(ctx, j.Job, done[:min(len(done), verdict.MaxRuns)])
		if err != nil {
			return false, err
		}
		if enough || givenUp {
			*j = judged
		}
		if enough {
			return true, nil
		}
		j.Runs = judged.Runs
	}
	j.State, j.Reason = core.TestsWaiting, ""
	switch n := len(failed); {
	case running:
		j.State = core.TestsRunning
	case givenUp:
		j.State, j.Reason = core.TestsCouldNotRun, failed[n-1].Problem
		return true, nil
	case n > 0 && time.Since(ended(failed[n-1])) < retries[n-1]:
		j.Reason = failed[n-1].Problem
	default:
		c.next = j.Job
	}
	return false, nil
}

// compare judges the runs next to main. They are enough when another one could
// not change what they say.
func (v *Verifier) compare(ctx context.Context, job string, runs []core.JobRun) (enough bool, j core.TestJob, err error) {
	var reports []verdict.Report
	for _, r := range runs {
		report, err := verdict.Fetch(ctx, v.Blobs, r)
		if err != nil {
			return false, j, err
		}
		reports = append(reports, report)
	}
	main, err := v.onMain(ctx, job)
	if err != nil {
		return false, j, err
	}
	return len(reports) > 1 || !verdict.Again(reports[0], main), verdict.Judge(job, main, reports...), nil
}

func ended(r core.JobRun) time.Time {
	if r.FinishedAt != nil {
		return *r.FinishedAt
	}
	return r.StartedAt
}

func (v *Verifier) onMain(ctx context.Context, job string) (*core.MainJob, error) {
	tests, err := v.Store.MainTests(ctx)
	if err != nil {
		return nil, err
	}
	if main, ok := tests[job]; ok {
		return &main, nil
	}
	return nil, nil
}

func (v *Verifier) start(ctx context.Context, c *check) (bool, error) {
	run, err := v.Reconciler.RunTest(ctx, c.env.ID, c.rec.Revision, c.rec.Attempt, c.next)
	if core.IsReason(err, core.ReasonConflict) {
		return false, nil // it changes just now, or somebody runs a job
	}
	if err != nil || run.State != core.JobRunning {
		return false, err
	}
	v.Log.Info("testing a revision", "env", c.env.Name, "revision", c.rec.Revision, "job", c.next, "run", run.ID)
	if c.rec.StartedAt == nil {
		now := time.Now()
		c.rec.StartedAt = &now
	}
	c.rec.State, c.rec.Summary = core.TestsRunning, "Running "+c.next
	return true, v.save(ctx, c)
}

func (v *Verifier) saveIfNew(ctx context.Context, c *check, before []byte) error {
	now, err := json.Marshal(c.rec)
	if err != nil || bytes.Equal(now, before) {
		return err
	}
	return v.save(ctx, c)
}

// save stores the verdict, and tells everybody when it is final.
func (v *Verifier) save(ctx context.Context, c *check) error {
	if err := core.SaveKV(ctx, v.Store, key(c.env.ID), c.rec); err != nil || !c.rec.Final() {
		return err
	}
	return v.Store.AppendEvent(ctx, core.Event{
		Env: c.env.ID, EnvName: c.env.Name, Type: "tests", Actor: actor, Revision: c.rec.Revision, Message: "Tests: " + c.rec.Summary,
	})
}

// Retest forgets the verdict on the newest revision and tests it again.
func (v *Verifier) Retest(ctx context.Context, id core.EnvID, by string) (core.Verdict, error) {
	release, err := core.Hold(ctx, v.working)
	if err != nil {
		return core.Verdict{}, err
	}
	defer release()
	e, err := v.Store.Environment(ctx, id)
	if err != nil {
		return core.Verdict{}, err
	}
	if e.Goal != core.GoalRunning {
		return core.Verdict{}, core.Errorf(core.ReasonConflict, "the environment does not run; start it first")
	}
	rev, err := v.Store.Revision(ctx, e.ID, e.Revision)
	if err != nil {
		return core.Verdict{}, err
	}
	if e.Name == core.MainEnvName || len(verdict.Jobs(rev)) == 0 {
		return core.Verdict{}, core.Errorf(core.ReasonNotFound, "no job tests this environment by itself; one with verify in its descriptor does")
	}
	attempt := 1
	rec, err := v.Stored(ctx, id)
	if err != nil {
		return core.Verdict{}, err
	}
	if rec != nil && rec.Revision == e.Revision {
		attempt = rec.Attempt + 1
	}
	now := verdict.Begin(rev, attempt)
	if err := core.SaveKV(ctx, v.Store, key(id), now); err != nil {
		return core.Verdict{}, err
	}
	err = v.Store.AppendEvent(ctx, core.Event{Env: id, EnvName: e.Name, Type: "tests", Actor: by, Revision: e.Revision, Message: "The tests run again"})
	select {
	case v.wake <- struct{}{}: // the next pass cancels a run of the attempt before
	default:
	}
	return *verdict.View(e, rev, &now), err
}

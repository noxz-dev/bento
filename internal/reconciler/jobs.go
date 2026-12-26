package reconciler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"time"

	"bento/internal/core"
	"bento/internal/logs"
	"bento/internal/reconciler/plan"
	"bento/internal/render"
)

const (
	// jobGrace is what a job gets on top of its timeout to pull its image and to
	// survive a connection that comes back.
	jobGrace = 10 * time.Minute
	runsKept = 100 // looked through to find unfinished runs
	// cancelTimeout is for one try to end a run on its host.
	cancelTimeout = time.Minute
)

// render produces the project with its values. The project carries the newest
// revision number even when it runs an older one, because the runner takes a
// lower number than it has seen for a message that arrived late.
func (m *Manager) render(ctx context.Context, e core.Environment, rev core.Revision, digests map[string]core.Digest) (render.Output, error) {
	out, err := m.planner.Rendered(ctx, e, rev, digests)
	out.Project.Revision = max(rev.Number, e.Revision)
	return out, err
}

// raise lifts the project's revision number to the one its host has seen. After
// a restore from a snapshot the store counts from an older number, and the
// runner would refuse everything until the count has caught up.
func (m *Manager) raise(ctx context.Context, runner core.Runner, e core.Environment, project *core.Project) error {
	m.mu.Lock()
	h := m.hosts[e.Host]
	reported := h != nil && !h.reported.IsZero()
	var seen core.ProjectState
	if reported {
		seen = h.projects[e.ID]
	}
	m.mu.Unlock()
	if !reported {
		projects, err := runner.Projects(ctx)
		if err != nil {
			return err
		}
		if i := slices.IndexFunc(projects, func(p core.ProjectState) bool { return p.Env == e.ID }); i >= 0 {
			seen = projects[i]
		}
	}
	project.Revision = max(project.Revision, seen.Revision)
	return nil
}

func (m *Manager) openRuns(ctx context.Context, id core.EnvID) ([]core.JobRun, error) {
	runs, err := m.Store.JobRuns(ctx, id, runsKept)
	return slices.DeleteFunc(runs, func(j core.JobRun) bool { return j.State != core.JobRunning }), err
}

// closeRuns ends the records of runs whose containers are gone.
func (m *Manager) closeRuns(ctx context.Context, id core.EnvID, why string) error {
	runs, err := m.openRuns(ctx, id)
	if err != nil {
		return err
	}
	for _, j := range runs {
		state := core.JobFailed
		if j.Automatic {
			state = core.JobCancelled
		}
		j.Problem = why
		if err := m.closeRun(ctx, j, state, j.Component+" did not finish: "+why); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) closeRun(ctx context.Context, j core.JobRun, state, message string) error {
	now := time.Now()
	j.State, j.FinishedAt = state, &now
	if err := m.Store.SaveJobRun(ctx, j); err != nil {
		return err
	}
	e, err := m.Store.Environment(ctx, j.Env)
	if err != nil {
		return err
	}
	return m.Store.AppendEvent(ctx, core.Event{Env: j.Env, EnvName: e.Name, Type: "job", Actor: j.Actor, Revision: j.Revision, Message: message})
}

// openRun stores a run before it starts, so that a restart finds it and
// attaches to it instead of starting a second one. attempt is 0 unless the run is
// an automatic one.
func (m *Manager) openRun(ctx context.Context, e core.Environment, rev core.Revision, component string, digest core.Digest, by string, attempt int) (core.JobRun, error) {
	id, err := m.newID()
	if err != nil {
		return core.JobRun{}, err
	}
	j := core.JobRun{
		ID: id, Env: e.ID, Component: component, Stage: rev.Descriptors[component].Stage, Revision: rev.Number,
		Commit: rev.Components[component].Commit, Digest: digest, Actor: by, State: core.JobRunning, StartedAt: time.Now(),
		Automatic: attempt > 0, Attempt: attempt,
	}
	if err := m.Store.SaveJobRun(ctx, j); err != nil {
		return j, err
	}
	return j, m.Store.AppendEvent(ctx, core.Event{Env: e.ID, EnvName: e.Name, Type: "job", Actor: by, Revision: rev.Number, Message: "Started " + component})
}

// attach runs a job or picks up the run of the same ID, and stores the result.
// A missing connection leaves the run open, for the next attempt.
func (m *Manager) attach(ctx context.Context, e core.Environment, out render.Output, timeout core.Duration, j core.JobRun) error {
	runner, err := m.runner(e.Host)
	if err != nil {
		return err
	}
	var res core.JobResult
	if err = m.raise(ctx, runner, e, &out.Project); err == nil {
		res, err = runner.RunJob(ctx, core.JobRequest{RunID: j.ID, Project: out.Project, Component: j.Component, Values: out.Values, Timeout: timeout})
	}
	if err != nil {
		if ctx.Err() != nil || core.IsReason(err, core.ReasonRunnerUnavailable) {
			return err
		}
		j.Problem = plan.Message(err)
		return errors.Join(err, m.closeRun(ctx, j, core.JobFailed, j.Component+" could not run"))
	}
	if ctx.Err() != nil {
		return ctx.Err() // whoever ended the run closes it
	}
	if res.Cancelled {
		return m.closeRun(ctx, j, core.JobCancelled, j.Component+" was cancelled")
	}
	j.ExitCode, j.StartedAt, j.LogRef = &res.ExitCode, res.StartedAt, res.Instance
	if len(res.Report) > 0 {
		j.ReportRef = logs.ReportKey(e.Name, e.ID, j.ID, path.Base(path.Clean("/"+res.ReportName)))
		if err := m.Blobs.Put(ctx, j.ReportRef, bytes.NewReader(res.Report), int64(len(res.Report))); err != nil {
			m.log(e).Error("keep the job report", "job", j.ID, "error", err)
			j.ReportRef = ""
		}
	}
	failed := func(reason core.Reason, state, message string) error {
		if err := m.closeRun(ctx, j, state, message); err != nil {
			return err
		}
		err := core.Errorf(reason, "%s", message)
		err.Component = j.Component
		return err
	}
	switch {
	case res.TimedOut:
		return failed(core.ReasonJobTimeout, core.JobTimeout, fmt.Sprintf("%s did not finish within %s", j.Component, timeout.D()))
	case res.ExitCode != 0:
		return failed(core.ReasonJobExitNonzero, core.JobFailed, fmt.Sprintf("%s exited with code %d", j.Component, res.ExitCode))
	}
	return m.closeRun(ctx, j, core.JobSucceeded, j.Component+" succeeded")
}

func (r *run) jobs(ctx context.Context, item plan.Item) error {
	for _, name := range item.Components() {
		if err := r.stageJob(ctx, name, nil); err != nil {
			return err
		}
	}
	return nil
}

func (r *run) migrate(ctx context.Context, item plan.Item) error {
	jobs := item.Components()
	for i, name := range jobs {
		// Only all migrators together bring the databases to the revision's schema.
		if err := r.stageJob(ctx, name, r.migrated(name, i == len(jobs)-1, r.plan.Migrations)); err != nil {
			return err
		}
	}
	return nil
}

func (r *run) stageJob(ctx context.Context, name string, also func(*core.Environment)) error {
	digest := r.plan.Digests[name]
	j, err := r.m.openRun(ctx, r.e, r.rev, name, digest, actor, 0)
	if err != nil {
		return err
	}
	if err := r.m.attach(r.jobCtx, r.e, r.out, r.rev.Descriptors[name].Timeout, j); err != nil {
		return r.interrupted(err)
	}
	return r.succeeded(ctx, name, digest, also)
}

// interrupted tells a job that was cut short on purpose from one that failed.
func (r *run) interrupted(err error) error {
	if errors.Is(context.Cause(r.jobCtx), errSuperseded) {
		return errSuperseded
	}
	return err
}

// succeeded notes a job and what follows from it in one write.
func (r *run) succeeded(ctx context.Context, name string, digest core.Digest, also func(*core.Environment)) error {
	asked := r.e.Redeploy[name]
	return r.record(ctx, func(e *core.Environment) []core.Event {
		if e.Applied.JobDigests == nil {
			e.Applied.JobDigests = map[string]core.Digest{}
		}
		e.Applied.JobDigests[name] = digest
		if asked > 0 && e.Redeploy[name] == asked {
			delete(e.Redeploy, name)
		}
		if also != nil {
			also(e)
		}
		return nil
	})
}

// migrated notes the new schema and asks for a restart of the services that use it.
func (r *run) migrated(job string, last bool, migrations []core.FileHash) func(*core.Environment) {
	return func(e *core.Environment) {
		if last {
			e.Applied.Migrations, e.Applied.MigratorPin = migrations, r.rev.Components[job].Commit
		}
		if e.Applied.StartedRev != 0 {
			for _, name := range plan.Dependents(r.rev, []string{job}) {
				bump(e, name)
			}
		}
	}
}

// finishStageJobs waits for jobs that a former process started. Two migrators
// must never work on one database, so nothing else begins before.
func (r *run) finishStageJobs(ctx context.Context) error {
	open, err := r.m.openRuns(ctx, r.e.ID)
	if err != nil {
		return err
	}
	for _, j := range open {
		if j.Stage == core.StageOnDemand {
			continue
		}
		if err := r.finish(ctx, j); err != nil {
			return err
		}
	}
	return nil
}

func (r *run) finish(ctx context.Context, j core.JobRun) error {
	step := core.StepMigrate
	switch j.Stage {
	case core.StageBootstrap:
		step = core.StepBootstrap
	case core.StageSeed:
		step = core.StepSeed
	}
	item := plan.Item{Key: plan.Key(step), Step: step}
	then := *r // the revision the job belongs to
	var err error
	if then.rev, err = r.m.Store.Revision(ctx, r.e.ID, j.Revision); err != nil {
		return err
	}
	digests, missing, err := r.m.Resolver.Images(ctx, then.rev)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return r.m.closeRun(ctx, j, core.JobFailed, j.Component+" did not finish")
	}
	if then.out, err = r.m.render(ctx, r.e, then.rev, digests); err != nil {
		return &failure{plan.Render, core.StepRender, err}
	}
	err = r.interrupted(r.m.attach(r.jobCtx, r.e, then.out, then.rev.Descriptors[j.Component].Timeout, j))
	if err != nil {
		reason := core.ReasonOf(err)
		if j.Revision != r.rev.Number && (reason == core.ReasonJobExitNonzero || reason == core.ReasonJobTimeout) {
			return nil // the newer revision gets its own chance
		}
		return wrap(item, err)
	}
	var also func(*core.Environment)
	if j.Stage == core.StageMigrate {
		migrations, err := r.m.Resolver.CheckSchema(ctx, then.e, then.rev)
		if err != nil {
			return &failure{plan.Resolve, core.StepResolve, err}
		}
		migrators := plan.Jobs(then.rev, core.StageMigrate)
		also = then.migrated(j.Component, j.Component == migrators[len(migrators)-1], migrations)
	}
	if err := then.succeeded(ctx, j.Component, j.Digest, also); err != nil {
		return err
	}
	r.e = then.e
	return nil
}

var paramRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,60}$`)

func requestKey(run string) string { return core.KVJobRun + run }

// RunJob starts an on-demand job on what the environment runs now, and returns
// as soon as the run is stored.
func (m *Manager) RunJob(ctx context.Context, id core.EnvID, req core.RunJobRequest, by string) (core.JobRun, error) {
	w := m.worker(id)
	if w == nil {
		return core.JobRun{}, core.Errorf(core.ReasonInternal, "the control service is starting or stopping")
	}
	e, err := m.Store.Environment(ctx, id)
	if err != nil {
		return core.JobRun{}, err
	}
	if e.Goal != core.GoalRunning || e.Applied.StartedRev == 0 || e.Applied.Revision == 0 || (e.State != core.StateReady && e.State != core.StateDegraded && e.State != core.StateFailed) {
		return core.JobRun{}, core.Errorf(core.ReasonConflict, "the environment is %s; a job needs one that is ready", e.State)
	}
	rev, err := m.jobRevision(ctx, e, req)
	if err != nil {
		return core.JobRun{}, err
	}
	digests, missing, err := m.Resolver.Images(ctx, rev)
	if err != nil {
		return core.JobRun{}, err
	}
	if len(missing) > 0 {
		return core.JobRun{}, core.Errorf(core.ReasonConflict, "the image %s is not in the registry", missing[0])
	}
	run, begin := w.holdForJob(false)
	if !begin {
		return core.JobRun{}, core.Errorf(core.ReasonConflict, "the environment is being updated; wait until it is ready and repeat the request")
	}
	j, err := m.openRun(ctx, e, rev, req.Component, digests[req.Component], by, 0)
	if err == nil {
		err = core.SaveKV(ctx, m.Store, requestKey(j.ID), req)
	}
	if err != nil {
		w.jobEnded(run.key)
		return core.JobRun{}, err
	}
	w.jobStarted(j.ID, run)
	m.follow(run.ctx, w, j, req)
	return j, nil
}

// RunTest starts a job of a revision by itself: nobody asked for it, so it gives
// way to every change, keeps nothing awake and does not count as use.
// ReasonConflict: not now. A job that cannot run leaves a failed run that says why.
func (m *Manager) RunTest(ctx context.Context, id core.EnvID, revision, attempt int, component string) (core.JobRun, error) {
	w := m.worker(id)
	if w == nil {
		return core.JobRun{}, core.Errorf(core.ReasonConflict, "the control service is starting or stopping")
	}
	run, begin := w.holdForJob(true)
	if !begin {
		return core.JobRun{}, core.Errorf(core.ReasonConflict, "the environment changes or runs another job")
	}
	j, err := m.openTest(ctx, id, revision, attempt, component)
	if err != nil || j.State != core.JobRunning {
		w.jobEnded(run.key)
		return j, err
	}
	w.jobStarted(j.ID, run)
	m.follow(run.ctx, w, j, core.RunJobRequest{Component: component})
	return j, nil
}

func (m *Manager) openTest(ctx context.Context, id core.EnvID, revision, attempt int, component string) (core.JobRun, error) {
	e, err := m.Store.Environment(ctx, id)
	if err != nil {
		return core.JobRun{}, err
	}
	if e.Goal != core.GoalRunning || e.State != core.StateReady || e.Revision != revision || e.Applied.Revision != revision || e.Applied.StartedRev != revision {
		return core.JobRun{}, core.Errorf(core.ReasonConflict, "revision %d is not what the environment runs now", revision)
	}
	rev, err := m.jobRevision(ctx, e, core.RunJobRequest{Component: component})
	if err != nil {
		return core.JobRun{}, err
	}
	digests, missing, problem := m.Resolver.Images(ctx, rev)
	if problem == nil && len(missing) > 0 {
		problem = core.Errorf(core.ReasonImageTimeout, "the image %s is not in the registry", missing[0])
	}
	j, err := m.openRun(ctx, e, rev, component, digests[component], actor, attempt)
	if err == nil && problem != nil {
		j.Problem = plan.Message(problem)
		err = m.closeRun(ctx, j, core.JobFailed, component+" could not run: "+j.Problem)
		j.State = core.JobFailed
	}
	return j, err
}

// CancelTest ends an automatic run. Its record closes once its host knows.
func (m *Manager) CancelTest(id core.EnvID, run string) {
	if w := m.worker(id); w != nil {
		w.mu.Lock()
		defer w.mu.Unlock()
		if j, ok := w.jobs[run]; ok && j.automatic {
			j.cancel(errGaveWay)
		}
	}
}

// jobRevision is the running revision with the job's image and parameters put in.
func (m *Manager) jobRevision(ctx context.Context, e core.Environment, req core.RunJobRequest) (core.Revision, error) {
	rev, err := m.Store.Revision(ctx, e.ID, e.Applied.StartedRev)
	if err != nil {
		return rev, err
	}
	d, ok := rev.Descriptors[req.Component]
	if !ok {
		return rev, core.Errorf(core.ReasonNotFound, "the environment has no component %s", req.Component)
	}
	if d.Kind != core.KindJob || d.Stage != core.StageOnDemand {
		return rev, core.Errorf(core.ReasonInvalidRequest, "%s is not an on-demand job", req.Component)
	}
	rev.Components, rev.Descriptors = maps.Clone(rev.Components), maps.Clone(rev.Descriptors)
	if req.Commit != "" {
		pin := rev.Components[req.Component]
		pin.Commit = req.Commit
		rev.Components[req.Component] = pin
	}
	for name, value := range req.Params {
		if !paramRE.MatchString(name) {
			return rev, core.Errorf(core.ReasonInvalidRequest, "parameter name %q may hold only letters, digits and underscores", name)
		}
		d = plan.WithParam(d, name, value)
	}
	rev.Descriptors[req.Component] = d
	return rev, nil
}

// follow waits for a run in the background, over lost connections.
func (m *Manager) follow(ctx context.Context, w *worker, j core.JobRun, req core.RunJobRequest) {
	m.wg.Go(func() {
		defer w.poke()
		defer w.jobEnded(j.ID)
		err := m.finishOnDemand(ctx, j, req)
		if err != nil && m.stopping() {
			return // the run stays open and is picked up again
		}
		if j.Automatic && ctx.Err() != nil {
			m.endTest(j, context.Cause(ctx).Error())
			return
		}
		if err != nil && ctx.Err() == nil {
			m.Log.Warn("on-demand job", "env", j.Env, "job", j.ID, "component", j.Component, "error", err)
		}
	})
}

// endTest ends an automatic run on its host as well. Nobody waits for that. The
// record stays open until then, so that a restart in between leads back here.
func (m *Manager) endTest(j core.JobRun, why string) {
	m.mu.Lock()
	ctx := m.ctx
	m.mu.Unlock()
	if ctx == nil {
		return
	}
	for deadline := time.Now().Add(jobGrace); ; {
		run, err := m.Store.JobRun(ctx, j.ID)
		if err == nil && run.State != core.JobRunning {
			return // it was over, or its containers are gone with those of the environment
		}
		if err == nil {
			err = m.cancelOnHost(ctx, j)
		}
		if err == nil || time.Now().After(deadline) {
			j.Problem = why
			err = m.closeRun(ctx, j, core.JobCancelled, j.Component+" was cancelled: "+why)
		}
		if err == nil || ctx.Err() != nil {
			return
		}
		m.Log.Warn("cancel an automatic job", "env", j.Env, "job", j.ID, "component", j.Component, "error", err)
		if rest(ctx, hostsEvery, nil, nil) != nil {
			return
		}
	}
}

func (m *Manager) cancelOnHost(ctx context.Context, j core.JobRun) error {
	e, err := m.Store.Environment(ctx, j.Env)
	if err != nil {
		return err
	}
	runner, err := m.runner(e.Host)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, cancelTimeout)
	defer cancel()
	if err = runner.CancelJob(ctx, m.project(e), j.ID); core.Unsupported(err) {
		return nil // it runs to its end there, and nobody reads what it says
	}
	return err
}

func (m *Manager) stopping() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ctx == nil || m.ctx.Err() != nil
}

func (m *Manager) finishOnDemand(ctx context.Context, j core.JobRun, req core.RunJobRequest) error {
	e, err := m.Store.Environment(ctx, j.Env)
	if err != nil {
		return err
	}
	var out render.Output
	rev, err := m.jobRevision(ctx, e, req)
	if err == nil {
		var digests map[string]core.Digest
		if digests, _, err = m.Resolver.Images(ctx, rev); err == nil {
			out, err = m.render(ctx, e, rev, digests)
		}
	}
	if err != nil {
		j.Problem = plan.Message(err)
		return errors.Join(err, m.closeRun(ctx, j, core.JobFailed, j.Component+" could not run"))
	}
	timeout := rev.Descriptors[j.Component].Timeout
	deadline := j.StartedAt.Add(timeout.D() + jobGrace)
	for {
		err := m.attach(ctx, e, out, timeout, j)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if run, rerr := m.Store.JobRun(ctx, j.ID); rerr == nil && run.State != core.JobRunning {
			if err != nil && !core.IsReason(err, core.ReasonJobTimeout) && !core.IsReason(err, core.ReasonJobExitNonzero) {
				m.log(e).Warn("an on-demand job ended with an error", "job", j.ID, "component", j.Component, "error", err)
			}
			break
		}
		// The host is away, or the store did not take the result, which the host still has.
		why := "its host cannot be reached"
		if !core.IsReason(err, core.ReasonRunnerUnavailable) {
			why = "its result could not be stored"
			m.log(e).Error("store the result of a job", "job", j.ID, "error", err)
		}
		if time.Now().After(deadline) {
			j.Problem = why
			return m.closeRun(ctx, j, core.JobFailed, j.Component+" did not finish: "+why)
		}
		if err := rest(ctx, hostsEvery, nil, nil); err != nil {
			return err
		}
	}
	if j.Automatic {
		return nil
	}
	if err := m.Store.SetKV(ctx, requestKey(j.ID), nil); err != nil {
		return err
	}
	_, err = m.Store.UpdateEnvironment(ctx, j.Env, func(e *core.Environment) (*core.Revision, []core.Event, error) {
		e.LastUsed = time.Now()
		return nil, nil, nil
	})
	return err
}

// resumeJobs picks up the on-demand jobs a former process started. It runs
// before the workers, so that no update replaces containers under a job.
func (m *Manager) resumeJobs(ctx context.Context, e core.Environment) {
	open, err := m.openRuns(ctx, e.ID)
	if err != nil {
		m.log(e).Error("read job runs", "error", err)
		return
	}
	for _, j := range open {
		if j.Stage != core.StageOnDemand {
			continue
		}
		req := core.RunJobRequest{Component: j.Component, Commit: j.Commit}
		raw, _, err := m.Store.KV(ctx, requestKey(j.ID))
		if err == nil && len(raw) > 0 {
			err = json.Unmarshal(raw, &req)
		}
		if err != nil {
			m.log(e).Error("read the job request; the run goes on without its parameters", "job", j.ID, "error", err)
		}
		w := m.worker(e.ID)
		if w == nil {
			return
		}
		run, ok := w.holdForJob(j.Automatic)
		if !ok {
			return // the process stops again
		}
		w.jobStarted(j.ID, run)
		m.follow(run.ctx, w, j, req)
	}
}

// jobHold is an on-demand job of an environment. One that somebody started keeps
// updates away, also before its run is stored.
type jobHold struct {
	key       string // in worker.jobs, until the run has an ID
	automatic bool
	ctx       context.Context
	cancel    context.CancelCauseFunc
}

var errGaveWay = errors.New("the environment changes")

// holdForJob keeps updates away, unless one is in progress. An automatic job
// keeps nothing away, and does not begin beside another job.
func (w *worker) holdForJob(automatic bool) (jobHold, bool) {
	w.m.mu.Lock()
	ctx := w.m.ctx
	w.m.mu.Unlock()
	w.mu.Lock()
	defer w.mu.Unlock()
	if ctx == nil || w.changing || automatic && len(w.jobs) > 0 {
		return jobHold{}, false
	}
	ctx, cancel := context.WithCancelCause(ctx)
	w.holds++
	h := jobHold{fmt.Sprint("starting ", w.holds), automatic, ctx, cancel}
	w.jobs[h.key] = h
	return h, true
}

func (w *worker) jobStarted(id string, h jobHold) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.jobs, h.key)
	w.jobs[id] = h
}

func (w *worker) jobEnded(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if j, ok := w.jobs[id]; ok {
		j.cancel(nil)
	}
	delete(w.jobs, id)
}

func (w *worker) cancelJobs(why string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, j := range w.jobs {
		j.cancel(errors.New(why))
	}
}

// asked reports whether somebody started one of the jobs. The caller holds w.mu.
func (w *worker) asked() bool {
	for _, j := range w.jobs {
		if !j.automatic {
			return true
		}
	}
	return false
}

// beginChange waits for on-demand jobs before containers are touched. A job on
// a lost host does not count, and an automatic one is cancelled.
func (w *worker) beginChange(hostGone bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.asked() && !w.skipJobWait && !hostGone {
		return &waiting{message: "waiting for a running job to finish", every: checkEvery}
	}
	for _, j := range w.jobs {
		if j.automatic {
			j.cancel(errGaveWay)
		}
	}
	w.changing, w.skipJobWait = true, false
	return nil
}

func (w *worker) endChange() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.changing = false
}

// SkipJobWait says whether the next change goes on although an on-demand job runs.
func (m *Manager) SkipJobWait(id core.EnvID, skip bool) {
	if w := m.worker(id); w != nil {
		w.mu.Lock()
		w.skipJobWait = skip
		w.mu.Unlock()
	}
}

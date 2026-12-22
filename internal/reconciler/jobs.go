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

// States of core.JobRun.
const (
	JobRunning   = "running"
	JobSucceeded = "succeeded"
	JobFailed    = "failed"
	JobTimeout   = "timeout"
)

const (
	defaultJobTimeout = 10 * time.Minute
	// jobGrace is what a job gets on top of its timeout to pull its image and to
	// survive a connection that comes back.
	jobGrace = 10 * time.Minute
	runsKept = 100 // looked through to find unfinished runs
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
	return slices.DeleteFunc(runs, func(j core.JobRun) bool { return j.State != JobRunning }), err
}

// closeRuns ends the records of runs whose containers are gone.
func (m *Manager) closeRuns(ctx context.Context, id core.EnvID, why string) error {
	runs, err := m.openRuns(ctx, id)
	if err != nil {
		return err
	}
	for _, j := range runs {
		if err := m.closeRun(ctx, j, JobFailed, j.Component+" did not finish: "+why); err != nil {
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
// attaches to it instead of starting a second one.
func (m *Manager) openRun(ctx context.Context, e core.Environment, rev core.Revision, component string, digest core.Digest, by string) (core.JobRun, error) {
	id, err := m.newID()
	if err != nil {
		return core.JobRun{}, err
	}
	j := core.JobRun{
		ID: id, Env: e.ID, Component: component, Stage: rev.Descriptors[component].Stage, Revision: rev.Number,
		Commit: rev.Components[component].Commit, Digest: digest, Actor: by, State: JobRunning, StartedAt: time.Now(),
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
	if timeout <= 0 {
		timeout = core.Duration(defaultJobTimeout)
	}
	var res core.JobResult
	if err = m.raise(ctx, runner, e, &out.Project); err == nil {
		res, err = runner.RunJob(ctx, core.JobRequest{RunID: j.ID, Project: out.Project, Component: j.Component, Values: out.Values, Timeout: timeout})
	}
	if err != nil {
		if ctx.Err() != nil || core.IsReason(err, core.ReasonRunnerUnavailable) {
			return err
		}
		return errors.Join(err, m.closeRun(ctx, j, JobFailed, j.Component+" could not run"))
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
		return failed(core.ReasonJobTimeout, JobTimeout, fmt.Sprintf("%s did not finish within %s", j.Component, timeout.D()))
	case res.ExitCode != 0:
		return failed(core.ReasonJobExitNonzero, JobFailed, fmt.Sprintf("%s exited with code %d", j.Component, res.ExitCode))
	}
	return m.closeRun(ctx, j, JobSucceeded, j.Component+" succeeded")
}

// ---- stages -----------------------------------------------------------------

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
	j, err := r.m.openRun(ctx, r.e, r.rev, name, digest, actor)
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
		return r.m.closeRun(ctx, j, JobFailed, j.Component+" did not finish")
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

// ---- on demand --------------------------------------------------------------

var paramRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,60}$`)

func requestKey(run string) string { return "job/" + run }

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
	raw, err := json.Marshal(req)
	if err != nil {
		return core.JobRun{}, err
	}
	run, begin := w.holdForJob(m)
	if !begin {
		return core.JobRun{}, core.Errorf(core.ReasonConflict, "the environment is being updated; wait until it is ready and repeat the request")
	}
	j, err := m.openRun(ctx, e, rev, req.Component, digests[req.Component], by)
	if err == nil {
		err = m.Store.SetKV(ctx, requestKey(j.ID), raw)
	}
	if err != nil {
		w.jobEnded(run.key)
		return core.JobRun{}, err
	}
	w.jobStarted(j.ID, run)
	m.follow(run.ctx, w, j, req)
	return j, nil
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
		if err != nil && ctx.Err() == nil {
			m.Log.Warn("on-demand job", "env", j.Env, "job", j.ID, "component", j.Component, "error", err)
		}
	})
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
		return errors.Join(err, m.closeRun(ctx, j, JobFailed, j.Component+" could not run"))
	}
	timeout := rev.Descriptors[j.Component].Timeout
	deadline := j.StartedAt.Add(cmpDuration(timeout.D(), defaultJobTimeout) + jobGrace)
	for {
		err := m.attach(ctx, e, out, timeout, j)
		if !core.IsReason(err, core.ReasonRunnerUnavailable) {
			break
		}
		if time.Now().After(deadline) {
			return m.closeRun(ctx, j, JobFailed, j.Component+" did not finish: its host cannot be reached")
		}
		if err := rest(ctx, hostsEvery, nil, nil); err != nil {
			return err
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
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

func cmpDuration(d, fallback time.Duration) time.Duration {
	if d <= 0 {
		return fallback
	}
	return d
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
		if raw, ok, err := m.Store.KV(ctx, requestKey(j.ID)); err == nil && ok && len(raw) > 0 {
			if err := json.Unmarshal(raw, &req); err != nil {
				m.log(e).Error("read the job request", "job", j.ID, "error", err)
			}
		}
		w := m.worker(e.ID)
		if w == nil {
			return
		}
		run, ok := w.holdForJob(m)
		if !ok {
			return // the process stops again
		}
		w.jobStarted(j.ID, run)
		m.follow(run.ctx, w, j, req)
	}
}

// ---- jobs against changes ----------------------------------------------------

// jobHold keeps updates away for a job whose run is not stored yet.
type jobHold struct {
	key    string // in worker.jobs, until the run has an ID
	ctx    context.Context
	cancel context.CancelCauseFunc
}

// holdForJob keeps updates away, unless one is in progress.
func (w *worker) holdForJob(m *Manager) (jobHold, bool) {
	m.mu.Lock()
	ctx := m.ctx
	m.mu.Unlock()
	w.mu.Lock()
	defer w.mu.Unlock()
	if ctx == nil || w.changing {
		return jobHold{}, false
	}
	ctx, cancel := context.WithCancelCause(ctx)
	w.holds++
	h := jobHold{fmt.Sprint("starting ", w.holds), ctx, cancel}
	w.jobs[h.key] = cancel
	return h, true
}

func (w *worker) jobStarted(id string, h jobHold) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.jobs, h.key)
	w.jobs[id] = h.cancel
}

func (w *worker) jobEnded(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if cancel := w.jobs[id]; cancel != nil {
		cancel(nil)
	}
	delete(w.jobs, id)
}

func (w *worker) cancelJobs(why string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, cancel := range w.jobs {
		cancel(errors.New(why))
	}
}

// beginChange waits for on-demand jobs before containers are touched. A job on
// a lost host does not count.
func (w *worker) beginChange(hostGone bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.jobs) > 0 && !w.skipJobWait && !hostGone {
		return &waiting{message: "waiting for a running job to finish", every: checkEvery}
	}
	w.changing, w.skipJobWait = true, false
	return nil
}

func (w *worker) endChange() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.changing = false
}

// SkipJobWait lets the next change go on although an on-demand job runs.
func (m *Manager) SkipJobWait(id core.EnvID) {
	if w := m.worker(id); w != nil {
		w.mu.Lock()
		w.skipJobWait = true
		w.mu.Unlock()
	}
}

package control

import (
	"cmp"
	"context"
	"errors"
	"io"
	"path"
	"slices"
	"strings"

	"bento/internal/core"
	"bento/internal/logs"
	"bento/internal/verdict"
)

// jobRunsShown bounds a list; older runs are still found by ID.
const jobRunsShown = 100

func (s *Service) RunJob(ctx context.Context, actor core.Identity, env string, req core.RunJobRequest) (core.JobRun, error) {
	if err := s.changing(actor, false); err != nil {
		return core.JobRun{}, err
	}
	if req.Component == "" {
		return core.JobRun{}, invalid("name the job to run")
	}
	req.Commit = core.Commit(strings.ToLower(string(req.Commit)))
	if req.Commit != "" && !req.Commit.Full() {
		return core.JobRun{}, invalid("the commit must be the full hash")
	}
	e, err := s.find(ctx, actor, env)
	if err != nil {
		return core.JobRun{}, err
	}
	if err := need(e, actor); err != nil {
		return core.JobRun{}, err
	}
	return s.Manager.RunJob(ctx, e.ID, req, actor.String())
}

var errNoTests = invalid("nothing is tested by itself here; run a job instead")

func (s *Service) Retest(ctx context.Context, actor core.Identity, env string) (core.Verdict, error) {
	if err := s.changing(actor, false); err != nil {
		return core.Verdict{}, err
	}
	e, err := s.find(ctx, actor, env)
	if err != nil {
		return core.Verdict{}, err
	}
	if err := need(e, actor); err != nil {
		return core.Verdict{}, err
	}
	if s.tests == nil {
		return core.Verdict{}, errNoTests
	}
	return s.tests.Retest(ctx, e.ID, actor.String())
}

// verdict is what the tests say about the newest revision, or nil.
func (s *Service) verdict(ctx context.Context, e core.Environment, rev core.Revision) (*core.Verdict, error) {
	if s.tests == nil {
		return nil, nil
	}
	stored, err := s.tests.Stored(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	return verdict.View(e, rev, stored), nil
}

func (s *Service) JobRuns(ctx context.Context, actor core.Identity, env string) ([]core.JobRun, error) {
	if err := caller(actor); err != nil {
		return nil, err
	}
	e, err := s.findAny(ctx, actor, env)
	if err != nil {
		return nil, err
	}
	return s.Store.JobRuns(ctx, e.ID, jobRunsShown)
}

func (s *Service) JobRun(ctx context.Context, actor core.Identity, env, id string) (core.JobRun, error) {
	if err := caller(actor); err != nil {
		return core.JobRun{}, err
	}
	e, err := s.findAny(ctx, actor, env)
	if err != nil {
		return core.JobRun{}, err
	}
	run, err := s.Store.JobRun(ctx, id)
	if core.IsReason(err, core.ReasonNotFound) || (err == nil && run.Env != e.ID) {
		return core.JobRun{}, core.Errorf(core.ReasonNotFound, "%s has no job run %s", e.Name, id)
	}
	return run, err
}

func (s *Service) JobReport(ctx context.Context, actor core.Identity, env, id string) (string, []byte, error) {
	run, err := s.JobRun(ctx, actor, env, id)
	if err != nil {
		return "", nil, err
	}
	gone := core.Errorf(core.ReasonNotFound, "job run %s has no report", id)
	if run.ReportRef == "" {
		return "", nil, gone
	}
	body, err := s.Blobs.Get(ctx, run.ReportRef)
	if errors.Is(err, core.ErrBlobNotFound) {
		return "", nil, gone
	}
	if err != nil {
		return "", nil, core.Wrap(core.ReasonInternal, err, "the report cannot be read")
	}
	defer body.Close()
	content, err := io.ReadAll(body)
	if err != nil {
		return "", nil, core.Wrap(core.ReasonInternal, err, "the report cannot be read")
	}
	return path.Base(run.ReportRef), content, nil
}

func (s *Service) ReportFile(ctx context.Context, actor core.Identity, env, id, file string) ([]byte, error) {
	name, report, err := s.JobReport(ctx, actor, env, id)
	if err != nil {
		return nil, err
	}
	content, ok := verdict.File(name, report, file)
	if !ok {
		return nil, core.Errorf(core.ReasonNotFound, "the report of job run %s has no file %q", id, file)
	}
	return content, nil
}

// JobTests may be asked by whoever may read the report.
func (s *Service) JobTests(ctx context.Context, actor core.Identity, env, id string) (core.JobTests, error) {
	run, err := s.JobRun(ctx, actor, env, id)
	if err != nil {
		return core.JobTests{}, err
	}
	all, err := s.Store.JobRuns(ctx, run.Env, 0)
	if err != nil {
		return core.JobTests{}, err
	}
	pair := verdict.Pair(run, all)
	if run.State == core.JobRunning {
		return verdict.Pending(run, pair), nil
	}
	onMain, err := s.Store.MainTests(ctx)
	if err != nil {
		return core.JobTests{}, err
	}
	report, err := verdict.Fetch(ctx, s.Blobs, run)
	if err != nil {
		return core.JobTests{}, core.Wrap(core.ReasonInternal, err, "the report cannot be read")
	}
	var other *verdict.Report
	for _, r := range pair {
		if r.ID == run.ID || !verdict.Counts(r) {
			continue
		}
		o, err := verdict.Fetch(ctx, s.Blobs, r)
		if err != nil {
			return core.JobTests{}, core.Wrap(core.ReasonInternal, err, "the report of the other run cannot be read")
		}
		other = &o
	}
	var main *core.MainJob
	if m, ok := onMain[run.Component]; ok {
		main = &m
	}
	return verdict.Tests(run, report, main, other, pair), nil
}

func (s *Service) LogInstances(ctx context.Context, actor core.Identity, env, component string) ([]core.LogInstance, error) {
	if err := caller(actor); err != nil {
		return nil, err
	}
	e, err := s.findAny(ctx, actor, env)
	if err != nil {
		return nil, err
	}
	runs, err := s.Store.JobRuns(ctx, e.ID, 0)
	if err != nil {
		return nil, err
	}
	return s.instances(ctx, e, component, runs)
}

// instances lists the container starts of a component, newest first; component
// "" means all. The runner announces each start with its log, which may arrive
// late, so what was reported otherwise is added.
func (s *Service) instances(ctx context.Context, e core.Environment, component string, runs []core.JobRun) ([]core.LogInstance, error) {
	out, err := s.Store.LogInstances(ctx, e.ID, component)
	if err != nil {
		return nil, err
	}
	add := func(i core.LogInstance) {
		if i.ID == "" || (component != "" && i.Component != component) || slices.ContainsFunc(out, func(o core.LogInstance) bool { return o.ID == i.ID }) {
			return
		}
		i.Env = e.ID
		out = append(out, i)
	}
	if e.Host != "" {
		if p, ok := s.Pool.Observed(e.Host, e.ID); ok {
			for _, c := range p.Containers {
				add(core.LogInstance{ID: c.Instance, Component: c.Service, Revision: p.Revision, Host: e.Host, StartedAt: c.StartedAt})
			}
		}
	}
	for _, r := range runs {
		add(core.LogInstance{ID: r.LogRef, Component: r.Component, Revision: r.Revision, Host: e.Host, StartedAt: r.StartedAt, EndedAt: r.FinishedAt})
	}
	slices.SortStableFunc(out, func(a, b core.LogInstance) int { return b.StartedAt.Compare(a.StartedAt) })
	return out, nil
}

// Logs asks the host first, because it has the newest lines. The archive
// answers for hosts that are gone and for what they deleted.
func (s *Service) Logs(ctx context.Context, actor core.Identity, env string, q core.LogsRequest) (core.LogPage, error) {
	if err := caller(actor); err != nil {
		return core.LogPage{}, err
	}
	if q.Component == "" && q.Instance == "" {
		return core.LogPage{}, invalid("name the component whose log you want")
	}
	e, err := s.findAny(ctx, actor, env)
	if err != nil {
		return core.LogPage{}, err
	}
	runs, err := s.Store.JobRuns(ctx, e.ID, 0)
	if err != nil {
		return core.LogPage{}, err
	}
	all, err := s.instances(ctx, e, q.Component, runs)
	if err != nil {
		return core.LogPage{}, err
	}
	i := slices.IndexFunc(all, func(i core.LogInstance) bool { return selects(q, i) })
	if i < 0 {
		return core.LogPage{}, core.Errorf(core.ReasonNotFound, "%s has no log of %s for this selection", e.Name, cmp.Or(q.Component, q.Instance))
	}
	inst := all[i]
	page, liveErr := s.liveLogs(ctx, e, inst, q)
	if ctx.Err() != nil {
		return core.LogPage{}, ctx.Err()
	}
	if liveErr == nil && len(page.Lines) > 0 {
		return page, nil
	}
	archived, err := logs.Reader{Blobs: s.Blobs}.Page(ctx, e.Name, inst, q)
	switch {
	case err == nil && (liveErr != nil || len(archived.Lines) > 0):
		return archived, nil
	case liveErr == nil && (err == nil || core.IsReason(err, core.ReasonNotFound)):
		return page, nil // it has not written anything
	case core.IsReason(err, core.ReasonNotFound):
		return core.LogPage{}, liveErr
	}
	return core.LogPage{}, err
}

// selects picks the instance a request means: the named one, else the newest
// that ran within the wanted time and at the wanted revision.
func selects(q core.LogsRequest, i core.LogInstance) bool {
	if q.Instance != "" {
		return i.ID == q.Instance || (len(q.Instance) > 12 && i.ID == q.Instance[:12])
	}
	return (q.Revision == 0 || i.Revision == q.Revision) &&
		(q.Until.IsZero() || !i.StartedAt.After(q.Until)) &&
		(q.Since.IsZero() || i.EndedAt == nil || !i.EndedAt.Before(q.Since))
}

func (s *Service) liveLogs(ctx context.Context, e core.Environment, inst core.LogInstance, q core.LogsRequest) (core.LogPage, error) {
	host := cmp.Or(inst.Host, e.Host)
	r, ok := s.Pool.Runner(host)
	if !ok {
		return core.LogPage{}, core.Errorf(core.ReasonRunnerUnavailable, "host %s is not connected, and the archive has nothing of this log", host)
	}
	page, err := r.Logs(ctx, core.LogQuery{Env: e.ID, Component: inst.Component, Instance: inst.ID, Since: q.Since, Until: q.Until, Tail: q.Tail})
	if page.Instance.ID == "" {
		page.Instance = inst
	}
	return page, err
}

package sim

import (
	"context"
	"fmt"
	"hash/fnv"
	"slices"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler"
	"bento/internal/reconciler/reconcilertest"
	"bento/internal/verdict"
	"bento/internal/verifier"
)

// testTakes is long enough that pushes arrive while a test runs.
const testTakes = 80 * time.Second

// breaks tells whether a commit of the api breaks a test. Every third does.
func breaks(c core.Commit) bool {
	h := fnv.New32a()
	h.Write([]byte(c))
	return h.Sum32()%3 == 0
}

// report is what the end-to-end job of the simulated platform finds.
func report(c reconcilertest.Call) (string, int) {
	if !breaks(reconcilertest.CommitOf(c.Job.Project, "api")) {
		return `<testsuite><testcase name="orders"/><testcase name="signs in"/></testsuite>`, 0
	}
	return `<testsuite><testcase name="orders"><failure message="no answer"/></testcase><testcase name="signs in"/></testsuite>`, 1
}

// tester is how the verifier reaches the manager.
func (s *Sim) tester(m *reconciler.Manager) verifier.Reconciler {
	if s.bad.insists {
		return insisting{m}
	}
	return m
}

// insisting starts every test as if somebody had asked for it.
type insisting struct{ *reconciler.Manager }

func (m insisting) RunTest(ctx context.Context, id core.EnvID, _, _ int, component string) (core.JobRun, error) {
	return m.RunJob(ctx, id, core.RunJobRequest{Component: component}, core.SystemIdentity.String())
}

// byItself reports whether bento started a job without being asked, by the name
// in its record. What it runs in main belongs to the baseline check.
func (s *Sim) byItself(req core.JobRequest) bool {
	run, err := s.w.Store.JobRun(outside(), req.RunID)
	return err == nil && nobodys(run) && s.nameOf(req.Project.Env) != core.MainEnvName
}

func nobodys(run core.JobRun) bool { return run.Actor == core.SystemIdentity.String() }

// giveWay finds an environment that waits for a test that nobody asked for.
func (s *Sim) giveWay(envs []core.Environment) {
	p := s.current()
	if p == nil {
		return
	}
	for _, e := range envs {
		if !isAlive(e) || e.Name == core.MainEnvName || p.manager.Activity(e.ID).Message != "waiting for a running job to finish" {
			continue
		}
		runs, err := s.w.Store.JobRuns(outside(), e.ID, 0)
		if err != nil {
			s.t.Fatal(err)
		}
		// The environment looks again only from time to time.
		if !slices.ContainsFunc(runs, func(j core.JobRun) bool {
			return j.Stage == core.StageOnDemand && !nobodys(j) && (j.FinishedAt == nil || time.Since(*j.FinishedAt) < time.Minute)
		}) {
			s.violate("Tests give way", "%s waits for a job, and nobody started one", e.Name)
		}
	}
}

func (s *Sim) stored(e core.Environment) *core.Verdict {
	v, ok, err := core.LoadKV[core.Verdict](outside(), s.w.Store, core.KVVerdict+string(e.ID))
	if err != nil {
		s.t.Fatal(err)
	}
	if !ok {
		return nil
	}
	return &v
}

// tested looks for the verdict on what runs.
func (s *Sim) tested(envs []core.Environment, report reporter) {
	for _, e := range envs {
		if !isAlive(e) || e.Name == core.MainEnvName || e.State != core.StateReady || e.Goal != core.GoalRunning || s.heldBack(e) {
			continue
		}
		v := s.stored(e)
		if v == nil || v.Revision != e.Revision || !v.Final() {
			got := "none"
			if v != nil {
				got = fmt.Sprintf("%s on revision %d: %s", v.State, v.Revision, v.Summary)
			}
			report("Every revision is tested", "%s is ready at revision %d, and the verdict is %s", e.Name, e.Revision, got)
			continue
		}
		rev, ok := s.newest(e)
		if j := v.Jobs[0]; ok && !j.ComparedWithMain && (j.State == core.TestsPassed || j.State == core.TestsFailed) &&
			!slices.ContainsFunc(j.Cases, func(c core.TestCase) bool { return c.WholeJob }) {
			if broken := breaks(rev.Components["api"].Commit); broken != (v.State == core.TestsFailed) {
				report("Every revision is tested", "the verdict on revision %d of %s is %s, and its api breaks a test: %v", e.Revision, e.Name, v.State, broken)
			}
		}
	}
}

// verdictOf is the state that the tests of the environment have on a pull request.
func (s *Sim) verdictOf(e core.Environment) string {
	rev, ok := s.newest(e)
	if !ok {
		return ""
	}
	switch v := verdict.View(e, rev, s.stored(e)); {
	case v == nil:
		return ""
	case v.State == core.TestsPassed:
		return string(core.StatusSucceeded)
	case v.State == core.TestsFailed:
		return string(core.StatusFailed)
	}
	return string(core.StatusPending)
}

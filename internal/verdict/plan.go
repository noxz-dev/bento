package verdict

import (
	"maps"
	"slices"

	"bento/internal/core"
)

// Jobs are the names of the jobs that check a revision, in a fixed order.
func Jobs(rev core.Revision) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(rev.Descriptors)) {
		if rev.Descriptors[name].Verify != nil {
			out = append(out, name)
		}
	}
	return out
}

// Needed reports whether a job has something to test: it comes from a branch
// itself, or a component that it covers does. It asks what is on a branch and not
// what changed last, so that a push to something else cannot hide a failure.
func Needed(rev core.Revision, job string) bool {
	covers := rev.Descriptors[job].Verify.Covers
	return len(covers) == 0 || rev.Components[job].Override ||
		slices.ContainsFunc(covers, func(name string) bool { return rev.Components[name].Override })
}

// View is what the tests of the newest revision say now. rec is the stored
// verdict, which may be of an earlier revision or nil. It returns nil when no job
// checks the environment.
func View(e core.Environment, rev core.Revision, rec *core.Verdict) *core.Verdict {
	jobs := Jobs(rev)
	if len(jobs) == 0 || e.Name == core.MainEnvName {
		return nil
	}
	v := Begin(rev, 1)
	if rec != nil && rec.Revision == e.Revision {
		v = *rec
	}
	if v.Final() {
		return &v
	}
	if e.Goal == core.GoalRunning && e.State == core.StateReady && e.Applied.Revision == e.Revision {
		return &v
	}
	v.State = core.TestsWaiting
	switch {
	case e.Goal != core.GoalRunning:
		v.Summary = "The environment is stopped, and its tests run when it starts"
	case e.State == core.StateFailed:
		v.Summary = "The deployment failed, so no tests run"
	case e.State == core.StateDegraded:
		v.Summary = "The environment is degraded, and its tests wait until it is ready"
	default:
		v.Summary = "The tests run when the environment is ready"
	}
	return &v
}

// Begin is the verdict on a revision before anything ran.
func Begin(rev core.Revision, attempt int) core.Verdict {
	v := core.Verdict{Revision: rev.Number, Attempt: attempt, State: core.TestsWaiting, Summary: "The tests wait for their turn", Jobs: []core.TestJob{}}
	for _, name := range Jobs(rev) {
		j := core.TestJob{Job: name, State: core.TestsWaiting, Runs: []string{}, Cases: []core.TestCase{}}
		if !Needed(rev, name) {
			j.State, j.Reason = core.TestsSkipped, "nothing that it covers comes from a branch"
		}
		v.Jobs = append(v.Jobs, j)
	}
	return v
}

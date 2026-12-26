package verdict

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"

	"bento/internal/core"
)

// Cases that stand for more than one case of the report.
var (
	wholeJob = core.CaseID{Name: "the whole job"}
	overflow = core.CaseID{Name: fmt.Sprintf("the cases after the first %d", maxCases)}
)

// Bounds on the cases in a verdict, for each kind of result.
const (
	maxBroken = 100
	maxOther  = 50
)

// Read makes a Report of a finished run. name is the file name of the stored
// report, or "" when the job left none. The exit code always counts: a job that
// fails while all its cases pass has failed, and so has one that ran out of time,
// because its report cannot be whole.
func Read(run core.JobRun, name string, report []byte) Report {
	r := Report{run: run.ID, cases: map[core.CaseID]testCase{}}
	if name != "" {
		r.read(name, report)
	}
	exit := 0
	if run.ExitCode != nil {
		exit = *run.ExitCode
	}
	found := len(r.order) > 0
	switch {
	case run.State == core.JobTimeout:
		r.add(wholeJob, testCase{result: failed, message: "It ran out of time."})
	case !found && exit == 0:
		r.add(wholeJob, testCase{result: passed})
	case !found:
		r.add(wholeJob, testCase{result: failed, message: fmt.Sprintf("It exited with code %d and left no JUnit report.", exit)})
	case exit != 0 && !r.anyFailed():
		r.add(wholeJob, testCase{result: failed, message: fmt.Sprintf("It exited with code %d, but no case in its report failed.", exit)})
	}
	return r
}

// Fetch reads the stored report of a finished run. A report that is gone counts as
// none.
func Fetch(ctx context.Context, blobs core.BlobStore, run core.JobRun) (Report, error) {
	if run.ReportRef == "" {
		return Read(run, "", nil), nil
	}
	in, err := blobs.Get(ctx, run.ReportRef)
	if errors.Is(err, core.ErrBlobNotFound) {
		return Read(run, "", nil), nil
	}
	if err != nil {
		return Report{}, fmt.Errorf("read the report of run %s: %w", run.ID, err)
	}
	defer in.Close()
	raw, err := io.ReadAll(in)
	if err != nil {
		return Report{}, fmt.Errorf("read the report of run %s: %w", run.ID, err)
	}
	return Read(run, path.Base(run.ReportRef), raw), nil
}

// of is what the run says about a case. A run that has nothing to say against the
// whole job passed as a whole.
func (r Report) of(id core.CaseID) (testCase, bool) {
	c, ok := r.cases[id]
	if !ok && id == wholeJob {
		return testCase{result: passed}, true
	}
	return c, ok
}

// known is what main says about its cases: true for those that pass.
type known map[core.CaseID]bool

func of(main *core.MainJob) known {
	if main == nil {
		return nil
	}
	k := known{wholeJob: true}
	for _, c := range main.Passed {
		k[c.CaseID] = true
	}
	for _, c := range main.Failed {
		k[c.CaseID] = false
	}
	return k
}

// Again reports whether a second run could change the verdict: a case failed that
// does not fail on main. main is nil when there are no results of it.
func Again(first Report, main *core.MainJob) bool {
	k := of(main)
	for id, c := range first.cases {
		if passes, ok := k[id]; c.result == failed && (passes || !ok) {
			return true
		}
	}
	return false
}

// Main sums up the runs of a job on main. A case fails there when it never passed.
func Main(runs ...Report) core.MainJob {
	out := core.MainJob{Passed: []core.MainCase{}, Failed: []core.MainCase{}}
	for _, id := range union(runs) {
		c, _ := runs[0].of(id)
		for _, r := range runs[1:] {
			if again, ok := r.of(id); ok && kindness[again.result] > kindness[c.result] {
				c = again
			}
		}
		one := core.MainCase{CaseID: id, Seconds: c.seconds}
		switch c.result {
		case passed:
			out.Passed = append(out.Passed, one)
		case failed:
			out.Failed = append(out.Failed, one)
		default:
			out.Skipped = append(out.Skipped, one)
		}
	}
	return out
}

// kindness orders the results of the runs on main, of which the best counts.
var kindness = map[result]int{skipped: 0, failed: 1, passed: 2}

func union(runs []Report) []core.CaseID {
	var out []core.CaseID
	seen := map[core.CaseID]bool{}
	for _, r := range runs {
		for _, id := range r.order {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	return out
}

// across returns the first failure of a case, whether it ran at all, and whether
// it passed once.
func across(runs []Report, id core.CaseID) (failure *core.TestCase, ran, passes bool) {
	for _, r := range runs {
		c, ok := r.of(id)
		if !ok || c.result == skipped {
			continue
		}
		ran = true
		if c.result == passed {
			passes = true
		} else if failure == nil {
			failure = &core.TestCase{CaseID: id, WholeJob: id == wholeJob, Message: c.message, Files: c.files, Run: r.run}
		}
	}
	return failure, ran, passes
}

// Judge compares the runs of a job in an environment, one or two of them, with main.
func Judge(job string, main *core.MainJob, runs ...Report) core.TestJob {
	k := of(main)
	out := core.TestJob{Job: job, State: core.TestsPassed, Runs: []string{}, Cases: []core.TestCase{}, ComparedWithMain: main != nil}
	cut := false
	for _, r := range runs {
		out.Runs, cut = append(out.Runs, r.run), cut || r.cut
		out.Files = append(out.Files, r.unclaimed()...)
	}
	out.MoreFiles = max(0, len(out.Files)-maxJobFiles)
	out.Files = out.Files[:len(out.Files)-out.MoreFiles]
	n := &out.Counts
	seen := map[core.CaseID]bool{}
	byResult := map[string][]core.TestCase{}
	for _, id := range union(runs) {
		seen[id] = true
		passesOnMain, knownOnMain := k[id]
		n.Total++
		if !knownOnMain {
			n.New++
		}
		failure, ran, passes := across(runs, id)
		switch {
		case !ran:
			n.Skipped++
			continue
		case failure == nil:
			n.Passed++
			continue
		case passes:
			n.Flaky++
			failure.Result = core.CaseFlaky
		case knownOnMain && !passesOnMain:
			n.AlreadyBroken++
			failure.Result = core.CaseAlreadyBroken
		default:
			n.Broken++
			failure.Result = core.CaseBroken
		}
		failure.New = !knownOnMain
		byResult[failure.Result] = append(byResult[failure.Result], *failure)
	}
	for id := range k {
		if !seen[id] && id != wholeJob && id != overflow && !cut {
			n.Missing++
		}
	}
	if n.Broken > 0 {
		out.State = core.TestsFailed
	}
	for _, kind := range []string{core.CaseBroken, core.CaseFlaky, core.CaseAlreadyBroken} {
		cases, limit := byResult[kind], maxOther
		if kind == core.CaseBroken {
			limit = maxBroken
		}
		shown := cases[:min(len(cases), limit)]
		out.Cases = append(out.Cases, shown...)
		out.MoreCases += len(cases) - len(shown)
	}
	return out
}

// Conclude fills in what the jobs of a verdict say together: state, counts and
// the summary. The caller decides when the jobs are over.
func Conclude(v *core.Verdict) {
	v.Counts, v.State, v.ComparedWithMain = core.TestCounts{}, core.TestsPassed, true
	judged := 0
	var stuck []string
	for _, j := range v.Jobs {
		v.Counts.Add(j.Counts)
		switch j.State {
		case core.TestsCouldNotRun:
			stuck = append(stuck, j.Job+" could not run: "+j.Reason)
			fallthrough
		case core.TestsFailed:
			v.State = core.TestsFailed
		}
		if j.State == core.TestsPassed || j.State == core.TestsFailed {
			judged++
			v.ComparedWithMain = v.ComparedWithMain && j.ComparedWithMain
		}
	}
	v.ComparedWithMain = v.ComparedWithMain && judged > 0
	if judged == 0 && len(stuck) == 0 {
		v.Summary = "No tests for what changed"
		return
	}
	parts := stuck
	if judged > 0 {
		parts = append(parts, counted(v))
	}
	v.Summary = strings.Join(parts, "; ")
}

func counted(v *core.Verdict) string {
	n := v.Counts
	var out string
	switch whole := brokenJob(v); {
	case n.Broken == 0:
		out = fmt.Sprintf("%s passed", tests(n.Passed))
	case whole != "":
		out = whole
	default:
		out = fmt.Sprintf("%d of %s broke", n.Broken, tests(n.Total))
	}
	for _, c := range []struct {
		n    int
		text string
	}{{n.Flaky, "flaky"}, {n.AlreadyBroken, "already broken on main"}, {n.Missing, "missing"}} {
		if c.n > 0 {
			out += fmt.Sprintf(", %d %s", c.n, c.text)
		}
	}
	if !v.ComparedWithMain {
		out += ", nothing to compare with yet"
	}
	return out
}

// brokenJob speaks for a job that failed as a whole, when nothing else broke.
func brokenJob(v *core.Verdict) string {
	for _, j := range v.Jobs {
		i := slices.IndexFunc(j.Cases, func(c core.TestCase) bool { return c.WholeJob && c.Result == core.CaseBroken })
		if i >= 0 && v.Counts.Broken == 1 {
			return j.Job + " failed as a whole"
		}
	}
	return ""
}

func tests(n int) string {
	return fmt.Sprintf("%d %s", n, cmp.Or(map[int]string{1: "test"}[n], "tests"))
}

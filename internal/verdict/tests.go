package verdict

import (
	"encoding/json"

	"bento/internal/core"
)

// Bounds on the cases of one JobTests, in bytes of JSON. A report can name one long
// class or file in every case, so its own size is no bound.
const (
	maxNames = 6 << 20
	maxTexts = 6 << 20 // messages, details and files
)

var results = map[result]string{passed: core.CasePassed, failed: core.CaseFailed, skipped: core.CaseSkipped}

// Pending is what can be said about the cases of a run that still goes on.
func Pending(run core.JobRun, pair []core.JobRun) core.JobTests {
	return core.JobTests{Run: run, Report: core.ReportPending, Cases: []core.ReportCase{}, Runs: ids(pair)}
}

// Tests is what a run says about each case, next to the results of main and to the
// other run of its verdict. Both may be nil. Nothing in it is judged.
func Tests(run core.JobRun, r Report, main *core.MainJob, other *Report, pair []core.JobRun) core.JobTests {
	out := core.JobTests{Run: run, Report: r.state(run), Runs: ids(pair)}
	files := r.unclaimed()
	for _, f := range files[:min(len(files), maxJobFiles)] {
		out.Files = append(out.Files, f.Name)
	}
	out.MoreFiles = len(files) - len(out.Files)
	onMain := mainCases(main)
	if len(onMain) > 0 {
		out.Main = &core.MainCheck{At: main.At}
	}
	var all []core.ReportCase
	total := 0.0
	for _, id := range r.order {
		if id == wholeJob {
			continue // the exit code and the problem of the run say it
		}
		c := r.cases[id]
		one := core.ReportCase{CaseID: id, Result: results[c.result], Seconds: c.seconds, Message: c.message, Details: c.details, Files: c.files}
		if c.entries > 1 {
			one.Entries = c.entries
		}
		if out.Main != nil {
			one.Main, one.MainSeconds = onMain.says(id)
		}
		if other != nil && other.junit {
			one.Other = other.says(id)
		}
		if c.seconds != nil {
			total += *c.seconds
			out.Seconds = &total
		}
		count(&out.Counts, c.result)
		if id == overflow {
			out.MoreCases = c.entries
		}
		all = append(all, one)
	}
	left := 0
	out.Cases, left, out.Shortened = fit(all)
	out.MoreCases += left
	return out
}

func (r Report) state(run core.JobRun) string {
	switch {
	case r.junit:
		return core.ReportRead
	case r.stored:
		return core.ReportUnreadable
	case run.ReportRef != "":
		return core.ReportGone
	}
	return core.ReportNone
}

func ids(runs []core.JobRun) []string {
	var out []string
	for _, r := range runs {
		out = append(out, r.ID)
	}
	return out
}

func count(n *core.ReportCounts, r result) {
	n.Total++
	switch r {
	case passed:
		n.Passed++
	case failed:
		n.Failed++
	default:
		n.Skipped++
	}
}

// says is what a run says about a case. A case beyond the bound may be there.
func (r Report) says(id core.CaseID) string {
	if c, ok := r.cases[id]; ok {
		return results[c.result]
	}
	if r.cut {
		return ""
	}
	return core.CaseAbsent
}

type mainCase struct {
	says    string
	seconds *float64
}

type casesOfMain map[core.CaseID]mainCase

// mainCases is empty when main had no report, because then it says nothing about
// any case.
func mainCases(main *core.MainJob) casesOfMain {
	if main == nil {
		return nil
	}
	out := casesOfMain{}
	for says, cases := range map[string][]core.MainCase{core.CasePassed: main.Passed, core.CaseFailed: main.Failed, core.CaseSkipped: main.Skipped} {
		for _, c := range cases {
			if c.CaseID != wholeJob {
				out[c.CaseID] = mainCase{says, c.Seconds}
			}
		}
	}
	return out
}

func (m casesOfMain) says(id core.CaseID) (string, *float64) {
	if c, ok := m[id]; ok {
		return c.says, c.seconds
	}
	if _, cut := m[overflow]; cut {
		return "", nil
	}
	return core.CaseAbsent, nil
}

// fit leaves out what makes the answer too large: first the texts of some cases,
// then whole ones. Failed cases have the first choice.
func fit(all []core.ReportCase) (kept []core.ReportCase, left int, shortened bool) {
	names, texts := maxNames, maxTexts
	gone := make([]bool, len(all))
	for _, failures := range []bool{true, false} {
		for i, c := range all {
			if (c.Result == core.CaseFailed) != failures {
				continue
			}
			bare := c
			bare.Message, bare.Details, bare.Files = "", "", nil
			size := encoded(bare)
			if size > names {
				gone[i] = true
				continue
			}
			names -= size
			if more := encoded(c) - size; more <= texts {
				texts -= more
			} else {
				all[i], shortened = bare, true
			}
		}
	}
	kept = make([]core.ReportCase, 0, len(all))
	for i, c := range all {
		if !gone[i] {
			kept = append(kept, c)
		}
	}
	return kept, len(all) - len(kept), shortened
}

func encoded(c core.ReportCase) int {
	raw, _ := json.Marshal(c) // of plain values, so it cannot fail
	return len(raw) + len(",")
}

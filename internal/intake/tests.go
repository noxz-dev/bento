package intake

import (
	"fmt"
	"slices"
	"strings"

	"bento/internal/core"
)

const (
	testsHeading = "**Tests:** "
	testsEnded   = "ended" // stands for the hash of a status of the tests and equals none
)

// testsReport is the second status of a pull request: what the tests say about
// its newest commit. An old green one must not outlive a push, so it says that a
// verdict is pending unless there is one on exactly this commit. ok is false when
// there is nothing to say.
func (p *pass) testsReport(pl *pull, st *core.Status) (r core.PRReport, ok bool) {
	g, had := pl.group, testsReported(pl)
	r.Name = core.StatusTests
	if g != nil {
		r.URL = p.envURL(g.name)
	}
	switch {
	case g == nil:
		r.State, r.Summary, ok = core.StatusNotApplicable, "No environment", had && pl.State == core.PROpen // endTests ends a closed one
	case g.gone:
	case g.env == nil:
		r.State, r.Summary, ok = core.StatusPending, "There is no environment yet", had
	case st == nil:
	case st.Tests == nil:
		r.State, r.Summary, ok = core.StatusNotApplicable, "No job tests this environment", had
	case !holds(st, pl):
		r.State, r.Summary, ok = core.StatusPending, "The newest commit is not deployed yet", true
	default:
		r.State, r.Summary, ok = core.StatusPending, st.Tests.Summary, true
		switch st.Tests.State {
		case core.TestsPassed:
			r.State = core.StatusSucceeded
		case core.TestsFailed:
			r.State = core.StatusFailed
		}
	}
	r.Summary = oneLine(r.Summary)
	return r, ok
}

// holds reports whether the newest revision has the newest commit of the pull request.
func holds(st *core.Status, pl *pull) bool {
	return slices.ContainsFunc(st.Members, func(m core.Member) bool { return m.PRKey == pl.PRKey && m.Head == pl.Head })
}

// testsReported tells whether the pull request got a status of its tests. The
// comments count too, because the store may have been lost.
func testsReported(pl *pull) bool {
	return pl.rec.LastTests != "" || slices.ContainsFunc(pl.comments, func(c core.PRComment) bool {
		return lastLine(c.Text) == reportSignature && strings.Contains(c.Text, "\n"+testsHeading)
	})
}

func (p *pass) postTests(pl *pull, r core.PRReport) error {
	hash := reportHash(pl, r)
	if hash == pl.rec.LastTests {
		return nil
	}
	if err := p.Provider.Report(p.ctx, pl.PRKey, r); err != nil {
		return err
	}
	pl.change(func(rec *core.PRRecord) { rec.LastTests, rec.TestsPending = hash, r.State == core.StatusPending })
	return p.saveRecord(p.ctx, pl)
}

// endTests takes a pending status back from a closed pull request that no
// environment holds any more, because no verdict will follow. A verdict stays.
func (p *pass) endTests(r core.PRRecord) error {
	if !r.TestsPending || r.ClosedAt.IsZero() {
		return nil
	}
	if e := p.byID[r.Env]; e != nil {
		if _, held := e.Layers.Members[r.PRKey.String()]; held {
			return nil
		}
	}
	err := p.Provider.Report(p.ctx, r.PRKey, core.PRReport{
		Name: core.StatusTests, State: core.StatusNotApplicable, Summary: "The pull request was closed before its tests ended",
	})
	if err != nil {
		return err
	}
	return p.Store.UpdatePRRecord(p.ctx, r.PRKey, func(r *core.PRRecord) { r.LastTests, r.TestsPending = testsEnded, false })
}

// shownCases is how many cases of each result a comment lists.
var shownCases = []struct {
	result, text string
	most         int
}{
	{core.CaseBroken, "broken", 10},
	{core.CaseFlaky, "flaky", 5},
	{core.CaseAlreadyBroken, "already broken on main", 5},
}

// testsText is the part of the comment about the tests. A branch controls the
// names, the messages and the reasons, so they appear only as code.
func testsText(v *core.Verdict, url string) string {
	if v == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n" + testsHeading)
	if v.State == core.TestsRunning { // the status says how far they are
		b.WriteString("they are running.")
		return b.String()
	}
	stuck := slices.ContainsFunc(v.Jobs, func(j core.TestJob) bool { return j.State == core.TestsCouldNotRun })
	if stuck {
		b.WriteString(code(oneLine(v.Summary)))
	} else {
		b.WriteString(sentence(v.Summary))
	}
	left, shown := 0, false
	for _, kind := range shownCases {
		n := 0
		for _, j := range v.Jobs {
			for _, c := range j.Cases {
				if c.Result != kind.result {
					continue
				}
				if n++; n > kind.most {
					left++
					continue
				}
				shown = true
				fmt.Fprintf(&b, "\n- %s: %s", kind.text, code(c.CaseID.String()))
				if len(v.Jobs) > 1 {
					b.WriteString(" in " + code(j.Job))
				}
				if line, _, _ := strings.Cut(c.Message, "\n"); strings.TrimSpace(line) != "" {
					b.WriteString(": " + code(oneLine(line)))
				}
			}
		}
	}
	for _, j := range v.Jobs {
		left += j.MoreCases
	}
	if left > 0 {
		fmt.Fprintf(&b, "\n- and %d more", left)
	}
	if shown || left > 0 {
		fmt.Fprintf(&b, "\n\nLogs, screenshots and other files of these tests are on [the page of the environment](%s).", url)
	}
	return b.String()
}

package cli

import (
	"strings"
	"testing"

	"bento/internal/core"
)

func TestTheTestsRunAgain(t *testing.T) {
	broken := core.Verdict{
		Revision: 3, State: core.TestsFailed, Summary: "1 of 2 tests broke",
		Jobs: []core.TestJob{{Job: "e2e", MoreCases: 4, Cases: []core.TestCase{
			{CaseID: core.CaseID{Class: "cart", Name: "pays\x1b[31m"}, Result: core.CaseBroken, Message: "expected 3\nat line 5", Run: "r7", Files: []string{"shots/pays.png"}},
		}}},
	}
	f := setup(t)
	f.ops.Set("Retest", core.Verdict{Revision: 3, State: core.TestsWaiting, Summary: "Waiting"})
	f.ops.Set("Describe", core.Status{Summary: core.Summary{Name: "a"}, Tests: &broken})
	out := f.run(1, "test", "a")
	contains(t, out, "Tests failed: 1 of 2 tests broke", "broken  cart", "pays", ": expected 3 (e2e, run r7)", "file: shots/pays.png", "and 4 more in e2e")
	if strings.Contains(out, "\x1b") || strings.Contains(out, "line 5") {
		t.Errorf("printed %q", out)
	}
	contains(t, f.err.String(), "The tests of revision 3 run again", "Waiting.")
	contains(t, f.run(0, "describe", "a"), "Tests failed: 1 of 2 tests broke")

	contains(t, f.run(0, "test", "a", "--no-wait"), "Tests waiting")
	f.ops.Set("Describe", core.Status{Summary: core.Summary{Name: "a"}})
	f.run(1, "test", "a")
	contains(t, f.err.String(), "no job tests the newest revision of a any more")
}

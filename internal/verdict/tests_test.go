package verdict_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"bento/internal/core"
	"bento/internal/verdict"
)

func timed(name, time string) string {
	return fmt.Sprintf(`<testcase classname="c" name=%q time=%q/>`, name, time)
}

func TestTimes(t *testing.T) {
	for in, want := range map[string]float64{
		"0": 0, "0.000": 0, "1.25": 1.25, " 3 ": 3, "1e-3": 0.001, "1,234.5": 1234.5, "12,345": 12345,
		"": -1, "fast": -1, "-1": -1, "NaN": -1, "Inf": -1, "+Infinity": -1, "1e300": -1, "1e999": -1, "604801": -1, "0,123": -1, "1,2": -1, "1.234,5": -1, "1,234,5": -1,
	} {
		got := verdict.Tests(run("1", 0), verdict.Read(run("1", 0), "junit.xml", suite(timed("a", in))), nil, nil, nil)
		if s := got.Cases[0].Seconds; (s == nil) != (want < 0) || s != nil && *s != want || (got.Seconds == nil) != (s == nil) {
			t.Errorf("time %q: %v, want %v", in, s, want)
		}
	}
}

func TestTests(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	here := verdict.Read(run("1", 1), "report.tar", archive(t, "junit.xml", string(suite(
		timed("same", "2"), bad("same on main"), bad("flaky"), skip("skipped"), timed("new", "1"), ok("twice"), bad("twice"),
		`<testcase classname="c" name="a trace"><failure message="no luck">no luck&#10;	at line 1&#10;	at line 2</failure><system-out>[[ATTACHMENT|a.png]]</system-out></testcase>`,
	)), "a.png", "1", "server.log", "1"))
	main := verdict.Main(verdict.Read(run("m", 1), "junit.xml", suite(timed("same", "0.5"), bad("same on main"), ok("flaky"), skip("skipped"), ok("twice"), ok("a trace"))))
	main.At = at
	other := verdict.Read(run("2", 0), "junit.xml", suite(ok("same"), bad("same on main"), ok("flaky"), skip("skipped"), ok("new"), ok("twice")))

	got := verdict.Tests(run("1", 1), here, &main, &other, []core.JobRun{run("1", 1), run("2", 0)})
	want := []core.ReportCase{
		{CaseID: id("same"), Result: "passed", Seconds: new(2.0), Main: "passed", MainSeconds: new(0.5), Other: "passed"},
		{CaseID: id("same on main"), Result: "failed", Message: "no same on main", Main: "failed", Other: "failed"},
		{CaseID: id("flaky"), Result: "failed", Message: "no flaky", Main: "passed", Other: "passed"},
		{CaseID: id("skipped"), Result: "skipped", Main: "skipped", Other: "skipped"},
		{CaseID: id("new"), Result: "passed", Seconds: new(1.0), Main: "absent", Other: "passed"},
		{CaseID: id("twice"), Result: "failed", Message: "no twice", Entries: 2, Main: "passed", Other: "passed"},
		{CaseID: id("a trace"), Result: "failed", Message: "no luck", Details: "no luck\n    at line 1\n    at line 2", Files: []string{"a.png"}, Main: "passed", Other: "absent"},
	}
	for i, c := range got.Cases {
		if i >= len(want) || !reflect.DeepEqual(c, want[i]) {
			t.Errorf("case %d: %+v", i, c)
		}
	}
	if got.Report != core.ReportRead || got.Counts != (core.ReportCounts{Total: 7, Passed: 2, Failed: 4, Skipped: 1}) || *got.Seconds != 3 ||
		!got.Main.At.Equal(at) || !slices.Equal(got.Files, []string{"server.log"}) || !slices.Equal(got.Runs, []string{"1", "2"}) || got.MoreCases != 0 || got.Shortened {
		t.Errorf("the report: %+v", got)
	}
}

func TestTestsWithoutSomethingToCompare(t *testing.T) {
	here := verdict.Read(run("1", 0), "junit.xml", suite(ok("a")))
	crashed := verdict.Read(run("2", 1), "", nil)
	main := verdict.Main(crashed)
	got := verdict.Tests(run("1", 0), here, &main, &crashed, nil)
	if c := got.Cases[0]; got.Main != nil || c.Main != "" || c.Other != "" {
		t.Errorf("compared with runs that had no report: %+v", got)
	}
}

func TestTestsWithoutAReport(t *testing.T) {
	stored := run("1", 1)
	stored.ReportRef = "x/junit.xml"
	timeout := core.JobRun{ID: "1", State: core.JobTimeout, ReportRef: "x"}
	tests := []struct {
		run          core.JobRun
		file, report string
		want         string
		total        int
	}{
		{run("1", 1), "", "", core.ReportNone, 0},
		{stored, "", "", core.ReportGone, 0},
		{stored, "junit.xml", "<testsuite><testcase>", core.ReportUnreadable, 0},
		{stored, "report-not-kept.txt", "too large", core.ReportUnreadable, 0},
		{stored, "junit.xml", "<testsuites/>", core.ReportRead, 0},
		{stored, "junit.xml", string(suite(ok("a"))), core.ReportRead, 1}, // what the exit code says is no case
		{timeout, "junit.xml", string(suite(ok("a"))), core.ReportRead, 1},
	}
	for _, tt := range tests {
		got := verdict.Tests(tt.run, verdict.Read(tt.run, tt.file, []byte(tt.report)), nil, nil, nil)
		if got.Report != tt.want || got.Counts.Total != tt.total || got.Cases == nil || len(got.Cases) != tt.total {
			t.Errorf("%s %q: %+v", tt.file, tt.report, got)
		}
	}
}

func TestTestsAreBounded(t *testing.T) {
	tests := func(raw []byte) core.JobTests {
		return verdict.Tests(run("1", 1), verdict.Read(run("1", 1), "junit.xml", raw), nil, nil, nil)
	}
	var many []string
	for i := range 10_003 {
		many = append(many, ok(fmt.Sprint("n", i)))
	}
	got := tests(suite(append(many, bad("late"))...))
	last := got.Cases[len(got.Cases)-1]
	if len(got.Cases) != 10_001 || got.MoreCases != 4 || got.Shortened || last.Result != core.CaseFailed || last.Entries != 4 || got.Counts.Failed != 1 {
		t.Errorf("too many cases: %d, %d more, the last is %+v", len(got.Cases), got.MoreCases, last)
	}

	// Every case has a long message, and the class of the suite in characters that
	// JSON writes with six.
	many = nil
	text := strings.Repeat("<", 1000)
	for i := range 9000 {
		many = append(many, fmt.Sprintf(`<testcase name="n%d"><skipped>%s</skipped></testcase>`, i, "<![CDATA["+text+"]]>"))
	}
	raw := `<testsuite name="` + strings.Repeat("&lt;", 200) + `">` + strings.Join(many, "") + `<testcase name="late"><failure message="it broke"/></testcase></testsuite>`
	got = tests([]byte(raw))
	answer, err := json.Marshal(got)
	if err != nil || len(answer) > 13<<20 {
		t.Errorf("the answer has %d bytes, %v", len(answer), err)
	}
	last = got.Cases[len(got.Cases)-1]
	if !got.Shortened || got.MoreCases == 0 || len(got.Cases)+got.MoreCases != 9001 || got.Counts.Total != 9001 || last.Name != "late" || last.Message != "it broke" {
		t.Errorf("%d cases, %d more, shortened %v, the last is %+v", len(got.Cases), got.MoreCases, got.Shortened, last)
	}
}

func TestPair(t *testing.T) {
	auto := func(id string, state string, exit *int) core.JobRun {
		return core.JobRun{ID: id, Component: "e2e", Revision: 3, Attempt: 1, Automatic: true, State: state, ExitCode: exit}
	}
	first, second, third := auto("1", core.JobFailed, new(1)), auto("2", core.JobRunning, nil), auto("3", core.JobFailed, new(1))
	cancelled, stuck := auto("x", core.JobCancelled, new(137)), auto("s", core.JobFailed, nil)
	byHand, earlier, smoke := first, first, first
	byHand.ID, byHand.Automatic = "h", false
	earlier.ID, earlier.Attempt = "e", 0
	smoke.ID, smoke.Component = "k", "smoke"
	all := []core.JobRun{third, byHand, second, smoke, first, stuck, cancelled, earlier} // newest first
	for _, tt := range []struct {
		run  core.JobRun
		want string
	}{{first, "1 2"}, {second, "1 2"}, {third, ""}, {byHand, ""}, {cancelled, ""}, {stuck, ""}, {earlier, "e"}, {smoke, "k"}} {
		got := []string{}
		for _, r := range verdict.Pair(tt.run, all) {
			got = append(got, r.ID)
		}
		if strings.Join(got, " ") != tt.want {
			t.Errorf("the runs beside %s: %q, want %q", tt.run.ID, got, tt.want)
		}
	}
}

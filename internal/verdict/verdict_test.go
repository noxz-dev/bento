package verdict_test

import (
	"archive/tar"
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"bento/internal/core"
	"bento/internal/verdict"
)

func run(id string, exit int) core.JobRun {
	state := core.JobSucceeded
	if exit != 0 {
		state = core.JobFailed
	}
	return core.JobRun{ID: id, State: state, ExitCode: &exit}
}

func suite(cases ...string) []byte {
	return []byte(`<?xml version="1.0" encoding="UTF-8"?><testsuite name="s">` + strings.Join(cases, "") + `</testsuite>`)
}

func ok(name string) string { return fmt.Sprintf(`<testcase classname="c" name=%q/>`, name) }
func bad(name string) string {
	return fmt.Sprintf(`<testcase classname="c" name=%q><failure message="no %s"/></testcase>`, name, name)
}
func skip(name string) string {
	return fmt.Sprintf(`<testcase classname="c" name=%q><skipped/></testcase>`, name)
}

func id(name string) core.CaseID { return core.CaseID{Class: "c", Name: name} }

// lines writes a verdict as one line for each case that did not pass.
func lines(j core.TestJob) []string {
	out := []string{}
	for _, c := range j.Cases {
		s := c.Result + " " + c.CaseID.String()
		if c.New {
			s += " (new)"
		}
		out = append(out, s)
	}
	return out
}

func TestRead(t *testing.T) {
	tests := []struct {
		name   string
		file   string
		report string
		run    core.JobRun
		want   []string // cases that failed, on a main that knows nothing
		total  int
	}{
		{"one suite", "junit.xml", string(suite(ok("a"), bad("b"))), run("1", 1), []string{"c b"}, 2},
		{"many suites, nested", "junit.xml", `<testsuites><testsuite name="x"><testsuite name="y"><testcase name="a"><error>boom</error></testcase></testsuite><testcase name="a"/></testsuite></testsuites>`, run("1", 1), []string{"y a"}, 2},
		{"a nested suite without a name", "junit.xml", `<testsuite name="x"><testsuite><testcase name="a"><failure/></testcase></testsuite></testsuite>`, run("1", 1), []string{"x a"}, 1},
		{"properties and output between", "junit.xml", `<testsuite name="x"><properties><property name="testcase"/></properties><testcase name="a"><system-out>&lt;failure/&gt;</system-out></testcase><system-err>x</system-err></testsuite>`, run("1", 0), nil, 1},
		{"skipped", "junit.xml", string(suite(ok("a"), skip("b"))), run("1", 0), nil, 2},
		{"a name twice, the failure counts", "junit.xml", string(suite(ok("a"), bad("a"), ok("a"), skip("a"))), run("1", 1), []string{"c a"}, 1},
		{"failures, but exit code 0", "junit.xml", string(suite(bad("a"))), run("1", 0), []string{"c a"}, 1},
		{"all passed, but exit code 3", "junit.xml", string(suite(ok("a"))), run("1", 3), []string{"the whole job"}, 2},
		{"all passed, but out of time", "junit.xml", string(suite(ok("a"))), core.JobRun{ID: "1", State: core.JobTimeout}, []string{"the whole job"}, 2},
		{"no report, failed", "", "", run("1", 1), []string{"the whole job"}, 1},
		{"no report, succeeded", "", "", run("1", 0), nil, 1},
		{"no cases", "junit.xml", `<testsuites/>`, run("1", 0), nil, 1},
		{"not XML", "report.txt", "all is well", run("1", 1), []string{"the whole job"}, 1},
		{"other XML", "coverage.xml", `<coverage><testcase name="a"/></coverage>`, run("1", 1), []string{"the whole job"}, 1},
		{"cut in the middle", "junit.xml", `<testsuite><testcase name="a"/><testcase name="b">`, run("1", 1), []string{"the whole job"}, 1},
		{"empty", "junit.xml", "", run("1", 1), []string{"the whole job"}, 1},
		{"a namespace", "junit.xml", `<testsuite xmlns="urn:x" name="s"><testcase name="a"/></testsuite>`, run("1", 0), nil, 1},
		{"another encoding", "junit.xml", "<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?><testsuite><testcase name=\"pr\xfcfen\"><failure/></testcase></testsuite>", run("1", 1), []string{"pr\uFFFDfen"}, 1},
		{"an entity from outside", "junit.xml", `<!DOCTYPE x [<!ENTITY e SYSTEM "file:///etc/passwd">]><testsuite><testcase name="&e;"/></testsuite>`, run("1", 1), []string{"the whole job"}, 1},
		{"white space and control characters in a name", "junit.xml", "<testsuite><testcase name=\"a&#10;b\u202e  c\x1b[31m&#x1b;[0m&#0;\"><failure/></testcase></testsuite>", run("1", 1), []string{"a b c\uFFFD"}, 1},
		{"no name", "junit.xml", `<testsuite><testcase><failure/></testcase></testsuite>`, run("1", 1), []string{"a case without a name"}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := verdict.Judge("e2e", nil, verdict.Read(tt.run, tt.file, []byte(tt.report)))
			var failed []string
			for _, c := range got.Cases {
				failed = append(failed, c.CaseID.String())
			}
			if !slices.Equal(failed, tt.want) || got.Counts.Total != tt.total {
				t.Errorf("failed %q of %d, want %q of %d", failed, got.Counts.Total, tt.want, tt.total)
			}
		})
	}
}

func TestMessages(t *testing.T) {
	report := `<testsuite>
<testcase name="attribute"><failure message="want 1&#10;  got	2">trace</failure></testcase>
<testcase name="text"><error type="X"><![CDATA[
  panic: gone
	at main.go:3
]]></error></testcase>
<testcase name="colours"><failure>` + "\x1b[31mred\x1b[0m #x1B[1mbold" + `</failure></testcase>
<testcase name="long"><failure message="` + strings.Repeat("é", 5000) + `"/></testcase>
</testsuite>`
	got := verdict.Judge("e2e", nil, verdict.Read(run("7", 1), "junit.xml", []byte(report)))
	want := map[string]string{"attribute": "want 1\ngot 2", "text": "panic: gone\nat main.go:3", "colours": "red bold", "long": strings.Repeat("é", 999) + "…"}
	if len(got.Cases) != len(want) {
		t.Fatalf("%d cases", len(got.Cases))
	}
	for _, c := range got.Cases {
		if c.Message != want[c.Name] || c.Run != "7" {
			t.Errorf("%s: %q from run %s", c.Name, c.Message, c.Run)
		}
	}
}

func TestTar(t *testing.T) {
	pack := func(files map[string]string) []byte {
		var buf bytes.Buffer
		w := tar.NewWriter(&buf)
		for name, body := range files {
			if err := w.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))}); err != nil {
				t.Fatal(err)
			}
			w.Write([]byte(body))
		}
		w.Close()
		return buf.Bytes()
	}
	raw := pack(map[string]string{"unit/a.xml": string(suite(ok("a"))), "B.XML": string(suite(bad("b"))), "log.txt": "x", "coverage.xml": "<coverage/>"})
	got := verdict.Judge("e2e", nil, verdict.Read(run("1", 1), "report.tar", raw))
	if got.Counts.Total != 2 || !slices.Equal(lines(got), []string{"broken c b (new)"}) {
		t.Errorf("%+v", got)
	}
	raw = pack(map[string]string{
		"chromium.xml": `<testsuite name="c" hostname="chromium">` + ok("a") + `</testsuite>`,
		"firefox.xml":  `<testsuite name="c" hostname="firefox">` + bad("a") + `</testsuite>`,
	})
	got = verdict.Judge("e2e", nil, verdict.Read(run("1", 1), "report.tar", raw))
	if got.Counts.Total != 2 || !slices.Equal(lines(got), []string{"broken [firefox] c a (new)"}) {
		t.Errorf("one report for each browser: %+v", got)
	}
	// Whatever is broken or claims a size it does not have ends in one case.
	for name, raw := range map[string][]byte{"cut": raw[:700], "noise": bytes.Repeat([]byte{0xff}, 5000), "nothing": nil} {
		if got := verdict.Judge("e2e", nil, verdict.Read(run("1", 1), "report.tar", raw)); got.State != core.TestsFailed {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// TestSeveralBrowsers uses the form in which Playwright writes its projects.
func TestSeveralBrowsers(t *testing.T) {
	on := func(host string, cases ...string) string {
		return fmt.Sprintf(`<testsuite name="c" hostname=%q>%s</testsuite>`, host, strings.Join(cases, ""))
	}
	read := func(suites ...string) verdict.Report {
		return verdict.Read(run("1", 1), "junit.xml", []byte("<testsuites>"+strings.Join(suites, "")+"</testsuites>"))
	}
	other := func(name string) string { return fmt.Sprintf(`<testcase classname="d" name=%q/>`, name) }
	tests := []struct {
		name  string
		main  verdict.Report
		here  verdict.Report
		want  []string
		total int
	}{
		{"one of them fails", read(on("chromium", ok("a")), on("firefox", ok("a"))), read(on("chromium", ok("a")), on("firefox", bad("a"))),
			[]string{"broken [firefox] c a"}, 2},
		{"another one fails on main", read(on("chromium", bad("a")), on("firefox", ok("a"))), read(on("chromium", bad("a")), on("firefox", bad("a"))),
			[]string{"broken [firefox] c a", "already_broken [chromium] c a"}, 2},
		{"a test for one of them", read(on("chromium", ok("a"), ok("b")), on("firefox", ok("a"))), read(on("chromium", ok("a"), bad("b")), on("firefox", ok("a"))),
			[]string{"broken [chromium] c b"}, 3},
		{"a project without a name", read(on("", ok("a")), on("firefox", ok("a"))), read(on("", bad("a")), on("firefox", ok("a"))),
			[]string{"broken c a"}, 2},
		{"the machine in another container", read(on("3f2a", ok("a"))), read(on("9c1d", bad("a"))),
			[]string{"broken c a"}, 1},
		{"beside another tool", read(on("3f2a", other("x")), on("chromium", ok("a")), on("firefox", ok("a"))), read(on("9c1d", other("x")), on("chromium", ok("a")), on("firefox", bad("a"))),
			[]string{"broken [firefox] c a"}, 3},
		{"twice on one machine", read(on("3f2a", ok("a"), ok("a"))), read(on("9c1d", ok("a"), bad("a"))),
			[]string{"broken c a"}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			main := verdict.Main(tt.main)
			got := verdict.Judge("e2e", &main, tt.here, tt.here)
			if !slices.Equal(lines(got), tt.want) || got.Counts.Total != tt.total || got.Counts.New+got.Counts.Missing != 0 {
				t.Errorf("%q, %+v", lines(got), got.Counts)
			}
		})
	}
}

func TestBounds(t *testing.T) {
	long := strings.Repeat("n", 5000)
	got := verdict.Judge("e2e", nil, verdict.Read(run("1", 1), "junit.xml", suite(bad(long+"1"), bad(long+"2"))))
	if got.Counts.Broken != 2 || got.Cases[0].CaseID == got.Cases[1].CaseID {
		t.Errorf("long names were mixed up: %+v", got.Counts)
	}
	for _, c := range got.Cases {
		if n := utf8.RuneCountInString(c.Name); n > 200 {
			t.Errorf("a name of %d characters", n)
		}
	}

	var many []string
	for i := range 10_500 {
		many = append(many, ok(fmt.Sprint("p", i)))
	}
	passing := verdict.Read(run("1", 0), "junit.xml", suite(many...))
	main := verdict.Main(passing)
	if got := verdict.Judge("e2e", &main, passing); got.State != core.TestsPassed || got.Counts.Total != 10_001 || got.Counts.Missing != 0 {
		t.Errorf("%s %+v", got.State, got.Counts)
	}
	got = verdict.Judge("e2e", &main, verdict.Read(run("1", 1), "junit.xml", suite(append(many, bad("late"))...)))
	if got.State != core.TestsFailed || got.Counts.Broken != 1 {
		t.Errorf("a failure beyond the bound was lost: %s %+v", got.State, got.Counts)
	}

	many = nil
	for i := range 300 {
		many = append(many, bad(fmt.Sprint("b", i)))
	}
	got = verdict.Judge("e2e", nil, verdict.Read(run("1", 1), "junit.xml", suite(many...)))
	if got.Counts.Broken != 300 || len(got.Cases) != 100 || got.MoreCases != 200 {
		t.Errorf("%d broken, %d shown, %d more", got.Counts.Broken, len(got.Cases), got.MoreCases)
	}

	start := time.Now()
	deep := strings.Repeat("<testsuite>", 300_000)
	verdict.Read(run("1", 1), "junit.xml", []byte(deep))
	verdict.Read(run("1", 1), "junit.xml", []byte("<testsuite><testcase><failure>"+strings.Repeat("<a>", 1_000_000)))
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("deep nesting took %s", took)
	}
}

func TestJudge(t *testing.T) {
	first := func(cases ...string) verdict.Report {
		exit := 0
		if strings.Contains(strings.Join(cases, ""), "<failure") {
			exit = 1
		}
		return verdict.Read(run("1", exit), "junit.xml", suite(cases...))
	}
	timeout := verdict.Read(core.JobRun{ID: "t", State: core.JobTimeout}, "junit.xml", suite(ok("a")))
	crash := verdict.Read(run("x", 2), "", nil)
	main := verdict.Main(first(ok("a"), ok("b"), bad("old"), skip("s")))
	if !slices.Equal(main.Passed, []core.MainCase{{CaseID: id("a")}, {CaseID: id("b")}}) || !slices.Equal(main.Failed, []core.MainCase{{CaseID: id("old")}}) || !slices.Equal(main.Skipped, []core.MainCase{{CaseID: id("s")}}) {
		t.Fatalf("main: %+v", main)
	}
	tests := []struct {
		name  string
		runs  []verdict.Report
		main  *core.MainJob
		again bool // after the first run
		state string
		want  []string
		count core.TestCounts
	}{
		{"all pass", []verdict.Report{first(ok("a"), ok("b"), ok("old"))}, &main, false, core.TestsPassed, []string{}, core.TestCounts{Total: 3, Passed: 3}},
		{"broken here", []verdict.Report{first(bad("a"), ok("b"), ok("old")), first(bad("a"), ok("b"), ok("old"))}, &main, true, core.TestsFailed, []string{"broken c a"}, core.TestCounts{Total: 3, Passed: 2, Broken: 1}},
		{"flaky", []verdict.Report{first(bad("a"), ok("b"), ok("old")), first(ok("a"), bad("b"), ok("old"))}, &main, true, core.TestsPassed, []string{"flaky c a", "flaky c b"}, core.TestCounts{Total: 3, Passed: 1, Flaky: 2}},
		{"already broken on main", []verdict.Report{first(ok("a"), ok("b"), bad("old"))}, &main, false, core.TestsPassed, []string{"already_broken c old"}, core.TestCounts{Total: 3, Passed: 2, AlreadyBroken: 1}},
		{"a new test that fails", []verdict.Report{first(ok("a"), ok("b"), ok("old"), bad("n")), first(ok("a"), ok("b"), ok("old"), bad("n"))}, &main, true, core.TestsFailed, []string{"broken c n (new)"}, core.TestCounts{Total: 4, Passed: 3, Broken: 1, New: 1}},
		{"skipped on main is not known there", []verdict.Report{first(ok("a"), ok("b"), ok("old"), bad("s"))}, &main, true, core.TestsFailed, []string{"broken c s (new)"}, core.TestCounts{Total: 4, Passed: 3, Broken: 1, New: 1}},
		{"missing", []verdict.Report{first(ok("a"), skip("old"))}, &main, false, core.TestsPassed, []string{}, core.TestCounts{Total: 2, Passed: 1, Skipped: 1, Missing: 1}},
		{"failed once and gone the second time", []verdict.Report{first(bad("a"), ok("b"), ok("old")), first(ok("b"), ok("old"))}, &main, true, core.TestsFailed, []string{"broken c a"}, core.TestCounts{Total: 3, Passed: 2, Broken: 1}},
		{"without results of main all is new", []verdict.Report{first(ok("a"), bad("old")), first(ok("a"), bad("old"))}, nil, true, core.TestsFailed, []string{"broken c old (new)"}, core.TestCounts{Total: 2, Passed: 1, Broken: 1, New: 2}},
		{"crashed at the start", []verdict.Report{crash, crash}, &main, true, core.TestsFailed, []string{"broken the whole job"}, core.TestCounts{Total: 1, Broken: 1, Missing: 3}},
		{"out of time once", []verdict.Report{timeout, first(ok("a"), ok("b"), ok("old"))}, &main, true, core.TestsPassed, []string{"flaky the whole job"}, core.TestCounts{Total: 4, Passed: 3, Flaky: 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := verdict.Again(tt.runs[0], tt.main); got != tt.again {
				t.Errorf("a second run: %v", got)
			}
			got := verdict.Judge("e2e", tt.main, tt.runs...)
			if got.State != tt.state || !slices.Equal(lines(got), tt.want) || got.Counts != tt.count {
				t.Errorf("%s %q %+v", got.State, lines(got), got.Counts)
			}
		})
	}
	if got := verdict.Main(first(bad("a")), first(ok("a"))); len(got.Failed) != 0 || len(got.Passed) != 1 {
		t.Errorf("a flaky case on main counts as broken there: %+v", got)
	}
	broken := verdict.Main(crash, crash)
	if got := verdict.Judge("e2e", &broken, crash); got.State != core.TestsPassed || verdict.Again(crash, &broken) {
		t.Errorf("a job that fails on main as a whole blocks: %+v", got)
	}
}

func TestConclude(t *testing.T) {
	job := func(state, reason string, n core.TestCounts, cases ...core.TestCase) core.TestJob {
		return core.TestJob{Job: "e2e", State: state, Reason: reason, Counts: n, Cases: cases, ComparedWithMain: true}
	}
	noMain := job(core.TestsPassed, "", core.TestCounts{Total: 3, Passed: 3, New: 3})
	noMain.ComparedWithMain = false
	tests := []struct {
		jobs    []core.TestJob
		state   string
		summary string
	}{
		{[]core.TestJob{job(core.TestsPassed, "", core.TestCounts{Total: 1, Passed: 1})}, core.TestsPassed, "1 test passed"},
		{[]core.TestJob{job(core.TestsPassed, "", core.TestCounts{Total: 40, Passed: 37, Flaky: 1, AlreadyBroken: 2, Missing: 4}), job(core.TestsSkipped, "", core.TestCounts{})}, core.TestsPassed, "37 tests passed, 1 flaky, 2 already broken on main, 4 missing"},
		{[]core.TestJob{job(core.TestsFailed, "", core.TestCounts{Total: 41, Passed: 39, Broken: 2})}, core.TestsFailed, "2 of 41 tests broke"},
		{[]core.TestJob{job(core.TestsFailed, "", core.TestCounts{Total: 1, Broken: 1}, core.TestCase{Result: core.CaseBroken, WholeJob: true})}, core.TestsFailed, "e2e failed as a whole"},
		{[]core.TestJob{job(core.TestsCouldNotRun, "its host was lost", core.TestCounts{}), job(core.TestsPassed, "", core.TestCounts{Total: 2, Passed: 2})}, core.TestsFailed, "e2e could not run: its host was lost; 2 tests passed"},
		{[]core.TestJob{job(core.TestsSkipped, "", core.TestCounts{})}, core.TestsPassed, "No tests for what changed"},
		{[]core.TestJob{noMain}, core.TestsPassed, "3 tests passed, nothing to compare with yet"},
	}
	for _, tt := range tests {
		v := core.Verdict{Jobs: tt.jobs}
		verdict.Conclude(&v)
		if v.State != tt.state || v.Summary != tt.summary {
			t.Errorf("%s: %q, want %s: %q", v.State, v.Summary, tt.state, tt.summary)
		}
	}
}

func FuzzRead(f *testing.F) {
	f.Add("junit.xml", suite(ok("a"), bad("b")))
	f.Add("report.tar", []byte("x"))
	f.Fuzz(func(t *testing.T, name string, raw []byte) {
		got := verdict.Judge("e2e", nil, verdict.Read(run("1", 1), name, raw))
		if got.State != core.TestsFailed {
			t.Errorf("exit code 1 gave %s", got.State)
		}
	})
}

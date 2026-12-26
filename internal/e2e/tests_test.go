package e2e_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"bento/internal/core"
)

// verdictOnAPullRequest breaks one check of the shop's suite on a branch, and
// repairs it. Main is tested before, so that there is something to compare with.
func (s *stack) verdictOnAPullRequest(t *testing.T) {
	const name, branch, broken = "verdict", "feature/verdict", "the page loads and names the API"
	s.watch(t, name)
	s.watch(t, core.MainEnvName)
	s.cli(t, "baseline", "verify")
	s.eventually(t, "main is tested", 2*settle, func() error {
		checks, err := s.admin.Timeline(s.ctx, nobody, core.AuditFilter{Type: "baseline", Limit: 1})
		if err != nil || len(checks) == 0 {
			return errors.Join(err, errors.New("the check goes on"))
		}
		if !strings.Contains(checks[0].Message, "are the new baseline") {
			t.Fatal(checks[0].Message)
		}
		return nil
	})

	page, err := os.ReadFile("../../examples/shop/frontend/index.html")
	if err != nil {
		t.Fatal(err)
	}
	at := s.push(t, "frontend", branch, map[string]string{"index.html": strings.Replace(string(page), "<title>Example shop", "<title>Nothing here", 1)})
	n := s.openPR(t, "frontend", branch, "[env:"+name+"] A new title", "ada")
	s.find(t, name)
	st := s.ready(t, name, commits{"frontend": at})
	s.testsSay(t, n, "failed", "1 of 9 tests broke")
	v := s.tested(t, name, st.Revision)
	if v.State != core.TestsFailed || !v.ComparedWithMain || len(v.Jobs) != 1 || len(v.Jobs[0].Runs) != 2 || len(v.Jobs[0].Cases) != 1 {
		t.Fatalf("want one broken case after two runs, compared with main, got %+v", v)
	}
	if c := v.Jobs[0].Cases[0]; c.Name != broken || c.Result != core.CaseBroken || c.New || !strings.Contains(c.Message, "want the shop's page") {
		t.Errorf("the broken case is %+v", c)
	} else {
		s.answerKept(t, name, c)
		s.caseByCase(t, name, v.Jobs[0].Runs, c)
	}
	s.reported(t, n, "succeeded", "broken: `shop "+broken+"`") // the environment itself is fine
	if out := s.cli(t, "describe", name); !strings.Contains(out, broken) {
		t.Errorf("the status does not name the case:\n%s", out)
	}

	fixed := s.push(t, "frontend", branch, map[string]string{"index.html": string(page) + "<!-- fixed -->\n"})
	s.testsSay(t, n, "pending", "")
	st = s.ready(t, name, commits{"frontend": fixed})
	s.testsSay(t, n, "succeeded", "9 tests passed")
	if v := s.tested(t, name, st.Revision); v.State != core.TestsPassed || v.Counts.Passed != 9 || len(v.Jobs[0].Runs) != 1 {
		t.Errorf("after the fix: %+v", v)
	}
	// The status never went back from pending to the verdict on the commit before.
	pr, err := s.lab.PR(n)
	if err != nil {
		t.Fatal(err)
	}
	var states []string
	for _, status := range pr.Statuses {
		if status.Name == core.StatusTests {
			states = append(states, status.State)
		}
	}
	if got := strings.Join(slices.Compact(states), " "); got != "pending failed pending succeeded" {
		t.Errorf("the tests said %s", got)
	}

	if out := s.run(t, "", "test", name); out.code != 0 || !strings.Contains(out.stdout, "9 tests passed") {
		t.Errorf("tested again: %s", out)
	}
	s.destroy(t, name)
}

// answerKept downloads the page that the failed check got, over the command line
// and as the dashboard does.
func (s *stack) answerKept(t *testing.T, name string, c core.TestCase) {
	t.Helper()
	if len(c.Files) != 1 {
		t.Fatalf("the broken case names the files %q", c.Files)
	}
	to := filepath.Join(t.TempDir(), "answer.txt")
	s.cli(t, "job", "report", name, c.Run, "--file", c.Files[0], "--output", to)
	page, err := os.ReadFile(to)
	if err != nil || !strings.Contains(string(page), "<title>Nothing here") {
		t.Errorf("the file %s holds %q, %v", c.Files[0], page, err)
	}

	res, err := s.web.Get(s.server + "/api/v1/environments/" + name + "/jobs/" + c.Run + "/report/file?name=" + url.QueryEscape(c.Files[0]))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != http.StatusOK || !bytes.Equal(body, page) {
		t.Errorf("the dashboard got %s, %v: %q", res.Status, err, body)
	}
	if kind, how := res.Header.Get("Content-Type"), res.Header.Get("Content-Disposition"); strings.Contains(kind, "html") || !strings.HasPrefix(how, "attachment") {
		t.Errorf("a page of a branch is sent as %q, %q", kind, how)
	}
}

// caseByCase asks for the report of the first run as the page of the dashboard
// does. It says about the broken case what the verdict says, and adds the facts of
// main and of the second run.
func (s *stack) caseByCase(t *testing.T, name string, runs []string, broken core.TestCase) {
	t.Helper()
	got, err := s.admin.JobTests(s.ctx, nobody, name, runs[0])
	if err != nil {
		t.Fatal(err)
	}
	if got.Report != core.ReportRead || got.Counts != (core.ReportCounts{Total: 9, Passed: 8, Failed: 1}) || got.Seconds == nil || !slices.Equal(got.Runs, runs) || got.Main == nil || got.Main.At.IsZero() {
		t.Errorf("the report of the failed run is %+v", got)
	}
	for _, c := range got.Cases {
		if c.Seconds == nil || c.MainSeconds == nil || c.Main != core.CasePassed {
			t.Errorf("%s has no time, or is not compared with main: %+v", c.Name, c)
		}
		failed := c.CaseID == broken.CaseID
		if (c.Result == core.CaseFailed) != failed || (c.Other == core.CaseFailed) != failed {
			t.Errorf("%s %s here and %s in the second run", c.Name, c.Result, c.Other)
		}
		if failed && (c.Message != broken.Message || !slices.Equal(c.Files, broken.Files)) {
			t.Errorf("the broken case is %+v, and in the verdict %+v", c, broken)
		}
	}
}

// tested waits for the verdict on a revision.
func (s *stack) tested(t *testing.T, name string, revision int) core.Verdict {
	t.Helper()
	var v core.Verdict
	s.eventually(t, fmt.Sprintf("revision %d of %s is tested", revision, name), 2*settle, func() error {
		st, err := s.admin.Describe(s.ctx, nobody, name)
		if err != nil || st.Tests == nil {
			return errors.Join(err, errors.New("there is no verdict"))
		}
		if v = *st.Tests; !v.Final() || v.Revision != revision {
			return fmt.Errorf("revision %d is %s: %s", v.Revision, v.State, v.Summary)
		}
		return nil
	})
	return v
}

// testsSay waits for the second status of a pull request.
func (s *stack) testsSay(t *testing.T, number int, state, summary string) {
	t.Helper()
	s.eventually(t, fmt.Sprintf("the tests of pull request %d are %s", number, state), 2*settle+20*time.Second, func() error {
		pr, err := s.lab.PR(number)
		if err != nil {
			return err
		}
		if got := pr.Status(core.StatusTests); got.State != state || !strings.Contains(got.Description, summary) {
			return fmt.Errorf("%s: %s", got.State, got.Description)
		}
		return nil
	})
}

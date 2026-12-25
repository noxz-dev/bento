package e2e_test

import (
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"bento/internal/core"
	"bento/internal/provider/fakehost"
)

// featureInTwoRepositories tags pull requests in two repositories, uses the
// environment, and pushes once more.
func (s *stack) featureInTwoRepositories(t *testing.T) {
	const name = "gift-wrap"
	s.watch(t, name)
	prs, err := s.lab.OpenFeature(name, "", "[env]")
	if err != nil {
		t.Fatal(err)
	}
	at := commits{}
	for repo := range prs {
		if at[repo], err = s.lab.Host.Head(repo, "feature/"+name); err != nil {
			t.Fatal(err)
		}
	}
	s.find(t, name)
	st := s.ready(t, name, at)
	if len(st.Members) != 2 || st.Creator.ID != "ada@shop.example" {
		t.Errorf("want both pull requests as members and ada as the creator, got %+v created by %v", st.Members, st.Creator)
	}

	t.Run("both pull requests report it", func(t *testing.T) {
		for _, number := range prs {
			s.reported(t, number, "succeeded", st.URLs["app"])
		}
	})

	t.Run("its address needs a sign-in", func(t *testing.T) {
		a, err := s.request(t, http.MethodGet, st.URLs["app"]+"/", "", "")
		if err != nil || a.status != http.StatusFound || !strings.Contains(a.location, "/sign-in") {
			t.Errorf("without a session: status %d to %q, %v", a.status, a.location, err)
		}
		if page := s.visit(t, st.URLs["app"]+"/?from=test"); !strings.Contains(page, "<title>Example shop") {
			t.Errorf("after a sign-in in the browser the page is not the shop's:\n%s", page)
		}
		if a, err := s.request(t, http.MethodGet, st.URLs["app"]+"/api/orders", "", ""); err != nil || a.status != http.StatusUnauthorized {
			t.Errorf("the API without a session: status %d, %v", a.status, err)
		}
		if page := s.get(t, st, "/"); !strings.Contains(page, "<title>Example shop") {
			t.Errorf("with the test token the page is not the shop's:\n%s", page)
		}
	})

	t.Run("its end-to-end job passes", func(t *testing.T) { s.passes(t, name) })

	t.Run("a push replaces only its component", func(t *testing.T) {
		before := s.containers(t, st.ID)
		commit := s.push(t, "api", "feature/"+name, map[string]string{"VERSION": "7.7.7"})
		now := s.ready(t, name, commits{"api": commit})
		if v := s.apiVersion(t, now); v != "7.7.7" {
			t.Errorf("the API still answers as version %s", v)
		}
		after := s.containers(t, st.ID)
		for service, id := range before {
			if (service == "api") == (after[service] == id) {
				t.Errorf("%s: container %.12s before the push, %.12s after", service, id, after[service])
			}
		}
		if len(after) != len(before) {
			t.Errorf("services before %v, after %v", slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
		}
		s.reported(t, prs["api"], "succeeded", commit.Short())
	})
	s.destroy(t, name)
}

// reported waits until a pull request has the status and Bento's one comment
// contains the text.
func (s *stack) reported(t *testing.T, number int, state, contains string) {
	t.Helper()
	s.eventually(t, fmt.Sprintf("pull request %d reports %s", number, state), 20*time.Second, func() error {
		pr, err := s.lab.PR(number)
		if err != nil {
			return err
		}
		if len(pr.Statuses) == 0 || pr.Statuses[len(pr.Statuses)-1].State != state {
			return fmt.Errorf("statuses %+v", pr.Statuses)
		}
		mine := slices.DeleteFunc(slices.Clone(pr.Comments), func(c fakehost.Comment) bool {
			return c.Deleted || !strings.Contains(c.Text, "This comment is kept up to date.")
		})
		if len(mine) != 1 {
			return fmt.Errorf("%d comments of Bento, want one", len(mine))
		}
		if !strings.Contains(mine[0].Text, contains) {
			return fmt.Errorf("the comment does not mention %q:\n%s", contains, mine[0].Text)
		}
		return nil
	})
}

// passes runs the end-to-end job of the shop from the command line and reads its report.
func (s *stack) passes(t *testing.T, name string) {
	t.Helper()
	var run core.JobRun
	s.cliJSON(t, &run, "job", "run", name, "e2e")
	raw := s.cli(t, "job", "report", name, run.ID)
	var report struct {
		Tests    int `xml:"tests,attr"`
		Failures int `xml:"failures,attr"`
	}
	if err := xml.Unmarshal([]byte(raw), &report); err != nil || report.Tests != 9 || report.Failures != 0 {
		t.Errorf("want 9 passed checks, got %+v, %v\n%s", report, err, raw)
	}
}

// pullRequestsLeave takes three pull requests out of one environment, each in
// its own way: untagged, merged, abandoned.
func (s *stack) pullRequestsLeave(t *testing.T) {
	const name, branch = "shelf", "feature/shelf"
	s.watch(t, name)
	prs, at := map[core.RepoName]int{}, commits{}
	for _, repo := range []core.RepoName{"api", "frontend", "worker"} {
		at[repo] = s.push(t, repo, branch, map[string]string{"VERSION": "3.0.0-shelf"})
		prs[repo] = s.openPR(t, repo, branch, "[env:"+name+"] Shelf", "ada")
	}
	s.find(t, name)
	s.eventually(t, "all three pull requests are members", 20*time.Second, func() error {
		if st, err := s.admin.Describe(s.ctx, nobody, name); err != nil || len(st.Members) != 3 {
			return fmt.Errorf("%d members, %v", len(st.Members), err)
		}
		return nil
	})
	st := s.ready(t, name, at)

	if err := s.lab.Retitle(prs["frontend"], "Shelf"); err != nil {
		t.Fatal(err)
	}
	s.runs(t, name, "frontend", st.Baseline.Commits["frontend"])
	s.eventually(t, "the untagged pull request says so", 20*time.Second, func() error {
		pr, err := s.lab.PR(prs["frontend"])
		if err != nil || !strings.Contains(pr.Comments[len(pr.Comments)-1].Text, "in no environment") {
			return fmt.Errorf("%v %+v", err, pr.Comments)
		}
		return nil
	})

	merge, err := s.lab.Merge(prs["worker"], true)
	if err != nil {
		t.Fatal(err)
	}
	s.runs(t, name, "worker", merge)
	s.reported(t, prs["worker"], "succeeded", "This pull request is merged")
	if st = s.ready(t, name, nil); !st.Components["api"].Override {
		t.Errorf("the pull request that is still open lost its override: %+v", st.Components["api"])
	}

	if err := s.lab.Abandon(prs["api"]); err != nil {
		t.Fatal(err)
	}
	s.abandoned, s.abandonedAt = st, time.Now()
}

// graceEnds checks the environment that lost its last pull request before. The
// lifetimes are looked at once a minute, so it takes up to two after the grace.
func (s *stack) graceEnds(t *testing.T) {
	st := s.abandoned
	if st.Name == "" {
		t.Skip("no environment lost its pull requests")
	}
	s.watch(t, st.Name)
	s.eventually(t, st.Name+" is destroyed", time.Until(s.abandonedAt.Add(2*time.Minute+grace+settle)), func() error {
		all, err := s.admin.List(s.ctx, nobody)
		if slices.ContainsFunc(all, func(e core.Summary) bool { return e.ID == st.ID }) {
			return errors.New("it is still there")
		}
		return err
	})
	events, err := s.admin.Timeline(s.ctx, nobody, core.AuditFilter{Env: string(st.ID), Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	destroyed := false
	for _, e := range events {
		if e.State != core.StateDestroying {
			continue
		}
		destroyed = true
		if after := e.At.Sub(s.abandonedAt); after < grace {
			t.Errorf("destroyed %s after the last pull request, before the grace of %s", after, grace)
		}
	}
	if !destroyed {
		t.Errorf("the history does not say when it was destroyed: %+v", events)
	}
	s.gone(t, st)
	if left := s.resources(t, string(st.ID)); len(left) > 0 {
		t.Errorf("left on the shared servers: %v", left)
	}
}

// runs waits until a component is part of the baseline and healthy at a commit.
func (s *stack) runs(t *testing.T, name, component string, commit core.Commit) {
	t.Helper()
	s.eventually(t, fmt.Sprintf("%s runs %s of main at %s", name, component, commit.Short()), settle, func() error {
		st, err := s.admin.Describe(s.ctx, nobody, name)
		if err != nil {
			return err
		}
		if c := st.Components[component]; c.Override || c.Commit != commit || c.State != "healthy" || st.State != core.StateReady {
			return fmt.Errorf("%s: %+v", st.State, c)
		}
		return nil
	})
}

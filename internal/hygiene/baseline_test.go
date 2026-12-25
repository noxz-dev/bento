package hygiene_test

import (
	"strings"
	"testing"
	"time"

	"bento/internal/core"
)

func (f *fixture) verified() core.Baseline {
	f.t.Helper()
	b, _, err := f.Store.VerifiedBaseline(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

func (f *fixture) track(repo core.RepoName) {
	f.t.Helper()
	if err := f.Resolver.TrackMain(f.t.Context(), repo); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) mainState(want core.State) {
	f.t.Helper()
	e, err := f.Store.EnvironmentByName(f.t.Context(), core.MainEnvName)
	if err != nil {
		f.t.Fatal(err)
	}
	f.Await(e.ID, 5*time.Minute, want)
}

func TestVerifyBaseline(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		f.Config.Baseline.TestJob = "e2e"
		first := f.Git.Head("web", "main")
		if err := f.h.VerifyBaseline(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := f.verified().Commits["web"]; got != first {
			t.Errorf("verified %q, want %q", got, first)
		}
		f.mainState(core.StateStopped)
		if c, err := f.h.LastBaselineCheck(t.Context()); err != nil || !c.OK || c.FinishedAt.IsZero() {
			t.Errorf("check %+v, %v", c, err)
		}

		// A broken main never becomes the baseline.
		broken := f.Push("web", "main", nil)
		f.Break("web", broken, true)
		f.track("web")
		if err := f.h.VerifyBaseline(t.Context()); err == nil {
			t.Error("a broken main passes")
		}
		if got := f.verified().Commits["web"]; got != first {
			t.Errorf("verified %q, want %q", got, first)
		}
		f.mainState(core.StateStopped)
		if c, err := f.h.LastBaselineCheck(t.Context()); err != nil || c.OK || !strings.Contains(c.Message, "web") {
			t.Errorf("check %+v, %v", c, err)
		}

		// Neither does one that fails the test job.
		fixed := f.Push("web", "main", nil)
		f.track("web")
		f.Break("e2e", f.Git.Head("jobs", "main"), true)
		if err := f.h.VerifyBaseline(t.Context()); !strings.Contains(err.Error(), "e2e") {
			t.Errorf("error %v", err)
		}
		if got := f.verified().Commits["web"]; got != first {
			t.Errorf("verified %q, want %q", got, first)
		}
		f.Break("e2e", f.Git.Head("jobs", "main"), false)
		if err := f.h.VerifyBaseline(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := f.verified().Commits["web"]; got != fixed {
			t.Errorf("verified %q, want %q", got, fixed)
		}
		f.want()
	})
}

// A changed migration must not block the check: the data of main is worth nothing.
func TestVerifyBaselineAfterAnEditedMigration(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		if err := f.h.VerifyBaseline(t.Context()); err != nil {
			t.Fatal(err)
		}
		c := f.Push("migrator", "main", map[string]string{"db/001.sql": "edited"})
		f.track("migrator")
		if err := f.h.VerifyBaseline(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := f.verified().Commits["migrator"]; got != c {
			t.Errorf("verified %q, want %q", got, c)
		}
	})
}

func TestNightlyRefresh(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		plain, busy, stopped := f.ready("plain"), f.ready("busy"), f.ready("stopped")
		f.goal(stopped, core.GoalStopped)
		f.JobTakes("e2e", 19*time.Minute)
		if _, err := f.m.RunJob(t.Context(), busy, core.RunJobRequest{Component: "e2e"}, "anna"); err != nil {
			t.Fatal(err)
		}
		next := f.Push("web", "main", nil)
		f.track("web")
		if err := f.h.Nightly(t.Context()); err != nil {
			t.Fatal(err)
		}
		f.want("refresh plain")
		f.Await(plain, 5*time.Minute, core.StateReady)
		if got := f.Hosts["h1"].Running(plain)["web"]; got != next {
			t.Errorf("runs %q, want %q", got, next)
		}
		if e := f.Env(stopped); e.State != core.StateStopped {
			t.Errorf("the stopped environment is %s", e.State)
		}

		// Without a new verified set, nobody is moved.
		f.Break("web", f.Push("web", "main", nil), true)
		f.track("web")
		if err := f.h.Nightly(t.Context()); err == nil {
			t.Error("a broken main passes")
		}
		f.want()
	})
}

func TestBaselineRunsAtNightAndOnRequest(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		f.ready("shop")
		now := time.Now()
		f.Config.Baseline.At = now.Add(2 * time.Hour).Format("15:04")
		stop := f.run()
		time.Sleep(time.Hour)
		if b := f.verified(); len(b.Commits) != 0 {
			t.Fatal("checked before its time")
		}

		// The process ends in the middle of a requested check; the next one starts it over.
		if err := f.h.RequestBaselineCheck(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Second)
		stop()
		f.restart()
		stop = f.run()
		time.Sleep(10 * time.Minute)
		first := f.verified()
		if len(first.Commits) == 0 {
			t.Fatal("the request is lost")
		}
		f.want() // a request moves nobody

		time.Sleep(time.Hour)
		if b := f.verified(); !b.PinnedAt.After(first.PinnedAt) {
			t.Error("no check at night")
		}
		f.want("refresh shop")
		stop()
	})
}

func TestACheckOnRequestDoesNotReplaceTheNight(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		f.ready("shop")
		f.Config.Baseline.TestJob = "e2e"
		f.JobTakes("e2e", 10*time.Minute)
		f.Config.Baseline.At = time.Now().Add(time.Hour).Format("15:04")
		stop := f.run()
		time.Sleep(55 * time.Minute)
		if err := f.h.RequestBaselineCheck(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Hour)
		f.want("refresh shop")
		stop()
	})
}

// Images that arrive during a check are not part of it, so a request made then
// needs a check of its own.
func TestARequestDuringACheckIsNotForgotten(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		f.Config.Baseline.TestJob = "e2e"
		f.JobTakes("e2e", 10*time.Minute)
		stop := f.run()
		if err := f.h.RequestBaselineCheck(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Minute)
		next := f.Push("web", "main", nil)
		f.track("web")
		if err := f.h.RequestBaselineCheck(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Minute)
		if got := f.verified().Commits["web"]; got != next {
			t.Errorf("verified %q, want %q", got, next)
		}
		stop()
	})
}

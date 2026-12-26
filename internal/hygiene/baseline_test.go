package hygiene_test

import (
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler/reconcilertest"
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

func TestHostsKeepTheImagesOfMain(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		image := func(component string) string {
			c := f.Cat.Components[component]
			d, _, err := f.Registry.Resolve(t.Context(), c.Image, string(f.Git.Head(c.Repository, "main")))
			if err != nil || d == "" {
				t.Fatalf("the image of %s: %q, %v", component, d, err)
			}
			return c.Image + "@" + string(d)
		}
		newest := func(host core.HostID, lists int) []string {
			t.Helper()
			kept := f.Hosts[host].Kept()
			if len(kept) != lists {
				t.Fatalf("%s was told %d times what to keep, want %d: %v", host, len(kept), lists, kept)
			}
			return kept[len(kept)-1]
		}
		draining, full := f.AddHost("draining", 64<<30), f.AddHost("full", 64<<30)
		full.Info.DiskTotal, full.Info.DiskFree = 100, 14
		if err := f.m.SetDraining(t.Context(), "draining", true); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		f.Hosts["h1"].FailFetches(1)
		stop := f.run()
		defer stop()

		// Nothing is verified yet, so a new environment gets the newest main.
		time.Sleep(5 * time.Minute)
		if n := len(f.Hosts["h1"].Kept()); n != 0 {
			t.Errorf("a host that failed was asked again at once")
		}
		time.Sleep(15 * time.Minute)
		first := newest("h1", 1)
		for _, name := range []string{"api", "worker", "web", "migrator", "bootstrap", "seed"} {
			if !slices.Contains(first, image(name)) {
				t.Errorf("the image of %s is not kept: %v", name, first)
			}
		}
		if slices.Contains(first, image("e2e")) {
			t.Error("the image of a job that no start runs is kept")
		}

		// The verified baseline counts from now on, whatever main does.
		if err := f.h.VerifyBaseline(t.Context()); err != nil {
			t.Fatal(err)
		}
		before := image("web")
		f.Push("web", "main", nil)
		f.track("web")
		time.Sleep(5 * time.Minute)
		if !slices.Contains(newest("h1", 1), before) {
			t.Error("the host dropped the verified image")
		}
		if err := f.h.VerifyBaseline(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Minute)
		if list := newest("h1", 2); !slices.Contains(list, image("web")) || slices.Contains(list, before) {
			t.Errorf("after the baseline changed the host keeps %v", list)
		}

		if len(draining.Kept()) != 0 || len(full.Kept()) != 0 {
			t.Errorf("told to keep images: the draining host %v, the full one %v", draining.Kept(), full.Kept())
		}
		if err := f.m.SetDraining(t.Context(), "draining", false); err != nil {
			t.Fatal(err)
		}
		f.AddHost("late", 64<<30)
		time.Sleep(2 * time.Minute)
		newest("draining", 1)
		newest("late", 1)
	})
}

func TestAnImageThatIsNotBuiltYetIsKeptOnceItIs(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		const image = "reg.test/p/report"
		f.SetComponent("report", core.Descriptor{
			Component: "report", Kind: core.KindService, Scope: core.ScopeEnvironment, Origin: core.OriginCentral, Repository: "web", Image: image,
		})
		stop := f.run()
		defer stop()
		time.Sleep(5 * time.Minute)
		has := func(repository string) bool {
			kept := f.Hosts["h1"].Kept()
			if len(kept) == 0 {
				t.Fatal("the host was not told what to keep")
			}
			return slices.ContainsFunc(kept[len(kept)-1], func(ref string) bool { return core.ImageRepository(ref) == repository })
		}
		if has(image) || !has("reg.test/p/web") {
			t.Errorf("before the image is built: %v", f.Hosts["h1"].Kept())
		}
		f.Registry.Push(image, f.Git.Head("web", "main"))
		time.Sleep(5 * time.Minute)
		if !has(image) {
			t.Errorf("after the image is built: %v", f.Hosts["h1"].Kept())
		}
	})
}

func (f *fixture) mainTests() core.MainTests {
	f.t.Helper()
	tests, err := f.Store.MainTests(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	for job, results := range tests {
		if results.At.IsZero() || results.At.After(time.Now()) {
			f.t.Errorf("%s was tested on main at %s", job, results.At)
		}
		results.At = time.Time{}
		tests[job] = results
	}
	return tests
}

// Every job with verify leaves its results with the baseline, but only the test
// job of the config can refuse one.
func TestBaselineKeepsTheResultsOfItsTests(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		e2e := f.Central().Components["e2e"]
		e2e.Verify = &core.Verify{When: core.VerifyReady, Covers: []string{"worker"}}
		f.SetComponent("e2e", e2e)
		smoke := e2e
		smoke.Component, smoke.Image = "smoke", "reg.test/p/smoke"
		f.SetComponent("smoke", smoke)
		f.Push("jobs", "main", nil)
		f.track("jobs")
		f.Config.Baseline.TestJob = "e2e"

		var mu sync.Mutex
		runs := map[string]int{}
		fails := map[string]bool{"smoke old": true}
		f.Tests = func(c reconcilertest.Call) (string, int) {
			mu.Lock()
			defer mu.Unlock()
			job := c.Job.Component
			runs[job]++
			if fails[job+" whole"] {
				return "", 1
			}
			report, exit := `<testsuite name="s">`, 0
			for _, name := range []string{"fine", "old", "shaky"} {
				report += `<testcase time="1.5" name="` + name + `">`
				if fails[job+" "+name] || name == "shaky" && job == "smoke" && runs[job] == 1 {
					report, exit = report+"<failure/>", 1
				}
				report += `</testcase>`
			}
			return report + `</testsuite>`, exit
		}
		id := func(names ...string) []core.MainCase {
			out := []core.MainCase{}
			for _, n := range names {
				out = append(out, core.MainCase{CaseID: core.CaseID{Class: "s", Name: n}, Seconds: new(1.5)})
			}
			return out
		}
		if err := f.h.VerifyBaseline(t.Context()); err != nil {
			t.Fatal(err)
		}
		if runs["e2e"] != 1 || runs["smoke"] != 2 {
			t.Errorf("runs %v; e2e passed at once, and smoke needs a second look", runs)
		}
		want := core.MainTests{
			"e2e":   {Passed: id("fine", "old", "shaky"), Failed: id()},
			"smoke": {Passed: id("fine", "shaky"), Failed: id("old")},
		}
		if got := f.mainTests(); !reflect.DeepEqual(got, want) {
			t.Errorf("results %+v\nwant %+v", got, want)
		}

		// The one that decides fails: the baseline and its results stay.
		web := f.Push("web", "main", nil)
		f.track("web")
		fails["e2e fine"] = true
		if err := f.h.VerifyBaseline(t.Context()); err == nil {
			t.Error("a failing test job passes")
		}
		if got := f.mainTests(); f.verified().Commits["web"] == web || !reflect.DeepEqual(got, want) {
			t.Errorf("results %+v", got)
		}

		// Another job fails as a whole: the baseline is good all the same.
		delete(fails, "e2e fine")
		fails["smoke whole"] = true
		if err := f.h.VerifyBaseline(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := f.mainTests()["smoke"]; f.verified().Commits["web"] != web || len(got.Failed) != 1 || len(got.Passed) != 0 {
			t.Errorf("results %+v", got)
		}
	})
}

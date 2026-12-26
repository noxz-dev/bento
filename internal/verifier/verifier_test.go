package verifier_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler"
	"bento/internal/reconciler/reconcilertest"
	"bento/internal/verifier"
)

const gib = 1 << 30

// world is a control process with a verifier, whose e2e job checks revisions.
type world struct {
	*reconcilertest.World
	t *testing.T
	v *verifier.Verifier

	mu   sync.Mutex
	runs int
	// fails lists the cases that fail in the n-th run, counted from 1.
	fails func(n int, c reconcilertest.Call) []string
	cases []string
}

func bubble(t *testing.T, test func(t *testing.T, w *world)) {
	t.Helper()
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := &world{World: reconcilertest.New(t), t: t, cases: []string{"orders", "signs in", "pays"}}
		w.AddHost("h1", 16*gib)
		w.verify("e2e")
		w.Tests = w.report
		w.Process = func(_ context.Context, m *reconciler.Manager) []func(context.Context) error {
			w.v = verifier.New(verifier.Deps{Store: w.Store, Blobs: w.Blobs, Reconciler: m, Log: w.Logger()})
			return []func(context.Context) error{w.v.Run}
		}
		w.Start()
		test(t, w)
	})
}

func (w *world) verify(component string, covers ...string) {
	d := w.Central().Components["e2e"]
	d.Component, d.Image, d.Verify = component, "reg.test/p/"+component, &core.Verify{When: core.VerifyReady, Covers: covers}
	w.SetComponent(component, d)
	w.Push("jobs", "main", nil)
}

func (w *world) report(c reconcilertest.Call) (string, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.runs++
	var fails []string
	if w.fails != nil {
		fails = w.fails(w.runs, c)
	}
	out, exit := `<testsuites><testsuite name="shop">`, 0
	for _, name := range w.cases {
		out += `<testcase name="` + name + `">`
		if slices.Contains(fails, name) {
			out, exit = out+`<failure message="`+name+` went wrong"/>`, 1
		}
		out += `</testcase>`
	}
	return out + `</testsuite></testsuites>`, exit
}

func (w *world) set(fails ...string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.runs, w.fails = 0, func(int, reconcilertest.Call) []string { return fails }
}

func (w *world) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.runs
}

// main stores what the tests say about main.
func (w *world) main(passed, failed []string) {
	w.t.Helper()
	ids := func(names []string) (out []core.MainCase) {
		for _, n := range names {
			out = append(out, core.MainCase{CaseID: core.CaseID{Class: "shop", Name: n}})
		}
		return out
	}
	if err := w.Store.SaveVerifiedBaseline(w.t.Context(), w.Baseline(), core.MainTests{"e2e": {Passed: ids(passed), Failed: ids(failed)}}); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) stored(id core.EnvID) core.Verdict {
	w.t.Helper()
	rec, err := w.v.Stored(w.t.Context(), id)
	if err != nil {
		w.t.Fatal(err)
	}
	if rec == nil {
		return core.Verdict{}
	}
	return *rec
}

// final waits for the verdict on the newest revision.
func (w *world) final(id core.EnvID, within time.Duration) core.Verdict {
	w.t.Helper()
	for deadline := time.Now().Add(within); time.Now().Before(deadline); time.Sleep(time.Second) {
		if v := w.stored(id); v.Final() && v.Revision == w.Env(id).Revision {
			return v
		}
	}
	w.t.Fatalf("no verdict after %s: %+v", within, w.stored(id))
	return core.Verdict{}
}

func (w *world) push(id core.EnvID, component string) {
	w.t.Helper()
	w.Change(id, reconcilertest.Override(component, w.Push(core.RepoName(component), "feature", nil)))
}

func (w *world) jobRuns(id core.EnvID) []core.JobRun {
	w.t.Helper()
	runs, err := w.Store.JobRuns(w.t.Context(), id, 0)
	if err != nil {
		w.t.Fatal(err)
	}
	return slices.DeleteFunc(runs, func(j core.JobRun) bool { return j.Stage != core.StageOnDemand })
}

func TestVerdicts(t *testing.T) {
	tests := []struct {
		name    string
		fails   func(n int) []string
		passed  []string // on main
		failed  []string
		state   string
		summary string
		cases   string
		runs    int
	}{
		{"all pass", func(int) []string { return nil }, []string{"orders", "signs in", "pays"}, nil, core.TestsPassed, "3 tests passed", "", 1},
		{"broken here", func(int) []string { return []string{"pays"} }, []string{"orders", "signs in", "pays"}, nil, core.TestsFailed, "1 of 3 tests broke", "broken shop pays: pays went wrong", 2},
		{"flaky", func(n int) []string { return []string{"", "pays"}[n%2 : n%2+1] }, []string{"orders", "signs in", "pays"}, nil, core.TestsPassed, "2 tests passed, 1 flaky", "flaky shop pays: pays went wrong", 2},
		{"already broken on main", func(int) []string { return []string{"pays"} }, []string{"orders", "signs in"}, []string{"pays"}, core.TestsPassed, "2 tests passed, 1 already broken on main", "already_broken shop pays: pays went wrong", 1},
		{"a new test", func(int) []string { return []string{"pays"} }, []string{"orders", "signs in"}, nil, core.TestsFailed, "1 of 3 tests broke", "broken shop pays: pays went wrong", 2},
		{"missing", func(int) []string { return nil }, []string{"orders", "signs in", "pays", "refunds"}, nil, core.TestsPassed, "3 tests passed, 1 missing", "", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				w.main(tt.passed, tt.failed)
				w.fails = func(n int, _ reconcilertest.Call) []string { return tt.fails(n) }
				id := w.Create("shop")
				got := w.final(id, 10*time.Minute)
				var cases []string
				for _, c := range got.Jobs[0].Cases {
					cases = append(cases, c.Result+" "+c.CaseID.String()+": "+c.Message)
				}
				if got.State != tt.state || got.Summary != tt.summary || strings.Join(cases, "; ") != tt.cases || !got.ComparedWithMain {
					t.Errorf("%s: %q %q", got.State, got.Summary, cases)
				}
				if n := w.count(); n != tt.runs || len(got.Jobs[0].Runs) != tt.runs {
					t.Errorf("%d runs, want %d", n, tt.runs)
				}
				time.Sleep(time.Hour)
				if n := w.count(); n != tt.runs {
					t.Errorf("it ran again without a reason: %d runs", n)
				}
			})
		})
	}
}

func TestNothingToCompareWith(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		id := w.Create("shop")
		if v := w.final(id, 10*time.Minute); v.State != core.TestsPassed || v.ComparedWithMain || v.Counts.New != 3 || v.Summary != "3 tests passed, nothing to compare with yet" {
			t.Errorf("%+v", v)
		}
	})
}

func TestTestsAreNoUse(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		id := w.Create("shop")
		used := w.Await(id, 10*time.Minute, core.StateReady).LastUsed
		w.final(id, 10*time.Minute)
		if at := w.Env(id).LastUsed; !at.Equal(used) {
			t.Errorf("last used moved by %s", at.Sub(used))
		}
	})
}

func TestAPushDuringATest(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.set("pays")
		w.JobTakes("e2e", 15*time.Minute)
		id := w.Create("shop")
		w.Await(id, 10*time.Minute, core.StateReady)
		time.Sleep(time.Minute)
		if v := w.stored(id); v.State != core.TestsRunning || v.Revision != 1 || v.StartedAt == nil {
			t.Fatalf("%+v", v)
		}
		w.set()
		w.JobTakes("e2e", 10*time.Second)
		start := time.Now()
		w.push(id, "web")
		e := w.Await(id, time.Minute, core.StateReady)
		if e.Applied.Revision != 2 || time.Since(start) > time.Minute {
			t.Errorf("revision %d after %s: the update waited for the test", e.Applied.Revision, time.Since(start))
		}
		if v := w.final(id, 2*time.Minute); v.State != core.TestsPassed || v.Revision != 2 || w.count() != 1 {
			t.Errorf("%+v after %d runs", v, w.count())
		}
		runs := w.jobRuns(id)
		if len(runs) != 2 || runs[1].State != core.JobCancelled || runs[0].State != core.JobSucceeded {
			t.Errorf("runs %+v", runs)
		}
	})
}

func TestARestartInTheMiddle(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.main([]string{"orders", "signs in", "pays"}, nil)
		w.set("pays")
		w.JobTakes("e2e", 5*time.Minute)
		id := w.Create("shop")
		w.Await(id, 10*time.Minute, core.StateReady)
		for range 6 { // in both runs and between them
			time.Sleep(95 * time.Second)
			w.Stop()
			time.Sleep(10 * time.Second)
			w.Start()
		}
		v := w.final(id, 20*time.Minute)
		if v.State != core.TestsFailed || v.Counts.Broken != 1 || w.count() != 2 {
			t.Errorf("%s %+v after %d runs", v.Summary, v.Counts, w.count())
		}
	})
}

func TestAJobThatCannotRun(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.RefuseJobs("e2e", 2)
		id := w.Create("shop")
		if v := w.final(id, 20*time.Minute); v.State != core.TestsPassed || w.count() != 1 {
			t.Errorf("a trouble that passed: %+v after %d runs", v, w.count())
		}

		w.set("pays")
		w.push(id, "web")
		for w.count() == 0 {
			time.Sleep(time.Second)
		}
		w.RefuseJobs("e2e", 100) // the second run never comes
		v := w.final(id, 20*time.Minute)
		if v.State != core.TestsFailed || v.Jobs[0].State != core.TestsCouldNotRun || v.Summary != "e2e could not run: no space left on device" || len(v.Jobs[0].Cases) != 1 {
			t.Errorf("%+v", v)
		}
		if runs := w.jobRuns(id); len(runs) != 3+1+3 {
			t.Errorf("%d runs", len(runs))
		}
	})
}

// The host dies with the job on it. The environment moves to another one, and the
// tests start over there.
func TestALostHost(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.JobTakes("e2e", 15*time.Minute)
		id := w.Create("shop")
		w.Await(id, 10*time.Minute, core.StateReady)
		time.Sleep(time.Minute)
		w.AddHost("h2", 16*gib)
		w.Hosts["h1"].Lose()
		v := w.final(id, 3*time.Hour)
		if v.State != core.TestsPassed || w.Env(id).Host != "h2" {
			t.Errorf("%+v on %s", v, w.Env(id).Host)
		}
	})
}

func TestTestAgain(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.set("pays")
		id := w.Create("shop")
		if v := w.final(id, 10*time.Minute); v.State != core.TestsFailed {
			t.Fatalf("%+v", v)
		}
		w.set()
		w.JobTakes("e2e", 5*time.Minute)
		for range 2 { // the second request ends the run that the first one started
			v, err := w.v.Retest(t.Context(), id, "user:anna@test")
			if err != nil || v.State != core.TestsWaiting || v.Final() {
				t.Fatalf("%+v %v", v, err)
			}
			time.Sleep(time.Minute)
		}
		if v := w.final(id, 20*time.Minute); v.State != core.TestsPassed || v.Attempt != 3 || w.count() != 1 {
			t.Errorf("%+v after %d runs", v, w.count())
		}
		w.Change(id, func(e *core.Environment) { e.Goal = core.GoalStopped })
		w.Await(id, time.Minute, core.StateStopped)
		if _, err := w.v.Retest(t.Context(), id, "user:anna@test"); !core.IsReason(err, core.ReasonConflict) {
			t.Errorf("of a stopped environment: %v", err)
		}
	})
}

func TestCovers(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.verify("e2e", "api", "worker")
		id := w.Create("shop")
		if v := w.final(id, 10*time.Minute); v.State != core.TestsPassed || v.Jobs[0].State != core.TestsSkipped || v.Summary != "No tests for what changed" || w.count() != 0 {
			t.Errorf("nothing from a branch: %+v after %d runs", v, w.count())
		}
		w.push(id, "web")
		if v := w.final(id, 10*time.Minute); v.Jobs[0].State != core.TestsSkipped || w.count() != 0 {
			t.Errorf("web alone: %+v", v)
		}
		w.set("pays")
		w.push(id, "api")
		if v := w.final(id, 10*time.Minute); v.State != core.TestsFailed {
			t.Errorf("api: %+v", v)
		}
		w.push(id, "web") // it does not make the red result green
		if v := w.final(id, 10*time.Minute); v.State != core.TestsFailed || v.Revision != 4 {
			t.Errorf("web after api: %+v", v)
		}
	})
}

func TestTwoAtATimeOnAHost(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.JobTakes("e2e", 10*time.Minute)
		var ids []core.EnvID
		for i := range 5 {
			ids = append(ids, w.Create(fmt.Sprint("shop", i)))
		}
		most := 0
		var done []core.EnvID
		for range 60 * 60 / 5 {
			time.Sleep(5 * time.Second)
			open := 0
			for _, id := range ids {
				for _, j := range w.jobRuns(id) {
					if j.State == core.JobRunning {
						open++
					}
				}
				if w.stored(id).Final() && !slices.Contains(done, id) {
					done = append(done, id)
				}
			}
			most = max(most, open)
		}
		if most != 2 || len(done) != 5 {
			t.Errorf("%d at once, %d done", most, len(done))
		}
	})
}

func TestEveryJobInTurn(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.verify("smoke")
		id := w.Create("shop")
		v := w.final(id, 10*time.Minute)
		if len(v.Jobs) != 2 || v.Jobs[0].Job != "e2e" || v.Jobs[1].Job != "smoke" || v.Counts.Total != 6 || v.State != core.TestsPassed {
			t.Errorf("%+v", v)
		}
		runs := w.jobRuns(id)
		if len(runs) != 2 || runs[0].StartedAt.Before(*runs[1].FinishedAt) {
			t.Errorf("two jobs worked on the same environment at once: %+v", runs)
		}
	})
}

func TestMainIsLeftAlone(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		id := w.Create(core.MainEnvName)
		w.Await(id, 10*time.Minute, core.StateReady)
		time.Sleep(10 * time.Minute)
		if w.count() != 0 || w.stored(id).Revision != 0 {
			t.Errorf("%d runs", w.count())
		}
	})
}

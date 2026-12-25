package reconciler_test

import (
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/catalog"
	"bento/internal/core"
	"bento/internal/reconciler"
	"bento/internal/reconciler/plan"
	"bento/internal/reconciler/reconcilertest"
)

const gib = int64(1) << 30

// bubble runs a test with a world that has one host.
func bubble(t *testing.T, test func(t *testing.T, w *reconcilertest.World)) {
	t.Helper()
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := reconcilertest.New(t)
		w.AddHost("h1", 16*gib)
		test(t, w)
	})
}

func ready(t *testing.T, w *reconcilertest.World, name string, change ...func(*core.Environment)) core.EnvID {
	t.Helper()
	id := w.Create(name, change...)
	w.Await(id, 5*time.Minute, core.StateReady)
	w.Log()
	w.Steps()
	return id
}

func wantLog(t *testing.T, w *reconcilertest.World, want ...string) {
	t.Helper()
	if got := w.Log(); !slices.Equal(got, want) {
		t.Errorf("done:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func TestCreateRunsEveryStageInOrder(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		id := w.Create("shop")
		e := w.Await(id, 5*time.Minute, core.StateReady)
		wantLog(t, w,
			"create", "create", // postgres and rabbitmq
			"apply gate",
			"job migrator", "job bootstrap",
			"apply api web worker",
			"job seed")
		if got := w.Hosts["h1"].Running(id); len(got) != 4 || got["api"] != w.Git.Head("api", "main") {
			t.Errorf("running %v", got)
		}
		if e.Applied.Revision != 1 || e.Applied.StartedRev != 1 || len(e.Applied.Migrations) != 1 || e.Reserved == 0 || e.Problem != nil {
			t.Errorf("stored %+v", e)
		}
	})
}

// The images come while the jobs run: 20 seconds of jobs and 40 of a pull take 40.
func TestImagesArriveWhileJobsRun(t *testing.T) {
	const pull = 40 * time.Second
	start := func(t *testing.T, w *reconcilertest.World) (took, migrated time.Duration) {
		w.PullTakes("api", pull)
		began := time.Now()
		w.After = func(c reconcilertest.Call) {
			if c.Op == "job" && c.Job.Component == "migrator" {
				migrated = time.Since(began)
			}
		}
		w.Start()
		id := w.Create("shop")
		w.Await(id, 5*time.Minute, core.StateReady)
		var pulled []string
		for _, image := range w.Hosts["h1"].Pulls() {
			pulled = append(pulled, core.ImageRepository(image))
		}
		for _, name := range []string{"api", "worker", "web", "migrator", "bootstrap", "seed"} {
			if !slices.Contains(pulled, w.Cat.Components[name].Image) {
				t.Errorf("the image of %s was not pulled: %v", name, pulled)
			}
		}
		if slices.Contains(pulled, w.Cat.Components["e2e"].Image) {
			t.Error("the image of a job that did not run was pulled")
		}
		return time.Since(began), migrated
	}
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		took, migrated := start(t, w)
		if migrated >= pull {
			t.Errorf("the migrator ended after %s, so it waited for the image of a service", migrated)
		}
		if took < pull || took > pull+20*time.Second {
			t.Errorf("ready after %s", took)
		}
	})
	t.Run("runner of the version before", func(t *testing.T) {
		bubble(t, func(t *testing.T, w *reconcilertest.World) {
			w.Hosts["h1"].Outdated()
			if took, _ := start(t, w); took < pull+20*time.Second {
				t.Errorf("ready after %s, although the pull waits for the jobs", took)
			}
		})
	})
}

func TestTheFetchEndsWithTheRun(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.PullTakes("api", time.Hour)
		w.Start()
		id := w.Create("shop")
		time.Sleep(5 * time.Second)
		w.Change(id, func(e *core.Environment) { e.Goal = core.GoalDestroyed })
		w.Await(id, time.Minute, core.StateDestroyed)

		w.Create("late")
		time.Sleep(5 * time.Second)
		began := time.Now()
		w.Stop()
		if waited := time.Since(began); waited > time.Second {
			t.Errorf("the control process needed %s to stop", waited)
		}
	})
}

func TestTheWaitForARevisionIsMeasuredOnce(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		var waits []time.Duration
		w.OnStep = func(r reconciler.StepResult) {
			if r.Ready > 0 {
				waits = append(waits, r.Ready.Round(time.Second))
			}
		}
		w.Start()
		began := time.Now()
		id := ready(t, w, "shop")
		want := []time.Duration{time.Since(began).Round(time.Second)}

		restart := func(e *core.Environment) { e.Redeploy = map[string]int{"api": 1} }
		stop := func(e *core.Environment) { e.Goal = core.GoalStopped }
		start := func(e *core.Environment) { e.Goal = core.GoalRunning }
		w.Change(id, restart)
		w.Await(id, 5*time.Minute, core.StateReady)
		w.Change(id, stop)
		w.Await(id, 5*time.Minute, core.StateStopped)
		w.Change(id, reconcilertest.Override("web", w.Push("web", "feature", nil)))
		time.Sleep(time.Hour)
		w.Change(id, start)
		w.Await(id, 5*time.Minute, core.StateReady)

		began = time.Now()
		w.Change(id, reconcilertest.Override("web", w.Push("web", "feature", nil)))
		w.Await(id, 5*time.Minute, core.StateReady)
		want = append(want, time.Since(began).Round(time.Second))
		time.Sleep(time.Second)
		if !slices.Equal(waits, want) {
			t.Errorf("measured %v, want %v", waits, want)
		}
	})
}

func TestUpdateRecreatesOnlyWhatChanged(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		id := ready(t, w, "shop")
		before := w.Hosts["h1"].Instances(id)

		c := w.Push("web", "feature", nil)
		w.Change(id, reconcilertest.Override("web", c))
		w.Await(id, 5*time.Minute, core.StateReady)
		wantLog(t, w, "apply web")
		after := w.Hosts["h1"].Instances(id)
		for _, name := range []string{"api", "worker", core.GateService} {
			if before[name] != after[name] {
				t.Errorf("%s was recreated", name)
			}
		}
		if w.Hosts["h1"].Running(id)["web"] != c {
			t.Error("web does not run the new commit")
		}

		// A migrator restarts the services on its databases, and only those.
		c = w.Push("migrator", "feature", map[string]string{"db/002.sql": "alter"})
		w.Change(id, reconcilertest.Override("migrator", c))
		e := w.Await(id, 5*time.Minute, core.StateReady)
		wantLog(t, w, "apply", "job migrator", "apply api")
		if len(e.Applied.Migrations) != 2 {
			t.Errorf("migrations %v", e.Applied.Migrations)
		}

		// Bootstrap and seed wait for the next data reset.
		c = w.Push("jobs", "feature", nil)
		w.Change(id, reconcilertest.Override("seed", c))
		w.Await(id, 5*time.Minute, core.StateReady)
		wantLog(t, w, "apply")
	})
}

func TestFailedMigratorKeepsOldServices(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		id := ready(t, w, "shop")
		before := w.Hosts["h1"].Instances(id)
		c := w.Push("migrator", "feature", map[string]string{"db/002.sql": "broken"})
		w.Break("migrator", c, true)
		w.Change(id, func(e *core.Environment) {
			reconcilertest.Override("migrator", c)(e)
			reconcilertest.Override("api", w.Push("api", "feature", nil))(e)
		})
		e := w.Await(id, 5*time.Minute, core.StateFailed)
		if p := e.Problem; p.Reason != core.ReasonJobExitNonzero || p.Step != core.StepMigrate || p.Component != "migrator" || p.Revision != 2 {
			t.Errorf("problem %+v", p)
		}
		if after := w.Hosts["h1"].Instances(id); after["api"] != before["api"] {
			t.Error("api was replaced although the migration failed")
		}
		time.Sleep(time.Hour)
		if e := w.Env(id); e.Problem.Attempts != 1 || e.State != core.StateFailed {
			t.Errorf("a failed job was retried: %+v", e.Problem)
		}

		// A fixed migration goes on from there.
		c = w.Push("migrator", "feature", map[string]string{"db/002.sql": "fixed"})
		w.Change(id, reconcilertest.Override("migrator", c))
		if e := w.Await(id, 5*time.Minute, core.StateReady); e.Problem != nil {
			t.Errorf("problem %+v", e.Problem)
		}
	})
}

func TestUnhealthyServiceFailsAtItsTimeout(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		w.Break("api", w.Git.Head("api", "main"), true)
		id := w.Create("shop")
		e := w.Await(id, 2*time.Minute, core.StateFailed)
		if p := e.Problem; p.Reason != core.ReasonHealthTimeout || p.Component != "api" || p.Attempts != 1 || p.Step != core.StepStart {
			t.Errorf("problem %+v", p)
		}
		if got := w.Hosts["h1"].Running(id); got["web"] == "" {
			t.Error("the other services have to stay for inspection")
		}
		w.Change(id, reconcilertest.Override("api", w.Push("api", "fix", nil)))
		w.Await(id, 5*time.Minute, core.StateReady)
	})
}

func TestResetData(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		id := ready(t, w, "shop")
		old, _ := w.Servers.Server("postgres").Tenant(id)
		w.Change(id, func(e *core.Environment) { e.ResetWanted = e.Applied.DataEpoch + 1 })
		e := w.Await(id, 5*time.Minute, core.StateReady)
		// web and the gate know no credentials, so they are only started again.
		wantLog(t, w, "stop", "reset", "reset", "apply", "job migrator", "job bootstrap", "apply api worker", "job seed")
		now, _ := w.Servers.Server("postgres").Tenant(id)
		if now.Password == old.Password || now.Stores[0].Incarnation != 2 {
			t.Errorf("tenant %+v was %+v", now, old)
		}
		if e.Applied.DataEpoch != 1 {
			t.Errorf("epoch %d", e.Applied.DataEpoch)
		}
	})
}

func TestGeneratedValues(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		api := w.Cat.Components["api"]
		api.Config = maps.Clone(api.Config)
		api.Config["SESSION"] = "{{ generated.session }}"
		w.SetComponent("api", api)
		w.Start()
		session := func(id core.EnvID) string {
			for _, h := range w.Hosts {
				for _, p := range h.Truth() {
					for _, c := range p.Containers {
						if p.Env == id && c.Service == "api" {
							return c.Values["SESSION"].V
						}
					}
				}
			}
			t.Fatalf("%s has no api", id)
			return ""
		}
		one, two := ready(t, w, "one"), ready(t, w, "two")
		first := session(one)
		if len(first) < 32 || first == session(two) {
			t.Errorf("the environments have %q and %q", first, session(two))
		}
		w.Change(one, func(e *core.Environment) { e.Redeploy = map[string]int{"*": 1} })
		w.Await(one, 5*time.Minute, core.StateReady)
		if again := session(one); again != first {
			t.Errorf("a redeploy made %q of %q", again, first)
		}
		w.Change(one, func(e *core.Environment) { e.ResetWanted = e.Applied.DataEpoch + 1 })
		w.Await(one, 5*time.Minute, core.StateReady)
		if reset := session(one); len(reset) < 32 || reset == first {
			t.Errorf("after a reset it is %q, before %q", reset, first)
		}
		w.Change(one, func(e *core.Environment) { e.Goal = core.GoalDestroyed })
		w.Await(one, 5*time.Minute, core.StateDestroyed)
		nothingLeft(t, w, one)
	})
}

func TestSchemaConflict(t *testing.T) {
	newMigration := func(w *reconcilertest.World, id core.EnvID) {
		w.Change(id, reconcilertest.Override("migrator", w.Push("migrator", "feature", map[string]string{"db/002.sql": "alter"})))
		w.Await(id, 5*time.Minute, core.StateReady)
		w.Log()
		w.Steps()
	}
	back := func(e *core.Environment) { e.Layers.Overrides = nil }

	t.Run("ask", func(t *testing.T) {
		bubble(t, func(t *testing.T, w *reconcilertest.World) {
			w.Start()
			id := ready(t, w, "shop")
			newMigration(w, id)
			w.Change(id, back)
			e := w.Await(id, 5*time.Minute, core.StateReady)
			if p := e.Problem; p == nil || p.Reason != core.ReasonDataResetRequired || p.Revision != 3 || !slices.Equal(p.Missing, []string{"db/002.sql"}) {
				t.Fatalf("problem %+v", p)
			}
			wantLog(t, w)
			if e.Applied.Revision != 2 {
				t.Errorf("applied revision %d", e.Applied.Revision)
			}

			// The last good revision also comes back after a stop.
			w.Change(id, func(e *core.Environment) { e.Goal = core.GoalStopped })
			w.Await(id, 5*time.Minute, core.StateStopped)
			w.Change(id, func(e *core.Environment) { e.Goal = core.GoalRunning })
			e = w.Await(id, 5*time.Minute, core.StateReady)
			if e.Problem == nil || e.Problem.Reason != core.ReasonDataResetRequired || e.Applied.StartedRev != 2 {
				t.Errorf("after the start: %+v, %+v", e.Problem, e.Applied)
			}

			w.Change(id, func(e *core.Environment) { e.ResetWanted = e.Applied.DataEpoch + 1 })
			if e = w.Await(id, 5*time.Minute, core.StateReady); e.Problem != nil || e.Applied.Revision != 3 || len(e.Applied.Migrations) != 1 {
				t.Errorf("after the reset: %+v, %+v", e.Problem, e.Applied)
			}
		})
	})
	t.Run("reset", func(t *testing.T) {
		bubble(t, func(t *testing.T, w *reconcilertest.World) {
			w.Start()
			id := ready(t, w, "shop", func(e *core.Environment) { e.Layers.Policy.OnSchemaConflict = "reset" })
			newMigration(w, id)
			w.Change(id, back)
			e := w.Await(id, 5*time.Minute, core.StateReady)
			if e.Problem != nil || e.Applied.DataEpoch != 1 || e.Applied.Revision != 3 {
				t.Errorf("stored %+v, problem %+v", e.Applied, e.Problem)
			}
			if !slices.Contains(w.Log(), "reset") {
				t.Error("the data was not reset")
			}
		})
	})
	t.Run("behind baseline", func(t *testing.T) {
		bubble(t, func(t *testing.T, w *reconcilertest.World) {
			w.Start()
			branch := w.Push("migrator", "feature", nil)
			w.Push("migrator", "main", map[string]string{"db/002.sql": "alter"})
			id := w.Create("shop", reconcilertest.Override("migrator", branch))
			e := w.Await(id, 5*time.Minute, core.StateFailed)
			if p := e.Problem; p.Reason != core.ReasonOverrideBehindBaseline || p.Step != core.StepResolve {
				t.Errorf("problem %+v", p)
			}
			wantLog(t, w)
		})
	})
}

func TestStopAndStart(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		id := ready(t, w, "shop")
		w.Change(id, func(e *core.Environment) { e.Goal = core.GoalStopped })
		e := w.Await(id, time.Minute, core.StateStopped)
		if e.Reserved != 0 || len(w.Hosts["h1"].Running(id)) != 0 || e.StoppedAt == nil {
			t.Errorf("stored %+v", e)
		}
		if _, ok := w.Servers.Server("postgres").Tenant(id); !ok {
			t.Error("the data is gone")
		}
		w.Log()
		w.Change(id, func(e *core.Environment) { e.Goal = core.GoalRunning })
		e = w.Await(id, time.Minute, core.StateReady)
		wantLog(t, w, "apply")
		if e.Reserved == 0 || e.StoppedAt != nil {
			t.Errorf("stored %+v", e)
		}
	})
}

func TestImageWait(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		m := w.Start()
		id := ready(t, w, "shop")
		late := w.Git.Commit("api", "feature", nil)
		w.Change(id, reconcilertest.Override("api", late))
		w.Await(id, time.Minute, core.StateResolving)
		time.Sleep(10 * time.Minute)
		if a := m.Activity(id); len(a.WaitingFor) != 1 || !strings.Contains(a.WaitingFor[0], string(late)) {
			t.Errorf("activity %+v", a)
		}
		if got := w.Hosts["h1"].Running(id)["api"]; got == "" || got == late {
			t.Errorf("api runs %q", got)
		}
		w.Build("api", late)
		w.Await(id, time.Minute, core.StateReady)

		never := w.Git.Commit("api", "feature", nil)
		w.Change(id, reconcilertest.Override("api", never))
		began := time.Now()
		e := w.Await(id, time.Hour, core.StateFailed)
		if p := e.Problem; p.Reason != core.ReasonImageTimeout || p.Component != "api" || p.Step != core.StepResolve {
			t.Errorf("problem %+v", p)
		}
		if d := time.Since(began); d < 30*time.Minute || d > 31*time.Minute {
			t.Errorf("gave up after %s", d)
		}

		// A newer revision ends the wait for the older one.
		w.Change(id, reconcilertest.Override("api", w.Git.Commit("api", "feature", nil)))
		w.Await(id, time.Minute, core.StateResolving)
		w.Change(id, reconcilertest.Override("api", w.Push("api", "feature", nil)))
		w.Await(id, time.Minute, core.StateReady)
	})
}

func TestFailedBuildEndsTheWait(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		m := w.Start()
		c := w.Git.Commit("api", "feature", nil)
		id := w.Create("shop", reconcilertest.Override("api", c))
		w.Await(id, time.Minute, core.StateResolving)
		if err := w.Store.SaveBuildResult(t.Context(), "api", c, false); err != nil {
			t.Fatal(err)
		}
		m.Notify(id)
		if e := w.Await(id, time.Second, core.StateFailed); e.Problem.Reason != core.ReasonImageBuildFailed {
			t.Errorf("problem %+v", e.Problem)
		}
	})
}

func TestCoalescing(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		id := ready(t, w, "shop")
		w.JobTakes("migrator", time.Minute)
		w.Change(id, reconcilertest.Override("migrator", w.Push("migrator", "feature", map[string]string{"db/002.sql": "a"})))
		w.Await(id, time.Minute, core.StateMigrating)
		var newest core.Commit
		for range 5 {
			newest = w.Push("web", "feature", nil)
			w.Change(id, reconcilertest.Override("web", newest))
		}
		e := w.Await(id, 5*time.Minute, core.StateReady)
		if e.Applied.Revision != 7 {
			t.Errorf("applied revision %d", e.Applied.Revision)
		}
		if got := w.Hosts["h1"].Running(id)["web"]; got != newest {
			t.Errorf("web runs %s", got)
		}
		wantLog(t, w, "apply", "job migrator", "apply api web")
	})
}

func TestUpdateWaitsForOnDemandJob(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		m := w.Start()
		id := ready(t, w, "shop")
		w.JobTakes("e2e", 10*time.Minute)
		j, err := m.RunJob(t.Context(), id, core.RunJobRequest{Component: "e2e", Params: map[string]string{"GREP": "login"}}, "user:anna@test")
		if err != nil || j.State != "running" || j.Revision != 1 {
			t.Fatalf("run %+v, %v", j, err)
		}
		w.Change(id, reconcilertest.Override("web", w.Push("web", "feature", nil)))
		time.Sleep(9 * time.Minute)
		wantLog(t, w, "job e2e")
		time.Sleep(2 * time.Minute)
		w.Await(id, time.Minute, core.StateReady)
		wantLog(t, w, "apply web")
		j, err = w.Store.JobRun(t.Context(), j.ID)
		if err != nil || j.State != "succeeded" || j.ReportRef == "" || *j.ExitCode != 0 {
			t.Fatalf("run %+v, %v", j, err)
		}
		r, err := w.Blobs.Get(t.Context(), j.ReportRef)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		b := make([]byte, 20)
		if n, _ := r.Read(b); string(b[:n]) != "param=login" {
			t.Errorf("report %q", b)
		}

		// With the flag, the update goes first.
		if _, err = m.RunJob(t.Context(), id, core.RunJobRequest{Component: "e2e"}, "user:anna@test"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait() // the job runs on the host
		wantLog(t, w, "job e2e")
		m.SkipJobWait(id, true)
		w.Change(id, reconcilertest.Override("web", w.Push("web", "feature", nil)))
		w.Await(id, time.Minute, core.StateReady)
		wantLog(t, w, "apply web")
	})
}

func TestOnDemandJobSurvivesRestart(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		m := w.Start()
		id := ready(t, w, "shop")
		w.JobTakes("e2e", 5*time.Minute)
		j, err := m.RunJob(t.Context(), id, core.RunJobRequest{Component: "e2e"}, "user:anna@test")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		w.Stop()
		w.Start()
		w.Change(id, reconcilertest.Override("web", w.Push("web", "feature", nil)))
		time.Sleep(2 * time.Minute)
		wantLog(t, w, "job e2e") // once, and the update waits
		w.Await(id, 5*time.Minute, core.StateReady)
		if j, err = w.Store.JobRun(t.Context(), j.ID); err != nil || j.State != "succeeded" {
			t.Errorf("run %+v, %v", j, err)
		}
	})
}

func TestDegradedAndBack(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		id := ready(t, w, "shop")
		api := w.Git.Head("api", "main")
		w.Break("api", api, true)
		if e := w.Await(id, 10*time.Second, core.StateDegraded); e.Problem.Reason != core.ReasonServiceUnhealthy || e.Problem.Component != "api" {
			t.Errorf("problem %+v", e.Problem)
		}
		w.Break("api", api, false)
		if e := w.Await(id, 10*time.Second, core.StateReady); e.Problem != nil {
			t.Errorf("problem %+v", e.Problem)
		}

		// Removed by hand: started again.
		w.Log()
		w.Hosts["h1"].Kill(id, "worker")
		time.Sleep(time.Minute)
		w.Await(id, time.Minute, core.StateReady)
		if got := w.Hosts["h1"].Running(id); got["worker"] == "" {
			t.Errorf("running %v", got)
		}
		wantLog(t, w, "apply worker")
	})
}

func TestSharedServerDownDuringCreate(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		w.Servers.Server("postgres").SetDown(true)
		id := w.Create("shop")
		time.Sleep(20 * time.Second)
		if e := w.Env(id); e.Problem == nil || e.Problem.Reason != core.ReasonSharedServerDown || e.State != core.StateProvisioning {
			t.Errorf("state %s, problem %+v", e.State, e.Problem)
		}
		w.Servers.Server("postgres").SetDown(false)
		w.Await(id, 5*time.Minute, core.StateReady)
	})
}

func TestDedicatedMode(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		id := ready(t, w, "shop")
		w.Change(id, func(e *core.Environment) {
			e.Layers.Dependencies = map[string]core.Mode{"postgres": core.ModeDedicated}
		})
		e := w.Await(id, 5*time.Minute, core.StateReady)
		wantLog(t, w, "apply gate postgres", "reset", "job migrator", "job bootstrap", "apply api gate web worker", "job seed", "drop")
		if _, ok := w.Servers.Server("postgres").Tenant(id); ok {
			t.Error("the data on the shared server is still there")
		}
		if _, ok := w.Dedicated(id, "postgres", "h1").Tenant(id); !ok {
			t.Error("the dedicated server has no tenant")
		}
		if len(e.Redeploy) != 0 {
			t.Errorf("open requests %v", e.Redeploy)
		}

		w.Change(id, func(e *core.Environment) { e.ResetWanted = e.Applied.DataEpoch + 1 })
		w.Await(id, 5*time.Minute, core.StateReady)
		wantLog(t, w, "stop", "remove volume postgres-data", "reset", "apply postgres", "reset", "job migrator", "job bootstrap", "apply api worker", "job seed")

		w.Change(id, func(e *core.Environment) { e.Layers.Dependencies = nil })
		w.Await(id, 5*time.Minute, core.StateReady)
		if _, ok := w.Servers.Server("postgres").Tenant(id); !ok {
			t.Error("the shared server has no tenant")
		}
	})
}

// The catalog can stop sharing a server, or drop it. Bento does not run it any
// more then, so nothing may wait for it.
func TestAServerThatIsNotShared(t *testing.T) {
	mongodb := func(modes ...core.Mode) core.Dependency {
		d := catalog.NewDependency("mongodb", core.EngineMongoDB, "mongo:8")
		d.Modes = modes
		return d
	}
	// need makes a new revision whose web needs the databases.
	need := func(w *reconcilertest.World, id core.EnvID, databases ...string) {
		web := w.Cat.Components["web"]
		web.Needs.Dependencies = nil
		if len(databases) > 0 {
			web.Needs.Dependencies = map[string]core.DependencyNeed{"mongodb": {Databases: databases}}
		}
		w.SetComponent("web", web)
		if id != "" {
			w.Change(id, reconcilertest.Override("web", w.Push("web", "feature", nil)))
		}
	}
	destroy := func(t *testing.T, w *reconcilertest.World, id core.EnvID) {
		t.Helper()
		w.Change(id, func(e *core.Environment) { e.Goal = core.GoalDestroyed })
		w.Await(id, 5*time.Minute, core.StateDestroyed)
	}

	t.Run("never was", func(t *testing.T) {
		bubble(t, func(t *testing.T, w *reconcilertest.World) {
			w.SetDependency("mongodb", mongodb(core.ModeDedicated))
			w.Servers.Server("mongodb").SetDown(true)
			need(w, "", "shop")
			w.Start()
			id := ready(t, w, "shop")
			need(w, id)
			w.Await(id, 5*time.Minute, core.StateReady)
			destroy(t, w, id)
			nothingLeft(t, w, id)
		})
	})
	t.Run("not any more", func(t *testing.T) {
		bubble(t, func(t *testing.T, w *reconcilertest.World) {
			w.SetDependency("mongodb", mongodb(core.ModeShared, core.ModeDedicated))
			need(w, "", "shop")
			w.Start()
			updated, untouched := ready(t, w, "updated"), ready(t, w, "untouched")
			w.SetDependency("mongodb", mongodb(core.ModeDedicated))
			w.Servers.Server("mongodb").SetDown(true)
			need(w, updated, "shop", "more")
			if e := w.Await(updated, 5*time.Minute, core.StateReady); e.Applied.Provisioned["mongodb"+plan.Abandoned] != "" || e.Applied.Provisioned["mongodb"] != "dedicated|more,shop" {
				t.Errorf("provisioned %v", e.Applied.Provisioned)
			}
			destroy(t, w, updated)
			destroy(t, w, untouched)
		})
	})
	t.Run("not in the catalog", func(t *testing.T) {
		bubble(t, func(t *testing.T, w *reconcilertest.World) {
			w.SetDependency("mongodb", mongodb(core.ModeShared, core.ModeDedicated))
			need(w, "", "shop")
			reports := 0
			w.OnStep = func(r reconciler.StepResult) {
				if r.Key != plan.Report {
					return
				}
				if reports++; reports == 20 { // a loop without a pause would stop the clock
					go w.Stop()
				}
			}
			w.Start()
			id := ready(t, w, "shop")
			w.Servers.Server("mongodb").SetDown(true)
			w.Change(id, func(e *core.Environment) {
				e.Layers.Dependencies = map[string]core.Mode{"mongodb": core.ModeDedicated}
			})
			time.Sleep(5 * time.Minute)
			if e := w.Env(id); e.Applied.Provisioned["mongodb"+plan.Abandoned] == "" {
				t.Fatalf("nothing is left on the shared server: %v", e.Applied.Provisioned)
			}
			w.Stop()
			w.Cat.Dependencies = maps.Clone(w.Cat.Dependencies)
			delete(w.Cat.Dependencies, "mongodb")
			need(w, "")
			w.Change(id, func(e *core.Environment) { e.Layers.Dependencies = nil })
			reports = 0
			w.Start()
			w.Await(id, 5*time.Minute, core.StateReady)
			time.Sleep(10 * time.Minute)
			if reports > 1 {
				t.Errorf("%d runs for one revision", reports)
			}
		})
	})
}

func TestRedeployOneComponent(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		id := ready(t, w, "shop")
		w.Change(id, func(e *core.Environment) { e.Redeploy = map[string]int{"api": 1} })
		w.Await(id, time.Minute, core.StateReady)
		wantLog(t, w, "apply api")
		w.Change(id, func(e *core.Environment) { e.Redeploy = map[string]int{"*": 1} })
		e := w.Await(id, time.Minute, core.StateReady)
		wantLog(t, w, "apply api gate web worker")
		if len(e.Redeploy) != 0 {
			t.Errorf("open requests %v", e.Redeploy)
		}
	})
}

func TestTeardown(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		id := ready(t, w, "shop")
		w.Change(id, func(e *core.Environment) { e.Goal = core.GoalDestroyed })
		e := w.Await(id, time.Minute, core.StateDestroyed)
		wantLog(t, w, "remove", "drop", "drop")
		if e.Host != "" || e.Reserved != 0 || e.DestroyedAt == nil {
			t.Errorf("stored %+v", e)
		}
		nothingLeft(t, w, id)
	})
}

func nothingLeft(t *testing.T, w *reconcilertest.World, id core.EnvID) {
	t.Helper()
	for name, h := range w.Hosts {
		if got := h.Instances(id); len(got) != 0 {
			t.Errorf("%s still has %v", name, got)
		}
	}
	for _, name := range w.Servers.Servers() {
		if tenant, ok := w.Servers.Server(name).Tenant(id); ok {
			t.Errorf("%s still has %+v", name, tenant)
		}
	}
	for _, scope := range []core.EnvID{id, id + ".fixed"} {
		if left, err := w.Store.ListSecrets(t.Context(), "env/"+string(scope)); err != nil || len(left) != 0 {
			t.Errorf("secrets left: %v, %v", left, err)
		}
	}
}

func TestDestroyInterruptsAJob(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		w.JobTakes("migrator", 8*time.Minute)
		id := w.Create("shop")
		w.Await(id, time.Minute, core.StateMigrating)
		time.Sleep(time.Minute)
		w.Change(id, func(e *core.Environment) { e.Goal = core.GoalDestroyed })
		w.Await(id, time.Minute, core.StateDestroyed)
		nothingLeft(t, w, id)
	})
}

func TestTeardownWithoutRunnerAndServer(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		id := ready(t, w, "shop")
		w.Hosts["h1"].SetConnected(false)
		w.Servers.Server("rabbitmq").SetDown(true)
		w.Change(id, func(e *core.Environment) { e.Goal = core.GoalDestroyed })
		time.Sleep(time.Hour)
		if e := w.Env(id); e.State != core.StateDestroying || e.Problem == nil {
			t.Errorf("state %s, problem %+v", e.State, e.Problem)
		}
		w.Servers.Server("rabbitmq").SetDown(false)
		w.Await(id, 10*time.Minute, core.StateDestroyed)
		w.Hosts["h1"].SetConnected(true)
		time.Sleep(time.Minute)
		nothingLeft(t, w, id)
	})
}

func TestSharedServiceDown(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.NeedAccounts(core.SharedSpec{URL: "https://accounts.test"})
		w.Start()
		id := ready(t, w, "shop")
		w.SetDown("accounts", true)
		if e := w.Await(id, 5*time.Minute, core.StateDegraded); e.Problem.Reason != core.ReasonSharedServerDown || e.Problem.Component != "accounts" {
			t.Errorf("problem %+v", e.Problem)
		}
		w.SetDown("accounts", false)
		if e := w.Await(id, 5*time.Minute, core.StateReady); e.Problem != nil {
			t.Errorf("problem %+v", e.Problem)
		}
	})
}

func TestRedeployOfAJobRunsItAgain(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		id := ready(t, w, "shop")
		w.Change(id, func(e *core.Environment) { e.Redeploy = map[string]int{"seed": 1} })
		e := w.Await(id, 5*time.Minute, core.StateReady)
		wantLog(t, w, "apply", "job seed")
		if len(e.Redeploy) != 0 {
			t.Errorf("still asked for: %v", e.Redeploy)
		}
	})
}

// Whoever reads "ready" may ask for a job at once, although the run that wrote
// it has not returned yet.
func TestAJobCanStartAsSoonAsReadyIsStored(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		var m *reconciler.Manager
		answer := make(chan error, 1)
		var once sync.Once
		w.OnStep = func(r reconciler.StepResult) {
			if r.Key != plan.Report {
				return
			}
			once.Do(func() {
				e, err := w.Store.EnvironmentByName(t.Context(), "shop")
				if err == nil {
					_, err = m.RunJob(t.Context(), e.ID, core.RunJobRequest{Component: "e2e"}, "user:anna@test")
				}
				answer <- err
			})
		}
		m = w.Start()
		ready(t, w, "shop")
		if err := <-answer; err != nil {
			t.Error(err)
		}
	})
}

// A shared server that was down before the environment was provisioned on it
// says nothing about the environment.
func TestAnOldCheckOfASharedServerDoesNotDegrade(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Servers.Server("postgres").SetDown(true)
		w.Start()
		time.Sleep(time.Second) // the first check fails
		w.Servers.Server("postgres").SetDown(false)
		id := ready(t, w, "shop")
		for range 90 {
			time.Sleep(time.Second)
			if e := w.Env(id); e.State != core.StateReady {
				t.Fatalf("state %s, problem %+v", e.State, e.Problem)
			}
		}
	})
}

func TestASharedServerThatIsBackCountsSoon(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		id := ready(t, w, "shop")
		w.Servers.Server("rabbitmq").SetDown(true)
		if e := w.Await(id, 3*time.Minute, core.StateDegraded); e.Problem.Reason != core.ReasonSharedServerDown || e.Problem.Component != "rabbitmq" {
			t.Errorf("problem %+v", e.Problem)
		}
		w.Servers.Server("rabbitmq").SetDown(false)
		w.Await(id, 10*time.Second, core.StateReady)
	})
}

// What may work the next time is tried five times.
func TestAStepThatKeepsFailingStopsAfterFiveAttempts(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.NeedAccounts(core.SharedSpec{URL: "https://accounts.test", EnvHook: "/hook"})
		w.Break("accounts", "", true)
		w.Start()
		id := w.Create("shop")
		e := w.Await(id, time.Hour, core.StateFailed)
		if p := e.Problem; p.Reason != core.ReasonSharedHookFailed || p.Attempts != 5 {
			t.Errorf("problem %+v", p)
		}
		w.Break("accounts", "", false)
		w.Change(id, func(e *core.Environment) { e.Redeploy = map[string]int{"api": 1}; e.Problem = nil })
		w.Await(id, 5*time.Minute, core.StateReady)
	})
}

// A run asks the host itself whether everything serves. The last pushed report
// may be older and show the start; it must not make "ready" flicker.
func TestAReportFromTheStartDoesNotDegrade(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		m := w.Start()
		id := ready(t, w, "shop")
		// An update without a job goes from healthy to ready at once. It gets
		// healthy between two reports, which come once a second, and the
		// wake-ups make the run see that before the next report.
		w.Hosts["h1"].StartTakes(4500 * time.Millisecond)
		w.Change(id, reconcilertest.Override("web", w.Push("web", "feature", nil)))
		for range 100 {
			time.Sleep(130 * time.Millisecond)
			m.Notify(id)
		}
		if e := w.Await(id, 2*time.Minute, core.StateReady); e.Applied.Revision != 2 {
			t.Fatalf("applied revision %d", e.Applied.Revision)
		}
		evs, err := w.Store.Events(t.Context(), id, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range evs {
			if ev.State == core.StateDegraded {
				t.Errorf("degraded: %s", ev.Message)
			}
		}
	})
}

package reconciler_test

import (
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler"
	"bento/internal/reconciler/reconcilertest"
)

func startTest(t *testing.T, w *reconcilertest.World, m *reconciler.Manager, id core.EnvID) core.JobRun {
	t.Helper()
	j, err := m.RunTest(t.Context(), id, w.Env(id).Revision, 1, "e2e")
	if err != nil {
		t.Fatal(err)
	}
	synctest.Wait() // the job runs on the host
	return j
}

func runState(t *testing.T, w *reconcilertest.World, id string) core.JobRun {
	t.Helper()
	j, err := w.Store.JobRun(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func TestAnAutomaticRunIsNoUse(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		m := w.Start()
		id := ready(t, w, "shop")
		before := w.Env(id).LastUsed
		time.Sleep(time.Hour)
		j := startTest(t, w, m, id)
		if m.JobRunning(id) {
			t.Error("it counts as a job that somebody waits for")
		}
		if _, err := m.RunTest(t.Context(), id, 1, 1, "e2e"); !core.IsReason(err, core.ReasonConflict) {
			t.Errorf("a second one beside it: %v", err)
		}
		time.Sleep(time.Minute)
		if j = runState(t, w, j.ID); j.State != core.JobSucceeded || !j.Automatic || j.ReportRef == "" {
			t.Errorf("run %+v", j)
		}
		if at := w.Env(id).LastUsed; !at.Equal(before) {
			t.Errorf("last used moved by %s", at.Sub(before))
		}
		if _, err := m.RunTest(t.Context(), id, 2, 1, "e2e"); !core.IsReason(err, core.ReasonConflict) {
			t.Errorf("a test of a revision that does not run: %v", err)
		}
	})
}

func TestAnAutomaticRunGivesWay(t *testing.T) {
	changes := map[string]struct {
		change func(w *reconcilertest.World, m *reconciler.Manager, id core.EnvID)
		state  core.State
	}{
		"update": {func(w *reconcilertest.World, _ *reconciler.Manager, id core.EnvID) {
			w.Change(id, reconcilertest.Override("web", w.Push("web", "feature", nil)))
		}, core.StateReady},
		"stop": {func(w *reconcilertest.World, _ *reconciler.Manager, id core.EnvID) {
			w.Change(id, func(e *core.Environment) { e.Goal = core.GoalStopped })
		}, core.StateStopped},
		"destroy": {func(w *reconcilertest.World, _ *reconciler.Manager, id core.EnvID) {
			w.Change(id, func(e *core.Environment) { e.Goal = core.GoalDestroyed })
		}, core.StateDestroyed},
	}
	for name, c := range changes {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *reconcilertest.World) {
				m := w.Start()
				id := ready(t, w, "shop")
				w.JobTakes("e2e", 15*time.Minute)
				j := startTest(t, w, m, id)
				c.change(w, m, id)
				w.Await(id, time.Minute, c.state)
				time.Sleep(time.Minute)
				if j = runState(t, w, j.ID); j.State != core.JobCancelled || j.ExitCode != nil || j.Problem == "" {
					t.Errorf("run %+v", j)
				}
				if name == "update" {
					startTest(t, w, m, id) // the host is free again
				}
			})
		})
	}
}

func TestACancelledTestEndsOnItsHost(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		m := w.Start()
		id := ready(t, w, "shop")
		w.JobTakes("e2e", 15*time.Minute)
		j := startTest(t, w, m, id)
		wantLog(t, w, "job e2e")

		// The host is away: the update waits for the host, not for the job, and the
		// run ends when the host is back.
		w.Hosts["h1"].SetConnected(false)
		m.CancelTest(id, j.ID)
		time.Sleep(time.Minute)
		if got := runState(t, w, j.ID); got.State != core.JobRunning {
			t.Errorf("closed before the host knows: %+v", got)
		}
		w.Hosts["h1"].SetConnected(true)
		time.Sleep(time.Minute)
		if got := runState(t, w, j.ID); got.State != core.JobCancelled {
			t.Errorf("run %+v", got)
		}
		wantLog(t, w, "cancel job "+j.ID)

		// A restart in the middle leaves the run open, and it goes on.
		j = startTest(t, w, m, id)
		w.Stop()
		m = w.Start()
		time.Sleep(time.Minute)
		if got := runState(t, w, j.ID); got.State != core.JobRunning {
			t.Errorf("after a restart: %+v", got)
		}
		m.CancelTest(id, j.ID)
		time.Sleep(time.Second)
		if got := runState(t, w, j.ID); got.State != core.JobCancelled {
			t.Errorf("run %+v", got)
		}
	})
}

// A runner of the version before cannot cancel a job. Nothing waits for it.
func TestAnOldRunnerCannotCancel(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Hosts["h1"].Outdated()
		m := w.Start()
		id := ready(t, w, "shop")
		w.JobTakes("e2e", 15*time.Minute)
		j := startTest(t, w, m, id)
		w.Change(id, reconcilertest.Override("web", w.Push("web", "feature", nil)))
		w.Await(id, time.Minute, core.StateReady)
		time.Sleep(time.Second)
		if got := runState(t, w, j.ID); got.State != core.JobCancelled {
			t.Errorf("run %+v", got)
		}
	})
}

func TestSomebodysJobStillKeepsUpdatesAway(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		m := w.Start()
		id := ready(t, w, "shop")
		w.JobTakes("e2e", 10*time.Minute)
		if _, err := m.RunJob(t.Context(), id, core.RunJobRequest{Component: "e2e"}, "user:anna@test"); err != nil {
			t.Fatal(err)
		}
		if _, err := m.RunTest(t.Context(), id, 1, 1, "e2e"); !core.IsReason(err, core.ReasonConflict) {
			t.Errorf("an automatic run beside it: %v", err)
		}
		w.Change(id, reconcilertest.Override("web", w.Push("web", "feature", nil)))
		time.Sleep(5 * time.Minute)
		if e := w.Env(id); e.Applied.Revision != 1 {
			t.Error("the update went over the job of a person")
		}
		w.Await(id, 10*time.Minute, core.StateReady)
	})
}

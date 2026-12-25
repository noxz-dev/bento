package reconciler_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler/reconcilertest"
)

func moveTo(host core.HostID) func(*core.Environment) {
	return func(e *core.Environment) { e.MoveTo = host }
}

// moves are what the history says about changes of the host.
func moves(t *testing.T, w *reconcilertest.World, id core.EnvID) (out []string) {
	t.Helper()
	events, err := w.Store.RecentEvents(t.Context(), core.EventFilter{Env: id, Type: "move", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		out = append(out, e.Message)
	}
	return out // the newest first
}

func TestAnEnvironmentMovesWhereItIsAsked(t *testing.T) {
	for name, mode := range map[string]func(*core.Environment){"shared": func(*core.Environment) {}, "dedicated": own} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *reconcilertest.World) {
				w.Start()
				id := ready(t, w, "shop", mode)
				w.AddHost("h2", 16*gib)
				w.AddHost("h3", 64*gib)
				if name == "dedicated" {
					writeOwn(t, w, id, "order", "1")
				}
				before := w.Env(id)
				w.Change(id, moveTo("h2"))
				e := w.Await(id, 5*time.Minute, core.StateReady)
				if e.Host != "h2" || e.MoveTo != "" || e.MovedAt == nil || e.Problem != nil || e.Applied.DataEpoch != before.Applied.DataEpoch {
					t.Fatalf("stored %+v", e)
				}
				// No job runs again, and the images arrive before anything stops.
				if name == "dedicated" {
					wantLog(t, w, "prepare", "stop", "read volume postgres-data", "write volume postgres-data", "remove", "apply api gate postgres web worker")
					if got := readOwn(t, w, id, "order"); got != "1" {
						t.Errorf("the data after the move: %q", got)
					}
					if w.Servers.Has(string(id) + "/postgres@h1") {
						t.Error("the old host still has the data")
					}
				} else {
					wantLog(t, w, "prepare", "remove", "apply api gate web worker")
				}
				if n := len(w.Hosts["h1"].Running(id)); n != 0 {
					t.Errorf("%d containers are left on h1", n)
				}
				if got := moves(t, w, id); !slices.Equal(got, []string{"Moved from host h1 to h2"}) {
					t.Errorf("history %q", got)
				}
			})
		})
	}
}

func TestAMoveWithoutAChanceChangesNothing(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		m := w.Start()
		id := ready(t, w, "shop", own)
		w.AddHost("small", 1<<20)
		w.AddHost("h3", 16*gib)
		if err := m.SetDraining(t.Context(), "h3", true); err != nil {
			t.Fatal(err)
		}
		instances := w.Hosts["h1"].Instances(id)
		for i, host := range []core.HostID{"small", "h3", "none", "h1"} {
			w.Change(id, moveTo(host))
			time.Sleep(time.Minute)
			if e := w.Env(id); e.Host != "h1" || e.MoveTo != "" || e.State != core.StateReady {
				t.Errorf("%s: stored %+v", host, e)
			}
			if got := moves(t, w, id); len(got) != i+1 || !strings.HasPrefix(got[0], "Stays on host h1: ") {
				t.Errorf("%s: history %q", host, got)
			}
		}
		wantLog(t, w)
		if now := w.Hosts["h1"].Instances(id); len(now) != 5 || now["api"] != instances["api"] {
			t.Error("containers were replaced")
		}
	})
}

// A copy can break at any moment. The environment then runs where it was.
func TestACopyThatBreaksLeavesTheDataWhereItWas(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		id := ready(t, w, "shop", own)
		writeOwn(t, w, id, "order", "1")
		w.AddHost("h2", 16*gib)
		w.FailVolumes(1)
		w.Change(id, moveTo("h2"))
		e := w.Await(id, 10*time.Minute, core.StateReady)
		if e.Host != "h1" || e.MoveTo != "" || readOwn(t, w, id, "order") != "1" {
			t.Fatalf("stored %+v", e)
		}
		if got := moves(t, w, id); len(got) != 1 || !strings.HasPrefix(got[0], "Stays on host h1, because the move to h2 failed") {
			t.Errorf("history %q", got)
		}
		time.Sleep(time.Minute)
		if w.Servers.Has(string(id) + "/postgres@h2") {
			t.Error("half a copy is left on h2")
		}
		w.Change(id, moveTo("h2"))
		if e := w.Await(id, 10*time.Minute, core.StateReady); e.Host != "h2" || readOwn(t, w, id, "order") != "1" {
			t.Errorf("the second attempt: %+v", e)
		}
	})
}

func TestAMoveSurvivesACrashAtAnyMoment(t *testing.T) {
	t.Parallel()
	crashes(t, func(t *testing.T, w *reconcilertest.World, n int) bool {
		w.Start()
		id := ready(t, w, "shop", own)
		writeOwn(t, w, id, "order", "1")
		w.AddHost("h2", 16*gib)
		crashed := outlive(w, n, func() { w.Change(id, moveTo("h2")) })
		time.Sleep(5 * time.Minute)
		e := w.Await(id, 10*time.Minute, core.StateReady)
		if e.Host != "h2" || e.MoveTo != "" || readOwn(t, w, id, "order") != "1" {
			t.Errorf("stored %+v", e)
		}
		if len(w.Hosts["h2"].Running(id)) != 5 || len(w.Hosts["h1"].Running(id)) != 0 || w.Servers.Has(string(id)+"/postgres@h1") {
			t.Error("not exactly one copy is left")
		}
		return crashed
	})
}

func TestADrainTakesTheDataAlong(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		m := w.Start()
		id := ready(t, w, "shop", own)
		asleep := ready(t, w, "asleep", own)
		writeOwn(t, w, id, "order", "1")
		writeOwn(t, w, asleep, "order", "2")
		w.Change(asleep, func(e *core.Environment) { e.Goal = core.GoalStopped })
		w.Await(asleep, 5*time.Minute, core.StateStopped)
		w.AddHost("h2", 16*gib)
		if err := m.SetDraining(t.Context(), "h1", true); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Minute)
		if e := w.Await(id, 10*time.Minute, core.StateReady); e.Host != "h2" || readOwn(t, w, id, "order") != "1" {
			t.Errorf("stored %+v", e)
		}
		// A stopped one stays until somebody needs it.
		if e := w.Env(asleep); e.Host != "h1" || e.State != core.StateStopped {
			t.Errorf("the stopped one: %+v", e)
		}
		w.Change(asleep, func(e *core.Environment) { e.Goal = core.GoalRunning })
		if e := w.Await(asleep, 10*time.Minute, core.StateReady); e.Host != "h2" || readOwn(t, w, asleep, "order") != "2" {
			t.Errorf("after its start: %+v", e)
		}
	})
}

func TestANewIntentEndsAMove(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		id := ready(t, w, "shop", own)
		writeOwn(t, w, id, "order", "1")
		w.AddHost("h2", 16*gib)
		w.Before = func(c *reconcilertest.Call) bool {
			if c.Op == "read volume" {
				w.Change(id, func(e *core.Environment) { e.Goal = core.GoalStopped })
			}
			return false
		}
		w.Change(id, moveTo("h2"))
		e := w.Await(id, 10*time.Minute, core.StateStopped)
		time.Sleep(5 * time.Minute)
		if e.MoveTo != "" || w.Servers.Has(string(id)+"/postgres@h1") == w.Servers.Has(string(id)+"/postgres@h2") {
			t.Errorf("stored %+v", e)
		}
		w.Before = nil
		w.Change(id, func(e *core.Environment) { e.Goal = core.GoalRunning })
		if w.Await(id, 10*time.Minute, core.StateReady); readOwn(t, w, id, "order") != "1" {
			t.Error("the data is gone")
		}
	})
}

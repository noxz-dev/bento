package reconciler_test

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/reconciler/plan"
	"bento/internal/reconciler/reconcilertest"
)

// everyCrash runs act once for every change that the manager makes to the store,
// a host or a server because of it. Each time the control process dies right
// before or right after that change, and a new one has to finish the work.
func everyCrash(t *testing.T, prepare func(*testing.T, *reconcilertest.World) core.EnvID, act func(*reconcilertest.World, core.EnvID), check func(*testing.T, *reconcilertest.World, core.EnvID)) {
	t.Parallel()
	const parallel = 8
	points := make([]int, parallel)
	for lane := range parallel {
		t.Run(fmt.Sprint("lane", lane), func(t *testing.T) {
			t.Parallel()
			for n, crashed := lane+1, true; crashed; n += parallel {
				synctest.Test(t, func(t *testing.T) {
					w := reconcilertest.New(t)
					w.AddHost("h1", 16*gib)
					w.Start()
					id := prepare(t, w)
					w.CrashAt(n)
					act(w, id)
					time.Sleep(5 * time.Minute)
					crashed = w.Crashed()
					w.CrashAt(0)
					w.Stop()
					w.Start()
					check(t, w, id)
					if t.Failed() {
						t.Logf("crash point %d, done %q", n, w.Log())
					}
				})
				if t.Failed() {
					return
				}
				if crashed {
					points[lane]++
				}
			}
		})
	}
	t.Cleanup(func() {
		total := 0
		for _, n := range points {
			total += n
		}
		if !t.Failed() && total < 5 {
			t.Errorf("only %d crash points", total)
		}
		t.Logf("%d crash points", total)
	})
}

func settled(t *testing.T, w *reconcilertest.World, id core.EnvID, epoch int) core.Environment {
	t.Helper()
	e := w.Await(id, 15*time.Minute, core.StateReady)
	if e.Problem != nil || e.Applied.Revision != e.Revision || e.Applied.DataEpoch != epoch || e.ResetWanted > e.Applied.DataEpoch || len(e.Redeploy) != 0 {
		t.Errorf("stored %+v", e)
	}
	w.Log()
	time.Sleep(3 * time.Minute)
	if log := w.Log(); len(log) != 0 {
		t.Errorf("work after the end: %v", log)
	}
	if e := w.Env(id); e.State != core.StateReady {
		t.Errorf("state %s, problem %+v", e.State, e.Problem)
	}
	return e
}

func fresh(*testing.T, *reconcilertest.World) core.EnvID { return "" }

func TestRestartDuringCreate(t *testing.T) {
	everyCrash(t, fresh,
		func(w *reconcilertest.World, _ core.EnvID) { w.Create("shop") },
		func(t *testing.T, w *reconcilertest.World, _ core.EnvID) {
			e, err := w.Store.EnvironmentByName(t.Context(), "shop")
			if err != nil {
				t.Fatal(err)
			}
			settled(t, w, e.ID, 0)
			if got := w.Hosts["h1"].Running(e.ID); len(got) != 4 {
				t.Errorf("running %v", got)
			}
		})
}

func TestRestartDuringUpdate(t *testing.T) {
	everyCrash(t,
		func(t *testing.T, w *reconcilertest.World) core.EnvID { return ready(t, w, "shop") },
		func(w *reconcilertest.World, id core.EnvID) {
			c, m := w.Push("api", "feature", nil), w.Push("migrator", "feature", map[string]string{"db/002.sql": "alter"})
			w.Change(id, func(e *core.Environment) {
				reconcilertest.Override("api", c)(e)
				reconcilertest.Override("migrator", m)(e)
			})
		},
		func(t *testing.T, w *reconcilertest.World, id core.EnvID) {
			e := settled(t, w, id, 0)
			if len(e.Applied.Migrations) != 2 || w.Hosts["h1"].Running(id)["api"] != w.Git.Head("api", "feature") {
				t.Errorf("stored %+v", e)
			}
		})
}

func TestRestartDuringReset(t *testing.T) {
	everyCrash(t,
		func(t *testing.T, w *reconcilertest.World) core.EnvID { return ready(t, w, "shop") },
		func(w *reconcilertest.World, id core.EnvID) {
			w.Change(id, func(e *core.Environment) { e.ResetWanted = 1 })
		},
		func(t *testing.T, w *reconcilertest.World, id core.EnvID) { settled(t, w, id, 1) })
}

func TestRestartDuringModeChange(t *testing.T) {
	everyCrash(t,
		func(t *testing.T, w *reconcilertest.World) core.EnvID { return ready(t, w, "shop") },
		func(w *reconcilertest.World, id core.EnvID) {
			w.Change(id, func(e *core.Environment) {
				e.Layers.Dependencies = map[string]core.Mode{"postgres": core.ModeDedicated}
			})
		},
		func(t *testing.T, w *reconcilertest.World, id core.EnvID) {
			settled(t, w, id, 0)
			if _, ok := w.Servers.Server("postgres").Tenant(id); ok {
				t.Error("the data on the shared server is still there")
			}
		})
}

func TestRestartDuringTeardown(t *testing.T) {
	everyCrash(t,
		func(t *testing.T, w *reconcilertest.World) core.EnvID { return ready(t, w, "shop") },
		func(w *reconcilertest.World, id core.EnvID) {
			w.Change(id, func(e *core.Environment) { e.Goal = core.GoalDestroyed })
		},
		func(t *testing.T, w *reconcilertest.World, id core.EnvID) {
			w.Await(id, 10*time.Minute, core.StateDestroyed)
			nothingLeft(t, w, id)
		})
}

func TestRestartDuringMove(t *testing.T) {
	everyCrash(t,
		func(t *testing.T, w *reconcilertest.World) core.EnvID {
			id := ready(t, w, "shop")
			w.AddHost("h2", 16*gib)
			return id
		},
		func(w *reconcilertest.World, id core.EnvID) { w.Hosts["h1"].SetConnected(false) },
		func(t *testing.T, w *reconcilertest.World, id core.EnvID) {
			time.Sleep(10 * time.Minute) // a new process counts from its start
			e := settled(t, w, id, 0)
			if e.Host != "h2" {
				t.Errorf("host %s", e.Host)
			}
			w.Hosts["h1"].SetConnected(true)
			time.Sleep(time.Minute)
			if got := w.Hosts["h1"].Instances(id); len(got) != 0 {
				t.Errorf("the old host still has %v", got)
			}
		})
}

func TestHostLossAndReturn(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		id := ready(t, w, "shop")
		w.AddHost("h2", 16*gib)
		old, _ := w.Servers.Server("postgres").Tenant(id)

		// A short interruption changes nothing.
		w.Hosts["h1"].SetConnected(false)
		time.Sleep(2 * time.Minute)
		w.Hosts["h1"].SetConnected(true)
		time.Sleep(5 * time.Minute)
		wantLog(t, w)

		w.Hosts["h1"].SetConnected(false)
		time.Sleep(170 * time.Second)
		if e := w.Env(id); e.Host != "h1" {
			t.Errorf("moved to %s too early", e.Host)
		}
		time.Sleep(5 * time.Minute)
		e := w.Await(id, time.Minute, core.StateReady)
		if e.Host != "h2" {
			t.Fatalf("host %s, problem %+v", e.Host, e.Problem)
		}
		// New passwords first, so that the old copy cannot write any more.
		wantLog(t, w, "rotate", "rotate", "apply api gate web worker")
		now, _ := w.Servers.Server("postgres").Tenant(id)
		if now.Password == old.Password || now.Stores[0].Incarnation != old.Stores[0].Incarnation {
			t.Errorf("tenant %+v was %+v", now, old)
		}

		if len(w.Hosts["h1"].Running(id)) == 0 {
			t.Error("the old copy should still run")
		}
		w.Hosts["h1"].SetConnected(true)
		time.Sleep(time.Minute)
		wantLog(t, w, "remove")
		if len(w.Hosts["h1"].Instances(id)) != 0 || len(w.Hosts["h2"].Running(id)) != 4 {
			t.Error("the returned host keeps its copy, or the new one lost it")
		}
		if e := w.Env(id); e.State != core.StateReady || e.Host != "h2" {
			t.Errorf("stored %+v", e)
		}
	})
}

func TestHostLossCountsOnlyWhileControlRuns(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		id := ready(t, w, "shop")
		w.AddHost("h2", 16*gib)
		w.Stop()
		w.Hosts["h1"].SetConnected(false)
		time.Sleep(time.Hour)
		w.Start()
		time.Sleep(2 * time.Minute)
		if e := w.Env(id); e.Host != "h1" {
			t.Errorf("moved to %s although nobody listened", e.Host)
		}
		w.Hosts["h1"].SetConnected(true)
		time.Sleep(5 * time.Minute)
		if e := w.Env(id); e.Host != "h1" || e.State != core.StateReady {
			t.Errorf("stored %+v", e)
		}
		wantLog(t, w)
	})
}

func TestAHostThatStaysAwayDoesNotFillTheHistory(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		id := ready(t, w, "shop")
		w.Hosts["h1"].SetConnected(false)
		w.Edit(id, func(e *core.Environment) { e.Applied.StartedRev = 0 })
		time.Sleep(5 * time.Minute)
		count := func() int {
			events, err := w.Store.Events(t.Context(), id, 0, 10000)
			if err != nil {
				t.Fatal(err)
			}
			return len(events)
		}
		before := count()
		time.Sleep(time.Hour)
		if more := count() - before; more > 0 {
			t.Errorf("%d more events in an hour without news", more)
		}
		w.Hosts["h1"].SetConnected(true)
		w.Await(id, 2*time.Minute, core.StateReady)
		wantLog(t, w, "apply")
	})
}

func TestDrainWhileStarting(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		if err := w.NewManager().SetDraining(t.Context(), "h1", true); !core.IsReason(err, core.ReasonRunnerUnavailable) {
			t.Errorf("before the hosts are read: %v", err)
		}
		m := w.Start()
		time.Sleep(time.Second)
		if err := m.SetDraining(t.Context(), "nowhere", true); !core.IsReason(err, core.ReasonNotFound) {
			t.Errorf("an unknown host: %v", err)
		}
	})
}

func TestOnlyHostLostWaitsForItsReturn(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		id := ready(t, w, "shop")
		w.Hosts["h1"].SetConnected(false)
		e := w.Await(id, 10*time.Minute, core.StateDegraded)
		if e.Problem == nil || e.Problem.Reason != core.ReasonRunnerUnavailable {
			t.Errorf("problem %+v", e.Problem)
		}
		time.Sleep(time.Hour)
		w.Hosts["h1"].SetConnected(true)
		w.Await(id, 2*time.Minute, core.StateReady)
		wantLog(t, w)
	})
}

func TestDedicatedDataStaysWithItsHost(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		id := ready(t, w, "shop", func(e *core.Environment) {
			e.Layers.Dependencies = map[string]core.Mode{"postgres": core.ModeDedicated}
		})
		w.AddHost("h2", 16*gib)
		w.Hosts["h1"].SetConnected(false)
		time.Sleep(20 * time.Minute)
		if e := w.Env(id); e.Host != "h1" || e.Problem == nil {
			t.Errorf("stored %+v", e)
		}
		// Whoever gives up the data gets another host.
		w.Change(id, func(e *core.Environment) { e.ResetWanted = 1 })
		if e := w.Await(id, 10*time.Minute, core.StateReady); e.Host != "h2" || e.Applied.DataEpoch != 1 {
			t.Errorf("stored %+v", e)
		}
	})
}

func TestDrainMovesOneAfterTheOther(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		m := w.Start()
		var ids []core.EnvID
		for _, name := range []string{"one", "two", "three"} {
			ids = append(ids, ready(t, w, name))
		}
		w.AddHost("h2", 16*gib)
		if err := m.SetDraining(t.Context(), "h1", true); err != nil {
			t.Fatal(err)
		}
		most := 0
		for deadline := time.Now().Add(20 * time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
			busy, left := 0, 0
			for _, id := range ids {
				e := w.Env(id)
				if e.State != core.StateReady {
					busy++
				}
				if e.Host == "h1" {
					left++
				}
			}
			most = max(most, busy)
			if left+busy == 0 {
				break
			}
		}
		if most != 1 {
			t.Errorf("%d environments moved at the same time", most)
		}
		for _, id := range ids {
			if e := w.Env(id); e.Host != "h2" || e.State != core.StateReady || len(w.Hosts["h1"].Instances(id)) != 0 {
				t.Errorf("stored %+v", e)
			}
		}
		// A draining host takes nobody.
		if id := ready(t, w, "four"); w.Env(id).Host != "h2" {
			t.Error("placed on a draining host")
		}
	})
}

// Two environments that could move, but for one that queued before them, once
// woke each other without end, and simulated time stood still.
func TestDrainWaitsBehindTheQueue(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		tight(w, 2)
		m := w.Start()
		one, two := ready(t, w, "one"), ready(t, w, "two")
		third := w.Create("third")
		queued(t, w, third)
		w.AddHost("h2", 16*gib)
		if err := m.SetDraining(t.Context(), "h1", true); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Minute)
		for _, id := range []core.EnvID{one, two} {
			if e := w.Env(id); e.State != core.StateReady || e.Host != "h1" {
				t.Errorf("%s did not keep running where it is: %s on %s", e.Name, e.State, e.Host)
			}
		}
		// Room for the third lets everyone go on.
		w.Change(one, func(e *core.Environment) { e.Goal = core.GoalDestroyed })
		time.Sleep(20 * time.Minute)
		for _, id := range []core.EnvID{two, third} {
			if e := w.Env(id); e.State != core.StateReady || e.Host != "h2" {
				t.Errorf("%s is %s on %s", e.Name, e.State, e.Host)
			}
		}
	})
}

// tight leaves room for n environments.
func tight(w *reconcilertest.World, n int) {
	w.Config.Capacity.Max = fmt.Sprint(n)
}

func queued(t *testing.T, w *reconcilertest.World, id core.EnvID) {
	t.Helper()
	time.Sleep(time.Minute)
	if e := w.Env(id); e.QueuedAt == nil || e.State.Settled() {
		t.Fatalf("%s is %s, not queued: %+v", e.Name, e.State, e.Problem)
	}
}

func TestWithoutAHostTheProblemSaysSo(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		w.Hosts["h1"].SetConnected(false)
		id := w.Create("shop")
		queued(t, w, id)
		if e := w.Env(id); e.Problem == nil || e.Problem.Reason != core.ReasonNoHost {
			t.Errorf("without a connected host: %+v", e.Problem)
		}
		w.Hosts["h1"].SetConnected(true)
		if e := w.Await(id, time.Minute, core.StateReady); e.QueuedAt != nil || e.Problem != nil {
			t.Errorf("after the host came: queued %v, problem %+v", e.QueuedAt, e.Problem)
		}
	})
}

func TestQueueKeepsItsOrder(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		m := w.Start()
		tight(w, 1)
		first := ready(t, w, "first")
		second := w.Create("second")
		queued(t, w, second)
		time.Sleep(time.Minute)
		third := w.Create("third")
		queued(t, w, third)
		if e := w.Env(second); e.Problem == nil || e.Problem.Reason != core.ReasonNoCapacity || e.QueuedAt == nil {
			t.Errorf("stored %+v", e)
		}
		time.Sleep(time.Hour)
		if e := w.Env(second); e.QueuedAt == nil || m.Activity(second).Step != core.StepPlace {
			t.Errorf("%s, activity %+v", e.State, m.Activity(second))
		}

		// The order survives a restart, whoever asks first.
		w.Stop()
		m = w.Start()
		m.Notify(third)
		w.Change(first, func(e *core.Environment) { e.Goal = core.GoalDestroyed })
		w.Await(second, 5*time.Minute, core.StateReady)
		if e := w.Env(third); e.QueuedAt == nil {
			t.Errorf("third is %s", e.State)
		}
		w.Change(second, func(e *core.Environment) { e.Goal = core.GoalStopped })
		w.Await(third, 5*time.Minute, core.StateReady)
	})
}

// The API answers before Run has read the store, and jumping the queue is no
// more possible then than right after it.
func TestTheQueueCountsBeforeTheManagerRuns(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Create("first", func(e *core.Environment) { e.QueuedAt = new(time.Now()) })
		m := w.NewManager()
		m.HostConnected(w.Hosts["h1"].Info)
		if reason, err := m.WouldQueue(t.Context(), core.Environment{ID: "second"}, gib, gib); err != nil || reason != core.ReasonNoCapacity {
			t.Errorf("reason %q, %v", reason, err)
		}
	})
}

func TestADryRunKnowsWhereTheDataIs(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		m := w.Start()
		id := ready(t, w, "shop", own)
		w.AddHost("h2", 16*gib)
		w.Change(id, func(e *core.Environment) { e.Goal = core.GoalStopped })
		e := w.Await(id, time.Minute, core.StateStopped)
		if reason, err := m.WouldQueue(t.Context(), e, gib, gib); err != nil || reason != "" {
			t.Errorf("with its host: %q, %v", reason, err)
		}
		w.Hosts["h1"].SetConnected(false)
		if reason, err := m.WouldQueue(t.Context(), e, gib, gib); err != nil || reason != core.ReasonNoCapacity {
			t.Errorf("without its host: %q, %v", reason, err)
		}
		w.Change(id, func(e *core.Environment) { e.Goal = core.GoalRunning })
		queued(t, w, id)
	})
}

func TestMemoryLimitsPlacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := reconcilertest.New(t)
		w.Start()
		id := w.Create("shop")
		queued(t, w, id)
		// The environment needs 1056 MiB.
		w.AddHost("small", gib)
		time.Sleep(5 * time.Minute)
		if e := w.Env(id); e.QueuedAt == nil {
			t.Errorf("state %s", e.State)
		}
		w.AddHost("big", 16*gib)
		if e := w.Await(id, 5*time.Minute, core.StateReady); e.Host != "big" {
			t.Errorf("host %s", e.Host)
		}
	})
}

// What sleeps gives its room to others, and takes it back without asking.
func TestAServiceThatSleepsGivesItsRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := reconcilertest.New(t)
		api := w.Cat.Components["api"]
		api.Sleep = &core.Sleep{After: core.Duration(10 * time.Minute)}
		w.SetComponent("api", api)
		w.Config.Capacity.Overcommit = 10
		w.Start()
		// Each environment needs 1072 MiB, and 256 less while api sleeps.
		const each, less = int64(1072) << 20, int64(256) << 20
		h1 := w.AddHost("h1", 2*each-less)
		first := ready(t, w, "first")
		if got := w.Env(first).Reserved; got != each {
			t.Fatalf("%d MiB are reserved", got>>20)
		}
		second := w.Create("second")
		queued(t, w, second)

		instances := h1.Instances(first)
		if !h1.Sleep(first, "api", true) {
			t.Fatal("api does not sleep")
		}
		w.Await(second, 5*time.Minute, core.StateReady)
		reserved := func() int64 {
			t.Helper()
			hosts, err := w.Manager().Hosts(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			return hosts[0].Reserved
		}
		if got := reserved(); got != 2*each-less {
			t.Errorf("%d MiB are reserved while api sleeps", got>>20)
		}
		time.Sleep(time.Hour)
		if e := w.Env(first); e.State != core.StateReady || !maps.Equal(h1.Instances(first), instances) {
			t.Errorf("one that sleeps is %s, %+v", e.State, e.Problem)
		}

		h1.Sleep(first, "api", false)
		time.Sleep(5 * time.Minute)
		if got := reserved(); got != 2*each {
			t.Errorf("%d MiB are reserved after api woke up", got>>20)
		}
		third := w.Create("third")
		queued(t, w, third)

		// The host has less than an update asks for. That is no reason to leave it.
		w.Change(third, func(e *core.Environment) { e.Goal = core.GoalDestroyed })
		w.AddHost("h2", 16*gib)
		for _, id := range []core.EnvID{first, second} {
			before := h1.Instances(id)["api"]
			w.Change(id, func(e *core.Environment) { e.Redeploy = map[string]int{"api": 1} })
			time.Sleep(5 * time.Minute)
			if e := w.Env(id); e.State != core.StateReady || e.Host != "h1" || h1.Instances(id)["api"] == before {
				t.Errorf("after a redeploy %s is %s on %s, %+v", e.Name, e.State, e.Host, e.Problem)
			}
		}

		// One that does not get healthy after its sleep is a problem like any other.
		h1.Sleep(first, "api", true)
		time.Sleep(time.Minute)
		w.Break("api", w.Git.Head("api", "main"), true)
		h1.Sleep(first, "api", false)
		if e := w.Await(first, time.Minute, core.StateDegraded); e.Problem.Reason != core.ReasonServiceUnhealthy || e.Problem.Component != "api" {
			t.Errorf("problem %+v", e.Problem)
		}
	})
}

// The runner of a host may be older than doors.
func TestNothingSleepsUnderAnOldRunner(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		api := w.Cat.Components["api"]
		api.Sleep = &core.Sleep{After: core.Duration(10 * time.Minute)}
		w.SetComponent("api", api)
		w.Hosts["h1"].Info.Sleeps = false
		w.Start()
		id := ready(t, w, "shop")
		if e := w.Env(id); w.Hosts["h1"].Sleep(id, "api", true) || len(e.Sleepers) > 0 {
			t.Errorf("api sleeps: %v", e.Sleepers)
		}
	})
}

func TestIdleEnvironmentsMakeRoom(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		tight(w, 3)
		oldest := ready(t, w, "oldest")
		time.Sleep(time.Hour)
		older := ready(t, w, "older")
		keep := ready(t, w, "keep", func(e *core.Environment) { e.Layers.Policy.IdleStopAfter = 0 })
		time.Sleep(6 * time.Hour)
		if e := w.Env(oldest); e.State != core.StateReady {
			t.Errorf("stopped without need: %s", e.State)
		}
		w.Log()
		ready(t, w, "new")
		if a, b, c := w.Env(oldest), w.Env(older), w.Env(keep); a.State != core.StateStopped || b.State != core.StateReady || c.State != core.StateReady {
			t.Errorf("states %s %s %s", a.State, b.State, c.State)
		}
		// Both that are left are older than the limit but one never stops, so
		// the next two get one place.
		four, five := w.Create("four"), w.Create("five")
		time.Sleep(10 * time.Minute)
		if a, b := w.Env(four), w.Env(five); (a.QueuedAt == nil) == (b.QueuedAt == nil) || (a.State == core.StateReady) == (b.State == core.StateReady) {
			t.Errorf("states %s and %s", a.State, b.State)
		}
	})
}

// A dry run has to list exactly what the manager does then.
func TestPlanEqualsExecutedSteps(t *testing.T) {
	override := func(component, branch string, files map[string]string) func(*reconcilertest.World) func(*core.Environment) {
		return func(w *reconcilertest.World) func(*core.Environment) {
			repo := w.Cat.Components[component].Repository
			return reconcilertest.Override(component, w.Push(repo, branch, files))
		}
	}
	plain := func(f func(*core.Environment)) func(*reconcilertest.World) func(*core.Environment) {
		return func(*reconcilertest.World) func(*core.Environment) { return f }
	}
	for name, change := range map[string]func(*reconcilertest.World) func(*core.Environment){
		"service":   override("web", "feature", nil),
		"migration": override("migrator", "feature", map[string]string{"db/002.sql": "alter"}),
		"seed":      override("seed", "feature", nil),
		"policy":    plain(func(e *core.Environment) { e.Layers.Policy.SeedSet = "large" }),
		"reset":     plain(func(e *core.Environment) { e.ResetWanted = 1 }),
		"stop":      plain(func(e *core.Environment) { e.Goal = core.GoalStopped }),
		"destroy":   plain(func(e *core.Environment) { e.Goal = core.GoalDestroyed }),
		"dedicated": plain(func(e *core.Environment) {
			e.Layers.Dependencies = map[string]core.Mode{"postgres": core.ModeDedicated}
		}),
		"redeploy": plain(func(e *core.Environment) { e.Redeploy = map[string]int{"api": 1} }),
		"nothing":  plain(func(e *core.Environment) {}),
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *reconcilertest.World) {
				m := w.Start()
				id := ready(t, w, "shop")
				apply := change(w)
				comparePlan(t, w, m.Planner(), id, apply)
			})
		})
	}
	t.Run("create", func(t *testing.T) {
		bubble(t, func(t *testing.T, w *reconcilertest.World) {
			w.Start()
			w.Stop() // nothing happens until the plan is made
			id := w.Create("shop")
			m := w.NewManager()
			e := w.Env(id)
			rev, err := w.Store.Revision(t.Context(), id, e.Revision)
			if err != nil {
				t.Fatal(err)
			}
			p, err := m.Planner().Plan(t.Context(), e, rev, false)
			if err != nil {
				t.Fatal(err)
			}
			w.Start()
			w.Await(id, 5*time.Minute, core.StateReady)
			sameSteps(t, w, p)
		})
	})
}

func TestThePlanNamesWhatRises(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		m := w.Start()
		id := ready(t, w, "shop")
		e := w.Env(id)
		rev, err := w.Store.Revision(t.Context(), id, e.Revision)
		if err != nil {
			t.Fatal(err)
		}
		e.Redeploy = map[string]int{"api": 1}
		w.Stop() // it reads the config that changes below
		api := w.Config.Limit("api")
		for want, limit := range map[string]config.LimitEntry{
			"Raise the memory limit from": {Memory: config.Bytes(api.Memory + gib)},
			"Raise the reservation from":  {Memory: config.Bytes(api.Memory + gib), Reserve: config.Bytes(api.Reserve + gib)},
		} {
			w.Config.Limits.Components = map[string]config.LimitEntry{"api": limit}
			p, err := m.Planner().Plan(t.Context(), e, rev, false)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(p.View().Actions, func(a core.PlanAction) bool { return strings.HasPrefix(a.Description, want) }) {
				t.Errorf("no action %q in %+v", want, p.View().Actions)
			}
		}
	})
}

func comparePlan(t *testing.T, w *reconcilertest.World, planner *plan.Planner, id core.EnvID, change func(*core.Environment)) {
	t.Helper()
	e := w.Env(id)
	change(&e)
	rev, err := w.Resolver.Compose(reconcilertest.Outside(), e, core.Cause{Actor: "test", Intent: "change"})
	if err != nil {
		t.Fatal(err)
	}
	if reflect.DeepEqual(e.Layers, w.Env(id).Layers) {
		rev.Number = e.Revision
	}
	p, err := planner.Plan(t.Context(), e, rev, false)
	if err != nil {
		t.Fatal(err)
	}
	w.Change(id, change)
	time.Sleep(10 * time.Minute)
	sameSteps(t, w, p)
}

func sameSteps(t *testing.T, w *reconcilertest.World, p plan.Plan) {
	t.Helper()
	var planned []string
	for _, i := range p.Items {
		planned = append(planned, string(i.Key))
	}
	if done := w.Steps(); !slices.Equal(planned, done) {
		t.Errorf("planned %v\ndone    %v", planned, done)
	}
}

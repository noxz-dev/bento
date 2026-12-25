package reconciler_test

import (
	"strings"
	"testing"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler/reconcilertest"
)

// inUse keeps an environment used, as visits do, until the test ends.
func inUse(t *testing.T, w *reconcilertest.World, id core.EnvID) {
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	go func() {
		for {
			w.Store.UpdateEnvironment(reconcilertest.Outside(), id, func(e *core.Environment) (*core.Revision, []core.Event, error) {
				e.LastUsed = time.Now()
				return nil, nil, nil
			})
			select {
			case <-done:
				return
			case <-time.After(time.Minute):
			}
		}
	}()
}

func TestAHotHostIsRelieved(t *testing.T) {
	for name, balance := range map[string]bool{"on": true, "off": false} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *reconcilertest.World) {
				w.Config.Capacity.Balance = &balance
				w.Start()
				quiet, small, used, data := ready(t, w, "quiet"), ready(t, w, "small"), ready(t, w, "used"), ready(t, w, "data", own)
				inUse(t, w, used)
				w.AddHost("h2", 16*gib)
				h1 := w.Hosts["h1"]
				h1.Uses(quiet, 5*gib/4, 0)
				h1.Uses(small, gib/2, 0)
				h1.Uses(used, 3*gib/2, 0)
				h1.Uses(data, gib, 0)
				time.Sleep(4 * time.Minute)
				if got := moves(t, w, quiet); len(got) != 0 {
					t.Fatalf("a short peak moved it: %q", got)
				}
				time.Sleep(26 * time.Minute)
				for id, want := range map[core.EnvID]core.HostID{quiet: "h2", small: "h1", used: "h1", data: "h1"} {
					if !balance {
						want = "h1"
					}
					if e := w.Env(id); e.Host != want || e.State != core.StateReady {
						t.Errorf("%s is on %s and %s, want %s", e.Name, e.Host, e.State, want)
					}
				}
				if !balance {
					return
				}
				got := moves(t, w, quiet)
				if len(got) != 2 || !strings.HasPrefix(got[1], "Moves to host h2, because the memory of h1 has been short for 5 minutes, and this environment uses ") {
					t.Errorf("history %q", got)
				}
			})
		})
	}
}

// Somebody is interrupted only when the host stays short for longer, and never
// for a host that would be short itself.
func TestAnEnvironmentInUseMovesLast(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Hosts["h1"].Info.CPUs = 4
		w.Start()
		used, other := ready(t, w, "used"), ready(t, w, "other")
		inUse(t, w, used)
		inUse(t, w, other)
		h2 := w.AddHost("h2", 16*gib)
		h2.Info.CPUs = 1 // too few for it
		w.Hosts["h1"].Uses(used, 0, 0.6)
		w.Hosts["h1"].Uses(other, 0, 0.5)
		time.Sleep(30 * time.Minute)
		if e := w.Env(used); e.Host != "h1" {
			t.Fatal("it moved to a host that is too small")
		}
		w.Hosts["h1"].Uses(used, 0, 0) // cool for a moment
		time.Sleep(time.Minute)
		w.AddHost("h3", 16*gib).Info.CPUs = 8
		w.Hosts["h1"].Uses(used, 0, 0.6)
		time.Sleep(14 * time.Minute)
		if e := w.Env(used); e.Host != "h1" {
			t.Fatal("it was interrupted too early")
		}
		time.Sleep(4 * time.Minute)
		if e := w.Env(used); e.Host != "h3" || e.State != core.StateReady || w.Env(other).Host != "h1" {
			t.Errorf("stored %+v", e)
		}
	})
}

// The hosts have room for one more environment together, but none of them alone.
func TestAMoveMakesRoomForTheQueue(t *testing.T) {
	for name, balance := range map[string]bool{"on": true, "off": false} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *reconcilertest.World) {
				w.Config.Capacity.Balance, w.Config.Capacity.Overcommit = &balance, 10
				w.Start()
				small, large := ready(t, w, "small"), ready(t, w, "large", own)
				s, l := w.Env(small).Reserved, w.Env(large).Reserved
				w.Change(large, func(e *core.Environment) { e.Goal = core.GoalDestroyed })
				w.Await(large, 5*time.Minute, core.StateDestroyed)
				w.Hosts["h1"].Info.MemoryTotal = int64(w.Config.Capacity.SystemReserve) + l
				w.AddHost("h2", s)
				time.Sleep(5 * time.Minute)

				queued := w.Create("queued", own)
				if !balance {
					time.Sleep(20 * time.Minute)
					if w.Env(queued).QueuedAt == nil || w.Env(small).Host != "h1" {
						t.Error("something moved")
					}
					return
				}
				if e := w.Await(queued, 10*time.Minute, core.StateReady); e.Host != "h1" {
					t.Errorf("stored %+v", e)
				}
				if e := w.Env(small); e.Host != "h2" || e.State != core.StateReady {
					t.Errorf("stored %+v", e)
				}
				if got := moves(t, w, small); len(got) != 2 || got[1] != "Moves to host h2, because queued waits for the room on h1" {
					t.Errorf("history %q", got)
				}
			})
		})
	}
}

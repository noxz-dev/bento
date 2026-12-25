package reconciler_test

import (
	"maps"
	"testing"
	"time"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/reconciler/reconcilertest"
)

const (
	mib = int64(1) << 20
	// What an environment of the test world counts with: three services, the gate and the largest job.
	configured = (3*256 + 32 + 256) * mib
	// The same when the services use 100 MiB each. Jobs end too soon to be measured.
	learned = (3*112 + 32 + 256) * mib
)

func TestMeasuredMemoryMakesRoom(t *testing.T) {
	off := false
	for name, tt := range map[string]struct {
		limits config.Limits
		watch  time.Duration
		size   int64
	}{
		"learned":             {watch: 65 * time.Minute, size: learned},
		"too little was seen": {watch: 50 * time.Minute, size: configured},
		"switched off":        {limits: config.Limits{Learn: &off}, watch: 65 * time.Minute, size: configured},
		"chosen in the config": {
			limits: config.Limits{Components: map[string]config.LimitEntry{"api": {Reserve: 256 << 20}, "web": {Reserve: 256 << 20}, "worker": {Reserve: 256 << 20}}},
			watch:  65 * time.Minute, size: configured,
		},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *reconcilertest.World) {
				w.Config.Limits.Learn, w.Config.Limits.Components = tt.limits.Learn, tt.limits.Components
				w.Config.Capacity.Overcommit = 10
				w.Hosts["h1"].Info.MemoryTotal = int64(w.Config.Capacity.SystemReserve) + 3*configured
				w.Start()
				inUse(t, w, ready(t, w, "first"))
				time.Sleep(tt.watch)
				for _, name := range []string{"second", "third"} {
					id := ready(t, w, name)
					inUse(t, w, id)
					if got := w.Env(id).Reserved; got != tt.size {
						t.Errorf("%s reserves %d MiB, want %d", name, got/mib, tt.size/mib)
					}
				}
				fourth := w.Create("fourth")
				time.Sleep(2 * time.Minute)
				if e := w.Env(fourth); (e.State == core.StateReady) != (tt.size == learned) {
					t.Errorf("the fourth is %s: %+v", e.State, e.Problem)
				}
			})
		})
	}
}

func TestLearningLeavesWhatRunsAlone(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		id := ready(t, w, "shop")
		inUse(t, w, id)
		before, revision := w.Hosts["h1"].Instances(id), w.Env(id).Revision
		time.Sleep(3 * time.Hour)
		if e := w.Env(id); e.Reserved != configured || e.Revision != revision || len(w.Steps()) != 0 || !maps.Equal(w.Hosts["h1"].Instances(id), before) {
			t.Errorf("something ran: %+v", e)
		}

		w.Change(id, reconcilertest.Override("web", w.Push("web", "feature", nil)))
		e := w.Await(id, 5*time.Minute, core.StateReady)
		after := w.Hosts["h1"].Instances(id)
		if after["web"] == before["web"] {
			t.Error("web still runs the old version")
		}
		delete(before, "web")
		delete(after, "web")
		if !maps.Equal(after, before) {
			t.Errorf("more than web was replaced: %v, before %v", after, before)
		}
		if e.Reserved != learned {
			t.Errorf("reserves %d MiB, want %d", e.Reserved/mib, learned/mib)
		}
	})
}

func TestMeasuredMemorySurvivesARestart(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		ready(t, w, "first")
		time.Sleep(70 * time.Minute)
		w.Stop()
		w.Start()
		if got := w.Env(ready(t, w, "second")).Reserved; got != learned {
			t.Errorf("reserves %d MiB, want %d", got/mib, learned/mib)
		}
	})
}

// An update does not wait for memory, or interrupt anybody, because Bento now
// expects more use of the containers that run already. A start counts it.
func TestGrownUseDoesNotHoldUpAnUpdate(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Hosts["h1"].Info.MemoryTotal = int64(w.Config.Capacity.SystemReserve) + configured*5/4
		w.Config.Capacity.Overcommit = 10
		w.Start()
		id := ready(t, w, "shop")
		inUse(t, w, id)
		w.Hosts["h1"].Uses(id, 400*mib, 0)
		time.Sleep(25 * time.Hour) // the first minutes no longer matter
		w.AddHost("h2", 16*gib)
		w.Change(id, reconcilertest.Override("web", w.Push("web", "feature", nil)))
		if e := w.Await(id, 5*time.Minute, core.StateReady); e.Host != "h1" || e.Reserved != configured {
			t.Errorf("it is on %s with %d MiB", e.Host, e.Reserved/mib)
		}
		w.Change(id, func(e *core.Environment) { e.Goal = core.GoalStopped })
		w.Await(id, 5*time.Minute, core.StateStopped)
		w.Change(id, func(e *core.Environment) { e.Goal = core.GoalRunning })
		if e := w.Await(id, 5*time.Minute, core.StateReady); e.Host != "h2" || e.Reserved != (3*448+32+256)*mib {
			t.Errorf("it is on %s with %d MiB", e.Host, e.Reserved/mib)
		}
	})
}

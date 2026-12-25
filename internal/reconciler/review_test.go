package reconciler_test

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler/plan"
	"bento/internal/reconciler/reconcilertest"
)

// slowed lets a test act in the middle of what the control process does.
type slowed struct {
	core.Store
	readKV  func(key string)
	saveJob func(core.JobRun) error
}

func (s *slowed) KV(ctx context.Context, key string) ([]byte, bool, error) {
	if s.readKV != nil {
		s.readKV(key)
	}
	return s.Store.KV(ctx, key)
}

func (s *slowed) SaveJobRun(ctx context.Context, j core.JobRun) error {
	if s.saveJob != nil {
		if err := s.saveJob(j); err != nil {
			return err
		}
	}
	return s.Store.SaveJobRun(ctx, j)
}

// The revision with the conflict is taken back while the plan is being made.
func TestAutomaticResetNeedsTheRevisionItWasPlannedFor(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		s := &slowed{Store: w.Store}
		w.Store = s
		w.Start()
		id := ready(t, w, "shop", func(e *core.Environment) { e.Layers.Policy.OnSchemaConflict = "reset" })
		newer := reconcilertest.Override("migrator", w.Push("migrator", "feature", map[string]string{"db/002.sql": "alter"}))
		w.Change(id, newer)
		w.Await(id, 5*time.Minute, core.StateReady)
		w.Log()

		var once sync.Once
		s.readKV = func(key string) { // the planner reads it after it has compared the migrations
			if key == plan.ContainersKey(id) && w.Env(id).Revision == 3 {
				once.Do(func() { w.Change(id, newer) })
			}
		}
		w.Change(id, func(e *core.Environment) { e.Layers.Overrides = nil })
		e := w.Await(id, 5*time.Minute, core.StateReady)
		if e.Revision != 4 || e.Applied.Revision != 4 {
			t.Fatalf("stored %+v", e)
		}
		if e.Applied.DataEpoch != 0 || slices.Contains(w.Log(), "reset") {
			t.Error("the data was reset for a revision that nobody wants any more")
		}
	})
}

func TestOutagesOfAnHourEndByThemselves(t *testing.T) {
	accounts := func(w *reconcilertest.World) {
		w.SetComponent("accounts", core.Descriptor{Component: "accounts", Kind: core.KindService, Scope: core.ScopeShared,
			Shared: &core.SharedSpec{URL: "https://accounts.test", EnvHook: "/hook"}})
	}
	for name, set := range map[string]func(w *reconcilertest.World, down bool){
		"shared server": func(w *reconcilertest.World, down bool) { w.Servers.Server("postgres").SetDown(down) },
		"shared service": func(w *reconcilertest.World, down bool) {
			w.SetDown("accounts", down)
			w.Break("accounts", "", down) // refuses its hook
		},
		"registry": func(w *reconcilertest.World, down bool) { w.Registry.SetDown(down) },
		"Git host": func(w *reconcilertest.World, down bool) { w.Git.SetDown(down) },
		"host":     func(w *reconcilertest.World, down bool) { w.Hosts["h1"].SetConnected(!down) },
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *reconcilertest.World) {
				accounts(w)
				id := w.Create("shop")
				w.Start()
				set(w, true)
				time.Sleep(time.Hour)
				if e := w.Env(id); e.State == core.StateFailed {
					t.Errorf("gave up: %+v", e.Problem)
				}
				set(w, false)
				w.Await(id, 10*time.Minute, core.StateReady)
			})
		})
	}
}

func TestDrainDoesNotWaitForAnImage(t *testing.T) {
	for name, stop := range map[string]func(w *reconcilertest.World, id core.EnvID){
		"image missing": func(w *reconcilertest.World, id core.EnvID) {
			w.Change(id, reconcilertest.Override("web", w.Git.Commit("web", "feature", nil)))
		},
		"registry down": func(w *reconcilertest.World, id core.EnvID) {
			w.Registry.SetDown(true)
			w.Change(id, reconcilertest.Override("web", w.Push("web", "feature", nil)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *reconcilertest.World) {
				m := w.Start()
				waits, moves := ready(t, w, "one"), ready(t, w, "two")
				// Failed, it does not ask for the turn yet.
				broken := w.Push("api", "feature", nil)
				w.Break("api", broken, true)
				w.Change(moves, reconcilertest.Override("api", broken))
				w.Await(moves, 5*time.Minute, core.StateFailed)
				w.AddHost("h2", 16*gib)
				stop(w, waits)
				time.Sleep(10 * time.Second)
				if err := m.SetDraining(t.Context(), "h1", true); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Minute)
				w.Change(moves, func(e *core.Environment) { e.Layers.Overrides = nil })
				time.Sleep(5 * time.Minute)
				if e := w.Env(moves); e.Host != "h2" || e.State != core.StateReady {
					t.Errorf("two is %s on %s", e.State, e.Host)
				}
				if e := w.Env(waits); e.Host != "h1" {
					t.Errorf("one is %s on %s", e.State, e.Host)
				}
			})
		})
	}
}

// An update must not begin while the record of a second job is written, just
// because a first job has got that far.
func TestTwoJobsThatStartTogetherBothHoldTheUpdate(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		var mu sync.Mutex
		delays := []time.Duration{time.Second, 5 * time.Minute}
		s := &slowed{Store: w.Store}
		w.Store = s
		m := w.Start()
		id := ready(t, w, "shop")
		s.saveJob = func(j core.JobRun) error {
			mu.Lock()
			var d time.Duration
			if j.Component == "e2e" && j.FinishedAt == nil && len(delays) > 0 {
				d, delays = delays[0], delays[1:]
			}
			mu.Unlock()
			time.Sleep(d)
			return nil
		}
		var started sync.WaitGroup
		for range 2 {
			started.Go(func() {
				if _, err := m.RunJob(t.Context(), id, core.RunJobRequest{Component: "e2e"}, "user:anna@test"); err != nil {
					t.Error(err)
				}
			})
			time.Sleep(100 * time.Millisecond)
		}
		w.Change(id, reconcilertest.Override("web", w.Push("web", "feature", nil)))
		started.Wait()
		w.Await(id, 10*time.Minute, core.StateReady)
		wantLog(t, w, "job e2e", "job e2e", "apply web")
	})
}

func TestARunnerThatConnectsFirstKeepsItsRecord(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		m := w.Start()
		time.Sleep(time.Minute)
		if err := m.SetDraining(t.Context(), "h1", true); err != nil {
			t.Fatal(err)
		}
		before, err := w.Store.Hosts(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		w.Stop()
		time.Sleep(time.Hour)

		m = w.NewManager()
		m.HostConnected(w.Hosts["h1"].Info)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error)
		go func() { done <- m.Run(ctx) }()
		time.Sleep(time.Second)
		views, err := m.Hosts(t.Context())
		if err != nil || len(views) != 1 || !views[0].Draining || !views[0].Connected || !views[0].JoinedAt.Equal(before[0].JoinedAt) {
			t.Errorf("known %+v, %v; before the restart %+v", views, err, before)
		}
		after, err := w.Store.Hosts(t.Context())
		if err != nil || len(after) != 1 || !after[0].Draining || !after[0].Connected || !after[0].JoinedAt.Equal(before[0].JoinedAt) {
			t.Errorf("stored %+v, %v; before the restart %+v", after, err, before)
		}
		cancel()
		<-done
	})
}

type refusing struct {
	core.Registry
	err error
}

func (r refusing) Resolve(context.Context, string, string) (core.Digest, bool, error) {
	return "", false, r.err
}

// A branch controls what a program prints, so it stays apart from the message.
func TestProgramOutputStaysApartFromTheMessage(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		id := ready(t, w, "shop")
		c := w.Push("web", "feature", nil)
		cause := &core.Error{Reason: core.ReasonCatalogInvalid, Message: "nginx refuses the file", Output: "bad directive"}
		w.Resolver.Registry = refusing{w.Resolver.Registry, core.Wrap(core.ReasonCatalogInvalid, cause, "web cannot be started")}
		w.Change(id, reconcilertest.Override("web", c))
		p := w.Await(id, 10*time.Minute, core.StateFailed).Problem
		if p.Output != "bad directive" || p.Message != "web cannot be started: nginx refuses the file" {
			t.Errorf("problem %+v", p)
		}
	})
}

func TestASeedJobGetsTheSeedSet(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		var mu sync.Mutex
		got := map[string]string{}
		w.After = func(c reconcilertest.Call) {
			if c.Job != nil {
				mu.Lock()
				defer mu.Unlock()
				if v, ok := c.Job.Values[c.Job.Component]["BENTO_PARAM_SEED"]; ok {
					got[string(c.Env)+c.Job.Component] = v.V
				}
			}
		}
		w.Start()
		plain := ready(t, w, "plain")
		demo := ready(t, w, "demo", func(e *core.Environment) { e.Layers.Policy.SeedSet = "demo" })
		if want := map[string]string{string(plain) + "seed": "none", string(demo) + "seed": "demo"}; !maps.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})
}

func TestTheManagerShowsThatItsLoopRuns(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		m := w.Start()
		time.Sleep(time.Hour)
		if since := time.Since(m.LastPass()); since > time.Minute {
			t.Errorf("the last pass was %s ago", since)
		}
		w.Stop()
		time.Sleep(time.Hour)
		if since := time.Since(m.LastPass()); since < time.Hour {
			t.Errorf("a loop that ended made a pass %s ago", since)
		}
	})
}

func TestAResultThatCannotBeStoredIsStoredLater(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		s := &slowed{Store: w.Store}
		w.Store = s
		m := w.Start()
		id := ready(t, w, "shop")
		w.JobTakes("e2e", time.Minute)
		full := time.Now().Add(5 * time.Minute)
		s.saveJob = func(j core.JobRun) error {
			if j.FinishedAt != nil && time.Now().Before(full) {
				return errors.New("the disk is full")
			}
			return nil
		}
		j, err := m.RunJob(t.Context(), id, core.RunJobRequest{Component: "e2e"}, "user:anna@test")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Minute)
		if j, err = w.Store.JobRun(t.Context(), j.ID); err != nil || j.State != "succeeded" {
			t.Errorf("run %+v, %v", j, err)
		}
		if raw, _, _ := w.Store.KV(t.Context(), "job/"+j.ID); len(raw) > 0 {
			t.Errorf("the request is left: %s", raw)
		}
	})
}

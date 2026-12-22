package hygiene_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/core"
	"bento/internal/hygiene"
	"bento/internal/reconciler/reconcilertest"
)

// snapshot copies the store as it is now. The function it returns stops the
// control process, puts the copy in place and starts again, like a restore.
func (f *fixture) snapshot() (restore func()) {
	f.t.Helper()
	path := filepath.Join(f.t.TempDir(), "snapshot.db")
	if err := f.Store.Backup(context.Background(), path); err != nil {
		f.t.Fatal(err)
	}
	return func() {
		f.t.Helper()
		f.Stop()
		f.Reopen(func(db string) error {
			for _, suffix := range []string{"", "-wal", "-shm"} {
				if err := os.Remove(db + suffix); err != nil && !os.IsNotExist(err) {
					return err
				}
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			return os.WriteFile(db, raw, 0o600)
		})
		if err := hygiene.MarkRestored(reconcilertest.Outside(), f.Store); err != nil {
			f.t.Fatal(err)
		}
		f.restart()
	}
}

func (f *fixture) settled(id core.EnvID) core.Environment {
	f.t.Helper()
	time.Sleep(10 * time.Second)
	synctest.Wait()
	e := f.Await(id, 15*time.Minute, core.StateReady)
	if e.Problem != nil || e.Applied.Revision != e.Revision || len(e.Redeploy) != 0 {
		f.t.Errorf("stored %+v", e)
	}
	return e
}

// works checks what runs and the data, not what the store says about them.
func (f *fixture) works(id core.EnvID) {
	f.t.Helper()
	marks := f.Marks(id)
	if marks[reconcilertest.MarkMigrated] == "" || marks[reconcilertest.MarkBootstrapped] == "" {
		f.t.Errorf("the databases hold %v", marks)
	}
	found := false
	for _, p := range f.Hosts["h1"].Truth() {
		if p.Env != id {
			continue
		}
		found = true
		for _, c := range p.Containers {
			if !c.LoggedIn || c.Stopped {
				f.t.Errorf("%s: logged in %v, stopped %v", c.Service, c.LoggedIn, c.Stopped)
			}
		}
	}
	if !found {
		f.t.Error("nothing runs")
	}
}

func dedicated(e *core.Environment) {
	e.Layers.Dependencies = map[string]core.Mode{"postgres": core.ModeDedicated}
}

func modes(t *testing.T, test func(t *testing.T, f *fixture, mode func(*core.Environment))) {
	for name, mode := range map[string]func(*core.Environment){"shared": func(*core.Environment) {}, "dedicated": dedicated} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, f *fixture) { test(t, f, mode) })
		})
	}
}

func (f *fixture) push(id core.EnvID) core.Commit {
	c := f.Push("api", "feature", map[string]string{"main.go": time.Now().String()})
	f.Change(id, reconcilertest.Override("api", c))
	return c
}

// The runner knows a newer revision than the restored store.
func TestUpdateAfterARestore(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		id := f.Create("shop")
		f.settled(id)
		restore := f.snapshot()
		for range 3 {
			f.push(id)
			f.settled(id)
		}
		restore()
		f.settled(id)
		if got, want := f.Hosts["h1"].Running(id)["api"], f.Git.Head("api", "main"); got != want {
			t.Errorf("api runs at %s, the restored revision has %s", got, want)
		}
		c := f.push(id)
		if f.settled(id); f.Hosts["h1"].Running(id)["api"] != c {
			t.Errorf("api runs at %s after a push of %s", f.Hosts["h1"].Running(id)["api"], c)
		}
		f.works(id)
		if _, err := f.m.RunJob(t.Context(), id, core.RunJobRequest{Component: "e2e"}, "anna"); err != nil {
			t.Error(err)
		}
	})
}

func TestRestoreFromBeforeADataReset(t *testing.T) {
	modes(t, func(t *testing.T, f *fixture, mode func(*core.Environment)) {
		id := f.Create("shop", mode)
		f.settled(id)
		restore := f.snapshot()
		f.Change(id, func(e *core.Environment) { e.ResetWanted = 1 })
		f.settled(id)
		before := f.incarnations(id)
		restore()
		f.settled(id)
		f.works(id)
		if after := f.incarnations(id); after != before {
			t.Errorf("the databases were created %d times, before the restore %d times", after, before)
		}
		f.push(id)
		f.settled(id)
		f.works(id)
	})
}

// incarnations counts how often the environment's databases were created.
func (f *fixture) incarnations(id core.EnvID) (n int) {
	for _, name := range f.Servers.Servers() {
		if t, ok := f.Servers.Server(name).Tenant(id); ok {
			for _, s := range t.Stores {
				n += s.Incarnation
			}
		}
	}
	return n
}

func TestRestoreFromBeforeADestroy(t *testing.T) {
	modes(t, func(t *testing.T, f *fixture, mode func(*core.Environment)) {
		id := f.Create("shop", mode)
		f.settled(id)
		restore := f.snapshot()
		f.goal(id, core.GoalDestroyed)
		restore()
		f.settled(id)
		f.works(id)
	})
}

// The process that made a tenant again may die before the jobs have filled it.
func TestCrashWhileARestoredEnvironmentIsRebuilt(t *testing.T) {
	t.Parallel()
	for n, crashed := 1, true; crashed; n++ {
		synctest.Test(t, func(t *testing.T) {
			f := &fixture{World: reconcilertest.New(t), t: t}
			f.AddHost("h1", 64<<30)
			f.restart()
			id := f.Create("shop")
			f.settled(id)
			restore := f.snapshot()
			f.goal(id, core.GoalDestroyed)
			f.CrashAt(0)
			restore()
			f.CrashAt(n)
			time.Sleep(5 * time.Minute)
			crashed = f.Crashed()
			f.CrashAt(0)
			f.restart()
			f.settled(id)
			f.works(id)
			if t.Failed() {
				t.Logf("crash point %d", n)
			}
		})
		if t.Failed() {
			return
		}
	}
}

func TestRestoreLeavesStoppedEnvironmentsStopped(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		id := f.Create("shop")
		f.settled(id)
		f.goal(id, core.GoalStopped)
		restore := f.snapshot()
		f.goal(id, core.GoalRunning)
		f.goal(id, core.GoalDestroyed)
		restore()
		time.Sleep(5 * time.Minute)
		if e := f.Env(id); e.State != core.StateStopped || len(f.Hosts["h1"].Running(id)) != 0 {
			t.Errorf("state %s, running %v", e.State, f.Hosts["h1"].Running(id))
		}
		f.goal(id, core.GoalRunning)
		f.works(id)
	})
}

// A lost host made the owner reset the data, which moved it. The restored
// store still names the old host.
func TestRestoreFindsDedicatedDataOnItsNewHost(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		id := f.Create("shop", dedicated)
		f.settled(id)
		restore := f.snapshot()
		h2 := f.AddHost("h2", 64<<30)
		f.Hosts["h1"].SetConnected(false)
		time.Sleep(5 * time.Minute)
		f.Change(id, func(e *core.Environment) { e.ResetWanted = 1 })
		f.settled(id)
		f.Hosts["h1"].SetConnected(true)
		time.Sleep(2 * time.Minute)
		if e := f.Env(id); e.Host != "h2" || len(f.Hosts["h1"].Truth()) != 0 {
			t.Fatalf("on host %s, h1 has %+v", e.Host, f.Hosts["h1"].Truth())
		}
		before := f.incarnations(id)
		restore()
		if e := f.settled(id); e.Host != "h2" || len(h2.Running(id)) == 0 {
			t.Errorf("on host %s, h2 runs %v", e.Host, h2.Running(id))
		}
		if after := f.incarnations(id); after != before {
			t.Errorf("databases created %d times, before the restore %d times", after, before)
		}
	})
}

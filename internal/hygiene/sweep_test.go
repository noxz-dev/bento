package hygiene_test

import (
	"context"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/core"
	"bento/internal/hygiene"
	"bento/internal/reconciler/reconcilertest"
	"bento/internal/store"
)

var admin = core.Identity{Kind: core.IdentityUser, ID: "root@test", Admin: true}

// docker is a host that holds whatever a test puts there.
type docker struct {
	core.Runner
	projects []core.ProjectState
	off      bool
	failing  error
}

func (d *docker) Projects(context.Context) ([]core.ProjectState, error) {
	return slices.Clone(d.projects), d.failing
}

func (d *docker) Remove(_ context.Context, name string) error {
	d.projects = slices.DeleteFunc(d.projects, func(p core.ProjectState) bool { return p.Name == name })
	return d.failing
}

func (d *docker) names() []string {
	out := []string{}
	for _, p := range d.projects {
		out = append(out, p.Name)
	}
	return out
}

func (d *docker) run(id core.EnvID, state string) {
	d.projects = append(d.projects, core.ProjectState{Name: "env-shop-" + string(id), Env: id, Containers: []core.ContainerState{{Service: "api", State: state}}})
}

// yard is an installation as the sweep sees it: a store, one host and the shared servers.
type yard struct {
	*fixture
	hosts map[core.HostID]*docker
	h1    *docker
}

func (y *yard) Runner(id core.HostID) (core.Runner, bool) {
	d := y.hosts[id]
	return d, d != nil && !d.off
}
func (y *yard) Observed(core.HostID, core.EnvID) (core.ProjectState, bool) {
	return core.ProjectState{}, false
}

func yardTest(t *testing.T, test func(t *testing.T, y *yard)) {
	t.Helper()
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		y := &yard{fixture: &fixture{World: reconcilertest.New(t), t: t}, hosts: map[core.HostID]*docker{}}
		y.start(y.Store)
		y.h1 = y.join("h1")
		test(t, y)
	})
}

// old is a yard whose store is past the first day, in which the sweep only reports.
func old(t *testing.T, test func(t *testing.T, y *yard)) {
	t.Helper()
	yardTest(t, func(t *testing.T, y *yard) {
		y.sweep()
		time.Sleep(25 * time.Hour)
		test(t, y)
	})
}

func (y *yard) start(s core.Store) {
	y.Store = s
	y.build(y, quiet{})
}

func (y *yard) join(id core.HostID) *docker {
	d := &docker{}
	y.hosts[id] = d
	if err := y.Store.SaveHost(y.t.Context(), core.Host{HostInfo: core.HostInfo{ID: id}, LastHeartbeat: time.Now()}); err != nil {
		y.t.Fatal(err)
	}
	return d
}

// database gives an ID a database and a user on the shared PostgreSQL.
func (y *yard) database(id core.EnvID) {
	y.t.Helper()
	d, err := y.Drivers().Shared(y.t.Context(), y.Cat.Dependencies["postgres"])
	if err == nil {
		err = d.Create(y.t.Context(), core.Tenant{Env: id, Databases: []string{"app"}, Password: "secret-password"})
	}
	if err != nil {
		y.t.Fatal(err)
	}
}

func (y *yard) hasDatabase(id core.EnvID) bool {
	_, ok := y.Servers.Server("postgres").Tenant(id)
	return ok
}

// destroyed is the ID of an environment that the store knows as destroyed.
func (y *yard) destroyed(name string) core.EnvID {
	id := y.Create(name)
	y.Edit(id, func(e *core.Environment) { e.Goal = core.GoalDestroyed })
	y.settle(id)
	return id
}

func (y *yard) sweep() core.SweepReport {
	y.t.Helper()
	r, err := y.h.Sweep(y.t.Context())
	if err != nil {
		y.t.Fatal(err)
	}
	return r
}

func (y *yard) confirm() core.SweepReport {
	y.t.Helper()
	r, err := y.h.ConfirmSweep(y.t.Context(), admin)
	if err != nil {
		y.t.Fatal(err)
	}
	return r
}

func TestSweepRemovesOrphansAfterAnHour(t *testing.T) {
	old(t, func(t *testing.T, y *yard) {
		id := y.destroyed("shop")
		alive := y.Create("alive")
		y.h1.run(id, "running")
		y.h1.run(alive, "running")
		y.database(id)
		y.database(alive)
		y.database("k3f9q2") // no record, but nothing runs either

		if r := y.sweep(); len(r.Orphans) != 5 || len(r.Removed) != 0 || r.Halted || r.ReportOnly {
			t.Errorf("first sweep %+v", r)
		}
		time.Sleep(59 * time.Minute)
		if r := y.sweep(); len(r.Removed) != 0 {
			t.Errorf("removed after 59 minutes: %+v", r)
		}
		time.Sleep(time.Minute)
		if r := y.sweep(); len(r.Removed) != 5 || !strings.Contains(strings.Join(r.Removed, " "), "k3f9q2") {
			t.Errorf("third sweep %+v", r)
		}
		if got := y.h1.names(); !slices.Equal(got, []string{"env-shop-" + string(alive)}) || y.hasDatabase(id) || y.hasDatabase("k3f9q2") || !y.hasDatabase(alive) {
			t.Errorf("left: %v", got)
		}
		events, err := y.Store.RecentEvents(t.Context(), core.EventFilter{Env: id, Type: "sweep"})
		if err != nil || len(events) != 3 {
			t.Errorf("logged %+v, %v", events, err)
		}
		if r := y.sweep(); len(r.Orphans) != 0 {
			t.Errorf("last sweep %+v", r)
		}
	})
}

func TestSweepTouchesOnlyPrefixAndID(t *testing.T) {
	old(t, func(t *testing.T, y *yard) {
		y.h1.projects = []core.ProjectState{
			{Name: "env-platform"},
			{Name: "test-shop-k3f9q2", Env: "k3f9q2"}, // another installation
			{Name: "env-shop-backup"},                 // looks like an ID, but the label says otherwise
			{Name: "grafana"},
		}
		before := y.h1.names()
		for range 3 {
			if r := y.sweep(); len(r.Orphans) != 0 {
				t.Errorf("orphans %v", r.Orphans)
			}
			time.Sleep(time.Hour)
		}
		if got := y.h1.names(); !slices.Equal(got, before) {
			t.Errorf("left %v", got)
		}
	})
}

func TestSweepKeepsWhatIsBeingDestroyed(t *testing.T) {
	old(t, func(t *testing.T, y *yard) {
		id := y.Create("shop")
		y.h1.run(id, "running")
		y.Edit(id, func(e *core.Environment) { e.Goal, e.State = core.GoalDestroyed, core.StateDestroying })
		y.sweep()
		time.Sleep(2 * time.Hour)
		if r := y.sweep(); len(r.Orphans) != 0 {
			t.Errorf("orphans %v", r.Orphans)
		}
	})
}

func TestSweepHaltsAboveThree(t *testing.T) {
	old(t, func(t *testing.T, y *yard) {
		var ids []core.EnvID
		for i := range 4 {
			id := y.destroyed(fmt.Sprintf("shop%d", i))
			y.h1.run(id, "exited")
			ids = append(ids, id)
		}
		y.sweep()
		time.Sleep(time.Hour)
		if r := y.sweep(); !r.Halted || len(r.Removed) != 0 {
			t.Fatalf("report %+v", r)
		}
		y.sweep()
		if events, err := y.Store.RecentEvents(t.Context(), core.EventFilter{Type: "sweep"}); err != nil || len(events) != 1 {
			t.Errorf("events %+v, %v", events, err)
		}

		// One goes by hand. That is not a confirmation of the other three.
		if err := y.h1.Remove(t.Context(), "env-shop-"+string(ids[0])); err != nil {
			t.Fatal(err)
		}
		if r := y.sweep(); !r.Halted || len(r.Removed) != 0 {
			t.Errorf("report %+v", r)
		}
		if last, err := y.h.LastSweep(t.Context()); err != nil || !last.Halted {
			t.Errorf("last report %+v, %v", last, err)
		}

		late := y.destroyed("late") // nobody has seen this one in a report yet
		y.h1.run(late, "exited")
		if r := y.confirm(); r.Halted || len(r.Removed) != 3 {
			t.Errorf("confirmed %+v", r)
		}
		if got := y.h1.names(); !slices.Equal(got, []string{"env-shop-" + string(late)}) {
			t.Errorf("left %v", got)
		}
		time.Sleep(time.Hour)
		if r := y.sweep(); r.Halted || len(r.Removed) != 1 {
			t.Errorf("after the confirmation %+v", r)
		}
	})
}

// An orphan that became old enough after the sweep halted was in no list that
// an admin could have read.
func TestSweepConfirmCoversOnlyWhatWasListed(t *testing.T) {
	old(t, func(t *testing.T, y *yard) {
		for i := range 4 {
			y.h1.run(y.destroyed(fmt.Sprintf("shop%d", i)), "exited")
		}
		y.sweep()
		time.Sleep(time.Hour)
		late := y.destroyed("late")
		y.h1.run(late, "exited")
		if r := y.sweep(); !r.Halted {
			t.Fatalf("report %+v", r)
		}
		time.Sleep(time.Hour)
		if r := y.confirm(); len(r.Removed) != 4 {
			t.Errorf("confirmed %+v", r)
		}
		if got := y.h1.names(); !slices.Equal(got, []string{"env-shop-" + string(late)}) {
			t.Errorf("left %v", got)
		}
	})
}

// The confirmed environment has a database that the sweep sees only now. It
// waits for its hour like everything else, and so does the environment.
func TestSweepStaysHaltedForWhatIsNotDueYet(t *testing.T) {
	old(t, func(t *testing.T, y *yard) {
		const id core.EnvID = "aaaaa1"
		y.h1.run(id, "running")
		y.database(id)
		y.Servers.Server("postgres").SetDown(true)
		for range 2 {
			if _, err := y.h.Sweep(t.Context()); err == nil {
				t.Fatal("the outage is not reported")
			}
			time.Sleep(time.Hour)
		}
		if r, err := y.h.LastSweep(t.Context()); err != nil || !r.Halted {
			t.Fatalf("report %+v, %v", r, err)
		}
		y.Servers.Server("postgres").SetDown(false)
		if r := y.sweep(); !r.Halted {
			t.Errorf("once the server is back %+v", r)
		}
		if r := y.confirm(); !r.Halted || len(r.Removed) != 0 {
			t.Errorf("confirmed %+v", r)
		}
		if events, err := y.Store.RecentEvents(t.Context(), core.EventFilter{Type: "sweep"}); err != nil || len(events) != 1 {
			t.Errorf("events %+v, %v", events, err)
		}
		time.Sleep(time.Hour)
		if r := y.confirm(); r.Halted || len(y.h1.names()) != 0 || y.hasDatabase(id) {
			t.Errorf("confirmed again %+v", r)
		}
	})
}

func TestSweepRemovesThree(t *testing.T) {
	old(t, func(t *testing.T, y *yard) {
		for i := range 3 {
			y.h1.run(y.destroyed(fmt.Sprintf("shop%d", i)), "running")
		}
		y.sweep()
		time.Sleep(time.Hour)
		if r := y.sweep(); r.Halted || len(r.Removed) != 3 {
			t.Errorf("report %+v", r)
		}
	})
}

func TestSweepOnlyReportsAfterARestore(t *testing.T) {
	old(t, func(t *testing.T, y *yard) {
		id := y.destroyed("shop")
		y.h1.run(id, "exited")
		y.sweep()
		if err := hygiene.MarkRestored(t.Context(), y.Store, y.Blobs); err != nil {
			t.Fatal(err)
		}
		y.start(y.Store)
		time.Sleep(24*time.Hour - time.Second)
		for _, sweep := range []func() core.SweepReport{y.sweep, y.confirm} {
			if r := sweep(); !r.ReportOnly || len(r.Orphans) != 1 || len(r.Removed) != 0 {
				t.Errorf("report %+v", r)
			}
		}
		time.Sleep(time.Second)
		if r := y.sweep(); r.ReportOnly || len(r.Removed) != 1 {
			t.Errorf("a day later %+v", r)
		}
	})
}

// empty replaces the store with a new one, as after the loss of the disk and of the bucket.
func (y *yard) empty() {
	s, err := store.Open(filepath.Join(y.t.TempDir(), "new.db"))
	if err != nil {
		y.t.Fatal(err)
	}
	y.t.Cleanup(func() { s.Close() })
	y.start(s)
}

func TestSweepNeverRemovesARunningEnvironmentOfALostStore(t *testing.T) {
	for name, lose := range map[string]func(*yard){
		"empty":    func(y *yard) { y.empty() },
		"outdated": func(y *yard) { y.must(hygiene.MarkRestored(y.t.Context(), y.Store, y.Blobs)) },
	} {
		t.Run(name, func(t *testing.T) {
			old(t, func(t *testing.T, y *yard) {
				const running, remote core.EnvID = "aaaaa1", "aaaaa2"
				lose(y)
				h1, h2 := y.join("h1"), y.join("h2")
				h1.run(running, "running")
				h2.run(remote, "restarting")
				y.database(running)
				y.database(remote)
				// A host that was cut off comes back days later.
				for hour := range 24 * 5 {
					h2.off = hour < 24*3
					if r := y.sweep(); len(r.Removed) != 0 {
						t.Fatalf("hour %d: %+v", hour, r)
					}
					time.Sleep(time.Hour)
				}
				if r := y.sweep(); !r.Halted || len(h1.names()) != 1 || len(h2.names()) != 1 || !y.hasDatabase(running) || !y.hasDatabase(remote) {
					t.Errorf("report %+v", r)
				}
				if r := y.confirm(); len(r.Removed) == 0 || len(h1.names()) != 0 || y.hasDatabase(remote) {
					t.Errorf("confirmed %+v", r)
				}
			})
		})
	}
}

// The store does not even know the host that runs the environment.
func TestSweepKeepsDatabasesOlderThanTheStore(t *testing.T) {
	for name, lose := range map[string]func(*yard){
		"empty":    func(y *yard) { y.empty() },
		"outdated": func(y *yard) { y.must(hygiene.MarkRestored(y.t.Context(), y.Store, y.Blobs)) },
	} {
		t.Run(name, func(t *testing.T) {
			old(t, func(t *testing.T, y *yard) {
				y.database("aaaaa1")
				lose(y)
				for range 72 {
					if r := y.sweep(); len(r.Removed) != 0 {
						t.Fatalf("report %+v", r)
					}
					time.Sleep(time.Hour)
				}
				if r := y.sweep(); !r.Halted || !y.hasDatabase("aaaaa1") {
					t.Errorf("report %+v", r)
				}
			})
		})
	}
}

// A server that is down for the whole first day does not make its databases look new.
func TestSweepReportsUntilEveryServerAnswered(t *testing.T) {
	yardTest(t, func(t *testing.T, y *yard) {
		y.database("aaaaa1")
		for hour := range 24 * 5 {
			y.Servers.Server("postgres").SetDown(hour < 30)
			if r, err := y.h.Sweep(t.Context()); len(r.Removed) != 0 || (err != nil) != (hour < 30) {
				t.Fatalf("hour %d: %+v, %v", hour, r, err)
			}
			time.Sleep(time.Hour)
		}
		if r := y.sweep(); !r.Halted || !y.hasDatabase("aaaaa1") {
			t.Errorf("report %+v", r)
		}
	})
}

// A host that is cut off may run what has no record, so its database stays. When
// the host does not come back, an admin decides.
func TestSweepWaitsForSilentHosts(t *testing.T) {
	old(t, func(t *testing.T, y *yard) {
		const id core.EnvID = "aaaaa1"
		y.database(id)
		y.must(y.Store.SaveHost(t.Context(), core.Host{HostInfo: core.HostInfo{ID: "h1"}, LastHeartbeat: time.Now()}))
		y.h1.off = true
		for hour := range 48 {
			if r := y.sweep(); len(r.Removed) != 0 || r.Halted != (hour >= 24) {
				t.Fatalf("after %d hours: %+v", hour, r)
			}
			time.Sleep(time.Hour)
		}
		if y.confirm(); y.hasDatabase(id) {
			t.Error("an admin cannot decide")
		}

		const other core.EnvID = "aaaaa2"
		y.must(y.Store.SaveHost(t.Context(), core.Host{HostInfo: core.HostInfo{ID: "h1"}, LastHeartbeat: time.Now()}))
		y.database(other)
		y.sweep()
		time.Sleep(2 * time.Hour)
		if r := y.sweep(); r.Halted || !y.hasDatabase(other) {
			t.Fatalf("report %+v", r)
		}
		y.h1.off = false
		if r := y.sweep(); len(r.Removed) == 0 || y.hasDatabase(other) {
			t.Errorf("once the host says that nothing runs: %+v", r)
		}
	})
}

func TestSweepConcludesNothingFromSilence(t *testing.T) {
	old(t, func(t *testing.T, y *yard) {
		id := y.destroyed("shop")
		y.h1.run(id, "exited")
		y.database(id)
		y.sweep()
		time.Sleep(time.Hour)
		y.h1.failing = net.ErrClosed
		y.Servers.Server("postgres").SetDown(true)
		if r, err := y.h.Sweep(t.Context()); err == nil || len(r.Removed) != 0 {
			t.Errorf("report %+v, %v", r, err)
		}
		y.h1.failing = nil
		y.Servers.Server("postgres").SetDown(false)
		if r := y.sweep(); len(r.Removed) == 0 || y.hasDatabase(id) { // the hour is not counted anew
			t.Errorf("report %+v", r)
		}
	})
}

func (y *yard) must(err error) {
	y.t.Helper()
	if err != nil {
		y.t.Fatal(err)
	}
}

// Somebody put an old database file back by hand, so nothing marks the store as restored.
func TestSweepHaltsForWhatRunsWithoutARecord(t *testing.T) {
	for _, state := range []string{"running", "restarting", "paused"} {
		t.Run(state, func(t *testing.T) {
			old(t, func(t *testing.T, y *yard) {
				y.h1.run("aaaaa1", state)
				y.sweep()
				time.Sleep(2 * time.Hour)
				if r := y.sweep(); !r.Halted || len(y.h1.names()) != 1 {
					t.Errorf("report %+v", r)
				}
			})
		})
	}
}

// A host that was silent for the whole time in which the sweep only reports may
// return with an environment that the store lost.
func TestSweepAsksAboutWhatALateHostBringsBack(t *testing.T) {
	for name, late := range map[string]func(y *yard) (back func()){
		"known": func(y *yard) func() {
			y.h1.off = true
			return func() { y.h1.off = false }
		},
		"joins again": func(y *yard) func() {
			return func() { y.h1 = y.join("h2") }
		},
	} {
		t.Run(name, func(t *testing.T) {
			yardTest(t, func(t *testing.T, y *yard) {
				back := late(y)
				for hour := range 24 * 4 {
					if hour == 48 {
						back()
						y.h1.run("aaaaa1", "exited")
					}
					if r := y.sweep(); len(r.Removed) != 0 || r.ReportOnly != (hour < 24) {
						t.Fatalf("hour %d: %+v", hour, r)
					}
					time.Sleep(time.Hour)
				}
				if r := y.sweep(); !r.Halted || len(y.h1.names()) != 1 {
					t.Errorf("report %+v", r)
				}
				if y.confirm(); len(y.h1.names()) != 0 {
					t.Error("an admin cannot decide")
				}
			})
		})
	}
}

package reconciler_test

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/core"
	"bento/internal/driver/fake"
	"bento/internal/reconciler/reconcilertest"
)

// save asks for a copy of the data, as the control service does.
func save(t *testing.T, w *reconcilertest.World, from core.EnvID, id core.EnvID) {
	t.Helper()
	if err := w.Store.SaveSavedData(t.Context(), core.SavedData{ID: id, Name: "orders-" + string(id), From: "shop"}); err != nil {
		t.Fatal(err)
	}
	w.Change(from, func(e *core.Environment) { e.Saving = id })
}

func write(t *testing.T, w *reconcilertest.World, id core.EnvID, key, value string) {
	t.Helper()
	s := w.Servers.Server("postgres")
	tenant, _ := s.Tenant(id)
	c, err := s.Login("postgres://" + tenant.User + ":" + tenant.Password + "@x/" + tenant.Stores[0].Resource)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Put(key, value); err != nil {
		t.Fatal(err)
	}
}

func read(w *reconcilertest.World, id core.EnvID, key string) string {
	tenant, ok := w.Servers.Server("postgres").Tenant(id)
	if !ok || len(tenant.Stores) == 0 {
		return ""
	}
	return tenant.Stores[0].Data[key]
}

func TestSavedDataStartsAnotherEnvironmentAndComesBackWithAReset(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		shop := ready(t, w, "shop")
		write(t, w, shop, "order", "1")
		save(t, w, shop, "saved1")
		if e := w.Await(shop, 5*time.Minute, core.StateReady); e.Saving != "" || len(w.Hosts["h1"].Running(shop)) != 4 {
			t.Fatalf("still saving %q, or not everything runs again", e.Saving)
		}
		d, err := w.Store.SavedData(t.Context(), "saved1")
		if err != nil || !d.Ready || !d.Holds("postgres", core.ModeShared) || len(d.Migrations) == 0 && d.MigratorPin == "" {
			t.Fatalf("saved %+v, %v", d, err)
		}
		if read(w, shop, "order") != "1" {
			t.Error("saving changed the environment")
		}

		other := ready(t, w, "other", func(e *core.Environment) { e.Data, e.ResetWanted = "saved1", 1 })
		if got := read(w, other, "order"); got != "1" {
			t.Fatalf("the new environment has %q", got)
		}
		write(t, w, other, "order", "broken")
		w.Change(other, func(e *core.Environment) { e.ResetWanted = e.Applied.DataEpoch + 1 })
		w.Await(other, 5*time.Minute, core.StateReady)
		if got := read(w, other, "order"); got != "1" {
			t.Errorf("a reset brought %q", got)
		}
		if read(w, shop, "order") != "1" || read(w, "saved1", "order") != "1" {
			t.Error("the others changed")
		}

		w.Change(other, func(e *core.Environment) { e.Data, e.ResetWanted = "", e.Applied.DataEpoch+1 })
		w.Await(other, 5*time.Minute, core.StateReady)
		if got := read(w, other, "order"); got != "" {
			t.Errorf("a reset to empty left %q", got)
		}
	})
}

func TestACopyThatFailsLeavesTheEnvironmentRunning(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		shop := ready(t, w, "shop")
		w.Servers.Server("postgres").FailNext(fake.OpCopy, 1)
		save(t, w, shop, "saved1")
		if e := w.Await(shop, 5*time.Minute, core.StateReady); e.Saving != "" || e.Problem != nil {
			t.Fatalf("saving %q, problem %+v", e.Saving, e.Problem)
		}
		if d, err := w.Store.SavedData(t.Context(), "saved1"); err != nil || d.Ready {
			t.Errorf("half a copy counts as ready: %+v, %v", d, err)
		}
	})
}

// bubbleNow is bubble for a test whose result decides about the next one.
func bubbleNow(t *testing.T, test func(t *testing.T, w *reconcilertest.World)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		w := reconcilertest.New(t)
		w.AddHost("h1", 16*gib)
		test(t, w)
	})
}

// crashes repeats a test with a crash at the first call, the second and so on,
// until one gets through without.
func crashes(t *testing.T, test func(t *testing.T, w *reconcilertest.World, n int) (crashed bool)) {
	for n := 1; ; n++ {
		crashed := false
		if !t.Run(fmt.Sprint(n), func(t *testing.T) {
			bubbleNow(t, func(t *testing.T, w *reconcilertest.World) { crashed = test(t, w, n) })
		}) {
			return
		}
		if !crashed {
			if n < 5 {
				t.Error("hardly anything ever crashed")
			}
			return
		}
	}
}

// outlive crashes the control process at its nth call, gives it time, and starts it again.
func outlive(w *reconcilertest.World, n int, do func()) (crashed bool) {
	w.CrashAt(n)
	do()
	time.Sleep(5 * time.Minute)
	if crashed = w.Crashed(); crashed {
		w.Stop()
		w.Start()
	}
	w.CrashAt(0)
	return crashed
}

func TestSavingSurvivesACrash(t *testing.T) {
	t.Parallel()
	crashes(t, func(t *testing.T, w *reconcilertest.World, n int) bool {
		w.Start()
		shop := ready(t, w, "shop")
		write(t, w, shop, "order", "1")
		crashed := outlive(w, n, func() { save(t, w, shop, "saved1") })
		w.Await(shop, 10*time.Minute, core.StateReady)
		if d, err := w.Store.SavedData(t.Context(), "saved1"); err != nil || !d.Ready || read(w, "saved1", "order") != "1" {
			t.Errorf("saved %+v, %v", d, err)
		}
		return crashed
	})
}

func TestLoadingSurvivesACrash(t *testing.T) {
	t.Parallel()
	crashes(t, func(t *testing.T, w *reconcilertest.World, n int) bool {
		w.Start()
		shop := ready(t, w, "shop")
		write(t, w, shop, "order", "1")
		save(t, w, shop, "saved1")
		w.Await(shop, 5*time.Minute, core.StateReady)
		var other core.EnvID
		crashed := outlive(w, n, func() {
			other = w.Create("other", func(e *core.Environment) { e.Data, e.ResetWanted = "saved1", 1 })
		})
		w.Await(other, 10*time.Minute, core.StateReady)
		if got := read(w, other, "order"); got != "1" {
			t.Errorf("loaded %q", got)
		}
		return crashed
	})
}

func TestSavedDataOfANewerSchemaIsRefused(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		err := w.Store.SaveSavedData(t.Context(), core.SavedData{ID: "saved1", Name: "orders", Ready: true,
			Databases:  map[string][]string{"postgres": {"app"}},
			Migrations: []core.FileHash{{Path: "db/99_future.sql", Hash: "x"}}, MigratorPin: core.Commit(strings.Repeat("f", 40))})
		if err != nil {
			t.Fatal(err)
		}
		id := w.Create("shop", func(e *core.Environment) { e.Data, e.ResetWanted = "saved1", 1 })
		time.Sleep(10 * time.Minute)
		if e := w.Env(id); e.Problem == nil || e.Problem.Reason != core.ReasonDataResetRequired {
			t.Errorf("%s with %+v", e.State, e.Problem)
		}
	})
}

func own(e *core.Environment) {
	e.Layers.Dependencies = map[string]core.Mode{"postgres": core.ModeDedicated}
}

// ownStore is the one database on the dedicated server of an environment. It
// may carry the names of another one.
func ownStore(t *testing.T, w *reconcilertest.World, id core.EnvID) (*fake.Server, fake.Tenant) {
	t.Helper()
	s := w.Dedicated(id, "postgres", w.Env(id).Host)
	all := s.Tenants()
	if len(all) != 1 || len(all[0].Stores) != 1 {
		t.Fatalf("the server of %s has %+v", id, all)
	}
	return s, all[0]
}

func writeOwn(t *testing.T, w *reconcilertest.World, id core.EnvID, key, value string) {
	t.Helper()
	s, tenant := ownStore(t, w, id)
	c, err := s.Login("postgres://" + tenant.User + ":" + tenant.Password + "@x/" + tenant.Stores[0].Resource)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Put(key, value); err != nil {
		t.Fatal(err)
	}
}

func readOwn(t *testing.T, w *reconcilertest.World, id core.EnvID, key string) string {
	t.Helper()
	_, tenant := ownStore(t, w, id)
	return tenant.Stores[0].Data[key]
}

func TestTheVolumeOfADedicatedServerIsSavedAndLoaded(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		m := w.Start()
		shop := ready(t, w, "shop", own)
		writeOwn(t, w, shop, "order", "first")
		save(t, w, shop, "saved1")
		w.Await(shop, 5*time.Minute, core.StateReady)
		d, err := w.Store.SavedData(t.Context(), "saved1")
		if err != nil || !d.Ready || !d.Holds("postgres", core.ModeDedicated) || d.Holds("postgres", core.ModeShared) || d.SizeBytes == 0 {
			t.Fatalf("saved %+v, %v", d, err)
		}
		writeOwn(t, w, shop, "order", "second")

		blob, err := w.Blobs.Get(t.Context(), core.VolumeKey("saved1", "postgres"))
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(blob)
		blob.Close()
		_, tenant := ownStore(t, w, shop)
		for _, secret := range []string{"order", tenant.Password} {
			if strings.Contains(string(raw), secret) {
				t.Errorf("the bucket shows %q", secret)
			}
		}

		// Another environment, under its own password.
		other := ready(t, w, "other", own, func(e *core.Environment) { e.Data, e.ResetWanted = "saved1", 1 })
		if got := readOwn(t, w, other, "order"); got != "first" {
			t.Fatalf("the new environment has %q", got)
		}
		_, a := ownStore(t, w, shop)
		_, b := ownStore(t, w, other)
		if a.Password == b.Password || a.User != b.User {
			t.Errorf("logins %s/%s and %s/%s", a.User, a.Password, b.User, b.Password)
		}
		if n := len(w.Hosts["h1"].Running(other)); n != 5 {
			t.Errorf("%d containers run", n)
		}

		// What was loaded can be saved again, and comes back with a reset.
		writeOwn(t, w, other, "order", "third")
		save(t, w, other, "saved2")
		w.Await(other, 5*time.Minute, core.StateReady)
		w.Change(other, func(e *core.Environment) { e.ResetWanted = e.Applied.DataEpoch + 1 })
		w.Await(other, 5*time.Minute, core.StateReady)
		if got := readOwn(t, w, other, "order"); got != "first" {
			t.Errorf("a reset brought %q", got)
		}
		w.Change(shop, func(e *core.Environment) { e.Data, e.ResetWanted = "saved2", e.Applied.DataEpoch+1 })
		w.Await(shop, 5*time.Minute, core.StateReady)
		if got := readOwn(t, w, shop, "order"); got != "third" {
			t.Errorf("the first one loaded %q", got)
		}

		w.Change(other, func(e *core.Environment) { e.Data, e.ResetWanted = "", e.Applied.DataEpoch+1 })
		w.Await(other, 5*time.Minute, core.StateReady)
		if got := readOwn(t, w, other, "order"); got != "" || len(w.Env(other).Applied.Names) != 0 {
			t.Errorf("a reset to empty left %q", got)
		}

		if err := m.DropSaved(t.Context(), "saved1"); err != nil {
			t.Fatal(err)
		}
		if left, _ := w.Blobs.List(t.Context(), core.VolumePrefix); len(left) != 1 {
			t.Errorf("after deleting one of two copies: %v", left)
		}
	})
}

func TestAChangedVolumeInTheBucketIsNotLoaded(t *testing.T) {
	bubble(t, func(t *testing.T, w *reconcilertest.World) {
		w.Start()
		shop := ready(t, w, "shop", own)
		save(t, w, shop, "saved1")
		w.Await(shop, 5*time.Minute, core.StateReady)
		key := core.VolumeKey("saved1", "postgres")
		blob, err := w.Blobs.Get(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(blob)
		blob.Close()
		raw[len(raw)/2] ^= 1
		if err := w.Blobs.Put(t.Context(), key, bytes.NewReader(raw), -1); err != nil {
			t.Fatal(err)
		}
		other := w.Create("other", own, func(e *core.Environment) { e.Data, e.ResetWanted = "saved1", 1 })
		if e := w.Await(other, time.Hour, core.StateFailed); e.Problem.Reason != core.ReasonProvisionFailed || !strings.Contains(e.Problem.Message, "orders") {
			t.Errorf("problem %+v", e.Problem)
		}
	})
}

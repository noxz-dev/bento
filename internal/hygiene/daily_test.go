package hygiene_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"bento/internal/core"
	"bento/internal/hygiene"
	"bento/internal/logs"
)

func TestMeasureData(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		id := f.ready("shop")
		dedicated := f.ready("own", func(e *core.Environment) {
			e.Layers.Dependencies = map[string]core.Mode{"postgres": core.ModeDedicated}
		})
		f.write(id, "postgres", 1000)
		f.write(dedicated, string(dedicated)+"/postgres@h1", 500)
		size := func(id core.EnvID, dep string) int64 {
			sizes, err := hygiene.DataBytes(t.Context(), f.Store, id)
			if err != nil {
				t.Fatal(err)
			}
			return sizes[dep]
		}
		if err := f.h.MeasureData(t.Context()); err != nil {
			t.Fatal(err)
		}
		if a, b := size(id, "postgres"), size(dedicated, "postgres"); a != 1001 || b != 501 {
			t.Errorf("sizes %d and %d", a, b)
		}
		f.Servers.Server("postgres").SetDown(true)
		if err := f.h.MeasureData(t.Context()); err == nil {
			t.Error("the outage is not reported")
		}
		if got := size(id, "postgres"); got != 1001 {
			t.Errorf("size %d after an outage", got)
		}
	})
}

// write stores n bytes under a key of one byte.
func (f *fixture) write(id core.EnvID, server string, n int) {
	f.t.Helper()
	s := f.Servers.Server(server)
	tenant, ok := s.Tenant(id)
	if !ok {
		f.t.Fatalf("no tenant on %s", server)
	}
	session, err := s.Login("postgres://" + tenant.User + ":" + tenant.Password + "@x/" + tenant.Stores[0].Resource)
	if err == nil {
		err = session.Put("k", strings.Repeat("x", n))
	}
	if err != nil {
		f.t.Fatal(err)
	}
}

func TestPrune(t *testing.T) {
	still(t, func(t *testing.T, f *fixture) {
		gone, recent, alive := f.ready("gone"), f.ready("recent"), f.ready("alive")
		put := func(key string) string {
			if err := f.Blobs.Put(t.Context(), key, strings.NewReader("x"), 1); err != nil {
				t.Fatal(err)
			}
			return key
		}
		dir := core.LogPrefix("gone", gone)
		old := []string{put(logs.Prefix("gone", gone) + "0123/1.jsonl.gz"), put(logs.ReportKey("gone", gone, "1", "junit.xml"))}
		kept := []string{put(logs.Prefix("recent", recent) + "1"), put(logs.Prefix("alive", alive) + "1"), put("logs/" + dir + "x/1"), put("state/1")}

		f.goal(gone, core.GoalDestroyed)
		time.Sleep(29 * day)
		f.goal(recent, core.GoalDestroyed)
		if err := f.h.Prune(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Blobs.Get(t.Context(), old[0]); err != nil {
			t.Errorf("deleted after 29 days: %v", err)
		}
		time.Sleep(day + time.Second)
		if err := f.h.Prune(t.Context()); err != nil {
			t.Fatal(err)
		}
		for _, key := range old {
			if _, err := f.Blobs.Get(t.Context(), key); !errors.Is(err, core.ErrBlobNotFound) {
				t.Errorf("%s: %v", key, err)
			}
		}
		for _, key := range kept {
			if r, err := f.Blobs.Get(t.Context(), key); err != nil {
				t.Errorf("%s: %v", key, err)
			} else {
				r.Close()
			}
		}
		if _, err := f.Store.Environment(t.Context(), gone); !core.IsReason(err, core.ReasonNotFound) {
			t.Errorf("the record of the destroyed environment: %v", err)
		}
		if _, err := f.Store.Environment(t.Context(), recent); err != nil {
			t.Error(err)
		}
	})
}

// Without its record nobody can read a saved volume, so it only costs money.
func TestSavedVolumesWithoutARecordAreDeleted(t *testing.T) {
	still(t, func(t *testing.T, f *fixture) {
		if err := f.Store.SaveSavedData(t.Context(), core.SavedData{ID: "known", Name: "orders"}); err != nil {
			t.Fatal(err)
		}
		known, lost := core.VolumeKey("known", "postgres"), core.VolumeKey("known2", "postgres")
		for _, key := range []string{known, lost, "state/1"} {
			if err := f.Blobs.Put(t.Context(), key, strings.NewReader("x"), 1); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.h.Daily(t.Context()); err != nil {
			t.Fatal(err)
		}
		for key, want := range map[string]bool{known: true, lost: false, "state/1": true} {
			r, err := f.Blobs.Get(t.Context(), key)
			if err == nil {
				r.Close()
			}
			if (err == nil) != want {
				t.Errorf("%s: %v", key, err)
			}
		}
	})
}

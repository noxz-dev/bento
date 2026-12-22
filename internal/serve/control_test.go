package serve

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"bento/internal/blob"
	"bento/internal/config"
	"bento/internal/core"
)

// A restore that cannot finish, here because the operator has not put the key
// back yet, must leave nothing behind that the next start takes for a database
// of its own: the sweep would delete what the snapshot does not know.
func TestRestoreWithoutTheKeyStartsOver(t *testing.T) {
	ctx := t.Context()
	blobs := blob.NewDir(t.TempDir())
	machine := func() *config.Config {
		dir := t.TempDir()
		return &config.Config{DataDir: filepath.Join(dir, "data"), KeyFile: filepath.Join(dir, "key")}
	}

	old := machine()
	st, key, err := openState(ctx, old, blobs)
	if err != nil {
		t.Fatal(err)
	}
	e := core.Environment{ID: "k3f9q2", Name: "shop", Goal: core.GoalRunning, State: core.StateReady, Revision: 1,
		Applied: core.Applied{Revision: 1, StartedRev: 1, Provisioned: map[string]string{"postgres": "shared|app"}}}
	if err := st.CreateEnvironment(ctx, e, core.Revision{Number: 1}, core.Event{Type: "revision"}); err != nil {
		t.Fatal(err)
	}
	if err := (&blob.Snapshotter{Store: st, Blobs: blobs, Dir: t.TempDir()}).Now(ctx); err != nil {
		t.Fatal(err)
	}
	st.Close()

	fresh := machine()
	if _, _, err := openState(ctx, fresh, blobs); err == nil {
		t.Fatal("restored without the key")
	}
	if entries, _ := os.ReadDir(fresh.DataDir); len(entries) != 0 {
		t.Errorf("left %v", entries)
	}
	if exists(fresh.KeyFile) {
		t.Error("made a new key for an old database")
	}

	raw, err := os.ReadFile(old.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fresh.KeyFile, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	st, again, err := openState(ctx, fresh, blobs)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if string(again) != string(key) {
		t.Error("another key")
	}
	var sweep struct {
		ReportUntil time.Time `json:"report_until"`
		Lost        bool      `json:"lost"`
	}
	raw, _, err = st.KV(ctx, "sweep")
	if err != nil || json.Unmarshal(raw, &sweep) != nil || !sweep.Lost || time.Until(sweep.ReportUntil) < 23*time.Hour {
		t.Errorf("the sweep would delete at once: %s, %v", raw, err)
	}
	if e, err := st.Environment(ctx, e.ID); err != nil || e.Applied.StartedRev != 0 {
		t.Errorf("the environment is not applied again: %+v, %v", e.Applied, err)
	}
}

package serve

import (
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"bento/internal/blob"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/secret"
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
	if _, err := secret.New(st, key[0], rand.Reader).Generated(ctx, "k3f9q2", "db"); err != nil {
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
	// A key made since then reads nothing, and says what is missing.
	other, err := secret.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := secret.SaveKeys(fresh.KeyFile, other); err != nil {
		t.Fatal(err)
	}
	if _, _, err := openState(ctx, fresh, blobs); err == nil || !strings.Contains(err.Error(), "second line") || exists(databasePath(fresh)) {
		t.Fatalf("restored with another key: %v", err)
	}
	if err := secret.WriteKeys(fresh.KeyFile, other, key[0]); err != nil {
		t.Fatal(err)
	}
	st, again, err := openState(ctx, fresh, blobs)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if len(again) != 2 || string(again[1]) != string(key[0]) {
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

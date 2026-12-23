package cli

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/secret"
	"bento/internal/store"
)

func withKey(t *testing.T) (*fixture, *config.Config) {
	t.Helper()
	f, _, _ := installed(t)
	cfg, err := config.Load(f.app.path("/etc/bento/bento.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return f, cfg
}

// value reads a secret the way the service does, with whatever the key file holds.
func value(t *testing.T, cfg *config.Config, set string) string {
	t.Helper()
	keys, err := secret.LoadKeys(cfg.KeyFile, false)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(databaseOf(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	src := secret.New(st, keys[0], rand.Reader, keys[1:]...)
	if set != "" {
		if err := src.SetNamed(t.Context(), "license", set, []string{"api"}, "ada"); err != nil {
			t.Fatal(err)
		}
	}
	v, err := src.Named(t.Context(), "license", "api")
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func kept(t *testing.T, cfg *config.Config) []string {
	t.Helper()
	files, err := filepath.Glob(cfg.KeyFile + ".old-*")
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestRotateKey(t *testing.T) {
	f, cfg := withKey(t)
	value(t, cfg, "a long licence")
	kv(t, cfg, "last_snapshot", "2026-01-01T00:00:00Z")
	before := read(t, cfg.KeyFile)
	f.exec = func(line string) (string, error) {
		if line == "systemctl stop bento.service" && read(t, cfg.KeyFile) != before {
			t.Error("the key changed while the service was running")
		}
		return "", nil
	}
	contains(t, f.run(0, "secret", "rotate-key", "--yes"), "1 secret is encrypted", "Back up")
	after := read(t, cfg.KeyFile)
	if after == before || value(t, cfg, "") != "a long licence" {
		t.Error("the key or the value is wrong")
	}
	if old := kept(t, cfg); len(old) != 1 || read(t, old[0]) != before {
		t.Errorf("the old key is not kept: %v", old)
	}
	if info, err := os.Stat(cfg.KeyFile); err != nil || info.Mode().Perm() != 0o600 {
		t.Error(info.Mode(), err)
	}
	if kv(t, cfg, "last_snapshot", "") != "" {
		t.Error("the next snapshot waits, so the newest one needs the old key")
	}
	if !f.ran("systemctl stop bento.service") || !f.ran("systemctl restart bento.service") || f.ran("systemctl restart bento-runner.service") {
		t.Errorf("%q", f.commands)
	}
}

func TestRotateKeyAfterACrash(t *testing.T) {
	f, cfg := withKey(t)
	value(t, cfg, "a long licence")
	old, err := secret.LoadKeys(cfg.KeyFile, false)
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := secret.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := secret.WriteKeys(cfg.KeyFile, fresh, old[0]); err != nil {
		t.Fatal(err)
	}
	contains(t, f.run(0, "secret", "rotate-key", "--yes"), "more than one key")
	keys, err := secret.LoadKeys(cfg.KeyFile, false)
	if err != nil || len(keys) != 1 || string(keys[0]) != string(fresh) || value(t, cfg, "") != "a long licence" {
		t.Errorf("not finished: %d keys, %v", len(keys), err)
	}
}

func TestRotateKeyChangesNothingWhenItFails(t *testing.T) {
	f, cfg := withKey(t)
	value(t, cfg, "a long licence")
	before := read(t, cfg.KeyFile)
	st, err := store.Open(databaseOf(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(st.PutSecret(t.Context(), "named", "broken", []byte("x"), nil), st.Close()); err != nil {
		t.Fatal(err)
	}
	f.run(1, "secret", "rotate-key", "--yes")
	contains(t, f.err.String(), "no secret was changed")
	if read(t, cfg.KeyFile) != before || len(kept(t, cfg)) != 0 || value(t, cfg, "") != "a long licence" {
		t.Error("something changed")
	}
	if !f.ran("systemctl restart bento.service") {
		t.Error("the service stays down")
	}
}

func TestADatabaseWithAnotherKeyDoesNotComeBack(t *testing.T) {
	f, cfg := withKey(t)
	c := &call{App: f.app, ctx: t.Context()}
	services, err := c.services()
	if err != nil {
		t.Fatal(err)
	}
	b := backup{Key: keyOf(cfg)}
	if err := c.checkKey(b, services); err != nil {
		t.Error(err)
	}
	f.run(0, "secret", "rotate-key", "--yes")
	if err := c.checkKey(b, services); !core.IsReason(err, core.ReasonConflict) {
		t.Errorf("got %v", err)
	}
}

package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestSchemaVersionReadsTheLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bento.db")
	want := func(when string, version int) {
		t.Helper()
		if got, err := SchemaVersion(path); err != nil || got != version {
			t.Errorf("%s: %d, %v; want %d", when, got, err, version)
		}
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	want("open", LatestSchema())
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	want("closed", LatestSchema())

	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(wal)&_pragma=wal_autocheckpoint(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	run := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	run("PRAGMA user_version = 40")
	want("in the log", 40)
	run("PRAGMA wal_checkpoint(FULL)")
	run("PRAGMA user_version = 41")
	want("in a log that began again", 41)
	run("BEGIN")
	run("PRAGMA user_version = 42")
	want("not committed", 41)
	run("COMMIT")
	want("committed", 42)

	// What a crash leaves: the files as they are now.
	copied := filepath.Join(t.TempDir(), "bento.db")
	for _, ext := range []string{"", "-wal"} {
		raw, err := os.ReadFile(path + ext)
		if err != nil {
			t.Fatal(fmt.Errorf("%s: %w", ext, err))
		}
		if err := os.WriteFile(copied+ext, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	path = copied
	want("after a crash", 42)
}

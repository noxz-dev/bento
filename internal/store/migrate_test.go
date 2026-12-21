package store

import (
	"database/sql"
	"net/url"
	"path/filepath"
	"sync"
	"testing"
)

// Only one schema has been released, so the upgrade path is tested with scripts
// of its own.
func TestMigrate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bento.db")
	db, err := sql.Open("sqlite", dsn(path, url.Values{"_txlock": {"immediate"}, "_pragma": {busyPragma}}))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	rows := func() (n int) {
		t.Helper()
		if err := db.QueryRow("SELECT count(*) FROM notes").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	one := "CREATE TABLE notes (text TEXT); INSERT INTO notes VALUES ('one');"
	if err := migrate(ctx, db, []string{one}); err != nil {
		t.Fatal(err)
	}
	broken := "INSERT INTO notes VALUES ('two'); INSERT INTO missing VALUES (1);"
	if err := migrate(ctx, db, []string{one, broken}); err == nil {
		t.Fatal("a broken migration was accepted")
	}
	if n := rows(); n != 1 {
		t.Errorf("%d rows after a failed migration, want 1", n)
	}

	fixed := []string{one, "INSERT INTO notes VALUES ('two');", "INSERT INTO notes VALUES ('three');"}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := migrate(ctx, db, fixed); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := rows(); n != 3 {
		t.Errorf("%d rows after the upgrade, want 3: each migration runs once", n)
	}
}

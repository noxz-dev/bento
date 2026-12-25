package store

import (
	"database/sql"
	"fmt"
	"net/url"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"bento/internal/core"
)

// The rules of the upgrade path, tested with scripts of their own.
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

// upgraded opens a database that was made with an older schema and filled then.
func upgraded(t *testing.T, schema int, inserts ...string) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bento.db")
	db, err := sql.Open("sqlite", dsn(path, url.Values{"_txlock": {"immediate"}, "_pragma": {busyPragma}}))
	if err != nil {
		t.Fatal(err)
	}
	if err := migrate(t.Context(), db, migrations()[:schema]); err != nil {
		t.Fatal(err)
	}
	for _, q := range inserts {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestUpgradeFromTheFirstSchemaKeepsTheImages(t *testing.T) {
	s := upgraded(t, 1, `INSERT INTO images VALUES ('r/api', 'c1', 'sha256:1'), ('r/api', 'c2', 'sha256:2')`)
	if err := s.PruneHistory(t.Context(), time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, c := range []core.Commit{"c1", "c2"} { // their age is not known, so they count as new
		if _, ok, err := s.Image(t.Context(), "r/api", c); !ok || err != nil {
			t.Errorf("%s: %v, %v", c, ok, err)
		}
	}
}

func TestUpgradeKeepsWhoCreatedAnEnvironment(t *testing.T) {
	var inserts []string
	for id, people := range map[string]string{
		"a": `"owners":[{"kind":"user","id":"anna@test"},{"kind":"user","id":"ben@test"}]`,
		"b": `"owners":[{"kind":"user","id":"ben@test"}],"carrier":{"kind":"agent","id":"bot","responsible":"anna@test"}`,
	} {
		doc := `{"id":"` + id + `","name":"` + id + `","version":1,` + people + `,"goal":"running"}`
		inserts = append(inserts, fmt.Sprintf(`INSERT INTO environments VALUES ('%s', '%s', 1, 1, 0, NULL, '%s')`, id, id, doc))
	}
	s := upgraded(t, 3, inserts...)
	for id, want := range map[core.EnvID]core.Identity{
		"a": {Kind: core.IdentityUser, ID: "anna@test"},
		"b": {Kind: core.IdentityAgent, ID: "bot", Responsible: "anna@test"},
	} {
		if e, err := s.Environment(t.Context(), id); err != nil || e.Creator != want || e.Goal != core.GoalRunning {
			t.Errorf("%s: %+v, %v", id, e, err)
		}
	}
}

func TestUpgradeEndsHostTokensThatLastedForever(t *testing.T) {
	const kept = 4102444800 // 2100-01-01
	s := upgraded(t, 5,
		`INSERT INTO tokens VALUES ('old', 'h-old', NULL, '{"id":"old","purpose":"runner","identity":{"kind":"runner","id":"h1"},"platform":true}')`,
		fmt.Sprintf(`INSERT INTO tokens VALUES ('new', 'h-new', %d000000, '{"id":"new","purpose":"runner","expires_at":"2100-01-01T00:00:00Z"}')`, kept),
		`INSERT INTO tokens VALUES ('other', 'h-other', NULL, '{"id":"other","purpose":"login"}')`)
	old, err := s.TokenByHash(t.Context(), "h-old")
	if err != nil || old.ExpiresAt == nil || !old.Platform || old.Identity.ID != "h1" {
		t.Fatalf("%+v, %v", old, err)
	}
	if off := time.Until(*old.ExpiresAt) - core.HostTokenLife; off.Abs() > time.Minute {
		t.Errorf("it ends %v away from a new one", off)
	}
	var column int64
	if err := s.reader.QueryRow(`SELECT expires_at FROM tokens WHERE id = 'old'`).Scan(&column); err != nil || (time.UnixMicro(column).Sub(*old.ExpiresAt)).Abs() > time.Second {
		t.Errorf("the column says %d, the document %v; %v", column, old.ExpiresAt, err)
	}
	if tok, err := s.TokenByHash(t.Context(), "h-new"); err != nil || tok.ExpiresAt == nil || tok.ExpiresAt.Unix() != kept {
		t.Errorf("a token that ends already: %+v, %v", tok, err)
	}
	if tok, err := s.TokenByHash(t.Context(), "h-other"); err != nil || tok.ExpiresAt != nil {
		t.Errorf("a token of another kind: %+v, %v", tok, err)
	}
}

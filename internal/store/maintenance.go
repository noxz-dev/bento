package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"time"
)

// PruneHistory removes environments destroyed before the cutoff with everything
// recorded about them, and for all environments the events, job runs, ended log
// instances, cached Git reads and expired tokens from before it. What intake
// remembers about pull requests and comments stays: without it, an old comment
// would count as a new command.
func (s *Store) PruneHistory(ctx context.Context, before time.Time) error {
	cutoff := stamp(before)
	return s.write(ctx, "prune history", func(w *writeTx) error {
		const gone = `SELECT id FROM environments WHERE live = 0 AND destroyed_at < ?`
		for _, q := range []string{
			`DELETE FROM job_runs WHERE env IN (` + gone + `)`,
			`DELETE FROM log_instances WHERE env IN (` + gone + `)`,
			`DELETE FROM environments WHERE id IN (` + gone + `)`,
			`DELETE FROM events WHERE at < ?`,
			`DELETE FROM job_runs WHERE started_at < ?`,
			`DELETE FROM log_instances WHERE ended_at < ?`,
			`DELETE FROM git_cache WHERE saved_at < ?`,
			`DELETE FROM tokens WHERE expires_at < ?`,
		} {
			if _, err := w.exec(q, cutoff); err != nil {
				return err
			}
		}
		return nil
	})
}

// Backup writes a complete copy to path, which must not exist. It neither waits
// for writers nor holds them up, and path appears only once the copy is on disk.
func (s *Store) Backup(ctx context.Context, path string) error {
	if s.isClosed() {
		return wrap("backup", errClosed)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			err = os.ErrExist
		}
		return wrap("backup", fmt.Errorf("%s: %w", path, err))
	}
	tmp := path + ".partial"
	if err := os.RemoveAll(tmp); err != nil {
		return wrap("backup", err)
	}
	defer os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600) // SQLite accepts an empty target and keeps its mode
	if err != nil {
		return wrap("backup", err)
	}
	defer f.Close()
	// Not a reader connection: query_only refuses VACUUM INTO.
	db, err := sql.Open("sqlite", dsn(s.path, url.Values{"_pragma": {busyPragma}}))
	if err != nil {
		return wrap("backup", err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, tmp); err != nil {
		return wrap("backup", err)
	}
	if err := f.Sync(); err != nil {
		return wrap("backup", err)
	}
	return wrap("backup", os.Rename(tmp, path))
}

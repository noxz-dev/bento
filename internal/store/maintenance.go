package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"bento/internal/core"
)

// keptRevisions of an environment stay however old they are, to roll back to.
const keptRevisions = 10

// PruneHistory removes environments destroyed before the cutoff with everything
// recorded about them, and for all environments what ended before it: events, job
// runs, log instances, revisions, closed pull requests, cached answers of the Git
// host and the registry, expired tokens. What is in use stays: the first revision,
// the ones the reconciler works from, and the images of every revision that is
// left. What intake remembers about an open pull request also stays, however old:
// without it, an old comment would count as a new command.
func (s *Store) PruneHistory(ctx context.Context, before time.Time) error {
	cutoff := stamp(before)
	return s.write(ctx, "prune history", func(w *writeTx) error {
		const (
			gone   = `SELECT id FROM environments WHERE destroyed_at < ?1`
			living = `SELECT id FROM environments WHERE destroyed_at IS NULL`
			// The commits that a revision, main or the verified baseline names.
			commits = `SELECT coalesce(json_extract(c.value, '$.commit'), '') FROM revisions, json_each(revisions.doc, '$.components') c
				UNION SELECT commit_hash FROM newest_main
				UNION SELECT c.value FROM kv, json_each(CAST(kv.value AS TEXT), '$.commits') c WHERE kv.key = '` + verifiedBaselineKey + `'`
		)
		orphans := func(prefix, ids string) string {
			return fmt.Sprintf(`DELETE FROM kv WHERE key GLOB '%s*' AND substr(key, %d) NOT IN (%s)`, prefix, len(prefix)+1, ids)
		}
		for _, q := range []string{
			`DELETE FROM job_runs WHERE env IN (` + gone + `)`,
			`DELETE FROM log_instances WHERE env IN (` + gone + `)`,
			`DELETE FROM environments WHERE id IN (` + gone + `)`,
			`DELETE FROM events WHERE at < ?1`,
			`DELETE FROM job_runs WHERE started_at < ?1`,
			`DELETE FROM log_instances WHERE ended_at < ?1`,
			`DELETE FROM git_cache WHERE saved_at < ?1`,
			`DELETE FROM tokens WHERE expires_at < ?1`,
			// A revision ends when the next one is made.
			`DELETE FROM revisions WHERE number > 1
				AND EXISTS (SELECT 1 FROM revisions n WHERE n.env = revisions.env AND n.number > revisions.number
					AND unixepoch(json_extract(n.doc, '$.created_at')) * 1000000 < ?1)
				AND number <= (SELECT json_extract(doc, '$.revision') FROM environments WHERE id = env) - ` + fmt.Sprint(keptRevisions) + `
				AND NOT EXISTS (SELECT 1 FROM environments WHERE id = env
					AND number IN (json_extract(doc, '$.applied.revision'), json_extract(doc, '$.applied.started_revision')))
				AND NOT EXISTS (SELECT 1 FROM job_runs j WHERE j.env = revisions.env AND json_extract(j.doc, '$.revision') = number)`,
			`DELETE FROM builds WHERE saved_at < ?1 AND commit_hash NOT IN (` + commits + `)`,
			// The newest answer for an image is what an outage of the registry falls back to.
			`DELETE FROM images WHERE saved_at < ?1 AND commit_hash NOT IN (` + commits + `)
				AND saved_at < (SELECT max(saved_at) FROM images n WHERE n.image = images.image)`,
			`DELETE FROM pr_records WHERE unixepoch(json_extract(doc, '$.closed_at')) * 1000000 < ?1
				AND coalesce(json_extract(doc, '$.env'), '') NOT IN (` + living + `)
				AND coalesce(json_extract(doc, '$.store_join'), '') NOT IN (` + living + `)`,
			orphans(core.KVPullRequest, `SELECT repo || '#' || number FROM pr_records`),
			orphans(core.KVJobRun, `SELECT id FROM job_runs`),
			orphans(core.KVContainers, living),
			orphans(core.KVVerdict, living),
		} {
			args := []any{cutoff}
			if !strings.Contains(q, "?1") {
				args = nil
			}
			if _, err := w.exec(q, args...); err != nil {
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

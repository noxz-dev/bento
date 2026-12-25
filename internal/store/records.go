package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"bento/internal/core"
)

// ---- pull requests ----------------------------------------------------------

func (s *Store) PRRecord(ctx context.Context, key core.PRKey) (core.PRRecord, error) {
	r, err := doc[core.PRRecord](ctx, s.reader, "pull request "+key.String(),
		`SELECT doc FROM pr_records WHERE repo = ? AND number = ?`, key.Repo, key.Number)
	if core.IsReason(err, core.ReasonNotFound) {
		return core.PRRecord{PRKey: key}, nil
	}
	return r, err
}

func (s *Store) UpdatePRRecord(ctx context.Context, key core.PRKey, fn func(*core.PRRecord)) (core.PRRecord, error) {
	rec := core.PRRecord{PRKey: key}
	err := s.write(ctx, "save pull request", func(w *writeTx) error {
		var raw []byte
		switch err := w.QueryRowContext(ctx, `SELECT doc FROM pr_records WHERE repo = ? AND number = ?`, key.Repo, key.Number).Scan(&raw); {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		default:
			if err := json.Unmarshal(raw, &rec); err != nil {
				return err
			}
		}
		before := rec
		fn(&rec)
		rec.PRKey = key
		if rec == before {
			return nil
		}
		saved, err := encode(rec)
		if err != nil {
			return err
		}
		_, err = w.exec(`INSERT INTO pr_records (repo, number, doc) VALUES (?, ?, ?) ON CONFLICT DO UPDATE SET doc = excluded.doc`, key.Repo, key.Number, saved)
		return err
	})
	return rec, err
}

func (s *Store) PRRecords(ctx context.Context) ([]core.PRRecord, error) {
	return docs[core.PRRecord](ctx, s.reader, "list pull requests", `SELECT doc FROM pr_records ORDER BY repo, number`)
}

// ---- images -----------------------------------------------------------------

func (s *Store) Image(ctx context.Context, image string, commit core.Commit) (core.Digest, bool, error) {
	return value[core.Digest](ctx, s.reader, "read image",
		`SELECT digest FROM images WHERE image = ? AND commit_hash = ?`, image, commit)
}

func (s *Store) SaveImage(ctx context.Context, image string, commit core.Commit, d core.Digest) error {
	_, err := s.exec(ctx, "save image",
		`INSERT INTO images (image, commit_hash, digest, saved_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT DO UPDATE SET digest = excluded.digest, saved_at = excluded.saved_at`,
		image, commit, d, stamp(time.Now()))
	return err
}

func (s *Store) SaveBuildResult(ctx context.Context, repo core.RepoName, commit core.Commit, ok bool) error {
	_, err := s.exec(ctx, "save build result",
		`INSERT INTO builds (repo, commit_hash, ok, saved_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT DO UPDATE SET ok = excluded.ok, saved_at = excluded.saved_at`,
		repo, commit, ok, stamp(time.Now()))
	return err
}

func (s *Store) BuildFailed(ctx context.Context, repo core.RepoName, commit core.Commit) (bool, error) {
	ok, known, err := value[bool](ctx, s.reader, "read build result",
		`SELECT ok FROM builds WHERE repo = ? AND commit_hash = ?`, repo, commit)
	return known && !ok, err
}

func (s *Store) NewestMain(ctx context.Context) (map[string]core.Commit, error) {
	out := map[string]core.Commit{}
	err := scan(ctx, s.reader, "read newest main", func(rows *sql.Rows) error {
		var component string
		var commit core.Commit
		if err := rows.Scan(&component, &commit); err != nil {
			return err
		}
		out[component] = commit
		return nil
	}, `SELECT component, commit_hash FROM newest_main`)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) SaveNewestMain(ctx context.Context, component string, commit core.Commit) error {
	_, err := s.exec(ctx, "save newest main",
		`INSERT INTO newest_main (component, commit_hash) VALUES (?, ?) ON CONFLICT DO UPDATE SET commit_hash = excluded.commit_hash`,
		component, commit)
	return err
}

const verifiedBaselineKey = "store/verified-baseline"

func (s *Store) VerifiedBaseline(ctx context.Context) (core.Baseline, bool, error) {
	var b core.Baseline
	raw, ok, err := s.KV(ctx, verifiedBaselineKey)
	if err != nil || !ok {
		return b, false, err
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		return b, false, wrap("read verified baseline", err)
	}
	return b, true, nil
}

func (s *Store) SaveVerifiedBaseline(ctx context.Context, b core.Baseline) error {
	raw, err := encode(b)
	if err != nil {
		return wrap("save verified baseline", err)
	}
	return s.SetKV(ctx, verifiedBaselineKey, []byte(raw))
}

func (s *Store) GitCache(ctx context.Context, repo core.RepoName, commit core.Commit, key string) ([]byte, bool, error) {
	return value[[]byte](ctx, s.reader, "read git cache",
		`SELECT value FROM git_cache WHERE repo = ? AND commit_hash = ? AND key = ?`, repo, commit, key)
}

func (s *Store) SaveGitCache(ctx context.Context, repo core.RepoName, commit core.Commit, key string, v []byte) error {
	_, err := s.exec(ctx, "save git cache",
		`INSERT INTO git_cache (repo, commit_hash, key, saved_at, value) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT DO UPDATE SET value = excluded.value, saved_at = excluded.saved_at`,
		repo, commit, key, stamp(time.Now()), blob(v))
	return err
}

// ---- hosts ------------------------------------------------------------------

func (s *Store) SaveHost(ctx context.Context, h core.Host) error {
	raw, err := encode(h)
	if err != nil {
		return wrap("save host", err)
	}
	_, err = s.exec(ctx, "save host", `INSERT INTO hosts (id, doc) VALUES (?, ?) ON CONFLICT DO UPDATE SET doc = excluded.doc`, h.ID, raw)
	return err
}

func (s *Store) Hosts(ctx context.Context) ([]core.Host, error) {
	return docs[core.Host](ctx, s.reader, "list hosts", `SELECT doc FROM hosts ORDER BY id`)
}

func (s *Store) DeleteHost(ctx context.Context, id core.HostID) error {
	_, err := s.exec(ctx, "delete host", `DELETE FROM hosts WHERE id = ?`, id)
	return err
}

// ---- saved data --------------------------------------------------------------

func (s *Store) SaveSavedData(ctx context.Context, d core.SavedData) error {
	raw, err := encode(d)
	if err != nil {
		return wrap("save the record of saved data", err)
	}
	_, err = s.exec(ctx, "save the record of saved data",
		`INSERT INTO saved_data (id, name, doc) VALUES (?, ?, ?) ON CONFLICT (id) DO UPDATE SET name = excluded.name, doc = excluded.doc`, d.ID, d.Name, raw)
	return err
}

func (s *Store) SavedData(ctx context.Context, id core.EnvID) (core.SavedData, error) {
	return doc[core.SavedData](ctx, s.reader, "saved data "+string(id), `SELECT doc FROM saved_data WHERE id = ?`, id)
}

func (s *Store) AllSavedData(ctx context.Context) ([]core.SavedData, error) {
	return docs[core.SavedData](ctx, s.reader, "list saved data", `SELECT doc FROM saved_data ORDER BY name`)
}

func (s *Store) DeleteSavedData(ctx context.Context, id core.EnvID) error {
	_, err := s.exec(ctx, "delete saved data", `DELETE FROM saved_data WHERE id = ?`, id)
	return err
}

// ---- job runs and logs ------------------------------------------------------

func (s *Store) SaveJobRun(ctx context.Context, j core.JobRun) error {
	raw, err := encode(j)
	if err != nil {
		return wrap("save job run", err)
	}
	_, err = s.exec(ctx, "save job run",
		`INSERT INTO job_runs (id, env, started_at, doc) VALUES (?, ?, ?, ?)
		 ON CONFLICT DO UPDATE SET env = excluded.env, started_at = excluded.started_at, doc = excluded.doc`,
		j.ID, j.Env, stamp(j.StartedAt), raw)
	return err
}

func (s *Store) JobRun(ctx context.Context, id string) (core.JobRun, error) {
	return doc[core.JobRun](ctx, s.reader, "job run "+id, `SELECT doc FROM job_runs WHERE id = ?`, id)
}

// JobRuns returns the newest first, and all of them when limit is 0.
func (s *Store) JobRuns(ctx context.Context, env core.EnvID, limit int) ([]core.JobRun, error) {
	return docs[core.JobRun](ctx, s.reader, "list job runs",
		`SELECT doc FROM job_runs WHERE env = ? ORDER BY started_at DESC, rowid DESC LIMIT ?`, env, rowLimit(limit))
}

// SaveLogInstance returns ReasonConflict when the ID is that of a container of
// another environment, component or host.
func (s *Store) SaveLogInstance(ctx context.Context, l core.LogInstance) error {
	raw, err := encode(l)
	if err != nil {
		return wrap("save log instance", err)
	}
	changed, err := s.exec(ctx, "save log instance",
		`INSERT INTO log_instances (id, env, component, started_at, ended_at, doc) VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT DO UPDATE SET started_at = excluded.started_at, ended_at = excluded.ended_at, doc = excluded.doc
			WHERE env = excluded.env AND component = excluded.component
				AND json_extract(doc, '$.host') IS json_extract(excluded.doc, '$.host')`,
		l.ID, l.Env, l.Component, stamp(l.StartedAt), stampPtr(l.EndedAt), raw)
	if err == nil && changed == 0 {
		err = core.Errorf(core.ReasonConflict, "the log instance %s belongs to another container", l.ID)
	}
	return err
}

// LogInstances returns those of every component when component is empty.
func (s *Store) LogInstances(ctx context.Context, env core.EnvID, component string) ([]core.LogInstance, error) {
	return docs[core.LogInstance](ctx, s.reader, "list log instances",
		`SELECT doc FROM log_instances WHERE env = ? AND (component = ? OR ? = '') ORDER BY started_at DESC, rowid DESC`,
		env, component, component)
}

// ---- tokens -----------------------------------------------------------------

func (s *Store) SaveToken(ctx context.Context, t core.Token) error {
	raw, err := encode(t)
	if err != nil {
		return wrap("save token", err)
	}
	_, err = s.exec(ctx, "save token",
		`INSERT INTO tokens (id, hash, expires_at, doc) VALUES (?, ?, ?, ?)
		 ON CONFLICT (id) DO UPDATE SET hash = excluded.hash, expires_at = excluded.expires_at, doc = excluded.doc`,
		t.ID, t.Hash, stampPtr(t.ExpiresAt), raw)
	return err
}

// TokenByHash also returns expired tokens; the caller checks ExpiresAt.
func (s *Store) TokenByHash(ctx context.Context, hash string) (core.Token, error) {
	t, err := doc[core.Token](ctx, s.reader, "token", `SELECT doc FROM tokens WHERE hash = ?`, hash)
	if err == nil {
		t.Hash = hash
	}
	return t, err
}

func (s *Store) Tokens(ctx context.Context) ([]core.Token, error) {
	out := []core.Token{}
	err := scan(ctx, s.reader, "list tokens", func(rows *sql.Rows) error {
		var t core.Token
		var hash string
		var raw []byte
		if err := rows.Scan(&hash, &raw); err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &t); err != nil {
			return err
		}
		t.Hash = hash
		out = append(out, t)
		return nil
	}, `SELECT hash, doc FROM tokens ORDER BY rowid`)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// DeleteToken returns ReasonNotFound when the token is already gone. Of several
// callers that redeem one one-time token, only the one that deletes it succeeds.
func (s *Store) DeleteToken(ctx context.Context, id string) error {
	changed, err := s.exec(ctx, "delete token", `DELETE FROM tokens WHERE id = ?`, id)
	if err == nil && changed == 0 {
		return core.Errorf(core.ReasonNotFound, "token %s does not exist", id)
	}
	return err
}

// ---- secrets ----------------------------------------------------------------

func (s *Store) PutSecret(ctx context.Context, scope, name string, ciphertext, meta []byte) error {
	_, err := s.exec(ctx, "save secret",
		`INSERT INTO secrets (scope, name, ciphertext, meta) VALUES (?, ?, ?, ?)
		 ON CONFLICT DO UPDATE SET ciphertext = excluded.ciphertext, meta = excluded.meta`,
		scope, name, blob(ciphertext), blob(meta))
	return err
}

func (s *Store) GetSecret(ctx context.Context, scope, name string) (ciphertext, meta []byte, err error) {
	found := false
	err = scan(ctx, s.reader, "read secret", func(rows *sql.Rows) error {
		found = true
		return rows.Scan(&ciphertext, &meta)
	}, `SELECT ciphertext, meta FROM secrets WHERE scope = ? AND name = ?`, scope, name)
	if err == nil && !found {
		err = core.Errorf(core.ReasonNotFound, "secret %s does not exist", name)
	}
	return ciphertext, meta, err
}

func (s *Store) ListSecrets(ctx context.Context, scope string) (map[string][]byte, error) {
	out := map[string][]byte{}
	err := scan(ctx, s.reader, "list secrets", func(rows *sql.Rows) error {
		var name string
		var meta []byte
		if err := rows.Scan(&name, &meta); err != nil {
			return err
		}
		out[name] = meta
		return nil
	}, `SELECT name, meta FROM secrets WHERE scope = ?`, scope)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) DeleteSecrets(ctx context.Context, scope, name string) error {
	_, err := s.exec(ctx, "delete secrets", `DELETE FROM secrets WHERE scope = ? AND (name = ? OR ? = '')`, scope, name, name)
	return err
}

// RewriteSecrets replaces every ciphertext by what fn makes of it, in one
// transaction. When fn fails, nothing changes.
func (s *Store) RewriteSecrets(ctx context.Context, fn func(scope, name string, ciphertext []byte) ([]byte, error)) (int, error) {
	type row struct {
		scope, name string
		ciphertext  []byte
	}
	var all []row
	err := s.write(ctx, "rewrite secrets", func(w *writeTx) error {
		err := scan(w.ctx, w, "read secrets", func(rows *sql.Rows) error {
			var r row
			if err := rows.Scan(&r.scope, &r.name, &r.ciphertext); err != nil {
				return err
			}
			all = append(all, r)
			return nil
		}, `SELECT scope, name, ciphertext FROM secrets ORDER BY scope, name`)
		if err != nil {
			return err
		}
		for _, r := range all {
			fresh, err := fn(r.scope, r.name, r.ciphertext)
			if err != nil {
				return err
			}
			if _, err := w.exec(`UPDATE secrets SET ciphertext = ? WHERE scope = ? AND name = ?`, blob(fresh), r.scope, r.name); err != nil {
				return err
			}
		}
		return nil
	})
	return len(all), err
}

// ---- key values -------------------------------------------------------------

func (s *Store) SetKV(ctx context.Context, key string, v []byte) error {
	_, err := s.exec(ctx, "save value", `INSERT INTO kv (key, value) VALUES (?, ?) ON CONFLICT DO UPDATE SET value = excluded.value`, key, blob(v))
	return err
}

func (s *Store) KV(ctx context.Context, key string) ([]byte, bool, error) {
	return value[[]byte](ctx, s.reader, "read value", `SELECT value FROM kv WHERE key = ?`, key)
}

// blob stores nil as an empty value, not as NULL.
func blob(b []byte) []byte {
	if b == nil {
		return []byte{}
	}
	return b
}

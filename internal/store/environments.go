package store

import (
	"context"
	"errors"
	"strconv"
	"time"

	"bento/internal/core"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// CreateEnvironment assigns the first revision number 1 and version 1. Zero
// timestamps are set to now.
func (s *Store) CreateEnvironment(ctx context.Context, e core.Environment, first core.Revision, ev core.Event) error {
	return s.write(ctx, "create environment", func(w *writeTx) error {
		now := time.Now()
		e.Version, e.Revision = 1, 1
		if e.CreatedAt.IsZero() {
			e.CreatedAt = now
		}
		if e.UpdatedAt.IsZero() {
			e.UpdatedAt = now
		}
		doc, err := encode(e)
		if err != nil {
			return err
		}
		_, err = w.exec(`INSERT INTO environments (id, name, live, version, created_at, destroyed_at, doc) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			e.ID, e.Name, live(e), e.Version, stamp(e.CreatedAt), destroyedAt(e), doc)
		if err != nil {
			return conflict(err, e)
		}
		if err := w.addRevision(e, first, now); err != nil {
			return err
		}
		return w.addEvents(e, true, now, ev)
	})
}

func (s *Store) Environment(ctx context.Context, id core.EnvID) (core.Environment, error) {
	return doc[core.Environment](ctx, s.reader, "environment "+string(id), `SELECT doc FROM environments WHERE id = ?`, id)
}

func (s *Store) EnvironmentByName(ctx context.Context, name string) (core.Environment, error) {
	return doc[core.Environment](ctx, s.reader, "environment "+name, `SELECT doc FROM environments WHERE name = ? AND destroyed_at IS NULL ORDER BY live DESC, created_at DESC LIMIT 1`, name)
}

// Environments returns them in order of creation.
func (s *Store) Environments(ctx context.Context, includeDestroyed bool) ([]core.Environment, error) {
	return docs[core.Environment](ctx, s.reader, "list environments",
		`SELECT doc FROM environments WHERE destroyed_at IS NULL OR ? ORDER BY created_at, id`, includeDestroyed)
}

// UpdateEnvironment holds the only writer while fn runs, so what fn reads from
// the store cannot change before the commit. For the same reason fn must not
// write to the store: it would wait for itself.
//
// The store owns ID, Version, Revision and UpdatedAt; changes fn makes to them
// are ignored. Events without an environment, time or revision get those of this
// update.
func (s *Store) UpdateEnvironment(ctx context.Context, id core.EnvID, fn func(e *core.Environment) (*core.Revision, []core.Event, error)) (core.Environment, error) {
	var current core.Environment
	err := s.write(ctx, "update environment", func(w *writeTx) error {
		const query = `SELECT doc FROM environments WHERE id = ?`
		read := func() (core.Environment, error) {
			return doc[core.Environment](w.ctx, w, "environment "+string(id), query, id)
		}
		before, err := read()
		if err != nil {
			return err
		}
		e, err := read() // a second copy, because fn may change maps in place and then give up
		if err != nil {
			return err
		}
		revision, events, err := fn(&e)
		if err != nil {
			if errors.Is(err, core.ErrNoChange) {
				current = before
			}
			return err
		}
		now := time.Now()
		e.ID, e.Version, e.Revision, e.UpdatedAt = before.ID, before.Version+1, before.Revision, now
		if revision != nil {
			e.Revision++
			if err := w.addRevision(e, *revision, now); err != nil {
				return err
			}
		}
		raw, err := encode(e)
		if err != nil {
			return err
		}
		changed, err := w.exec(`UPDATE environments SET name = ?, live = ?, version = ?, destroyed_at = ?, doc = ? WHERE id = ? AND version = ?`,
			e.Name, live(e), e.Version, destroyedAt(e), raw, e.ID, before.Version)
		if err != nil {
			return conflict(err, e)
		}
		if changed != 1 {
			return core.Errorf(core.ReasonConflict, "environment %s changed during the update", e.Name)
		}
		if err := w.addEvents(e, revision != nil, now, events...); err != nil {
			return err
		}
		current, err = read()
		return err
	})
	if err != nil && !errors.Is(err, core.ErrNoChange) {
		return core.Environment{}, err
	}
	return current, nil
}

func (s *Store) Revision(ctx context.Context, id core.EnvID, number int) (core.Revision, error) {
	return doc[core.Revision](ctx, s.reader, "revision "+string(id)+"/"+strconv.Itoa(number),
		`SELECT doc FROM revisions WHERE env = ? AND number = ?`, id, number)
}

// Revisions returns all of them when limit is 0.
func (s *Store) Revisions(ctx context.Context, id core.EnvID, limit int) ([]core.Revision, error) {
	return docs[core.Revision](ctx, s.reader, "list revisions",
		`SELECT doc FROM revisions WHERE env = ? ORDER BY number DESC LIMIT ?`, id, rowLimit(limit))
}

func (w *writeTx) addRevision(e core.Environment, r core.Revision, now time.Time) error {
	r.Env, r.Number = e.ID, e.Revision
	if r.CreatedAt.IsZero() {
		r.CreatedAt = now
	}
	raw, err := encode(r)
	if err != nil {
		return err
	}
	_, err = w.exec(`INSERT INTO revisions (env, number, doc) VALUES (?, ?, ?)`, r.Env, r.Number, raw)
	return err
}

func (w *writeTx) addEvents(e core.Environment, newRevision bool, now time.Time, events ...core.Event) error {
	for _, ev := range events {
		if ev.Env == "" {
			ev.Env, ev.EnvName = e.ID, e.Name
		}
		if ev.At.IsZero() {
			ev.At = now
		}
		if ev.Revision == 0 && newRevision {
			ev.Revision = e.Revision
		}
		if err := w.addEvent(ev); err != nil {
			return err
		}
	}
	return nil
}

// live says that e holds its name. A teardown gives the name free at once.
func live(e core.Environment) bool {
	return e.Goal != core.GoalDestroyed && e.State != core.StateDestroyed
}

func destroyedAt(e core.Environment) any {
	switch {
	case e.State != core.StateDestroyed:
		return nil
	case e.DestroyedAt != nil:
		return stamp(*e.DestroyedAt)
	default:
		return stamp(e.UpdatedAt)
	}
}

func conflict(err error, e core.Environment) error {
	se, ok := errors.AsType[*sqlite.Error](err)
	if !ok {
		return err
	}
	switch se.Code() {
	case sqlite3.SQLITE_CONSTRAINT_UNIQUE:
		return core.Errorf(core.ReasonConflict, "an environment named %s already exists", e.Name)
	case sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY:
		return core.Errorf(core.ReasonConflict, "the environment ID %s is already in use", e.ID)
	}
	return err
}

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"bento/internal/core"
)

func users(ctx context.Context, q queryer, where string, args ...any) ([]core.User, error) {
	out := []core.User{}
	err := scan(ctx, q, "read users", func(rows *sql.Rows) error {
		var u core.User
		var password string
		var seen int64
		var raw []byte
		if err := rows.Scan(&password, &seen, &raw); err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &u); err != nil {
			return err
		}
		u.Password = password
		if seen > 0 {
			u.LastSeen = time.UnixMicro(seen)
		}
		out = append(out, u)
		return nil
	}, `SELECT password, last_seen, doc FROM users `+where, args...)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) Users(ctx context.Context) ([]core.User, error) {
	return users(ctx, s.reader, `ORDER BY id`)
}

func (s *Store) User(ctx context.Context, id string) (core.User, error) {
	return oneUser(ctx, s.reader, id)
}

func oneUser(ctx context.Context, q queryer, id string) (core.User, error) {
	all, err := users(ctx, q, `WHERE id = ?`, id)
	if err != nil {
		return core.User{}, err
	}
	if len(all) == 0 {
		return core.User{}, core.Errorf(core.ReasonNotFound, "there is no user %s", id)
	}
	return all[0], nil
}

// UpdateUser changes one record, or creates it when there is none, in one transaction.
func (s *Store) UpdateUser(ctx context.Context, id string, fn func(u *core.User, exists bool) error) (core.User, error) {
	var out core.User
	err := s.write(ctx, "save user", func(w *writeTx) error {
		u, err := oneUser(w.ctx, w, id)
		exists := err == nil
		if err != nil && !core.IsReason(err, core.ReasonNotFound) {
			return err
		}
		out = u
		if err := fn(&u, exists); err != nil {
			return err
		}
		u.ID = id
		raw, err := encode(u)
		if err != nil {
			return err
		}
		_, err = w.exec(`INSERT INTO users (id, password, doc) VALUES (?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET password = excluded.password, doc = excluded.doc`, id, u.Password, raw)
		out = u
		return err
	})
	if errors.Is(err, core.ErrNoChange) {
		err = nil
	}
	return out, err
}

// TouchUser records that the person was here.
func (s *Store) TouchUser(ctx context.Context, id string, at time.Time) error {
	_, err := s.exec(ctx, "save user", `UPDATE users SET last_seen = ? WHERE id = ?`, stamp(at), id)
	return err
}

func (s *Store) DeleteUser(ctx context.Context, id string) error {
	changed, err := s.exec(ctx, "delete user", `DELETE FROM users WHERE id = ?`, id)
	if err == nil && changed == 0 {
		return core.Errorf(core.ReasonNotFound, "there is no user %s", id)
	}
	return err
}

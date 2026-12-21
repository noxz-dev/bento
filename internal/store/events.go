package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"bento/internal/core"
)

const subscriptionBuffer = 256

type subscription struct {
	ch   chan core.Event
	stop func() bool
}

func (s *Store) AppendEvent(ctx context.Context, ev core.Event) error {
	return s.write(ctx, "append event", func(w *writeTx) error {
		if ev.At.IsZero() {
			ev.At = time.Now()
		}
		return w.addEvent(ev)
	})
}

func (w *writeTx) addEvent(ev core.Event) error {
	ev.Seq = 0 // the row ID is the sequence number; the document does not repeat it
	raw, err := encode(ev)
	if err != nil {
		return err
	}
	res, err := w.ExecContext(w.ctx, `INSERT INTO events (at, env, type, actor, doc) VALUES (?, ?, ?, ?, ?)`,
		stamp(ev.At), ev.Env, ev.Type, ev.Actor, raw)
	if err != nil {
		return err
	}
	if ev.Seq, err = res.LastInsertId(); err != nil {
		return err
	}
	w.events = append(w.events, ev)
	return nil
}

// Events returns all of them when limit is 0.
func (s *Store) Events(ctx context.Context, env core.EnvID, afterSeq int64, limit int) ([]core.Event, error) {
	query, args := `SELECT seq, doc FROM events WHERE seq > ?`, []any{afterSeq}
	if env != "" {
		query, args = query+` AND env = ?`, append(args, env)
	}
	return s.events(ctx, query+` ORDER BY seq LIMIT ?`, append(args, rowLimit(limit))...)
}

// RecentEvents returns all matching events when the limit is 0.
func (s *Store) RecentEvents(ctx context.Context, f core.EventFilter) ([]core.Event, error) {
	var where []string
	var args []any
	add := func(set bool, cond string, arg any) {
		if set {
			where, args = append(where, cond), append(args, arg)
		}
	}
	add(f.Env != "", "env = ?", f.Env)
	add(f.Actor != "", "actor = ?", f.Actor)
	add(f.Type != "", "type = ?", f.Type)
	add(f.Before > 0, "seq < ?", f.Before)
	query := `SELECT seq, doc FROM events`
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, " AND ")
	}
	return s.events(ctx, query+` ORDER BY seq DESC LIMIT ?`, append(args, rowLimit(f.Limit))...)
}

func (s *Store) events(ctx context.Context, query string, args ...any) ([]core.Event, error) {
	out := []core.Event{}
	err := scan(ctx, s.reader, "read events", func(rows *sql.Rows) error {
		var ev core.Event
		var seq int64
		var raw []byte
		if err := rows.Scan(&seq, &raw); err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &ev); err != nil {
			return err
		}
		ev.Seq = seq
		out = append(out, ev)
		return nil
	}, query, args...)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Subscribe never holds up a writer. A reader that falls more than 256 events
// behind loses the oldest ones; it sees that as a gap in Seq, which otherwise
// rises by one, and reads the missing events with Events. The channel closes
// when ctx ends or the store closes.
func (s *Store) Subscribe(ctx context.Context) <-chan core.Event {
	sub := &subscription{ch: make(chan core.Event, subscriptionBuffer)}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		close(sub.ch)
		return sub.ch
	}
	s.subs[sub] = struct{}{}
	sub.stop = context.AfterFunc(ctx, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, ok := s.subs[sub]; ok {
			delete(s.subs, sub)
			close(sub.ch)
		}
	})
	return sub.ch
}

func (s *Store) publish(events []core.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for sub := range s.subs {
		for _, ev := range events {
			sub.offer(ev)
		}
	}
}

// offer relies on publish being the only sender.
func (sub *subscription) offer(ev core.Event) {
	for {
		select {
		case sub.ch <- ev:
			return
		default:
		}
		select {
		case <-sub.ch:
		default:
		}
	}
}

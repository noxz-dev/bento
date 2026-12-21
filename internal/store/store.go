// Package store keeps the orchestrator's state in one SQLite file.
//
// Writes go through a single connection, each in one immediate transaction, so
// they are serialised. Reads use their own connections and never wait for a
// writer. A write is durable when its method returns: nothing is buffered, so
// closing the store and killing the process leave the same data behind.
//
// In a testing/synctest bubble, open, use and close the store inside that bubble.
// The store starts no timers, and Close ends the goroutines that Open started. A
// store opened outside works only until database/sql replaces a broken connection:
// its goroutine outside then sends on a channel of the bubble, which panics. A
// simulated crash is Close followed by Open on the same path in the same bubble;
// without Close the goroutines outlive the bubble and synctest reports a deadlock.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"bento/internal/core"

	_ "modernc.org/sqlite"
)

const (
	readers    = 4
	busyPragma = "busy_timeout(5000)" // only another process, such as a second bento, can make us wait
)

var errClosed = errors.New("the store is closed")

type Store struct {
	path   string
	writer *sql.DB
	reader *sql.DB

	mu     sync.Mutex
	subs   map[*subscription]struct{}
	closed bool
}

var _ core.Store = (*Store)(nil)

// Open opens or creates the database at path and brings its schema up to date.
// It returns ErrNewerSchema, and changes nothing, when a newer version of Bento
// wrote the file.
func Open(path string) (*Store, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	if err := createPrivate(path); err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	s := &Store{path: path, subs: map[*subscription]struct{}{}}
	w := url.Values{"_txlock": {"immediate"}, "_pragma": {busyPragma, "foreign_keys(1)", "synchronous(FULL)"}}
	if s.writer, err = sql.Open("sqlite", dsn(path, w)); err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	s.writer.SetMaxOpenConns(1)
	if err := migrate(context.Background(), s.writer, migrations()); err != nil {
		s.writer.Close()
		return nil, fmt.Errorf("open store %s: %w", path, err)
	}

	r := url.Values{"_pragma": {busyPragma, "query_only(1)"}}
	if s.reader, err = sql.Open("sqlite", dsn(path, r)); err != nil {
		s.writer.Close()
		return nil, fmt.Errorf("open store: %w", err)
	}
	s.reader.SetMaxOpenConns(readers)
	s.reader.SetMaxIdleConns(readers)
	return s, nil
}

// createPrivate creates the database before SQLite does, because SQLite would
// make it readable for everyone. It never opens an existing file: closing that
// descriptor would drop the locks another handle in this process holds.
func createPrivate(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return f.Close()
}

func dsn(path string, q url.Values) string {
	return "file:" + (&url.URL{Path: path}).EscapedPath() + "?" + q.Encode()
}

// Close waits for the write in progress, closes every subscription and the
// database. Later calls do nothing.
func (s *Store) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	for sub := range s.subs {
		sub.stop()
		close(sub.ch)
	}
	clear(s.subs)
	s.mu.Unlock()

	last, err := s.writer.Conn(context.Background())
	// The writer closes last, so that SQLite folds the write-ahead log into the file.
	errs := []error{err, s.reader.Close(), s.writer.Close()}
	if last != nil {
		errs = append(errs, last.Close())
	}
	return errors.Join(errs...)
}

func (s *Store) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

type writeTx struct {
	*sql.Tx
	ctx    context.Context
	events []core.Event
}

func (w *writeTx) exec(query string, args ...any) (changed int64, err error) {
	res, err := w.ExecContext(w.ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// write runs fn in one transaction and publishes its events after the commit.
// ctx bounds the wait for the writer only: once a write has begun it completes,
// so a cancelled caller never sees a half-known outcome.
func (s *Store) write(ctx context.Context, op string, fn func(*writeTx) error) error {
	conn, err := s.writer.Conn(ctx)
	if err != nil {
		return wrap(op, err)
	}
	defer conn.Close()
	ctx = context.WithoutCancel(ctx)
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return wrap(op, err)
	}
	defer tx.Rollback()
	w := &writeTx{Tx: tx, ctx: ctx}
	if err := fn(w); err != nil {
		return wrap(op, err)
	}
	if err := tx.Commit(); err != nil {
		return wrap(op, err)
	}
	// Still holding the writer, so subscribers see events in commit order.
	s.publish(w.events)
	return nil
}

func (s *Store) exec(ctx context.Context, op, query string, args ...any) (changed int64, err error) {
	err = s.write(ctx, op, func(w *writeTx) error {
		changed, err = w.exec(query, args...)
		return err
	})
	return changed, err
}

func wrap(op string, err error) error {
	if _, ok := errors.AsType[*core.Error](err); ok || err == nil {
		return err
	}
	return core.Wrap(core.ReasonInternal, err, "store: %s", op)
}

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// scan calls fn for every row of query.
func scan(ctx context.Context, q queryer, op string, fn func(*sql.Rows) error, query string, args ...any) error {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return wrap(op, err)
	}
	defer rows.Close()
	for rows.Next() {
		if err := fn(rows); err != nil {
			return wrap(op, err)
		}
	}
	return wrap(op, rows.Err())
}

// docs decodes the JSON documents that query selects.
func docs[T any](ctx context.Context, q queryer, op, query string, args ...any) ([]T, error) {
	out := []T{}
	err := scan(ctx, q, op, func(rows *sql.Rows) error {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		var v T
		if err := json.Unmarshal(raw, &v); err != nil {
			return err
		}
		out = append(out, v)
		return nil
	}, query, args...)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// doc is docs for exactly one row; what names the thing for ReasonNotFound.
func doc[T any](ctx context.Context, q queryer, what, query string, args ...any) (T, error) {
	var zero T
	all, err := docs[T](ctx, q, "read "+what, query, args...)
	if err != nil {
		return zero, err
	}
	if len(all) == 0 {
		return zero, core.Errorf(core.ReasonNotFound, "%s does not exist", what)
	}
	return all[0], nil
}

// value reads one column of one row; ok is false when there is no row.
func value[T any](ctx context.Context, q queryer, op, query string, args ...any) (v T, ok bool, err error) {
	err = scan(ctx, q, op, func(rows *sql.Rows) error {
		ok = true
		return rows.Scan(&v)
	}, query, args...)
	return v, ok, err
}

func encode(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}

// rowLimit turns "no limit given" into SQLite's spelling of it.
func rowLimit(n int) int {
	if n <= 0 {
		return -1
	}
	return n
}

// stamp is microseconds, because nanoseconds overflow for the zero time.
func stamp(t time.Time) int64 { return t.UnixMicro() }

func stampPtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return stamp(*t)
}

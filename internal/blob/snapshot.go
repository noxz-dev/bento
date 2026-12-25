package blob

import (
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"bento/internal/core"
)

const (
	snapshotEvery   = 5 * time.Minute
	snapshotRetry   = 30 * time.Second
	shutdownTimeout = time.Minute
	keepAll         = 24 * time.Hour
	// KeepDaily is how old a snapshot can get.
	KeepDaily = keepAll + 30*24*time.Hour
	// expireAfter is how long a process runs before it removes snapshots. Until
	// then the clock may still be wrong, and every snapshot could look expired.
	expireAfter = time.Hour

	snapshotPrefix = "state/"
	snapshotSuffix = ".db.gz"
	stampLayout    = "20060102T150405.000Z" // sorts by time

	// LastSnapshotKey is the store's KV entry with the time of the last snapshot,
	// in RFC 3339, so its age is known right after a restart.
	LastSnapshotKey = "last_snapshot"
)

// Snapshotter copies the database to the blob store.
type Snapshotter struct {
	Store core.Store
	Blobs core.BlobStore
	Dir   string // for temporary files; needs room for a copy of the database and a compressed one

	mu     sync.Mutex
	last   time.Time
	first  time.Time     // when Now was called first
	taking chan struct{} // holds a value while a snapshot is taken
}

// Run takes a snapshot every five minutes, retries a failed one sooner, and
// takes a last one when ctx ends. Its error is that of the last one. The store
// must stay open until Run returns.
func (s *Snapshotter) Run(ctx context.Context) error {
	s.removeLeftovers()
	s.loadLast(ctx)
	timer := time.NewTimer(max(0, snapshotEvery-time.Since(s.Last())))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
			defer cancel()
			if err := s.Now(ctx); err != nil {
				return fmt.Errorf("snapshot at shutdown: %w", err)
			}
			return nil
		case <-timer.C:
			next := snapshotEvery
			if err := s.Now(ctx); err != nil && ctx.Err() == nil {
				slog.Error("snapshot failed", "error", err, "last", s.Last(), "retry_in", snapshotRetry)
				next = snapshotRetry
			}
			timer.Reset(next)
		}
	}
}

// Last is the time of the newest successful snapshot, or zero.
func (s *Snapshotter) Last() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

func (s *Snapshotter) setLast(at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last = at
}

func (s *Snapshotter) loadLast(ctx context.Context) {
	raw, ok, err := s.Store.KV(ctx, LastSnapshotKey)
	if err != nil || !ok {
		return
	}
	// A time in the future, after a clock correction, would hold up the next snapshot.
	if at, err := time.Parse(time.RFC3339Nano, string(raw)); err == nil && !at.After(time.Now()) {
		s.setLast(at)
	}
}

// Now takes one snapshot and removes the expired ones. Once the upload has
// succeeded, later problems are only logged. Calls take turns, so that the
// newest snapshot is also the last one to arrive.
func (s *Snapshotter) Now(ctx context.Context) error {
	s.mu.Lock()
	if s.taking == nil {
		s.first, s.taking = time.Now(), make(chan struct{}, 1)
	}
	s.mu.Unlock()
	release, err := core.Hold(ctx, s.taking) // not a mutex: a hanging upload must not hold up the shutdown
	if err != nil {
		return fmt.Errorf("wait for the running snapshot: %w", err)
	}
	defer release()
	at := time.Now().UTC().Truncate(time.Millisecond)
	if err := s.upload(ctx, snapshotKey(at)); err != nil {
		return err
	}
	s.setLast(at)
	if err := s.Store.SetKV(ctx, LastSnapshotKey, []byte(at.Format(time.RFC3339Nano))); err != nil {
		slog.Warn("could not record the snapshot time", "error", err)
	}
	if time.Since(s.first) < expireAfter { // on the monotonic clock
		return nil
	}
	if err := s.expire(ctx, at); err != nil {
		slog.Warn("could not remove expired snapshots", "error", err)
	}
	return nil
}

func (s *Snapshotter) upload(ctx context.Context, key string) error {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(s.Dir, "snapshot-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	db := filepath.Join(dir, "copy.db")
	if err := s.Store.Backup(ctx, db); err != nil {
		return err
	}
	f, err := os.Create(db + ".gz")
	if err != nil {
		return err
	}
	defer f.Close()
	if err := compress(f, db); err != nil {
		return fmt.Errorf("compress: %w", err)
	}
	size, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return s.Blobs.Put(ctx, key, f, size)
}

func compress(w io.Writer, path string) error {
	src, err := os.Open(path)
	if err != nil {
		return err
	}
	defer src.Close()
	z := gzip.NewWriter(w)
	_, err = io.Copy(z, src)
	return errors.Join(err, z.Close())
}

func (s *Snapshotter) removeLeftovers() {
	stale, _ := filepath.Glob(filepath.Join(s.Dir, "snapshot-*"))
	for _, dir := range stale {
		os.RemoveAll(dir)
	}
}

func (s *Snapshotter) expire(ctx context.Context, now time.Time) error {
	all, err := listSnapshots(ctx, s.Blobs)
	if err != nil {
		return err
	}
	var errs []error
	for _, snap := range expired(all, now) {
		errs = append(errs, s.Blobs.Delete(ctx, snap.key))
	}
	return errors.Join(errs...)
}

type snapshot struct {
	key string
	at  time.Time
}

func snapshotKey(at time.Time) string {
	return snapshotPrefix + at.Format(stampLayout) + snapshotSuffix
}

// listSnapshots returns the newest first and ignores blobs with other names.
func listSnapshots(ctx context.Context, b core.BlobStore) ([]snapshot, error) {
	infos, err := b.List(ctx, snapshotPrefix)
	if err != nil {
		return nil, err
	}
	var out []snapshot
	for _, i := range infos {
		name := strings.TrimSuffix(strings.TrimPrefix(i.Key, snapshotPrefix), snapshotSuffix)
		if at, err := time.Parse(stampLayout, name); err == nil && snapshotKey(at) == i.Key {
			out = append(out, snapshot{i.Key, at})
		}
	}
	slices.SortFunc(out, func(a, b snapshot) int { return b.at.Compare(a.at) })
	return out, nil
}

// expired expects the newest first. It keeps everything for 24 hours, then the
// newest of each day (UTC) for 30 days. now is the time of a snapshot that was
// just taken, so a later one comes from a clock that ran ahead: it holds older
// data and would win every restore.
func expired(all []snapshot, now time.Time) []snapshot {
	var out []snapshot
	keptDay := ""
	for _, s := range all {
		age, day := now.Sub(s.at), s.at.Format(time.DateOnly)
		switch {
		case age < 0:
			out = append(out, s)
		case age <= keepAll:
		case age <= KeepDaily && day != keptDay:
			keptDay = day
		default:
			out = append(out, s)
		}
	}
	return out
}

// Restore puts the newest snapshot at dbPath when no database is there.
//
//   - A database exists: false and no error, without contacting b.
//   - b answers that it holds no snapshot: false and no error. Starting empty is safe.
//   - b cannot be read, or its newest snapshot is damaged: an error. The caller
//     must not start, because an empty store would forget every environment.
//
// prepare gets the path of the downloaded database before it appears at dbPath.
// When it fails, or the process ends before it is done, nothing was restored and
// the next call starts over. It has to close the database.
func Restore(ctx context.Context, b core.BlobStore, dbPath string, prepare func(path string) error) (restored bool, at time.Time, err error) {
	exists, err := databaseExists(dbPath)
	if err != nil || exists {
		return false, time.Time{}, err
	}
	all, err := listSnapshots(ctx, b)
	if err != nil {
		return false, time.Time{}, fmt.Errorf("look for a snapshot to restore: %w", err)
	}
	if len(all) == 0 {
		return false, time.Time{}, nil
	}
	newest := all[0]
	switch err := fetch(ctx, b, newest.key, dbPath, prepare); {
	case errors.Is(err, fs.ErrExist): // appeared during the download; it wins
		return false, time.Time{}, nil
	case err != nil:
		return false, time.Time{}, fmt.Errorf("restore snapshot %s: %w", newest.key, err)
	}
	return true, newest.at, nil
}

func databaseExists(dbPath string) (bool, error) {
	exists := func(path string) (bool, error) {
		_, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return err == nil, err
	}
	if ok, err := exists(dbPath); ok || err != nil {
		return ok, err
	}
	// SQLite would replay a leftover log into the restored file and damage it.
	for _, suffix := range []string{"-wal", "-journal"} {
		if ok, err := exists(dbPath + suffix); ok || err != nil {
			return false, cmp.Or(err, fmt.Errorf("%s exists without its database; move it away to restore a snapshot", dbPath+suffix))
		}
	}
	return false, nil
}

const sqliteHeader = "SQLite format 3\x00"

// fetch writes a complete file under another name and links it into place, so a
// crash leaves no partial database and an existing one is never replaced.
func fetch(ctx context.Context, b core.BlobStore, key, dbPath string, prepare func(path string) error) error {
	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	stale, _ := filepath.Glob(filepath.Join(dir, ".restore-*"))
	for _, p := range stale {
		os.Remove(p)
	}
	body, err := b.Get(ctx, key)
	if err != nil {
		return err
	}
	defer body.Close()
	z, err := gzip.NewReader(body)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".restore-*") // mode 0600
	if err != nil {
		return err
	}
	path := f.Name()
	defer func() {
		for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
			os.Remove(path + suffix)
		}
	}()
	defer f.Close()
	if _, err := io.Copy(f, contextReader{ctx, z}); err != nil { // gzip checks length and checksum
		return err
	}
	header := make([]byte, len(sqliteHeader))
	if _, err := f.ReadAt(header, 0); err != nil || string(header) != sqliteHeader {
		return errors.New("the snapshot is not a database")
	}
	// Closed before SQLite opens the file, and synced after it wrote: closing any
	// descriptor of a database drops the locks that this process holds on it.
	if err := f.Close(); err != nil {
		return err
	}
	if err := prepare(path); err != nil {
		return err
	}
	if _, err := os.Lstat(path + "-wal"); err == nil {
		return errors.New("the restored database was not closed")
	}
	if err := syncFile(path); err != nil {
		return err
	}
	if err := os.Link(path, dbPath); err != nil {
		return err
	}
	return syncFile(dir)
}

func syncFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

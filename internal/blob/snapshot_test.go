package blob_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/blob"
	"bento/internal/core"
	"bento/internal/store"
)

func openStore(t testing.TB, path string) *store.Store {
	t.Helper()
	s, err := store.Open(path)
	must(t, err)
	t.Cleanup(func() { s.Close() })
	return s
}

func value(t testing.TB, s *store.Store) string {
	t.Helper()
	v, _, err := s.KV(t.Context(), "value")
	must(t, err)
	return string(v)
}

// keep leaves a restored database as it is.
func keep(string) error { return nil }

func snapshotAndRestore(t *testing.T, b core.BlobStore) {
	ctx, dir := t.Context(), t.TempDir()
	fresh := filepath.Join(dir, "new-server", "bento.db")
	if restored, at, err := blob.Restore(ctx, b, fresh, keep); restored || !at.IsZero() || err != nil {
		t.Fatalf("a bucket without snapshots: %v, %v, %v", restored, at, err)
	}
	if _, err := os.Stat(fresh); err == nil {
		t.Error("Restore created a database although there is no snapshot")
	}

	s := openStore(t, filepath.Join(dir, "bento.db"))
	snap := &blob.Snapshotter{Store: s, Blobs: b, Dir: filepath.Join(dir, "tmp")}
	must(t, s.SetKV(ctx, "value", []byte("old")))
	must(t, snap.Now(ctx))
	first := snap.Last()
	must(t, s.SetKV(ctx, "value", []byte("new")))
	for !snap.Last().After(first) {
		must(t, snap.Now(ctx))
	}
	must(t, s.SetKV(ctx, "value", []byte("after the snapshot")))

	must(t, os.MkdirAll(filepath.Dir(fresh), 0o700))
	must(t, os.WriteFile(filepath.Join(filepath.Dir(fresh), ".restore-1"), []byte("a crash during an earlier restore"), 0o600))
	restored, at, err := blob.Restore(ctx, b, fresh, keep)
	if err != nil || !restored || !at.Equal(snap.Last()) {
		t.Fatalf("restore: %v, %v, %v, want a snapshot from %v", restored, at, err, snap.Last())
	}
	info, err := os.Stat(fresh)
	must(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Errorf("restored database has mode %v", info.Mode())
	}
	for _, d := range []string{filepath.Dir(fresh), filepath.Join(dir, "tmp")} {
		entries, err := os.ReadDir(d)
		must(t, err)
		if d == filepath.Dir(fresh) && len(entries) != 1 || d != filepath.Dir(fresh) && len(entries) != 0 {
			t.Errorf("temporary files left in %s: %v", d, entries)
		}
	}
	r := openStore(t, fresh)
	if got := value(t, r); got != "new" {
		t.Errorf("restored value %q, want that of the newest snapshot", got)
	}
}

func TestSnapshotAndRestore(t *testing.T) {
	snapshotAndRestore(t, blob.NewDir(t.TempDir()))
}

// faulty wraps a store; err, when set, is what every call returns.
type faulty struct {
	core.BlobStore
	err  atomic.Pointer[error]
	puts atomic.Int32
}

func (f *faulty) fail(err error) { f.err.Store(&err) }
func (f *faulty) heal()          { f.err.Store(nil) }
func (f *faulty) check() error {
	if e := f.err.Load(); e != nil {
		return *e
	}
	return nil
}
func (f *faulty) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	f.puts.Add(1)
	if err := f.check(); err != nil {
		return err
	}
	return f.BlobStore.Put(ctx, key, r, size)
}
func (f *faulty) List(ctx context.Context, prefix string) ([]core.BlobInfo, error) {
	if err := f.check(); err != nil {
		return nil, err
	}
	return f.BlobStore.List(ctx, prefix)
}

func TestRestoreNeverReplacesADatabase(t *testing.T) {
	b := &faulty{BlobStore: blob.NewDir(t.TempDir())}
	dir := t.TempDir()
	path := filepath.Join(dir, "bento.db")
	s := openStore(t, path)
	must(t, s.SetKV(t.Context(), "value", []byte("snapshot")))
	must(t, (&blob.Snapshotter{Store: s, Blobs: b, Dir: t.TempDir()}).Now(t.Context()))
	must(t, s.SetKV(t.Context(), "value", []byte("current")))
	must(t, s.Close())

	b.fail(errors.New("bucket is down")) // a running installation starts without its bucket
	if restored, _, err := blob.Restore(t.Context(), b, path, keep); restored || err != nil {
		t.Fatalf("restore over a database: %v, %v", restored, err)
	}
	b.heal()
	if restored, _, err := blob.Restore(t.Context(), b, path, keep); restored || err != nil {
		t.Fatalf("restore over a database: %v, %v", restored, err)
	}
	if got := value(t, openStore(t, path)); got != "current" {
		t.Errorf("value %q", got)
	}

	orphan := filepath.Join(t.TempDir(), "bento.db")
	must(t, os.WriteFile(orphan+"-wal", []byte("committed work"), 0o600))
	if restored, _, err := blob.Restore(t.Context(), b, orphan, keep); restored || err == nil {
		t.Errorf("restored a snapshot under the log of another database: %v, %v", restored, err)
	}
}

func TestConcurrentRestoresAgree(t *testing.T) {
	b := blob.NewDir(t.TempDir())
	s := openStore(t, filepath.Join(t.TempDir(), "bento.db"))
	must(t, (&blob.Snapshotter{Store: s, Blobs: b, Dir: t.TempDir()}).Now(t.Context()))
	path := filepath.Join(t.TempDir(), "bento.db")
	results := make(chan bool)
	for range 4 {
		go func() {
			// One of them may lose its temporary file to another; it must then fail, not damage the winner.
			restored, _, _ := blob.Restore(t.Context(), b, path, keep)
			results <- restored
		}()
	}
	won := 0
	for range 4 {
		if <-results {
			won++
		}
	}
	if won != 1 {
		t.Errorf("%d restores claim to have written the database, want 1", won)
	}
	openStore(t, path)
}

func TestRestoreRefusesADamagedSnapshot(t *testing.T) {
	dir := t.TempDir()
	b := blob.NewDir(dir)
	s := openStore(t, filepath.Join(t.TempDir(), "bento.db"))
	must(t, (&blob.Snapshotter{Store: s, Blobs: b, Dir: t.TempDir()}).Now(t.Context()))
	key := keys(t, b, "state/")[0]
	good := get(t, b, key)
	var notDB bytes.Buffer
	z := gzip.NewWriter(&notDB)
	z.Write([]byte("a text that is not a database"))
	z.Close()
	// One other byte of the database under the checksum of the right one. Changing the
	// packed bytes is not enough: within a run of zeros they can mean the same.
	r, err := gzip.NewReader(strings.NewReader(good))
	must(t, err)
	raw, err := io.ReadAll(r)
	must(t, err)
	raw[len(raw)/2] ^= 1
	var changed bytes.Buffer
	z = gzip.NewWriter(&changed)
	z.Write(raw)
	z.Close()
	for name, content := range map[string]string{
		"cut off":        good[:len(good)/2],
		"changed":        changed.String()[:changed.Len()-8] + good[len(good)-8:],
		"empty":          "",
		"not a database": notDB.String(),
	} {
		put(t, b, key, content)
		target := t.TempDir()
		if restored, _, err := blob.Restore(t.Context(), b, filepath.Join(target, "bento.db"), keep); restored || err == nil {
			t.Errorf("%s: %v, %v", name, restored, err)
		}
		if entries, _ := os.ReadDir(target); len(entries) != 0 {
			t.Errorf("%s: left %v", name, entries)
		}
	}
}

func TestSnapshotterRun(t *testing.T) {
	files, blobs := t.TempDir(), t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		s, err := store.Open(filepath.Join(files, "bento.db"))
		must(t, err)
		defer s.Close()
		leftover := filepath.Join(files, "tmp", "snapshot-123")
		must(t, os.MkdirAll(leftover, 0o700))

		b := &faulty{BlobStore: blob.NewDir(blobs)}
		snap := &blob.Snapshotter{Store: s, Blobs: b, Dir: filepath.Join(files, "tmp")}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error)
		go func() { done <- snap.Run(ctx) }()

		expect := func(when string, puts int32) {
			t.Helper()
			synctest.Wait()
			if got := b.puts.Load(); got != puts {
				t.Errorf("%s: %d uploads, want %d", when, got, puts)
			}
		}
		expect("at the first start", 1)
		if _, err := os.Stat(leftover); err == nil {
			t.Error("the leftover of a crash is still there")
		}
		time.Sleep(5 * time.Minute)
		expect("after five minutes", 2)
		good := snap.Last()

		b.fail(errors.New("bucket is down"))
		time.Sleep(5 * time.Minute)
		expect("at the outage", 3)
		time.Sleep(time.Minute)
		expect("a minute into the outage", 5)
		if !snap.Last().Equal(good) {
			t.Errorf("a failed snapshot counts as the last one: %v", snap.Last())
		}
		b.heal()
		time.Sleep(30 * time.Second)
		expect("after the outage", 6)
		if !snap.Last().After(good) {
			t.Error("the snapshot after the outage was not recorded")
		}

		time.Sleep(time.Minute)
		must(t, s.SetKV(ctx, "value", []byte("last words")))
		cancel()
		must(t, <-done)
		expect("at shutdown", 7)

		restored := filepath.Join(files, "restored.db")
		_, at, err := blob.Restore(t.Context(), b, restored, keep)
		must(t, err)
		if !at.Equal(snap.Last()) {
			t.Errorf("restored the snapshot of %v, want %v", at, snap.Last())
		}
		r, err := store.Open(restored)
		must(t, err)
		defer r.Close()
		if got := value(t, r); got != "last words" {
			t.Errorf("the shutdown snapshot holds %q", got)
		}

		// A quick restart knows when the last snapshot was and keeps the rhythm.
		ctx, cancel = context.WithCancel(t.Context())
		again := &blob.Snapshotter{Store: s, Blobs: b, Dir: snap.Dir}
		go func() { done <- again.Run(ctx) }()
		expect("right after a restart", 7)
		if !again.Last().Equal(snap.Last()) {
			t.Errorf("last snapshot after a restart: %v, want %v", again.Last(), snap.Last())
		}
		time.Sleep(5 * time.Minute)
		expect("five minutes after a restart", 8)
		b.fail(errors.New("bucket is down"))
		cancel()
		if err := <-done; err == nil {
			t.Error("a failed snapshot at shutdown went unreported")
		}
	})
}

// Retention depends on keys and time alone, so these stand in for the hundreds of
// synced writes that a real store and directory would need.
type stubStore struct{ core.Store }

func (stubStore) Backup(_ context.Context, path string) error {
	return os.WriteFile(path, []byte("copy"), 0o600)
}
func (stubStore) SetKV(context.Context, string, []byte) error { return nil }

type memory map[string][]byte

func (m memory) Put(_ context.Context, key string, r io.Reader, _ int64) (err error) {
	m[key], err = io.ReadAll(r)
	return err
}
func (m memory) Get(_ context.Context, key string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(m[key])), nil
}
func (m memory) List(_ context.Context, prefix string) (out []core.BlobInfo, err error) {
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if strings.HasPrefix(k, prefix) {
			out = append(out, core.BlobInfo{Key: k})
		}
	}
	return out, nil
}
func (m memory) Delete(_ context.Context, key string) error {
	delete(m, key)
	return nil
}

func TestRetention(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		b := memory{}
		snap := &blob.Snapshotter{Store: stubStore{}, Blobs: b, Dir: dir}
		put(t, b, "state/notes.txt", "written by a person")

		// Every six hours for 40 days, from midnight UTC on 1 January 2000.
		for range 40 * 4 {
			must(t, snap.Now(t.Context()))
			time.Sleep(6 * time.Hour)
		}
		now := time.Now().Add(-6 * time.Hour) // the time of the last snapshot: 9 February, 18:00

		var recent, daily []string
		for _, k := range keys(t, b, "state/2") {
			at, err := time.Parse("state/20060102T150405.000Z.db.gz", k)
			must(t, err)
			if now.Sub(at) <= 24*time.Hour {
				recent = append(recent, k)
			} else {
				daily = append(daily, at.Format("0102 15"))
			}
		}
		if len(recent) != 5 { // 18:00 the day before to 18:00
			t.Errorf("%d snapshots of the last 24 hours, want 5: %v", len(recent), recent)
		}
		// 8 February up to 12:00 is older than 24 hours; before it one per day, for 30 days.
		if len(daily) < 30 || len(daily) > 31 || daily[len(daily)-1] != "0208 12" || daily[len(daily)-2] != "0207 18" {
			t.Errorf("%d daily snapshots: %v", len(daily), daily)
		}
		for i, d := range daily[:len(daily)-1] {
			if !strings.HasSuffix(d, " 18") || i > 0 && d[:4] == daily[i-1][:4] {
				t.Errorf("kept %s, want the newest snapshot of each day: %v", d, daily)
			}
		}
		if !slices.Contains(keys(t, b, "state/"), "state/notes.txt") {
			t.Error("retention removed a file that is not a snapshot")
		}

		time.Sleep(100 * 24 * time.Hour) // switched off for a while
		must(t, snap.Now(t.Context()))
		if left := keys(t, b, "state/2"); len(left) != 1 {
			t.Errorf("left after a long pause: %v", left)
		}
	})
}

// A clock that ran ahead for a while must not make its snapshots the newest
// ones for ever.
func TestSnapshotsFromTheFutureEnd(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		b := memory{}
		snap := &blob.Snapshotter{Store: stubStore{}, Blobs: b, Dir: dir}
		now := time.Now().UTC()
		ahead := now.AddDate(1, 0, 0)
		for _, at := range []time.Time{ahead, now.Add(3 * time.Hour), now.Add(-time.Hour)} {
			put(t, b, keyAt(at), "x")
		}
		must(t, snap.Now(t.Context()))
		time.Sleep(2 * time.Hour)
		must(t, snap.Now(t.Context()))
		want := []string{keyAt(now.Add(-time.Hour)), keyAt(now), keyAt(now.Add(2 * time.Hour))}
		if got := keys(t, b, "state/"); !slices.Equal(got, want) {
			t.Errorf("snapshots %v, want %v", got, want)
		}
	})
}

func keyAt(at time.Time) string { return "state/" + at.Format("20060102T150405.000Z") + ".db.gz" }

// A server can start with a wrong date and correct it a moment later.
func TestAWrongClockAtTheStartKeepsTheHistory(t *testing.T) {
	for name, oldest := range map[string]int{"behind": 60, "ahead": -90} {
		t.Run(name, func(t *testing.T) {
			b := memory{}
			for day := range 20 {
				put(t, b, keyAt(time.Now().UTC().AddDate(0, 0, oldest+day)), "x")
			}
			must(t, (&blob.Snapshotter{Store: stubStore{}, Blobs: b, Dir: t.TempDir()}).Now(t.Context()))
			if got := keys(t, b, "state/"); len(got) != 21 {
				t.Errorf("%d snapshots, want the 20 old ones and the new one", len(got))
			}
		})
	}
}

// slow holds up the first Put until release is closed.
type slow struct {
	memory
	puts             atomic.Int32
	started, release chan struct{}
}

func (s *slow) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	if s.puts.Add(1) == 1 {
		close(s.started)
		<-s.release
	}
	return s.memory.Put(ctx, key, r, size)
}

func TestSnapshotsDoNotOverlap(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		b := &slow{memory: memory{}, started: make(chan struct{}), release: make(chan struct{})}
		snap := &blob.Snapshotter{Store: stubStore{}, Blobs: b, Dir: dir}
		first, second := make(chan error, 1), make(chan error, 1)
		go func() { first <- snap.Now(t.Context()) }()
		<-b.started

		impatient, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		if err := snap.Now(impatient); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("a snapshot behind a hanging one: %v, want the end of its own time", err)
		}

		go func() { second <- snap.Now(t.Context()) }()
		synctest.Wait()
		close(b.release)
		must(t, errors.Join(<-first, <-second))
		got := keys(t, b, "state/")
		if len(got) != 2 || got[1] != keyAt(snap.Last()) {
			t.Errorf("snapshots %v, the last one is of %v", got, snap.Last())
		}
	})
}

func TestRestoreIsPreparedBeforeItCounts(t *testing.T) {
	b := blob.NewDir(t.TempDir())
	s := openStore(t, filepath.Join(t.TempDir(), "bento.db"))
	must(t, s.SetKV(t.Context(), "value", []byte("old")))
	must(t, (&blob.Snapshotter{Store: s, Blobs: b, Dir: t.TempDir()}).Now(t.Context()))
	dir := t.TempDir()
	path := filepath.Join(dir, "bento.db")
	prepare := func(result error) func(string) error {
		return func(path string) error {
			s, err := store.Open(path)
			must(t, err)
			must(t, s.SetKV(t.Context(), "value", []byte("prepared")))
			return errors.Join(result, s.Close())
		}
	}
	if restored, _, err := blob.Restore(t.Context(), b, path, prepare(errors.New("no key"))); restored || err == nil {
		t.Errorf("restored %v, %v", restored, err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("a failed preparation left %v", entries)
	}
	if restored, _, err := blob.Restore(t.Context(), b, path, prepare(nil)); !restored || err != nil {
		t.Fatalf("restored %v, %v", restored, err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("left %v", entries)
	}
	if got := value(t, openStore(t, path)); got != "prepared" {
		t.Errorf("value %q", got)
	}
}

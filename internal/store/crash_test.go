package store_test

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/core"
	"bento/internal/store"
)

const crashEnv = "BENTO_STORE_CRASH_PATH"

func TestMain(m *testing.M) {
	if path := os.Getenv(crashEnv); path != "" {
		writeUntilKilled(path)
	}
	os.Exit(m.Run())
}

// writeUntilKilled prints the version of each update after it was acknowledged.
func writeUntilKilled(path string) {
	s, err := store.Open(path)
	if err != nil {
		panic(err)
	}
	for {
		e, err := s.UpdateEnvironment(context.Background(), "aaaaaa", func(e *core.Environment) (*core.Revision, []core.Event, error) {
			e.ResetWanted++
			return &core.Revision{}, []core.Event{{Type: "revision"}}, nil
		})
		if err != nil {
			panic(err)
		}
		fmt.Println(e.Version)
	}
}

func TestKilledProcessLosesNothingAcknowledged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bento.db")
	s := openAt(t, path)
	create(t, s, "aaaaaa", "checkout")
	must(t, s.Close())

	for round := range 3 {
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), crashEnv+"="+path)
		out, err := cmd.StdoutPipe()
		must(t, err)
		must(t, cmd.Start())
		var acknowledged int64
		lines := bufio.NewScanner(out)
		for i := 0; lines.Scan(); i++ {
			if _, err := fmt.Sscan(lines.Text(), &acknowledged); err != nil {
				t.Fatal(err)
			}
			if i == 20+7*round {
				must(t, cmd.Process.Kill())
			}
		}
		cmd.Wait()

		s := openAt(t, path)
		e, err := s.Environment(t.Context(), "aaaaaa")
		must(t, err)
		revs, err := s.Revisions(t.Context(), "aaaaaa", 0)
		must(t, err)
		evs, err := s.Events(t.Context(), "aaaaaa", 0, 0)
		must(t, err)
		if acknowledged == 0 || e.Version < acknowledged {
			t.Errorf("version %d after the crash, %d was acknowledged", e.Version, acknowledged)
		}
		if int64(e.Revision) != e.Version || len(revs) != e.Revision || len(evs) != e.Revision || e.ResetWanted != e.Revision-1 {
			t.Errorf("half a transaction: version %d, revision %d, %d revisions, %d events, counter %d",
				e.Version, e.Revision, len(revs), len(evs), e.ResetWanted)
		}
		must(t, s.Close())
	}
}

func TestOpenRefusesNewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bento.db")
	s := openAt(t, path)
	must(t, s.SetKV(t.Context(), "k", []byte("v")))
	must(t, s.Close())

	db, err := sql.Open("sqlite", path)
	must(t, err)
	_, err = db.Exec("PRAGMA user_version = 9999")
	must(t, err)
	must(t, db.Close())
	before, err := os.ReadFile(path)
	must(t, err)

	if _, err := store.Open(path); !errors.Is(err, store.ErrNewerSchema) {
		t.Fatalf("got %v, want ErrNewerSchema", err)
	}
	after, err := os.ReadFile(path)
	must(t, err)
	if string(after) != string(before) {
		t.Error("the refused database was changed")
	}
}

func TestBackupWhileWriting(t *testing.T) {
	s := open(t)
	create(t, s, "aaaaaa", "checkout")
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			if _, err := s.UpdateEnvironment(t.Context(), "aaaaaa", func(e *core.Environment) (*core.Revision, []core.Event, error) {
				return &core.Revision{}, []core.Event{{Type: "revision"}}, nil
			}); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	dir := t.TempDir()
	for i := range 5 {
		path := filepath.Join(dir, fmt.Sprintf("copy%d.db", i))
		must(t, s.Backup(t.Context(), path))
		info, err := os.Stat(path)
		must(t, err)
		if info.Mode().Perm() != 0o600 {
			t.Errorf("backup mode is %v", info.Mode())
		}
		c := openAt(t, path)
		e, err := c.Environment(t.Context(), "aaaaaa")
		must(t, err)
		evs, err := c.Events(t.Context(), "aaaaaa", 0, 0)
		must(t, err)
		if int64(e.Revision) != e.Version || len(evs) != e.Revision {
			t.Errorf("copy %d is inconsistent: version %d, revision %d, %d events", i, e.Version, e.Revision, len(evs))
		}
		must(t, c.Close())
	}
	stop()
	<-done
}

func TestBackupTarget(t *testing.T) {
	s := open(t)
	path := filepath.Join(t.TempDir(), "copy.db")
	must(t, os.WriteFile(path+".partial", []byte("left behind by a crash"), 0o600))
	must(t, s.Backup(t.Context(), path))
	if err := s.Backup(t.Context(), path); !errors.Is(err, os.ErrExist) {
		t.Errorf("backup over an existing file: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	other := filepath.Join(t.TempDir(), "other.db")
	if err := s.Backup(ctx, other); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled backup: %v", err)
	}
	if entries, err := os.ReadDir(filepath.Dir(other)); err != nil || len(entries) != 0 {
		t.Errorf("a cancelled backup left %v (%v)", entries, err)
	}
}

// The simulation runs the control plane with a real store inside a bubble.
// synctest.Test fails when a goroutine outlives the test function, and
// synctest.Wait returns only when all of them are durably blocked.
func TestStoreInsideSynctestBubble(t *testing.T) {
	dir := t.TempDir()
	for run := range 2 { // state shared between bubbles would panic in the second
		synctest.Test(t, func(t *testing.T) {
			path := filepath.Join(dir, fmt.Sprintf("%d.db", run))
			s, err := store.Open(path)
			must(t, err)
			create(t, s, "aaaaaa", "checkout")

			ctx, cancel := context.WithCancel(t.Context())
			received := 0
			go func() {
				for range s.Subscribe(ctx) {
					received++
				}
			}()
			synctest.Wait()

			const workers = 8
			for i := range workers {
				go func() {
					time.Sleep(time.Duration(i%3) * time.Hour)
					if err := update(s, "aaaaaa", func(e *core.Environment) { e.ResetWanted++ }); err != nil {
						t.Error(err)
					}
					if err := s.AppendEvent(ctx, core.Event{}); err != nil {
						t.Error(err)
					}
					if _, err := s.Environments(ctx, false); err != nil {
						t.Error(err)
					}
				}()
			}
			start := time.Now()
			time.Sleep(24 * time.Hour)
			synctest.Wait()
			if got := time.Since(start); got != 24*time.Hour {
				t.Errorf("the store moved the clock: %v passed", got)
			}
			if received != workers {
				t.Errorf("received %d events, want %d", received, workers)
			}
			must(t, s.Backup(ctx, path+".copy"))

			// A simulated crash and restart.
			must(t, s.Close())
			s, err = store.Open(path)
			must(t, err)
			e, err := s.Environment(ctx, "aaaaaa")
			must(t, err)
			if e.ResetWanted != workers {
				t.Errorf("%d updates after the restart, want %d", e.ResetWanted, workers)
			}
			cancel()
			must(t, s.Close())
		})
	}
}

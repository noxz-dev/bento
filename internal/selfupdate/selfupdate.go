// Package selfupdate lets a runner run a program that the control service sent.
//
// The runner has no right to replace the installed program, and does not need
// it: it keeps the new one in its data directory. The installed program starts
// first, finds the new one there and becomes it. When the new one does not reach
// the control service in a few starts, the installed one runs again. An installed
// program that somebody replaced by hand always wins.
package selfupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"bento/internal/build"
	"bento/internal/core"
	"bento/internal/protocol"
)

const (
	// installedEnv names the installed program for the one that took its place.
	installedEnv = "BENTO_INSTALLED"

	maxTries   = 3
	maxProgram = 1 << 30
	maxFetch   = 10 * time.Minute
	// A new program that runs without reaching the control service counts as one
	// that does not start.
	maxSilence = 5 * time.Minute
)

// Updater is the update side of one runner process.
type Updater struct {
	Dir       string // the runner's data directory
	installed string // path of the installed program
	connected atomic.Bool
	gaveUp    atomic.Bool
}

// state is Dir/update/state.json.
type state struct {
	Build   string `json:"build"` // SHA-256 of the new program, and its file name
	Version string `json:"version"`
	Base    string `json:"base"` // SHA-256 of the installed program it takes the place of
	Tries   int    `json:"tries"`
	Good    bool   `json:"good"`             // it reached the control service once
	Failed  string `json:"failed,omitempty"` // why it is not used any more
}

func New(dataDir string) (*Updater, error) {
	installed := os.Getenv(installedEnv)
	if installed == "" {
		var err error
		if installed, err = os.Executable(); err != nil {
			return nil, err
		}
	}
	return &Updater{Dir: dataDir, installed: installed}, nil
}

// Supported: a program can be replaced this way only where it can become another one.
func Supported() bool { return runtime.GOOS == "linux" }

func (u *Updater) path(name string) string { return filepath.Join(u.Dir, "update", name) }

func (u *Updater) load() (state, bool, error) {
	var s state
	raw, err := os.ReadFile(u.path("state.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return s, false, nil
	}
	if err == nil {
		err = json.Unmarshal(raw, &s)
	}
	return s, err == nil, err
}

func (u *Updater) save(s state) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp := u.path("state.new")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, u.path("state.json"))
}

// Become continues as the newest program that works. It returns when that is the
// running one already.
func (u *Updater) Become() error {
	if os.Getenv(installedEnv) != "" {
		return nil // this is the new one
	}
	s, ok, err := u.next()
	if err != nil || !ok {
		return err
	}
	program := u.path(s.Build)
	slog.Info("continuing as the updated bento", "version", s.Version)
	err = syscall.Exec(program, append([]string{program}, os.Args[1:]...), append(os.Environ(), installedEnv+"="+u.installed))
	return u.giveUp(s, "the downloaded program does not start: "+err.Error())
}

// next is the update to start, if any. It counts the start.
func (u *Updater) next() (state, bool, error) {
	s, ok, err := u.load()
	switch {
	case err != nil:
		slog.Warn("the record of the last update cannot be read, so the installed bento runs", "error", err)
		return s, false, nil
	case !ok || s.Failed != "":
		return s, false, nil
	case s.Base != build.ID():
		slog.Info("the installed bento was replaced, so it runs instead of the update", "update", s.Version)
		return s, false, os.RemoveAll(filepath.Join(u.Dir, "update"))
	case !s.Good && s.Tries >= maxTries:
		return s, false, u.giveUp(s, fmt.Sprintf("bento %s did not reach the control service in %d starts", s.Version, maxTries))
	}
	if sum, err := build.SumFile(u.path(s.Build)); err != nil || sum != s.Build {
		return s, false, u.giveUp(s, "the downloaded program is damaged")
	}
	if !s.Good {
		s.Tries++
		if err := u.save(s); err != nil {
			return s, false, err
		}
	}
	return s, true, nil
}

func (u *Updater) giveUp(s state, why string) error {
	s.Failed = why
	slog.Error("the update is taken back", "error", why)
	return u.save(s)
}

// Connected notes that this program reached the control service.
func (u *Updater) Connected() {
	u.connected.Store(true)
	s, ok, err := u.load()
	if err != nil || !ok || s.Good || s.Build != build.ID() {
		return
	}
	s.Good, s.Tries = true, 0
	if err := u.save(s); err != nil {
		slog.Warn("the update is not recorded as good", "error", err)
	}
}

// Watch calls stop when a new program does not reach the control service in time.
func (u *Updater) Watch(ctx context.Context, stop func()) {
	s, ok, err := u.load()
	if err != nil || !ok || s.Good || s.Build != build.ID() {
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(maxSilence):
	}
	if !u.connected.Load() {
		slog.Error("the updated bento does not reach the control service; starting again")
		u.gaveUp.Store(true)
		stop()
	}
}

func (u *Updater) GaveUp() bool { return u.gaveUp.Load() }

// Problem is why the last update is not in use.
func (u *Updater) Problem() string {
	s, _, _ := u.load()
	return s.Failed
}

// Fetch downloads the program that the control service runs and prepares the
// next start to use it.
func (u *Updater) Fetch(ctx context.Context, client *http.Client, control, token string, want protocol.Update) error {
	if !Supported() {
		return core.Errorf(core.ReasonInvalidRequest, "a runner on %s cannot update itself", runtime.GOOS)
	}
	base, err := build.SumFile(u.installed)
	if err != nil {
		return core.Wrap(core.ReasonInternal, err, "read the installed bento")
	}
	if err := os.MkdirAll(filepath.Join(u.Dir, "update"), 0o700); err != nil {
		return core.Wrap(core.ReasonInternal, err, "prepare the update")
	}
	if want.Build == base { // back to what is installed
		return u.forget()
	}
	ctx, cancel := context.WithTimeout(ctx, maxFetch)
	defer cancel()
	q := url.Values{"platform": {build.Platform}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(control, "/")+protocol.ProgramPath+"?"+q.Encode(), nil)
	if err != nil {
		return core.Wrap(core.ReasonInternal, err, "ask for the program")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := client.Do(req)
	if err != nil {
		return core.Wrap(core.ReasonInternal, err, "download the program")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return core.Errorf(core.ReasonInternal, "the control service answered the download with status %d", res.StatusCode)
	}
	f, err := os.CreateTemp(filepath.Join(u.Dir, "update"), "download-*")
	if err != nil {
		return core.Wrap(core.ReasonInternal, err, "store the program")
	}
	defer os.Remove(f.Name())
	sum, err := build.Sum(io.TeeReader(io.LimitReader(res.Body, maxProgram), f))
	if err = errors.Join(err, f.Chmod(0o700), f.Sync(), f.Close()); err != nil {
		return core.Wrap(core.ReasonInternal, err, "store the program")
	}
	if sum != want.Build {
		return core.Errorf(core.ReasonInternal, "the downloaded program is not the one that was announced")
	}
	if err := os.Rename(f.Name(), u.path(sum)); err != nil {
		return core.Wrap(core.ReasonInternal, err, "store the program")
	}
	if err := u.save(state{Build: sum, Version: want.Version, Base: base}); err != nil {
		return core.Wrap(core.ReasonInternal, err, "record the update")
	}
	u.tidy(sum)
	return nil
}

func (u *Updater) forget() error {
	if err := os.Remove(u.path("state.json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return core.Wrap(core.ReasonInternal, err, "return to the installed bento")
	}
	return nil
}

// tidy keeps the new program and the one that runs now.
func (u *Updater) tidy(keep string) {
	entries, _ := os.ReadDir(filepath.Join(u.Dir, "update"))
	for _, e := range entries {
		if n := e.Name(); len(n) == 64 && n != keep && n != build.ID() {
			_ = os.Remove(u.path(n))
		}
	}
}

// Restart begins again with the installed program, which then finds the update.
// It returns only when that fails.
func (u *Updater) Restart() error {
	var env []string
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, installedEnv+"=") {
			env = append(env, v)
		}
	}
	return syscall.Exec(u.installed, append([]string{u.installed}, os.Args[1:]...), env)
}

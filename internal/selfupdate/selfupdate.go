// Package selfupdate lets a runner run a program that the control service sent.
//
// The runner has no right to replace the installed program, and does not need
// it: it keeps the new one in its data directory. The installed program starts
// first, finds the new one there and becomes it. When the new one does not reach
// the control service in a few starts, the one before it runs again: the last
// update that worked, or else the installed program. An installed program that
// somebody replaced by hand always wins.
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

	"bento/internal/atomicfile"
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

type program struct {
	Build   string `json:"build"` // SHA-256 of the program, and its file name
	Version string `json:"version"`
}

// state is Dir/update/state.json.
type state struct {
	program          // to run; without a build, the installed one runs
	Previous program `json:"previous,omitzero"` // that worked, for the way back
	Base     string  `json:"base"`              // SHA-256 of the installed program it takes the place of
	Tries    int     `json:"tries"`
	Good     bool    `json:"good"`             // it reached the control service once
	Failed   string  `json:"failed,omitempty"` // why the last update is not in use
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
	return atomicfile.Write(u.path("state.json"), raw, 0o600)
}

// Become continues as the newest program that works. It returns when that is the
// running one already.
func (u *Updater) Become() error {
	if os.Getenv(installedEnv) != "" {
		return nil // this is the new one
	}
	for { // ends: whatever does not start is given up
		s, ok, err := u.next()
		if err != nil || !ok {
			return err
		}
		path := u.path(s.Build)
		slog.Info("continuing as the updated bento", "version", s.Version)
		err = syscall.Exec(path, append([]string{path}, os.Args[1:]...), append(os.Environ(), installedEnv+"="+u.installed))
		if err := u.giveUp(s, fmt.Sprintf("bento %s does not start: %s", s.Version, err)); err != nil {
			return err
		}
	}
}

// next is the update to start, if any. It counts the start.
func (u *Updater) next() (state, bool, error) {
	s, ok, err := u.load()
	switch {
	case err != nil:
		slog.Warn("the record of the last update cannot be read, so the installed bento runs", "error", err)
		return s, false, nil
	case !ok || s.Build == "":
		return s, false, nil
	case s.Base != build.ID():
		slog.Info("the installed bento was replaced, so it runs instead of the update", "update", s.Version)
		return s, false, os.RemoveAll(filepath.Join(u.Dir, "update"))
	case !s.Good && s.Tries >= maxTries:
		return u.back(s, fmt.Sprintf("bento %s did not reach the control service in %d starts", s.Version, maxTries))
	}
	if sum, err := build.SumFile(u.path(s.Build)); err != nil || sum != s.Build {
		return u.back(s, "the downloaded bento "+s.Version+" is damaged")
	}
	if !s.Good {
		s.Tries++
		if err := u.save(s); err != nil {
			return s, false, err
		}
	}
	return s, true, nil
}

func (u *Updater) back(s state, why string) (state, bool, error) {
	if err := u.giveUp(s, why); err != nil {
		return s, false, err
	}
	return u.next()
}

func (u *Updater) giveUp(s state, why string) error {
	s = state{program: s.Previous, Base: s.Base, Good: true, Failed: why}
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
	s, _, err := u.load()
	if err != nil {
		return "the record of the last update cannot be read: " + err.Error()
	}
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
	if err := u.save(state{program: program{sum, want.Version}, Previous: u.running(), Base: base}); err != nil {
		return core.Wrap(core.ReasonInternal, err, "record the update")
	}
	u.tidy(sum)
	return nil
}

// running is this program when it is a downloaded one.
func (u *Updater) running() program {
	s, _, _ := u.load()
	for _, p := range []program{s.program, s.Previous} {
		if p.Build == build.ID() {
			return p
		}
	}
	return program{}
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

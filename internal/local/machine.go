package local

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"bento/internal/api/wire"
	"bento/internal/cli"
	"bento/internal/client"
	"bento/internal/core"
)

// machine is the side of the commands: it prepares descriptions, and starts the
// background process when something has to be asked of it.
type machine struct {
	home home
	app  *cli.App
	// progress receives the output of docker build.
	progress io.Writer
	// patience bounds the wait for another command; 0 waits until it is done.
	patience time.Duration
	said     sync.Map // warnings
}

func newMachine(app *cli.App) *machine {
	return &machine{home: home(filepath.Join(app.ConfigDir, "local")), app: app, progress: app.Err}
}

const (
	startTime = 20 * time.Second
	startStep = 50 * time.Millisecond
)

func (m *machine) connect(ctx context.Context) (net.Conn, error) {
	addr, err := os.ReadFile(m.home.file(addrFile))
	if err != nil {
		return nil, err
	}
	return (&net.Dialer{}).DialContext(ctx, "unix", string(addr))
}

// dial connects to the background process. It starts one when there are
// environments that need it, and otherwise says that there are none.
func (m *machine) dial(ctx context.Context) (net.Conn, error) {
	if c, err := m.connect(ctx); err == nil {
		return c, nil
	}
	names, err := m.home.names()
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, core.Errorf(core.ReasonNotFound, "there is no local environment; bento local up in a checkout creates one")
	}
	if err := m.ensure(ctx, endpoint{}); err != nil {
		return nil, err
	}
	return m.connect(ctx)
}

func (m *machine) client() *client.Client { return client.NewDial(m.dial) }

// ask sends one request that is not part of the ordinary API.
func (m *machine) ask(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://bento"+path, body)
	if err != nil {
		return err
	}
	t := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return m.connect(ctx) }}
	defer t.CloseIdleConnections()
	res, err := (&http.Client{Transport: t}).Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		var e wire.ErrorBody
		if err := json.NewDecoder(res.Body).Decode(&e); err != nil || e.Error.Reason == "" {
			return fmt.Errorf("the background process answered with status %d", res.StatusCode)
		}
		return e.Error.Core()
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}

func (m *machine) status(ctx context.Context) (status, error) {
	ctx, cancel := context.WithTimeout(ctx, startTime)
	defer cancel()
	var s status
	return s, m.ask(ctx, http.MethodGet, "/local/status", nil, &s)
}

// ensure makes sure that a background process of this build runs, and works with
// the Docker at, unless that is empty. It has the Docker settings of the command
// that started it. The containers do not notice when it is replaced.
func (m *machine) ensure(ctx context.Context, at endpoint) error {
	release, err := m.home.lock(ctx, "start.lock", true)
	if err != nil {
		return err
	}
	defer release()
	if now, err := m.status(ctx); err == nil {
		var its endpoint
		if now.Build == buildID() && at != its {
			if err := m.ask(ctx, http.MethodGet, "/local/docker", nil, &its); err != nil {
				return err
			}
		}
		if now.Build == buildID() && its.same(at) {
			m.tellPort(now)
			return nil
		}
		if err := m.ask(ctx, http.MethodPost, "/local/stop", nil, nil); err != nil {
			return fmt.Errorf("replace the background process: %w", err)
		}
	}
	// One that ends or has just started holds the lock. Only the first case frees it.
	free, cancel := context.WithTimeout(ctx, startTime)
	defer cancel()
	if unlock, err := m.home.lock(free, lockFile, true); err == nil {
		unlock()
	} else if ctx.Err() != nil {
		return ctx.Err()
	}

	path, err := os.Executable()
	if err != nil {
		return err
	}
	if info, err := os.Stat(m.home.file(logFile)); err == nil && info.Size() > maxLog {
		_ = os.Rename(m.home.file(logFile), m.home.file(logFile+".1"))
	}
	log, err := os.OpenFile(m.home.file(logFile), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.Command(path, "local", "daemon", "--home", string(m.home))
	cmd.Dir, cmd.Stdout, cmd.Stderr = string(m.home), log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // it outlives this terminal
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start the background process: %w", err)
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	deadline := time.After(startTime)
	for {
		if now, err := m.status(ctx); err == nil {
			m.tellPort(now)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-ended:
			if err != nil {
				return core.Errorf(core.ReasonInternal, "the background process did not start: %s", m.home.lastWords())
			}
		case <-deadline:
			return core.Errorf(core.ReasonInternal, "the background process does not answer; see %s", m.home.file(logFile))
		case <-time.After(startStep):
		}
	}
}

func (m *machine) tellPort(now status) {
	if now.Usual != now.Port {
		m.warn("Another program uses port %d, so the addresses have port %d until the background process starts again. A sign-in service may know only the usual ones.", now.Usual, now.Port)
	}
}

// put hands a description to the background process.
func (m *machine) put(ctx context.Context, s Spec) (core.ChangeResult, error) {
	var res core.ChangeResult
	for try := 0; ; try++ {
		if err := m.ensure(ctx, s.Docker); err != nil {
			return res, err
		}
		err := m.ask(ctx, http.MethodPut, "/local/environments/"+url.PathEscape(s.Name), s, &res)
		// It may have ended in between, because its last environment was removed.
		if _, answered := errors.AsType[*core.Error](err); err == nil || answered || try == 2 || ctx.Err() != nil {
			return res, err
		}
	}
}

func list(names []string) string { return strings.Join(names, ", ") }

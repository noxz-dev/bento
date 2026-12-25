package local

import (
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"bento/internal/cli"
	"bento/internal/core"
	"bento/internal/mcp"
)

// MCP is the body of bento mcp --local.
func MCP(ctx context.Context, app *cli.App) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	m := newMachine(app)
	m.patience = lockWait
	s := &starter{m: m, life: ctx, running: map[string]*attempt{}}
	err := mcp.ServeLocal(ctx, m.operations(), s.start, m.explain, cli.Version, mcp.Standard(app.In, app.Out))
	cancel()
	s.wg.Wait()
	return err
}

// buildWait leaves the rest of a call's time for the environment to start.
const buildWait = 50 * time.Second

// lockWait is for a command in a terminal that works on the same environment.
const lockWait = 45 * time.Second

// errorKept is how long the error of a build waits for the call that asks for it.
// Later the files are probably others.
const errorKept = 5 * time.Minute

// starter lets a build go on when the call that asked for it has to end. The
// same call finds it again.
type starter struct {
	m    *machine
	life context.Context
	wg   sync.WaitGroup

	mu      sync.Mutex
	running map[string]*attempt
}

type attempt struct {
	done  chan struct{}
	ended time.Time
	out   Outcome
	err   error
}

func (s *starter) start(ctx context.Context, in mcp.LocalStart) (core.ChangeResult, []string, bool, error) {
	req := Request{Dir: in.Directory, Name: in.Name, Components: in.Components, With: in.With, From: in.From, Refresh: in.Refresh}
	if req.Dir == "" {
		req.Dir = s.m.app.Dir
	}
	if !filepath.IsAbs(req.Dir) {
		req.Dir = filepath.Join(s.m.app.Dir, req.Dir)
	}
	key := strings.Join(slices.Concat([]string{req.Dir, req.Name, req.From, strconv.FormatBool(req.Refresh)}, req.Components, []string{"--with"}, req.With), "\n")
	s.mu.Lock()
	a, ok := s.running[key]
	if !ok || !a.ended.IsZero() && time.Since(a.ended) > errorKept {
		a = &attempt{done: make(chan struct{})}
		s.running[key] = a
		s.wg.Go(func() {
			a.out, a.err = s.m.up(s.life, req)
			s.mu.Lock()
			a.ended = time.Now()
			if a.err == nil {
				delete(s.running, key) // the next call builds the files as they are then
			}
			s.mu.Unlock()
			close(a.done)
		})
	}
	s.mu.Unlock()
	select {
	case <-a.done:
		if a.err == nil {
			s.wg.Go(func() { s.tidy(a.out.Spec.Name) })
		}
		s.mu.Lock()
		if s.running[key] == a {
			delete(s.running, key)
		}
		s.mu.Unlock()
		return a.out.Result, a.out.Warnings, false, a.err
	case <-time.After(buildWait):
		return core.ChangeResult{}, nil, true, nil
	case <-ctx.Done():
		return core.ChangeResult{}, nil, false, ctx.Err()
	}
}

// tidy removes the images of earlier builds when the new containers run.
func (s *starter) tidy(name string) {
	res, err := s.m.client().Wait(s.life, core.Identity{}, name, core.WaitRequest{Timeout: core.Duration(4 * time.Minute)})
	if err == nil && res.Done && res.Status.State == core.StateReady {
		_ = s.m.tidy(s.life, name) // what stays goes with the next start, or with the environment
	}
}

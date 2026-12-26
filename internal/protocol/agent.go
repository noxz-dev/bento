package protocol

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"bento/internal/core"
)

const (
	heartbeatEvery = 10 * time.Second
	stateEvery     = 30 * time.Second
	stateAtMost    = time.Second
	backoffMin     = time.Second
	backoffMax     = 30 * time.Second
	reportTimeout  = 20 * time.Second
)

// Agent is the runner end: it keeps its connections up, reports to control
// and answers its calls with Runner. A simulated runner uses it as well.
type Agent struct {
	Session string // unique per process
	Dial    func(ctx context.Context, kind string) (net.Conn, error)
	Runner  core.Runner
	Info    func(ctx context.Context) core.HostInfo
	// State is the current report. An error means it is not known yet and skips the report.
	State func(ctx context.Context) (core.StateReport, error)
	// Changed signals that State has something new.
	Changed <-chan struct{}
	// Update prepares the runner's restart as another program. nil: it cannot.
	Update func(ctx context.Context, u Update) error
	// OnLink is called when a connection is up (err nil) and when it, or an attempt, failed.
	OnLink func(kind string, err error)

	// Tunnel keeps a third connection for DialShared: this host does not run the
	// shared servers.
	Tunnel bool

	mu     sync.Mutex
	data   *Session
	tunnel *Session
}

// Run connects and reconnects until ctx ends.
func (a *Agent) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	wg.Go(func() { a.keep(ctx, KindControl, a.control) })
	wg.Go(func() { a.keep(ctx, KindData, a.dataLink) })
	if a.Tunnel {
		wg.Go(func() { a.keep(ctx, KindTunnel, a.tunnelLink) })
	}
	wg.Wait()
	return ctx.Err()
}

// ErrNoData is returned by SendLogs while there is no data connection.
var ErrNoData = errors.New("no data connection to control")

// SendLogs archives lines at the control process. from is the number of lines
// of this instance sent before.
func (a *Agent) SendLogs(ctx context.Context, inst core.LogInstance, from int64, lines []core.LogLine) error {
	a.mu.Lock()
	s := a.data
	a.mu.Unlock()
	if s == nil {
		return ErrNoData
	}
	return s.Call(ctx, MethodLogChunk, LogChunk{From: from, Instance: inst, Lines: lines}, nil)
}

// DialShared connects to a shared server through the control service. It waits
// for the connection to control as long as ctx allows.
func (a *Agent) DialShared(ctx context.Context, d DialShared) (net.Conn, error) {
	for {
		a.mu.Lock()
		s := a.tunnel
		a.mu.Unlock()
		if s != nil {
			return s.Open(ctx, MethodDialShared, d)
		}
		select {
		case <-ctx.Done():
			return nil, errors.New("this host is not connected to Bento")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (a *Agent) tunnelLink(ctx context.Context, s *Session) error {
	a.mu.Lock()
	a.tunnel = s
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.tunnel = nil
		a.mu.Unlock()
	}()
	return s.Serve(ctx, nil)
}

func (a *Agent) keep(ctx context.Context, kind string, run func(context.Context, *Session) error) {
	wait := backoffMin
	for ctx.Err() == nil {
		started := time.Now()
		err := a.once(ctx, kind, run)
		if ctx.Err() != nil {
			return
		}
		a.OnLink(kind, err)
		if time.Since(started) > backoffMax {
			wait = backoffMin
		}
		slog.Warn("connection to control ended", "kind", kind, "error", err, "retry_in", wait)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
		}
		wait = min(wait*2, backoffMax)
	}
}

func (a *Agent) once(ctx context.Context, kind string, run func(context.Context, *Session) error) error {
	dialCtx, dialCancel := context.WithTimeout(ctx, reportTimeout)
	conn, err := a.Dial(dialCtx, kind)
	dialCancel()
	if err != nil {
		return err
	}
	s := Server(conn)
	defer s.Close()
	stop := context.AfterFunc(ctx, s.Close)
	defer stop()
	if err := a.call(ctx, s, MethodHello, Hello{a.Info(ctx), a.Session}, nil); err != nil {
		return err
	}
	a.OnLink(kind, nil)
	return run(ctx, s)
}

func (a *Agent) call(ctx context.Context, s *Session, method string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, reportTimeout)
	defer cancel()
	return s.Call(ctx, method, in, out)
}

func (a *Agent) control(ctx context.Context, s *Session) error {
	ctx, cancel := context.WithCancelCause(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel(nil)
	wg.Go(func() { cancel(a.heartbeats(ctx, s)) })
	wg.Go(func() { cancel(a.states(ctx, s)) })
	err := s.Serve(ctx, map[string]Handler{
		MethodApply:  Unary(a.Runner.Apply),
		MethodRunJob: Unary(a.Runner.RunJob),
		MethodCancelJob: Unary(func(ctx context.Context, run Run) (struct{}, error) {
			return struct{}{}, a.Runner.CancelJob(ctx, run.Project, run.Run)
		}),
		MethodStop: Unary(func(ctx context.Context, p ProjectName) (struct{}, error) {
			return struct{}{}, a.Runner.Stop(ctx, p.Project)
		}),
		MethodRemove: Unary(func(ctx context.Context, p ProjectName) (struct{}, error) {
			return struct{}{}, a.Runner.Remove(ctx, p.Project)
		}),
		MethodProjects: Unary(func(ctx context.Context, _ struct{}) ([]core.ProjectState, error) {
			return a.Runner.Projects(ctx)
		}),
		MethodFetch: Unary(func(ctx context.Context, req core.FetchRequest) (struct{}, error) {
			return struct{}{}, a.Runner.Fetch(ctx, req)
		}),
		MethodPrepare: Unary(func(ctx context.Context, p core.Project) (struct{}, error) {
			return struct{}{}, a.Runner.Prepare(ctx, p)
		}),
		MethodRemoveVolume: Unary(func(ctx context.Context, v Volume) (struct{}, error) {
			return struct{}{}, a.Runner.RemoveVolume(ctx, v.Project, v.Volume)
		}),
		MethodUpdate: Unary(func(ctx context.Context, u Update) (struct{}, error) {
			if a.Update == nil {
				return struct{}{}, core.Errorf(core.ReasonInvalidRequest, "this runner cannot update itself")
			}
			return struct{}{}, a.Update(ctx, u)
		}),
	})
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	return err
}

func (a *Agent) dataLink(ctx context.Context, s *Session) error {
	a.mu.Lock()
	a.data = s
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.data = nil
		a.mu.Unlock()
	}()
	return s.Serve(ctx, map[string]Handler{
		MethodLogs: Unary(a.Runner.Logs),
		MethodOpenStream: Pipe(func(ctx context.Context, o OpenStream) (net.Conn, error) {
			return a.Runner.OpenStream(ctx, o.Env, o.Service, o.Port)
		}),
		MethodReadVolume: Download(func(ctx context.Context, v Volume, w io.Writer) error {
			return a.Runner.ReadVolume(ctx, v.Project, v.Volume, w)
		}),
		MethodWriteVolume: Upload(func(ctx context.Context, v Volume, r io.Reader) error {
			return a.Runner.WriteVolume(ctx, v.Project, v.Volume, r)
		}),
	})
}

func (a *Agent) heartbeats(ctx context.Context, s *Session) error {
	t := time.NewTicker(heartbeatEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			if err := a.call(ctx, s, MethodHeartbeat, a.Info(ctx), nil); err != nil {
				return err
			}
		}
	}
}

func (a *Agent) states(ctx context.Context, s *Session) error {
	for {
		if report, err := a.State(ctx); err != nil {
			slog.Warn("state is not known", "error", err)
		} else if err := a.call(ctx, s, MethodState, report, nil); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(stateAtMost):
		}
		select {
		case <-ctx.Done():
			return nil
		case <-a.Changed:
		case <-time.After(stateEvery - stateAtMost):
		}
	}
}

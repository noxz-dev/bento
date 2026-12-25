// Package pool is the control side of the runner connections.
package pool

import (
	"context"
	"crypto/rand"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"

	"bento/internal/core"
	"bento/internal/protocol"
)

// dataWait is how long a call waits for the data connection of a host whose
// control connection is already up.
const dataWait = 10 * time.Second

// Pool holds the connected runners. It implements core.RunnerPool.
type Pool struct {
	// Rand makes host tokens; replace it before use in a simulation.
	Rand io.Reader
	// Settings is what a host gets when it joins; nil for nothing.
	Settings func() (protocol.HostSettings, error)

	// Program opens the program a runner on a platform can continue as, for an
	// update; nil or ok false when there is none.
	Program func(platform string) (f *os.File, ok bool, err error)

	// DialShared connects to a shared server for an environment of a host, or
	// refuses; nil refuses everything.
	DialShared func(ctx context.Context, host core.HostID, d protocol.DialShared) (net.Conn, error)

	store   core.Store
	events  core.RunnerEvents
	version string
	tokens  func(ctx context.Context, token string) (core.Identity, error)
	joinMu  sync.Mutex

	mu    sync.Mutex
	hosts map[core.HostID]*host
}

var _ core.RunnerPool = (*Pool)(nil)

func New(st core.Store, ev core.RunnerEvents, version string, tokens func(ctx context.Context, token string) (core.Identity, error)) *Pool {
	return &Pool{Rand: rand.Reader, store: st, events: ev, version: version, tokens: tokens, hosts: map[core.HostID]*host{}}
}

type link struct {
	*protocol.Session
	process string // Hello.Session of the runner process
	// platform is the role that the host's token gives it.
	platform *bool // nil inside the control process, which needs no token
}

type host struct {
	id core.HostID
	// eventMu is held over a change of the connection and the callback that
	// reports it, so callbacks arrive in the order of the changes. The callbacks
	// may use the pool, which needs only mu.
	eventMu sync.Mutex

	mu       sync.Mutex
	control  *link
	data     *link
	tunnel   *link
	changed  chan struct{} // closed and replaced when control or data changes
	projects map[core.EnvID]core.ProjectState

	logMu    sync.Mutex
	received map[string]int64 // lines archived, by open instance
}

func (p *Pool) host(id core.HostID) *host {
	p.mu.Lock()
	defer p.mu.Unlock()
	h := p.hosts[id]
	if h == nil {
		h = &host{id: id, changed: make(chan struct{}), received: map[string]int64{}}
		p.hosts[id] = h
	}
	return h
}

// Runner returns the host's runner when it is connected. The value stays
// usable over reconnects.
func (p *Pool) Runner(id core.HostID) (core.Runner, bool) {
	h := p.host(id)
	h.mu.Lock()
	defer h.mu.Unlock()
	return remote{h}, h.control != nil
}

func (p *Pool) Observed(id core.HostID, env core.EnvID) (core.ProjectState, bool) {
	h := p.host(id)
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.projects[env]
	return s, ok
}

// Update tells a runner to continue as the program of this process. It returns
// when the runner has downloaded it and is about to restart.
func (p *Pool) Update(ctx context.Context, id core.HostID, u protocol.Update) error {
	l, err := (remote{p.host(id)}).control()
	if err != nil {
		return err
	}
	return l.Call(ctx, protocol.MethodUpdate, u, nil)
}

// Disconnect drops a host's connections, for a host whose token was removed.
func (p *Pool) Disconnect(id core.HostID) {
	h := p.host(id)
	h.mu.Lock()
	links := []*link{h.control, h.data, h.tunnel}
	h.mu.Unlock()
	for _, l := range links {
		if l != nil {
			l.Close()
		}
	}
}

// Serve runs a connection that was made inside this process until it or ctx
// ends. The caller vouches for the host and its role; Handler takes both from
// the host's token.
func (p *Pool) Serve(ctx context.Context, id core.HostID, kind string, conn net.Conn) error {
	return p.serve(ctx, id, nil, kind, conn)
}

func (p *Pool) serve(ctx context.Context, id core.HostID, platform *bool, kind string, conn net.Conn) error {
	h := p.host(id)
	s := &link{Session: protocol.Client(conn), platform: platform}
	var handlers map[string]protocol.Handler
	switch kind {
	case protocol.KindControl:
		handlers = p.controlHandlers(h, s)
		defer p.controlEnded(h, s)
	case protocol.KindData:
		handlers = p.dataHandlers(h, s)
		defer h.ended(&h.data, s)
	case protocol.KindTunnel:
		handlers = p.tunnelHandlers(h, s)
		defer h.ended(&h.tunnel, s)
	default:
		s.Close()
		return core.Errorf(core.ReasonInvalidRequest, "unknown connection kind %q", kind)
	}
	return s.Serve(ctx, handlers)
}

func (p *Pool) accept(h *host, s *link, hello protocol.Hello) error {
	if err := s.vouches(h, hello.Info); err != nil {
		return err
	}
	return protocol.CheckVersion(p.version, hello.Info.Version)
}

// owns refuses a report in the name of another host than the token's.
func (h *host) owns(id core.HostID) error {
	if id != h.id {
		return core.Errorf(core.ReasonForbidden, "the token belongs to host %q, not to %q", h.id, id)
	}
	return nil
}

// vouches refuses a runner that claims to be another host, or to have another
// role, than its token says. The platform host is given the admin passwords of
// the shared servers, so its own word is not enough.
func (s *link) vouches(h *host, info core.HostInfo) error {
	if err := h.owns(info.ID); err != nil {
		return err
	}
	if s.platform == nil || *s.platform == info.Platform {
		return nil
	}
	if info.Platform {
		return core.Errorf(core.ReasonForbidden, "the token of host %q does not make it the platform host; join again with a token that an admin created with --platform", h.id)
	}
	return core.Errorf(core.ReasonForbidden, "the token of host %q is for the platform host; join again with --platform or with another token", h.id)
}

func (p *Pool) controlHandlers(h *host, s *link) map[string]protocol.Handler {
	return map[string]protocol.Handler{
		protocol.MethodHello: protocol.Unary(func(_ context.Context, hello protocol.Hello) (protocol.Welcome, error) {
			if err := p.accept(h, s, hello); err != nil {
				return protocol.Welcome{}, err
			}
			h.eventMu.Lock()
			defer h.eventMu.Unlock()
			old := h.install(&h.control, s, hello.Session)
			// Closing waits for the old connection's reader, never for its handlers.
			if old != nil {
				slog.Info("runner connection replaced", "host", h.id)
				old.Close()
			}
			p.events.HostConnected(hello.Info)
			return protocol.Welcome{Version: p.version}, nil
		}),
		protocol.MethodHeartbeat: protocol.Unary(func(_ context.Context, info core.HostInfo) (struct{}, error) {
			if err := s.vouches(h, info); err != nil {
				return struct{}{}, err
			}
			return struct{}{}, h.current(s, info.ID, func() { p.events.HostHeartbeat(info) })
		}),
		protocol.MethodState: protocol.Unary(func(_ context.Context, r core.StateReport) (struct{}, error) {
			return struct{}{}, h.current(s, r.Host, func() {
				projects := make(map[core.EnvID]core.ProjectState, len(r.Projects))
				for _, ps := range r.Projects {
					projects[ps.Env] = ps
				}
				h.mu.Lock()
				h.projects = projects
				h.mu.Unlock()
				p.events.StateReported(r)
			})
		}),
	}
}

// current runs f when s is still the host's control connection. A report over
// a replaced one is older than what the new connection said.
func (h *host) current(s *link, reported core.HostID, f func()) error {
	if err := h.owns(reported); err != nil {
		return err
	}
	h.eventMu.Lock()
	defer h.eventMu.Unlock()
	h.mu.Lock()
	ok := h.control == s
	h.mu.Unlock()
	if !ok {
		return core.Errorf(core.ReasonConflict, "this connection has been replaced or did not say hello")
	}
	f()
	return nil
}

// hello accepts a connection that needs no report to the reconciler.
func (p *Pool) hello(h *host, slot **link, s *link) protocol.Handler {
	return protocol.Unary(func(_ context.Context, hello protocol.Hello) (protocol.Welcome, error) {
		if err := p.accept(h, s, hello); err != nil {
			return protocol.Welcome{}, err
		}
		if old := h.install(slot, s, hello.Session); old != nil {
			old.Close()
		}
		return protocol.Welcome{Version: p.version}, nil
	})
}

func (p *Pool) tunnelHandlers(h *host, s *link) map[string]protocol.Handler {
	return map[string]protocol.Handler{
		protocol.MethodHello: p.hello(h, &h.tunnel, s),
		protocol.MethodDialShared: protocol.Pipe(func(ctx context.Context, d protocol.DialShared) (net.Conn, error) {
			h.mu.Lock()
			ok := h.tunnel == s
			h.mu.Unlock()
			if !ok || p.DialShared == nil {
				return nil, core.Errorf(core.ReasonForbidden, "this connection may not reach the shared servers")
			}
			return p.DialShared(ctx, h.id, d)
		}),
	}
}

func (p *Pool) dataHandlers(h *host, s *link) map[string]protocol.Handler {
	return map[string]protocol.Handler{
		protocol.MethodHello: p.hello(h, &h.data, s),
		protocol.MethodLogChunk: protocol.Unary(func(ctx context.Context, c protocol.LogChunk) (struct{}, error) {
			if err := h.owns(c.Instance.Host); err != nil {
				return struct{}{}, err
			}
			return struct{}{}, h.archive(c, func(lines []core.LogLine) error {
				return p.events.LogChunk(ctx, h.id, c.Instance, lines)
			})
		}),
	}
}

// archive stores the part of a chunk that is new. A runner repeats a chunk
// when the connection broke before it learned that the chunk was stored.
func (h *host) archive(c protocol.LogChunk, store func([]core.LogLine) error) error {
	h.logMu.Lock()
	defer h.logMu.Unlock()
	lines := c.Lines
	if have, known := h.received[c.Instance.ID]; known && have > c.From {
		lines = lines[min(have-c.From, int64(len(lines))):]
	}
	if len(lines) == 0 && len(c.Lines) > 0 {
		return nil
	}
	if err := store(lines); err != nil {
		return err
	}
	if len(c.Lines) == 0 && c.Instance.EndedAt != nil {
		delete(h.received, c.Instance.ID) // the last word on this instance
	} else {
		h.received[c.Instance.ID] = c.From + int64(len(c.Lines))
	}
	return nil
}

// install makes s the current link in slot and returns the one it replaced.
func (h *host) install(slot **link, s *link, process string) (old *link) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if *slot == s {
		return nil
	}
	s.process = process
	old, *slot = *slot, s
	h.signal()
	return old
}

func (h *host) signal() {
	close(h.changed)
	h.changed = make(chan struct{})
}

func (h *host) ended(slot **link, s *link) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if *slot == s {
		*slot = nil
		h.signal()
	}
}

func (p *Pool) controlEnded(h *host, s *link) {
	h.eventMu.Lock()
	defer h.eventMu.Unlock()
	h.mu.Lock()
	gone := h.control == s
	if gone {
		h.control = nil
		h.signal()
	}
	h.mu.Unlock()
	if gone {
		p.events.HostDisconnected(h.id)
	}
}

// remote is core.Runner over the current connections of a host.
type remote struct{ h *host }

func call[Out any](ctx context.Context, l *link, method string, in any) (Out, error) {
	var out Out
	err := l.Call(ctx, method, in, &out)
	return out, err
}

func (r remote) unavailable() error {
	return core.Errorf(core.ReasonRunnerUnavailable, "host %s is not connected", r.h.id)
}

func (r remote) control() (*link, error) {
	r.h.mu.Lock()
	defer r.h.mu.Unlock()
	if r.h.control == nil {
		return nil, r.unavailable()
	}
	return r.h.control, nil
}

func (r remote) data(ctx context.Context) (*link, error) {
	timeout := time.NewTimer(dataWait)
	defer timeout.Stop()
	for {
		r.h.mu.Lock()
		c, d, changed := r.h.control, r.h.data, r.h.changed
		r.h.mu.Unlock()
		if c == nil {
			return nil, r.unavailable()
		}
		if d != nil && d.process == c.process {
			return d, nil
		}
		select {
		case <-changed:
		case <-timeout.C:
			return nil, r.unavailable()
		case <-ctx.Done():
			return nil, core.Wrap(core.ReasonRunnerUnavailable, ctx.Err(), "waiting for host %s", r.h.id)
		}
	}
}

func (r remote) Apply(ctx context.Context, req core.ApplyRequest) (core.ApplyResult, error) {
	l, err := r.control()
	if err != nil {
		return core.ApplyResult{}, err
	}
	return call[core.ApplyResult](ctx, l, protocol.MethodApply, req)
}

func (r remote) RunJob(ctx context.Context, req core.JobRequest) (core.JobResult, error) {
	l, err := r.control()
	if err != nil {
		return core.JobResult{}, err
	}
	return call[core.JobResult](ctx, l, protocol.MethodRunJob, req)
}

func (r remote) Stop(ctx context.Context, project string) error {
	l, err := r.control()
	if err != nil {
		return err
	}
	return l.Call(ctx, protocol.MethodStop, protocol.ProjectName{Project: project}, nil)
}

func (r remote) Remove(ctx context.Context, project string) error {
	l, err := r.control()
	if err != nil {
		return err
	}
	return l.Call(ctx, protocol.MethodRemove, protocol.ProjectName{Project: project}, nil)
}

func (r remote) Projects(ctx context.Context) ([]core.ProjectState, error) {
	l, err := r.control()
	if err != nil {
		return nil, err
	}
	return call[[]core.ProjectState](ctx, l, protocol.MethodProjects, struct{}{})
}

func (r remote) Logs(ctx context.Context, q core.LogQuery) (core.LogPage, error) {
	l, err := r.data(ctx)
	if err != nil {
		return core.LogPage{}, err
	}
	return call[core.LogPage](ctx, l, protocol.MethodLogs, q)
}

func (r remote) OpenStream(ctx context.Context, env core.EnvID, service string, port int) (net.Conn, error) {
	l, err := r.data(ctx)
	if err != nil {
		return nil, err
	}
	return l.Open(ctx, protocol.MethodOpenStream, protocol.OpenStream{Env: env, Service: service, Port: port})
}

func (r remote) Prepare(ctx context.Context, p core.Project) error {
	l, err := r.control()
	if err != nil {
		return err
	}
	return l.Call(ctx, protocol.MethodPrepare, p, nil)
}

func (r remote) RemoveVolume(ctx context.Context, project, volume string) error {
	l, err := r.control()
	if err != nil {
		return err
	}
	return l.Call(ctx, protocol.MethodRemoveVolume, protocol.Volume{Project: project, Volume: volume}, nil)
}

func (r remote) ReadVolume(ctx context.Context, project, volume string, w io.Writer) error {
	l, err := r.data(ctx)
	if err != nil {
		return err
	}
	return l.Download(ctx, protocol.MethodReadVolume, protocol.Volume{Project: project, Volume: volume}, w)
}

func (r remote) WriteVolume(ctx context.Context, project, volume string, archive io.Reader) error {
	l, err := r.data(ctx)
	if err != nil {
		return err
	}
	return l.Upload(ctx, protocol.MethodWriteVolume, protocol.Volume{Project: project, Volume: volume}, archive)
}

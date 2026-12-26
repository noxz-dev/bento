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
	// Settings is what a host gets when it joins.
	Settings func() (protocol.HostSettings, error)

	// Program opens the program a runner on a platform can continue as, for an
	// update; ok is false when there is none.
	Program func(platform string) (f *os.File, ok bool, err error)

	// DialShared connects to a shared server for an environment of a host, or
	// refuses; nil refuses everything.
	DialShared func(ctx context.Context, host core.HostID, d protocol.DialShared) (net.Conn, error)

	store   core.Store
	events  core.RunnerEvents
	version string
	tokens  func(ctx context.Context, token string) (core.Identity, error)
	joinMu  sync.Mutex // held while the tokens of hosts change, and while a connection is accepted for one

	mu    sync.Mutex
	hosts map[core.HostID]*host
}

var _ core.RunnerPool = (*Pool)(nil)

func New(st core.Store, ev core.RunnerEvents, version string, tokens func(ctx context.Context, token string) (core.Identity, error)) *Pool {
	return &Pool{Rand: rand.Reader, store: st, events: ev, version: version, tokens: tokens, hosts: map[core.HostID]*host{}}
}

type link struct {
	*protocol.Session
	process string      // Hello.Session of the runner process
	token   *core.Token // that opened it; nil inside the control process, which needs none
}

type host struct {
	id core.HostID
	// events is a lock, see core.Hold. It is held over a change of the connection
	// and the callback that reports it, so callbacks arrive in the order of the
	// changes. The callbacks may use the pool, which needs only mu.
	events chan struct{}

	mu       sync.Mutex
	control  *link
	data     *link
	tunnel   *link
	changed  chan struct{} // closed and replaced when a link changes
	projects map[core.EnvID]core.ProjectState

	logMu    sync.Mutex
	received map[string]int64 // lines archived, by open instance
}

func (p *Pool) host(id core.HostID) *host {
	p.mu.Lock()
	defer p.mu.Unlock()
	h := p.hosts[id]
	if h == nil {
		h = &host{id: id, events: make(chan struct{}, 1), changed: make(chan struct{}), received: map[string]int64{}}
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
	return remote{p.host(id)}.call(ctx, protocol.MethodUpdate, u, nil)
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

func (p *Pool) serve(ctx context.Context, id core.HostID, token *core.Token, kind string, conn net.Conn) error {
	h := p.host(id)
	s := &link{Session: protocol.Client(conn), token: token}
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
	if s.token == nil || s.token.Platform == info.Platform {
		return nil
	}
	if info.Platform {
		return core.Errorf(core.ReasonForbidden, "the token of host %q does not make it the platform host; join again with a token that an admin created with --platform", h.id)
	}
	return core.Errorf(core.ReasonForbidden, "the token of host %q is for the platform host; join again with --platform or with another token", h.id)
}

func (p *Pool) controlHandlers(h *host, s *link) map[string]protocol.Handler {
	return map[string]protocol.Handler{
		protocol.MethodHello: protocol.Unary(func(ctx context.Context, hello protocol.Hello) (struct{}, error) {
			if err := p.accept(h, s, hello); err != nil {
				return struct{}{}, err
			}
			release, err := core.Hold(ctx, h.events)
			if err != nil {
				return struct{}{}, err
			}
			defer release()
			old, err := p.install(ctx, h, &h.control, s, hello.Session)
			if err != nil {
				return struct{}{}, err
			}
			// Closing waits for the old connection's reader, never for its handlers.
			if old != nil {
				slog.Info("runner connection replaced", "host", h.id)
				old.Close()
			}
			p.events.HostConnected(hello.Info)
			return struct{}{}, nil
		}),
		protocol.MethodHeartbeat: protocol.Unary(func(ctx context.Context, info core.HostInfo) (struct{}, error) {
			if err := s.vouches(h, info); err != nil {
				return struct{}{}, err
			}
			return struct{}{}, h.current(ctx, s, info.ID, func() { p.events.HostHeartbeat(info) })
		}),
		protocol.MethodState: protocol.Unary(func(ctx context.Context, r core.StateReport) (struct{}, error) {
			return struct{}{}, h.current(ctx, s, r.Host, func() {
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
func (h *host) current(ctx context.Context, s *link, reported core.HostID, f func()) error {
	if err := h.owns(reported); err != nil {
		return err
	}
	release, err := core.Hold(ctx, h.events)
	if err != nil {
		return err
	}
	defer release()
	if !h.holds(&h.control, s) {
		return errNotCurrent
	}
	f()
	return nil
}

var errNotCurrent = core.Errorf(core.ReasonConflict, "this connection has been replaced or did not say hello")

func (h *host) holds(slot **link, s *link) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return *slot == s
}

// hello accepts a connection that needs no report to the reconciler.
func (p *Pool) hello(h *host, slot **link, s *link) protocol.Handler {
	return protocol.Unary(func(ctx context.Context, hello protocol.Hello) (struct{}, error) {
		if err := p.accept(h, s, hello); err != nil {
			return struct{}{}, err
		}
		old, err := p.install(ctx, h, slot, s, hello.Session)
		if err != nil {
			return struct{}{}, err
		}
		if old != nil {
			old.Close()
		}
		return struct{}{}, nil
	})
}

func (p *Pool) tunnelHandlers(h *host, s *link) map[string]protocol.Handler {
	return map[string]protocol.Handler{
		protocol.MethodHello: p.hello(h, &h.tunnel, s),
		protocol.MethodDialShared: protocol.Pipe(func(ctx context.Context, d protocol.DialShared) (net.Conn, error) {
			if !h.holds(&h.tunnel, s) || p.DialShared == nil {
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
			if !h.holds(&h.data, s) {
				return struct{}{}, errNotCurrent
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

// install makes s the current link in slot and returns the one it replaced. It
// refuses a link whose token has ended since it was opened: Revoke either ends the
// token before that look or finds the link.
func (p *Pool) install(ctx context.Context, h *host, slot **link, s *link, process string) (old *link, err error) {
	if s.token != nil {
		p.joinMu.Lock()
		defer p.joinMu.Unlock()
		if _, err := p.hostToken(ctx, s.token.Hash); err != nil {
			return nil, err
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if *slot == s {
		return nil, nil
	}
	s.process = process
	old, *slot = *slot, s
	h.signal()
	return old, nil
}

func (h *host) signal() {
	close(h.changed)
	h.changed = make(chan struct{})
}

// ended empties slot unless another link has replaced s there.
func (h *host) ended(slot **link, s *link) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if *slot != s {
		return false
	}
	*slot = nil
	h.signal()
	return true
}

func (p *Pool) controlEnded(h *host, s *link) {
	release, _ := core.Hold(context.Background(), h.events) // the background never ends
	defer release()
	if h.ended(&h.control, s) {
		p.events.HostDisconnected(h.id)
	}
}

// remote is core.Runner over the current connections of a host.
type remote struct{ h *host }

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

func (r remote) call(ctx context.Context, method string, in, out any) error {
	l, err := r.control()
	if err != nil {
		return err
	}
	return l.Call(ctx, method, in, out)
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

func (r remote) Apply(ctx context.Context, req core.ApplyRequest) (out core.ApplyResult, err error) {
	err = r.call(ctx, protocol.MethodApply, req, &out)
	return out, err
}

func (r remote) RunJob(ctx context.Context, req core.JobRequest) (out core.JobResult, err error) {
	err = r.call(ctx, protocol.MethodRunJob, req, &out)
	return out, err
}

func (r remote) CancelJob(ctx context.Context, project, run string) error {
	return r.call(ctx, protocol.MethodCancelJob, protocol.Run{Project: project, Run: run}, nil)
}

func (r remote) Stop(ctx context.Context, project string) error {
	return r.call(ctx, protocol.MethodStop, protocol.ProjectName{Project: project}, nil)
}

func (r remote) Remove(ctx context.Context, project string) error {
	return r.call(ctx, protocol.MethodRemove, protocol.ProjectName{Project: project}, nil)
}

func (r remote) Projects(ctx context.Context) (out []core.ProjectState, err error) {
	err = r.call(ctx, protocol.MethodProjects, struct{}{}, &out)
	return out, err
}

func (r remote) Logs(ctx context.Context, q core.LogQuery) (out core.LogPage, err error) {
	l, err := r.data(ctx)
	if err != nil {
		return out, err
	}
	err = l.Call(ctx, protocol.MethodLogs, q, &out)
	return out, err
}

func (r remote) OpenStream(ctx context.Context, env core.EnvID, service string, port int) (net.Conn, error) {
	l, err := r.data(ctx)
	if err != nil {
		return nil, err
	}
	return l.Open(ctx, protocol.MethodOpenStream, protocol.OpenStream{Env: env, Service: service, Port: port})
}

func (r remote) Fetch(ctx context.Context, req core.FetchRequest) error {
	return r.call(ctx, protocol.MethodFetch, req, nil)
}

func (r remote) Prepare(ctx context.Context, p core.Project) error {
	return r.call(ctx, protocol.MethodPrepare, p, nil)
}

func (r remote) RemoveVolume(ctx context.Context, project, volume string) error {
	return r.call(ctx, protocol.MethodRemoveVolume, protocol.Volume{Project: project, Volume: volume}, nil)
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

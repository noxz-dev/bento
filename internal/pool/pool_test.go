package pool_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"bytes"
	"crypto/tls"
	"encoding/json"

	"bento/internal/core"
	"bento/internal/pool"
	"bento/internal/protocol"
)

// events records callbacks and calls back into the pool, as control does.
type events struct {
	mu   sync.Mutex
	log  []string
	pool *pool.Pool
	new  chan string
}

func newEvents() *events { return &events{new: make(chan string, 1000)} }

func (e *events) add(f string, a ...any) {
	s := fmt.Sprintf(f, a...)
	e.mu.Lock()
	e.log = append(e.log, s)
	e.mu.Unlock()
	e.new <- s
}
func (e *events) HostConnected(h core.HostInfo) {
	_, ok := e.pool.Runner(h.ID)
	e.add("connected %s %v", h.ID, ok)
}
func (e *events) HostHeartbeat(h core.HostInfo) { e.add("heartbeat %s", h.ID) }
func (e *events) HostDisconnected(id core.HostID) {
	_, ok := e.pool.Runner(id)
	e.add("disconnected %s %v", id, ok)
}
func (e *events) StateReported(r core.StateReport) { e.add("state %s %d", r.Host, len(r.Projects)) }
func (e *events) LogChunk(_ context.Context, host core.HostID, i core.LogInstance, l []core.LogLine) error {
	e.add("logs %s %s %d", host, i.ID, len(l))
	return nil
}

// links are the connect and disconnect events, without the periodic ones.
func (e *events) links() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(e.log), func(s string) bool { return !strings.Contains(s, "connected") })
}

// fakeRunner is what a host does with the calls.
type fakeRunner struct {
	core.Runner
	projects []core.ProjectState
	stream   func() (net.Conn, error)
	stopping chan struct{}
}

func (f *fakeRunner) Apply(_ context.Context, r core.ApplyRequest) (core.ApplyResult, error) {
	if r.Project.Revision < 0 {
		return core.ApplyResult{}, core.Errorf(core.ReasonConflict, "older revision")
	}
	return core.ApplyResult{Recreated: []string{r.Values["api"]["KEY"].V}}, nil
}
func (f *fakeRunner) Projects(context.Context) ([]core.ProjectState, error) { return f.projects, nil }
func (f *fakeRunner) Stop(ctx context.Context, _ string) error {
	close(f.stopping)
	<-ctx.Done()
	return ctx.Err()
}
func (f *fakeRunner) OpenStream(context.Context, core.EnvID, string, int) (net.Conn, error) {
	return f.stream()
}
func (f *fakeRunner) Logs(_ context.Context, q core.LogQuery) (core.LogPage, error) {
	return core.LogPage{Instance: core.LogInstance{Component: q.Component}}, nil
}

func agent(id core.HostID, process string, r core.Runner, dial func(context.Context, string) (net.Conn, error)) *protocol.Agent {
	return &protocol.Agent{
		Session: process, Runner: r, Dial: dial,
		Info: func(context.Context) core.HostInfo { return core.HostInfo{ID: id, Version: "1.0.0"} },
		State: func(ctx context.Context) (core.StateReport, error) {
			p, err := r.Projects(ctx)
			return core.StateReport{Host: id, Projects: p}, err
		},
		OnLink: func(string, error) {},
	}
}

// network connects agents to a pool over pipes and remembers the wires.
type network struct {
	pool *pool.Pool
	ctx  context.Context
	mu   sync.Mutex
	down bool
	wire map[string][]net.Conn
	wg   sync.WaitGroup
}

func (n *network) dial(host core.HostID) func(context.Context, string) (net.Conn, error) {
	return func(_ context.Context, kind string) (net.Conn, error) {
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.down {
			return nil, errors.New("no route")
		}
		a, b := net.Pipe()
		n.wire[kind] = append(n.wire[kind], a)
		n.wg.Go(func() { n.pool.Serve(n.ctx, host, kind, b) })
		return a, nil
	}
}

func (n *network) cut(down bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.down = down
	for _, list := range n.wire {
		for _, c := range list {
			c.Close()
		}
	}
	n.wire = map[string][]net.Conn{}
}

// bubble runs f with a pool, a network and a context that ends with the test.
func bubble(t *testing.T, f func(t *testing.T, ctx context.Context, n *network, ev *events)) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		ev := newEvents()
		ev.pool = pool.New(nil, ev, "1.0.0", nil)
		n := &network{pool: ev.pool, ctx: ctx, wire: map[string][]net.Conn{}}
		f(t, ctx, n, ev)
		cancel()
		n.wg.Wait()
	})
}

func TestReconnect(t *testing.T) {
	bubble(t, func(t *testing.T, ctx context.Context, n *network, ev *events) {
		state := core.ProjectState{Env: "k3f9q2", Name: "env-login-k3f9q2", Revision: 3}
		r := &fakeRunner{projects: []core.ProjectState{state}, stopping: make(chan struct{})}
		go agent("h1", "p1", r, n.dial("h1")).Run(ctx)
		synctest.Wait()

		h, ok := n.pool.Runner("h1")
		if !ok {
			t.Fatal("host is not connected")
		}
		if got, ok := n.pool.Observed("h1", "k3f9q2"); !ok || got.Revision != 3 {
			t.Errorf("observed %+v %v", got, ok)
		}
		if _, ok := n.pool.Observed("h1", "other1"); ok {
			t.Error("observed an environment nobody reported")
		}
		if _, ok := n.pool.Observed("h2", "k3f9q2"); ok {
			t.Error("observed an environment on the wrong host")
		}
		res, err := h.Apply(ctx, core.ApplyRequest{Values: core.Values{"api": {"KEY": {V: "secret", Sensitive: true}}}})
		if err != nil || res.Recreated[0] != "secret" {
			t.Errorf("apply: %v %v", res, err)
		}

		failed := make(chan error, 1)
		go func() { failed <- h.Stop(ctx, "p") }()
		<-r.stopping
		n.cut(true)
		if err := <-failed; !core.IsReason(err, core.ReasonRunnerUnavailable) {
			t.Errorf("call over a dropped connection: %v", err)
		}
		synctest.Wait()
		if _, ok := n.pool.Runner("h1"); ok {
			t.Error("a dropped host is still connected")
		}
		if err := h.Remove(ctx, "p"); !core.IsReason(err, core.ReasonRunnerUnavailable) {
			t.Errorf("call to a host that is gone: %v", err)
		}
		time.Sleep(3 * time.Minute)
		n.cut(false)
		time.Sleep(time.Minute)
		synctest.Wait()
		if _, err := h.Projects(ctx); err != nil {
			t.Errorf("the runner value did not survive a reconnect: %v", err)
		}
		if _, err := h.Logs(ctx, core.LogQuery{Component: "api"}); err != nil {
			t.Errorf("logs after a reconnect: %v", err)
		}
		want := []string{"connected h1 true", "disconnected h1 false", "connected h1 true"}
		if got := ev.links(); !slices.Equal(got, want) {
			t.Errorf("events %v, want %v", got, want)
		}
		if beats := strings.Count(strings.Join(ev.log, "\n"), "heartbeat"); beats < 2 {
			t.Errorf("%d heartbeats in the minute after the reconnect", beats)
		}
	})
}

// A runner restarts and connects before control has noticed that the old
// connection is dead. The old one's end must not mark the host as gone, and
// streams must not go to the dead process.
func TestReplacedConnection(t *testing.T) {
	bubble(t, func(t *testing.T, ctx context.Context, n *network, ev *events) {
		dead := &fakeRunner{stream: func() (net.Conn, error) { return nil, errors.New("dead process") }}
		live := &fakeRunner{stream: func() (net.Conn, error) {
			a, b := net.Pipe()
			go func() { io.WriteString(b, "live"); b.Close() }()
			return a, nil
		}}
		oldCtx, killOld := context.WithCancel(ctx)
		go agent("h1", "old", dead, n.dial("h1")).Run(oldCtx)
		synctest.Wait()

		// The new process brings up control first; its data connection is slow.
		slow := func(ctx context.Context, kind string) (net.Conn, error) {
			if kind == protocol.KindData {
				time.Sleep(5 * time.Second)
			}
			return n.dial("h1")(ctx, kind)
		}
		go agent("h1", "new", live, slow).Run(ctx)
		synctest.Wait()
		killOld()
		synctest.Wait()

		h, ok := n.pool.Runner("h1")
		if !ok {
			t.Fatal("the end of the replaced connection marked the host as gone")
		}
		c, err := h.OpenStream(ctx, "k3f9q2", "api", 80)
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := io.ReadAll(c); string(b) != "live" {
			t.Errorf("the stream carried %q", b)
		}
		c.Close()
		if got := ev.links(); !slices.Equal(got, []string{"connected h1 true", "connected h1 true"}) {
			t.Errorf("events %v", got)
		}
	})
}

func TestTunnelConnection(t *testing.T) {
	bubble(t, func(t *testing.T, ctx context.Context, n *network, ev *events) {
		n.pool.DialShared = func(_ context.Context, host core.HostID, d protocol.DialShared) (net.Conn, error) {
			if d.Name != "postgres" {
				return nil, core.Errorf(core.ReasonForbidden, "no access")
			}
			a, b := net.Pipe()
			go func() { fmt.Fprintf(b, "%s %s", host, d.Env); b.Close() }()
			return a, nil
		}
		a := agent("h1", "p1", &fakeRunner{}, n.dial("h1"))
		a.Tunnel = true
		go a.Run(ctx)
		// More at once than calls are allowed.
		var open []net.Conn
		for range 100 {
			c, err := a.DialShared(ctx, protocol.DialShared{Env: "k3f9q2", Name: "postgres"})
			if err != nil {
				t.Fatal(err)
			}
			open = append(open, c)
		}
		for _, c := range open {
			if b, _ := io.ReadAll(c); string(b) != "h1 k3f9q2" {
				t.Errorf("the stream carried %q", b)
			}
			c.Close()
		}
		if _, err := a.DialShared(ctx, protocol.DialShared{Env: "k3f9q2", Name: "mongodb"}); !core.IsReason(err, core.ReasonForbidden) {
			t.Errorf("a refused server: %v", err)
		}
		n.mu.Lock()
		n.down = true
		n.mu.Unlock()
		n.pool.Disconnect("h1")
		short, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if _, err := a.DialShared(short, protocol.DialShared{Name: "postgres"}); err == nil {
			t.Error("a disconnected host reached a shared server")
		}
	})
}

func TestHostMustMatchItsToken(t *testing.T) {
	bubble(t, func(t *testing.T, ctx context.Context, n *network, ev *events) {
		a, b := net.Pipe()
		go n.pool.Serve(ctx, "h1", protocol.KindControl, b)
		s := protocol.Server(a)
		defer s.Close()
		call := func(method string, in any) error { return s.Call(ctx, method, in, nil) }

		if err := call(protocol.MethodState, core.StateReport{Host: "h1"}); err == nil {
			t.Error("a report before hello was accepted")
		}
		if err := call(protocol.MethodHello, protocol.Hello{Info: core.HostInfo{ID: "h2", Version: "1.0.0"}}); !core.IsReason(err, core.ReasonForbidden) {
			t.Errorf("hello as another host: %v", err)
		}
		if err := call(protocol.MethodHello, protocol.Hello{Info: core.HostInfo{ID: "h1", Version: "0.3.0"}}); err == nil || !strings.Contains(err.Error(), "1.0") {
			t.Errorf("hello of an old version: %v", err)
		}
		if err := call(protocol.MethodHello, protocol.Hello{Info: core.HostInfo{ID: "h1", Version: "1.0.0"}}); err != nil {
			t.Fatal(err)
		}
		if err := call(protocol.MethodState, core.StateReport{Host: "h2", Projects: []core.ProjectState{{Env: "k3f9q2"}}}); !core.IsReason(err, core.ReasonForbidden) {
			t.Errorf("state of another host: %v", err)
		}
		if err := call(protocol.MethodHeartbeat, core.HostInfo{ID: "h2"}); !core.IsReason(err, core.ReasonForbidden) {
			t.Errorf("heartbeat of another host: %v", err)
		}
		if _, ok := n.pool.Observed("h2", "k3f9q2"); ok {
			t.Error("the forged report was stored")
		}

		c, d := net.Pipe()
		go n.pool.Serve(ctx, "h1", protocol.KindData, d)
		data := protocol.Server(c)
		defer data.Close()
		if err := data.Call(ctx, protocol.MethodLogChunk, protocol.LogChunk{Instance: core.LogInstance{Host: "h2"}}, nil); !core.IsReason(err, core.ReasonForbidden) {
			t.Errorf("logs of another host: %v", err)
		}
		if err := data.Call(ctx, protocol.MethodLogChunk, protocol.LogChunk{Instance: core.LogInstance{Host: "h1"}}, nil); !core.IsReason(err, core.ReasonConflict) {
			t.Errorf("logs before hello: %v", err)
		}
	})
}

// tokenStore is the part of the store that joining uses.
type tokenStore struct {
	core.Store
	mu     sync.Mutex
	tokens map[string]core.Token // by ID
	hosts  []core.Host
}

func (s *tokenStore) Hosts(context.Context) ([]core.Host, error) { return s.hosts, nil }

func (s *tokenStore) TokenByHash(_ context.Context, hash string) (core.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.tokens {
		if t.Hash == hash {
			return t, nil
		}
	}
	return core.Token{}, core.Errorf(core.ReasonNotFound, "no such token")
}
func (s *tokenStore) Tokens(context.Context) (out []core.Token, _ error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.tokens {
		out = append(out, t)
	}
	return out, nil
}
func (s *tokenStore) SaveToken(_ context.Context, t core.Token) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens[t.ID] = t
	return nil
}
func (s *tokenStore) DeleteToken(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tokens, id)
	return nil
}

func TestJoinAndConnectOverHTTP(t *testing.T) {
	past := time.Now().Add(-time.Minute)
	h1 := core.Identity{Kind: core.IdentityRunner, ID: "h1"}
	st := &tokenStore{hosts: []core.Host{{HostInfo: core.HostInfo{ID: "known"}}}, tokens: map[string]core.Token{
		"j0":  {ID: "j0", Hash: core.HashToken("join-0"), Purpose: "join", Identity: core.Identity{Kind: core.IdentityRunner}},
		"j4":  {ID: "j4", Hash: core.HashToken("join-4"), Purpose: "join", Platform: true, Identity: core.Identity{Kind: core.IdentityRunner, ID: "p1"}},
		"j1":  {ID: "j1", Hash: core.HashToken("join-1"), Purpose: "join", Identity: h1},
		"j2":  {ID: "j2", Hash: core.HashToken("join-2"), Purpose: "join", ExpiresAt: &past},
		"j3":  {ID: "j3", Hash: core.HashToken("join-3"), Purpose: "join", Identity: core.Identity{Kind: core.IdentityRunner, ID: "other"}},
		"old": {ID: "old", Hash: core.HashToken("old"), Purpose: "runner", Identity: h1},
		"usr": {ID: "usr", Hash: core.HashToken("user"), Purpose: "login", Identity: core.Identity{Kind: core.IdentityUser, ID: "h1"}},
	}}
	ev := newEvents()
	ev.pool = pool.New(st, ev, "1.0.0", func(ctx context.Context, token string) (core.Identity, error) {
		t, err := st.TokenByHash(ctx, core.HashToken(token))
		if err != nil {
			return core.Identity{}, core.Errorf(core.ReasonUnauthorized, "unknown token")
		}
		return t.Identity, nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	srv := httptest.NewUnstartedServer(ev.pool.Handler())
	srv.Config.BaseContext = func(net.Listener) context.Context { return ctx }
	srv.Start()
	defer srv.Close()
	defer cancel()

	settingsErr := error(nil)
	ev.pool.Settings = func() (protocol.HostSettings, error) {
		return protocol.HostSettings{Prefix: "env", Registry: protocol.JoinRegistry{URL: "registry.test/platform", User: "puller", Password: "pull-secret"}}, settingsErr
	}
	join := func(token string, host core.HostID, platform ...bool) (int, string) {
		b, _ := json.Marshal(protocol.JoinRequest{Token: token, Host: host, Platform: len(platform) > 0})
		resp, err := http.Post(srv.URL+protocol.JoinPath, "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out protocol.JoinResponse
		json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out.Token
	}
	for _, tc := range []struct {
		token string
		host  core.HostID
		code  int
	}{
		{"join-1", "../etc", 422}, {"nonsense", "h1", 401}, {"join-2", "h1", 401}, {"old", "h1", 401}, {"join-3", "h1", 403},
		{"join-0", "h1", 403}, {"join-0", "known", 403}, // names that are taken
		{"join-0", "", 422}, // nobody names the host
	} {
		if code, tok := join(tc.token, tc.host); code != tc.code || tok != "" {
			t.Errorf("join with %s as %s: status %d, want %d", tc.token, tc.host, code, tc.code)
		}
	}
	if code, _ := join("join-1", "h1", true); code != 403 {
		t.Errorf("an ordinary token for the platform host: status %d", code)
	}
	settingsErr = errors.New("the login cannot be read")
	if code, _ := join("join-1", "h1"); code != 500 {
		t.Errorf("without the settings: status %d", code)
	}
	settingsErr = nil
	// None of the refusals above spent a token.
	if code, _ := join("join-0", "new"); code != 200 {
		t.Errorf("an open token for a new name: status %d", code)
	}
	code, platform := join("join-4", "") // the token names the host and its role
	if code != 200 {
		t.Fatalf("join as the platform host: status %d", code)
	}
	code, token := join("join-1", "h1")
	if code != 200 || token == "" {
		t.Fatalf("join: status %d", code)
	}
	if stored, err := st.TokenByHash(t.Context(), core.HashToken(token)); err != nil || stored.ExpiresAt == nil || stored.ExpiresAt.Sub(stored.CreatedAt) != core.HostTokenLife {
		t.Errorf("the host token: %+v, %v", stored, err)
	}
	if code, _ := join("join-1", "h2"); code != 401 {
		t.Errorf("a used join token gave status %d", code)
	}

	for name, tc := range map[string]struct {
		token, version string
		code           int
	}{
		"the token before the join": {"old", "1.0.0", 401},
		"a person's token":          {"user", "1.0.0", 403},
		"an old version":            {token, "0.4.0", 409},
	} {
		req, _ := http.NewRequest("GET", srv.URL+protocol.ConnectPath+"?kind=control", nil)
		req.Header.Set("Authorization", "Bearer "+tc.token)
		req.Header.Set(protocol.VersionHeader, tc.version)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.Body.Close(); resp.StatusCode != tc.code {
			t.Errorf("%s: status %d, want %d", name, resp.StatusCode, tc.code)
		}
	}

	// The role is the token's; what the runner says about it is only compared.
	for _, tc := range []struct {
		host  core.HostID
		token string
		says  bool
		ok    bool
	}{{"h1", token, true, false}, {"p1", platform, false, false}, {"p1", platform, true, true}} {
		conn, err := protocol.WebSocketDialer(srv.URL, "1.0.0", func() (string, error) { return tc.token, nil }, nil)(ctx, protocol.KindControl)
		if err != nil {
			t.Fatal(err)
		}
		s := protocol.Server(conn)
		info := core.HostInfo{ID: tc.host, Version: "1.0.0", Platform: tc.says}
		if err := s.Call(ctx, protocol.MethodHello, protocol.Hello{Info: info}, nil); (err == nil) != tc.ok || err != nil && !core.IsReason(err, core.ReasonForbidden) {
			t.Errorf("hello of %s with platform %v: %v", tc.host, tc.says, err)
		}
		if tc.ok {
			info.Platform = false
			if err := s.Call(ctx, protocol.MethodHeartbeat, info, nil); !core.IsReason(err, core.ReasonForbidden) {
				t.Errorf("a heartbeat with another role: %v", err)
			}
		}
		s.Close()
	}

	r := &fakeRunner{projects: []core.ProjectState{{Env: "k3f9q2"}}}
	ag := agent("h1", "p1", r, protocol.WebSocketDialer(srv.URL, "1.0.0", func() (string, error) { return token, nil }, nil))
	done := make(chan struct{})
	agCtx, stop := context.WithCancel(ctx)
	go func() { defer close(done); ag.Run(agCtx) }()
	wait := func(want string) {
		t.Helper()
		timeout := time.After(10 * time.Second)
		for {
			select {
			case got := <-ev.new:
				if got == want {
					return
				}
			case <-timeout:
				t.Fatalf("no event %q", want)
			}
		}
	}
	wait("connected h1 true")
	wait("state h1 1")
	h, _ := ev.pool.Runner("h1")
	if _, err := h.Apply(ctx, core.ApplyRequest{Project: core.Project{Revision: -1}}); !core.IsReason(err, core.ReasonConflict) {
		t.Errorf("apply: %v", err)
	}
	if _, err := h.Logs(ctx, core.LogQuery{}); err != nil { // the data connection is up now
		t.Error(err)
	}
	if err := ag.SendLogs(ctx, core.LogInstance{ID: "c1", Host: "h1"}, 0, make([]core.LogLine, 3)); err != nil {
		t.Error(err)
	}
	wait("logs h1 c1 3")
	// Lines 1 and 2 were delivered before the connection broke.
	if err := ag.SendLogs(ctx, core.LogInstance{ID: "c1", Host: "h1"}, 1, make([]core.LogLine, 7)); err != nil {
		t.Error(err)
	}
	wait("logs h1 c1 5")
	stop()
	<-done
	wait("disconnected h1 false")
}

// The answer to a join holds the registry login, so it leaves only where nobody
// can read it, and a refusal does not cost the token.
func TestTheRegistryLoginTravelsOnlyInPrivate(t *testing.T) {
	st := &tokenStore{tokens: map[string]core.Token{}}
	ev := newEvents()
	ev.pool = pool.New(st, ev, "1.0.0", nil)
	ev.pool.Settings = func() (protocol.HostSettings, error) {
		return protocol.HostSettings{Registry: protocol.JoinRegistry{URL: "registry.test/platform", User: "puller", Password: "pull-secret"}}, nil
	}
	for name, tc := range map[string]struct {
		from, host, header string
		tls, own           bool
		code               int
		login              string
	}{
		"encrypted":                    {from: "10.0.0.9:1", host: "bento.test", tls: true, code: 200, login: "pull-secret"},
		"on this machine":              {from: "127.0.0.1:1", host: "bento.localhost:8080", code: 200, login: "pull-secret"},
		"on this machine, IPv6":        {from: "[::1]:1", host: "[::1]:8080", code: 200, login: "pull-secret"},
		"over the network":             {from: "10.0.0.9:1", host: "bento.test", code: 422},
		"claims to be local":           {from: "10.0.0.9:1", host: "localhost", code: 422},
		"through a proxy":              {from: "127.0.0.1:1", host: "bento.test", code: 422},
		"through a proxy, named":       {from: "127.0.0.1:1", host: "localhost:8080", header: "X-Forwarded-For", code: 422},
		"with a login of the host":     {from: "10.0.0.9:1", host: "bento.test", own: true, code: 200},
		"encrypted, with an own login": {from: "10.0.0.9:1", host: "bento.test", tls: true, own: true, code: 200},
	} {
		t.Run(name, func(t *testing.T) {
			st.tokens["j"] = core.Token{ID: "j", Hash: core.HashToken("join"), Purpose: "join", Identity: core.Identity{Kind: core.IdentityRunner, ID: "h1"}}
			body, _ := json.Marshal(protocol.JoinRequest{Token: "join", OwnLogin: tc.own})
			r := httptest.NewRequest("POST", protocol.JoinPath, bytes.NewReader(body))
			r.RemoteAddr, r.Host = tc.from, tc.host
			if tc.tls {
				r.TLS = &tls.ConnectionState{}
			}
			if tc.header != "" {
				r.Header.Set(tc.header, "10.0.0.9")
			}
			w := httptest.NewRecorder()
			ev.pool.Handler().ServeHTTP(w, r)
			if w.Code != tc.code || tc.login == "" && strings.Contains(w.Body.String(), "pull-secret") {
				t.Fatalf("status %d, want %d: %s", w.Code, tc.code, w.Body)
			}
			if _, left := st.tokens["j"]; left != (tc.code != 200) {
				t.Errorf("the token is left: %v", left)
			}
			if tc.code != 200 {
				return
			}
			var out protocol.JoinResponse
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out.Host != "h1" || out.Registry.URL != "registry.test/platform" || out.Registry.Password != tc.login {
				t.Errorf("%+v, %v", out, err)
			}
		})
	}
}

func TestRenewingAHostToken(t *testing.T) {
	h1 := core.Identity{Kind: core.IdentityRunner, ID: "h1"}
	ahead := time.Now().Add(time.Hour) // the clock was set back since then
	st := &tokenStore{tokens: map[string]core.Token{
		"now":   {ID: "now", Hash: core.HashToken("now"), Purpose: "runner", Identity: h1, Platform: true, CreatedAt: ahead},
		"other": {ID: "other", Hash: core.HashToken("other"), Purpose: "runner", Identity: core.Identity{Kind: core.IdentityRunner, ID: "h2"}},
		"usr":   {ID: "usr", Hash: core.HashToken("user"), Purpose: "login", Identity: core.Identity{Kind: core.IdentityUser, ID: "h1"}},
	}}
	p := pool.New(st, newEvents(), "1.0.0", func(ctx context.Context, token string) (core.Identity, error) {
		t, err := st.TokenByHash(ctx, core.HashToken(token))
		if err != nil {
			return core.Identity{}, core.Errorf(core.ReasonUnauthorized, "unknown token")
		}
		return t.Identity, nil
	})
	renew := func(token string, stored bool, code int) string {
		t.Helper()
		b, _ := json.Marshal(protocol.RenewRequest{Stored: stored})
		req := httptest.NewRequest("POST", protocol.RenewPath, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		p.Handler().ServeHTTP(w, req)
		var out protocol.RenewResponse
		json.NewDecoder(w.Body).Decode(&out)
		if w.Code != code || (out.Token != "") != (code == 200 && !stored) {
			t.Fatalf("status %d, want %d; token %v", w.Code, code, out.Token != "")
		}
		return out.Token
	}
	renew("nonsense", false, 401)
	renew("user", false, 403)
	lost := renew("now", false, 200) // the answer does not arrive
	next := renew("now", false, 200) // so the present token still works
	renew(lost, true, 401)
	renew(next, true, 200)
	renew("now", false, 401)
	renew("other", true, 200)
	stored, err := st.TokenByHash(t.Context(), core.HashToken(next))
	if err != nil || !stored.Platform || !stored.Identity.Same(h1) || stored.ExpiresAt == nil || !stored.CreatedAt.After(ahead) {
		t.Errorf("%+v, %v", stored, err)
	}
	if len(st.tokens) != 3 {
		t.Errorf("tokens left: %v", st.tokens)
	}
}

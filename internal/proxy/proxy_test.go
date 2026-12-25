package proxy_test

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"bento/internal/api/apitest"
	"bento/internal/auth"
	"bento/internal/auth/authtest"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/proxy"
)

// memory is the part of the store the proxy reads.
type memory struct {
	mu     sync.Mutex
	envs   map[core.EnvID]core.Environment
	revs   map[string]core.Revision
	runs   []core.JobRun // newest first
	events chan core.Event
	reads  int
}

func (m *memory) JobRuns(context.Context, core.EnvID, int) ([]core.JobRun, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.runs), nil
}

func (m *memory) set(e core.Environment, revs ...core.Revision) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e.Version = m.envs[e.ID].Version + 1
	m.envs[e.ID] = e
	for _, r := range revs {
		m.revs[fmt.Sprint(r.Env, r.Number)] = r
	}
}

func (m *memory) Environments(context.Context, bool) (out []core.Environment, _ error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.envs {
		if e.State != core.StateDestroyed {
			out = append(out, e)
		}
	}
	return out, nil
}

func (m *memory) Environment(_ context.Context, id core.EnvID) (core.Environment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.envs[id]; ok {
		return e, nil
	}
	return core.Environment{}, core.Errorf(core.ReasonNotFound, "no")
}

func (m *memory) EnvironmentByName(_ context.Context, name string) (core.Environment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads++
	for _, e := range m.envs {
		if e.Name == name && e.State != core.StateDestroyed {
			return e, nil
		}
	}
	return core.Environment{}, core.Errorf(core.ReasonNotFound, "no")
}

func (m *memory) Revision(_ context.Context, id core.EnvID, n int) (core.Revision, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.revs[fmt.Sprint(id, n)]; ok {
		return r, nil
	}
	return core.Revision{}, core.Errorf(core.ReasonNotFound, "no revision")
}

func (m *memory) UpdateEnvironment(ctx context.Context, id core.EnvID, fn func(*core.Environment) (*core.Revision, []core.Event, error)) (core.Environment, error) {
	e, err := m.Environment(ctx, id)
	if err != nil {
		return e, err
	}
	if _, _, err := fn(&e); err == core.ErrNoChange {
		return m.Environment(ctx, id)
	} else if err != nil {
		return e, err
	}
	m.set(e)
	return m.Environment(ctx, id)
}

func (m *memory) Subscribe(context.Context) <-chan core.Event { return m.events }

// host is a connected runner whose streams end at a local server.
type host struct {
	core.Runner
	addr func(env core.EnvID, service string, port int) (string, bool)
}

func (h host) OpenStream(ctx context.Context, env core.EnvID, service string, port int) (net.Conn, error) {
	addr, ok := h.addr(env, service, port)
	if !ok {
		return nil, core.Errorf(core.ReasonApplyFailed, "the gate cannot reach %s:%d", service, port)
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
}

type pool map[core.HostID]core.Runner

func (p pool) Runner(id core.HostID) (core.Runner, bool) { r, ok := p[id]; return r, ok }
func (p pool) Observed(core.HostID, core.EnvID) (core.ProjectState, bool) {
	return core.ProjectState{}, false
}

type fixture struct {
	t        *testing.T
	store    *memory
	pool     pool
	proxy    *proxy.Proxy
	front    *httptest.Server
	backend  http.HandlerFunc
	started  []core.Identity
	startErr error
	registry *prometheus.Registry
	auth     *apitest.Auth
	streams  []string
}

var users = map[string]core.Identity{
	"anna": {Kind: core.IdentityUser, ID: "anna"}, "bot": {Kind: core.IdentityAgent, ID: "bot"}, "ci": {Kind: core.IdentityPipeline, ID: "api"},
}

func environment() (core.Environment, core.Revision) {
	return core.Environment{ID: "k3f9q2", Name: "shop", Goal: core.GoalRunning, State: core.StateReady, Host: "host.a", Revision: 2, Applied: core.Applied{Revision: 1, StartedRev: 1}},
		core.Revision{Env: "k3f9q2", Number: 1, Descriptors: map[string]core.Descriptor{
			"gate_way": {Kind: core.KindService, Expose: &core.Expose{Name: "app", Port: 8080, Auth: core.AuthSelf}},
			"admin":    {Kind: core.KindService, Expose: &core.Expose{Name: "admin", Port: 3000, PublicPaths: []string{"/hook", "/hooks/*"}}},
			"auth":     {Kind: core.KindService, Scope: core.ScopeShared, Expose: &core.Expose{Name: "auth"}},
			"api":      {Kind: core.KindService},
		}}
}

func setup(t *testing.T, change ...func(*proxy.Deps)) *fixture {
	f := &fixture{t: t, store: &memory{envs: map[core.EnvID]core.Environment{}, revs: map[string]core.Revision{}, events: make(chan core.Event)}, registry: prometheus.NewRegistry(), auth: &apitest.Auth{Users: users}}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { f.backend(w, r) }))
	t.Cleanup(backend.Close)
	f.backend = func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "backend "+r.RequestURI) }
	f.pool = pool{"host.a": host{addr: func(env core.EnvID, service string, port int) (string, bool) {
		f.streams = append(f.streams, fmt.Sprint(env, " ", service, " ", port))
		return backend.Listener.Addr().String(), true
	}}}
	cfg := &config.Config{BaseDomain: "envs.example.test", ControlHost: "bento.envs.example.test", InsecureTLS: true}
	d := proxy.Deps{Config: cfg, Store: f.store, Pool: f.pool, Auth: f.auth, Metrics: f.registry,
		Control: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "control "+r.URL.Path) }),
		Start: func(_ context.Context, actor core.Identity, env string, _ bool) (core.ChangeResult, error) {
			f.started = append(f.started, actor)
			return core.ChangeResult{}, f.startErr
		}}
	for _, c := range change {
		c(&d)
	}
	f.proxy = proxy.New(d)
	f.front = httptest.NewServer(f.proxy)
	t.Cleanup(f.front.Close)
	f.store.set(environment())
	return f
}

// do sends a request to a hostname; headers are name, value pairs.
func (f *fixture) do(method, rawURL, body string, headers ...string) (*http.Response, string) {
	f.t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		f.t.Fatal(err)
	}
	req := httptest.NewRequest(method, rawURL, strings.NewReader(body))
	req.RequestURI = ""
	req.Host = u.Host
	req.URL.Host = f.front.Listener.Addr().String()
	for i := 0; i < len(headers); i += 2 {
		req.Header.Add(headers[i], headers[i+1])
	}
	res, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res, string(raw)
}

const (
	app   = "http://app-shop.envs.example.test"
	admin = "http://admin-shop.envs.example.test"
	html  = "text/html,application/xhtml+xml"
)

func TestDispatch(t *testing.T) {
	f := setup(t)
	for _, c := range []struct {
		url, body string
		status    int
	}{
		{"http://bento.envs.example.test/api/v1/me", "control /api/v1/me", 200},
		{"http://BENTO.envs.example.test.:8080/", "control /", 200},
		{app + "/a?b=c", "backend /a?b=c", 200},
		{"http://APP-SHOP.envs.example.test/a%2Fb/", "backend /a%2Fb/", 200},
		{"http://10.0.0.1/healthz", "control /healthz", 200},
		{"http://10.0.0.1/api/v1/me", "does not know", 421},
		{"http://nope-shop.envs.example.test/", "no such address", 404},
		{"http://auth-shop.envs.example.test/", "no such address", 404},
		{"http://app-other.envs.example.test/", "no environment", 404},
		{"http://x.app-shop.envs.example.test/", "does not know", 421},
	} {
		res, body := f.do("GET", c.url, "")
		if res.StatusCode != c.status || !strings.Contains(body, c.body) {
			t.Errorf("%s: %d %q", c.url, res.StatusCode, body)
		}
	}
	if f.streams[0] != "k3f9q2 gate_way 8080" {
		t.Errorf("streams %v", f.streams)
	}
}

func TestEdgeAuthentication(t *testing.T) {
	f := setup(t)
	for _, c := range []struct {
		name, method, url string
		headers           []string
		want              int
	}{
		{"self authenticates", "GET", app + "/", nil, 200},
		{"program without token", "GET", admin + "/", nil, 401},
		{"browser", "GET", admin + "/x?y=1", []string{"Accept", html}, 302},
		{"browser posts", "POST", admin + "/x", []string{"Accept", html}, 401},
		{"script in a page", "GET", admin + "/x", []string{"Accept", "text/html", "Sec-Fetch-Mode", "cors"}, 401},
		{"person", "GET", admin + "/", []string{"Authorization", "Bearer anna"}, 200},
		{"agent", "GET", admin + "/", []string{"Authorization", "Bearer bot"}, 200},
		{"pipeline", "GET", admin + "/", []string{"Authorization", "Bearer ci"}, 403},
		{"public path", "POST", admin + "/hook?x=1", nil, 200},
		{"below a wildcard", "POST", admin + "/hooks/git/push", nil, 200},
		{"below an exact path", "GET", admin + "/hook/x", nil, 401},
		{"longer name", "GET", admin + "/hookx", nil, 401},
		{"traversal", "GET", admin + "/hooks/../admin", nil, 401},
		{"encoded traversal", "GET", admin + "/hooks/%2e%2e/admin", nil, 401},
		{"encoded slash", "GET", admin + "/hooks/..%2fadmin", nil, 401},
		{"double encoding", "GET", admin + "/hooks/%252e%252e/admin", nil, 401},
		{"backslash", "GET", admin + "/hooks/..%5cadmin", nil, 401},
		{"path parameter", "GET", admin + "/hooks/..;/admin", nil, 401},
		{"double slash", "GET", admin + "//hook", nil, 401},
		{"inner double slash", "GET", admin + "/hooks//admin", nil, 401},
		{"encoded letter", "GET", admin + "/%68ook", nil, 401},
	} {
		if res, body := f.do(c.method, c.url, "", c.headers...); res.StatusCode != c.want {
			t.Errorf("%s: %d, want %d: %.100s", c.name, res.StatusCode, c.want, body)
		}
	}
	res, _ := f.do("GET", admin+"/x?y=1", "", "Accept", html)
	if got := res.Header.Get("Location"); got != "/challenge?return_to="+admin+"/x?y=1" {
		t.Errorf("challenge returns to %q", got)
	}
}

// Every environment is a sibling site of the others, so SameSite cookies do not
// keep a page of one from writing into another as its visitor.
func TestPagesOfOtherEnvironmentsCannotWrite(t *testing.T) {
	f := setup(t)
	other := "http://app-evil.envs.example.test"
	cookie := []string{"Cookie", "session=anna"}
	upgrade := []string{"Cookie", "session=anna", "Connection", "Upgrade", "Upgrade", "websocket"}
	for _, c := range []struct {
		name, method, path string
		headers            []string
		want               int
	}{
		{"another environment", "POST", "/x", append(cookie, "Origin", other, "Sec-Fetch-Site", "same-site"), 403},
		{"the dashboard's site", "POST", "/x", append(cookie, "Origin", "http://bento.envs.example.test"), 403},
		{"a sandboxed page", "POST", "/x", append(cookie, "Origin", "null"), 403},
		{"the same name on another scheme", "POST", "/x", append(cookie, "Origin", "https://admin-shop.envs.example.test"), 403},
		{"no origin but a sibling", "DELETE", "/x", append(cookie, "Sec-Fetch-Site", "same-site"), 403},
		{"no origin but a foreign site", "PUT", "/x", append(cookie, "Sec-Fetch-Site", "cross-site"), 403},
		{"a web socket of another environment", "GET", "/ws", append(upgrade, "Origin", other), 403},
		{"the page itself", "POST", "/x", append(cookie, "Origin", admin, "Sec-Fetch-Site", "same-origin"), 200},
		{"another component of the environment", "POST", "/x", append(cookie, "Origin", app, "Sec-Fetch-Site", "same-site"), 200},
		{"a web socket of the environment", "GET", "/ws", append(upgrade, "Origin", app), 200},
		{"a program with the cookie", "POST", "/x", cookie, 200},
		{"typed by the person", "POST", "/x", append(cookie, "Sec-Fetch-Site", "none"), 200},
		{"a token", "POST", "/x", []string{"Authorization", "Bearer bot", "Origin", other}, 200},
		{"a link", "GET", "/x", append(cookie, "Sec-Fetch-Site", "same-site"), 200},
		{"a public path", "POST", "/hook", append(cookie, "Origin", other), 200},
	} {
		if res, body := f.do(c.method, admin+c.path, "", c.headers...); res.StatusCode != c.want {
			t.Errorf("%s: %d, want %d: %.100s", c.name, res.StatusCode, c.want, body)
		}
	}
}

func TestOnlyWebSocketsBecomeTunnels(t *testing.T) {
	f := setup(t)
	var asked []string
	f.backend = func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Header.Get("Upgrade"))
		if r.URL.Path == "/switch" {
			w.Header().Set("Connection", "Upgrade")
			if up := r.Header.Get("Upgrade"); up != "" {
				w.Header().Set("Upgrade", up)
			}
			w.WriteHeader(http.StatusSwitchingProtocols)
			return
		}
		_, _ = io.WriteString(w, "plain")
	}
	// Clients that can speak h2c ask for it on ordinary requests and take a plain answer.
	if res, body := f.do("GET", app+"/", "", "Connection", "Upgrade", "Upgrade", "h2c"); res.StatusCode != 200 || body != "plain" {
		t.Errorf("%d %q", res.StatusCode, body)
	}
	if res, _ := f.do("GET", app+"/switch", "", "Connection", "Upgrade", "Upgrade", "raw"); res.StatusCode != http.StatusBadGateway {
		t.Errorf("a component made a tunnel of an ordinary request: %d", res.StatusCode)
	}
	if strings.Join(asked, "") != "" {
		t.Errorf("passed on: %q", asked)
	}
}

func TestCredentialsStayOutsideTheEnvironment(t *testing.T) {
	cfg := &config.Config{BaseDomain: "envs.example.test", ControlHost: "bento.envs.example.test", InsecureTLS: true}
	cfg.ApplyDefaults(t.TempDir())
	tokens := authtest.NewStore()
	service, err := auth.New(auth.Options{Config: cfg, Store: tokens})
	if err != nil {
		t.Fatal(err)
	}
	const token = auth.TokenPrefix + "agent-token"
	_ = tokens.SaveToken(t.Context(), core.Token{ID: "1", Hash: core.HashToken(token), Purpose: "agent", Identity: users["bot"]})
	f := setup(t, func(d *proxy.Deps) { d.Auth, d.Config = service, cfg })

	var seen http.Header
	var seenHost string
	f.backend = func(w http.ResponseWriter, r *http.Request) {
		seen, seenHost = r.Header.Clone(), r.Host
		w.Header().Add("Set-Cookie", "bento_session=stolen; Path=/")
		w.Header().Add("Set-Cookie", "sid=1; Domain=envs.example.test; HttpOnly")
	}
	for _, target := range []string{admin + "/", app + "/", admin + "/hook"} {
		seen = nil
		res, _ := f.do("GET", target, "", "Authorization", "Bearer "+token, "Cookie", "bento_session=secret; mine=1; __Host-bento_session=x",
			"X-Bento-Environment", "other", "X-Forwarded-For", "6.6.6.6", "X-Forwarded-Host", "evil.test", "X-Real-Ip", "6.6.6.6")
		if seen == nil {
			t.Fatalf("%s: %d", target, res.StatusCode)
		}
		u, _ := url.Parse(target)
		for name, want := range map[string]string{"Authorization": "", "Cookie": "mine=1", "X-Bento-Environment": "", "X-Forwarded-For": "127.0.0.1",
			"X-Forwarded-Host": u.Host, "X-Forwarded-Proto": "http", "X-Real-Ip": "127.0.0.1"} {
			if got := strings.Join(seen.Values(name), "|"); got != want {
				t.Errorf("%s: %s = %q, want %q", target, name, got, want)
			}
		}
		if seenHost != u.Host {
			t.Errorf("host %q", seenHost)
		}
		if got := res.Header.Values("Set-Cookie"); len(got) != 1 || got[0] != "sid=1; HttpOnly" {
			t.Errorf("%s sets cookies %q", target, got)
		}
	}
	f.do("GET", app+"/", "", "Authorization", "Bearer eyJhbGciOi")
	if seen.Get("Authorization") != "Bearer eyJhbGciOi" {
		t.Errorf("the service's own token was changed: %q", seen.Get("Authorization"))
	}

	// The whole browser sign-in on an environment hostname passes through the proxy.
	res, _ := f.do("GET", admin+"/x", "", "Accept", html)
	if to := res.Header.Get("Location"); !strings.HasPrefix(to, "http://bento.envs.example.test/auth/env?") {
		t.Errorf("challenge leads to %q", to)
	}
	if res, body := f.do("GET", admin+auth.EnvPath+"auth?code=x", ""); res.StatusCode != http.StatusBadRequest || strings.Contains(body, "backend") {
		t.Errorf("%s reached the environment: %d", auth.EnvPath, res.StatusCode)
	}
}

func TestPagesOfEnvironmentsThatCannotAnswer(t *testing.T) {
	f := setup(t)
	base, rev := environment()
	problem := &core.Problem{Step: core.StepMigrate, Reason: core.ReasonJobExitNonzero, Message: "migrator exited with code 1", Component: "migrator"}
	queued := time.Now()
	for _, c := range []struct {
		name   string
		change func(*core.Environment)
		url    string
		status int
		has    []string
		hasNot []string
		user   string
	}{
		{"stopped", func(e *core.Environment) { e.Goal, e.State, e.Host = core.GoalStopped, core.StateStopped, "" }, app + "/orders?a=1", 503,
			[]string{"shop is stopped", `action="/.bento/start"`, `value="/orders?a=1"`, "bento start shop"}, []string{"http-equiv"}, "anna"},
		{"stopped, signed out", func(e *core.Environment) { e.Goal, e.State, e.Host = core.GoalStopped, core.StateStopped, "" }, app + "/orders?a=1", 503,
			[]string{"shop is stopped", `href="/.bento/start?to=%2Forders%3Fa%3D1"`}, []string{"<form"}, ""},
		{"starting", func(e *core.Environment) { e.State, e.Applied.StartedRev, e.Revision = core.StateMigrating, 0, 1 }, app + "/", 503, []string{"shop is starting", `http-equiv="refresh"`}, []string{"<form"}, ""},
		{"queued", func(e *core.Environment) {
			e.State, e.Applied.StartedRev, e.Revision, e.QueuedAt, e.Host = core.StateResolving, 0, 1, &queued, ""
		}, app + "/", 503, []string{"waiting for memory"}, nil, ""},
		{"failed, signed in", func(e *core.Environment) {
			e.State, e.Problem, e.Applied.StartedRev, e.Revision = core.StateFailed, problem, 0, 1
		}, admin + "/", 503, []string{"migrator exited with code 1", "Read the job log"}, nil, "anna"},
		{"failed, anyone", func(e *core.Environment) {
			e.State, e.Problem, e.Applied.StartedRev, e.Revision = core.StateFailed, problem, 0, 1
		}, app + "/", 503, []string{"shop did not start"}, []string{"migrator"}, ""},
		{"failed, public path", func(e *core.Environment) {
			e.State, e.Problem, e.Applied.StartedRev, e.Revision = core.StateFailed, problem, 0, 1
		}, admin + "/hook", 503, []string{"shop did not start"}, []string{"migrator"}, ""},
		{"destroying", func(e *core.Environment) { e.Goal, e.State = core.GoalDestroyed, core.StateDestroying }, app + "/", 410, []string{"is being removed"}, []string{"<form"}, ""},
		{"host gone", func(e *core.Environment) { e.Host = "host.b" }, app + "/", 503, []string{"cannot be reached"}, nil, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := base
			c.change(&env)
			f.store.set(env, rev)
			res, body := f.do("GET", c.url, "", "Accept", html, "Authorization", "Bearer "+c.user)
			if res.StatusCode != c.status {
				t.Errorf("status %d, want %d", res.StatusCode, c.status)
			}
			for _, s := range c.has {
				if !strings.Contains(body, s) {
					t.Errorf("page lacks %q:\n%s", s, body)
				}
			}
			for _, s := range c.hasNot {
				if strings.Contains(body, s) {
					t.Errorf("page shows %q", s)
				}
			}
			res, body = f.do("GET", c.url, "", "Accept", "application/json", "Authorization", "Bearer "+c.user)
			for _, s := range c.hasNot {
				if strings.Contains(body, s) {
					t.Errorf("a program sees %q", s)
				}
			}
			var e struct {
				Error struct{ Reason, Message string }
			}
			if err := json.Unmarshal([]byte(body), &e); err != nil || e.Error.Reason == "" || res.StatusCode != c.status {
				t.Errorf("a program receives %d %q", res.StatusCode, body)
			}
		})
	}

	t.Run("component is silent", func(t *testing.T) {
		f.store.set(base, rev)
		f.do("GET", app+"/", "") // without events, a failed request is what notices the new host
		f.pool["host.a"] = host{addr: func(core.EnvID, string, int) (string, bool) { return "", false }}
		if res, body := f.do("GET", app+"/", "", "Accept", html); res.StatusCode != 502 || !strings.Contains(body, "gate_way") || !strings.Contains(body, "/environments/shop/logs?component=gate_way") {
			t.Errorf("%d %s", res.StatusCode, body)
		}
	})
}

func TestStartButton(t *testing.T) {
	f := setup(t)
	env, rev := environment()
	env.Goal, env.State = core.GoalStopped, core.StateStopped
	f.store.set(env, rev)
	const form = "application/x-www-form-urlencoded"
	post := func(headers ...string) *http.Response {
		res, _ := f.do("POST", app+"/.bento/start", "to=%2Forders", append(headers, "Content-Type", form, "Accept", html)...)
		return res
	}

	if res := post("Cookie", "session=anna", "Origin", "http://app-evil.envs.example.test"); res.StatusCode != 403 {
		t.Errorf("another environment's page: %d", res.StatusCode)
	}
	if res := post("Cookie", "session=anna", "Sec-Fetch-Site", "same-site"); res.StatusCode != 403 {
		t.Errorf("a sibling site: %d", res.StatusCode)
	}
	// Not a redirect: browsers would apply the page's form-action policy to it.
	if res := post("Origin", app); res.StatusCode != 401 {
		t.Errorf("signed out: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	if res, _ := f.do("GET", app+"/.bento/start?to=%2Forders", ""); res.StatusCode != 302 || res.Header.Get("Location") != "/challenge?return_to="+app+"/orders" {
		t.Errorf("sign-in link: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	if res, _ := f.do("GET", app+"/.bento/start?to=%2Forders", "", "Cookie", "session=anna"); res.StatusCode != 303 || res.Header.Get("Location") != "/orders" {
		t.Errorf("sign-in link while signed in: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	// Branch code sees what its visitors send to the platform's authentication
	// service, and could use it on another environment.
	f.auth.Edge = map[string]core.Identity{"captured": {Kind: core.IdentityUser, ID: "anna"}}
	if res := post("Authorization", "Bearer captured", "Origin", app); res.StatusCode != 401 {
		t.Errorf("a credential of an environment: %d", res.StatusCode)
	}
	if res, body := f.do("GET", app+"/", "", "Accept", html, "Authorization", "Bearer captured"); res.StatusCode != 503 || strings.Contains(body, "<form") || !strings.Contains(body, "/.bento/start?to=") {
		t.Errorf("the page of a stopped environment: %d %s", res.StatusCode, body)
	}
	if len(f.started) != 0 {
		t.Fatalf("started by %v", f.started)
	}
	if res := post("Cookie", "session=anna", "Origin", app); res.StatusCode != 303 || res.Header.Get("Location") != "/orders" {
		t.Errorf("signed in: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	if len(f.started) != 1 || f.started[0].ID != "anna" {
		t.Errorf("started by %v", f.started)
	}
	res, _ := f.do("POST", app+"/.bento/start", "to=%2F%2Fevil.test", "Content-Type", form, "Cookie", "session=anna", "Origin", app)
	if res.Header.Get("Location") != "/" {
		t.Errorf("redirect to %q", res.Header.Get("Location"))
	}
	f.startErr = core.Errorf(core.ReasonForbidden, "an agent changes only environments it created")
	if res := post("Cookie", "session=anna", "Origin", app); res.StatusCode != 403 {
		t.Errorf("refused start: %d", res.StatusCode)
	}
}

// asleep makes the environment one that Bento stopped because nobody used it.
func (f *fixture) asleep() (core.Environment, core.Revision) {
	env, rev := environment()
	env.Goal, env.State, env.Asleep, env.Applied.StartedRev, env.Revision = core.GoalStopped, core.StateStopped, true, 0, 1
	f.store.set(env, rev)
	return env, rev
}

func TestAVisitWakesAnEnvironment(t *testing.T) {
	var f *fixture
	f = setup(t, func(d *proxy.Deps) {
		d.Start = func(_ context.Context, actor core.Identity, _ string, _ bool) (core.ChangeResult, error) {
			if f.startErr != nil {
				return core.ChangeResult{}, f.startErr
			}
			f.started = append(f.started, actor)
			e, rev := environment()
			e.State, e.Applied.StartedRev, e.Revision = core.StateRequested, 0, 1
			f.store.set(e, rev)
			return core.ChangeResult{}, nil
		}
	})
	env, rev := f.asleep()

	for name, h := range map[string][]string{
		"a program":  {"Accept", "application/json"},
		"a prefetch": {"Accept", html, "Sec-Purpose", "prefetch;prerender"},
		"a frame":    {"Accept", html, "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "iframe"},
		"a script":   {"Accept", html, "Sec-Fetch-Mode", "cors"},
	} {
		if res, _ := f.do("GET", app+"/", "", append(h, "Cookie", "session=anna")...); res.StatusCode != 503 || len(f.started) != 0 {
			t.Fatalf("%s: %d, started by %v", name, res.StatusCode, f.started)
		}
	}

	// Signed out: to the sign-in once, then a page instead of a circle.
	res, _ := f.do("GET", app+"/orders?a=1", "", "Accept", html)
	if res.StatusCode != 302 || res.Header.Get("Location") != "/challenge?return_to="+app+"/orders?a=1" || len(res.Cookies()) != 1 {
		t.Fatalf("signed out: %d %v", res.StatusCode, res.Header)
	}
	asked := res.Cookies()[0]
	if res, body := f.do("GET", app+"/", "", "Accept", html, "Cookie", asked.Name+"="+asked.Value); res.StatusCode != 503 || !strings.Contains(body, "shop is asleep") || !strings.Contains(body, "Sign in to start it") {
		t.Errorf("signed out again: %d %s", res.StatusCode, body)
	}

	f.startErr = core.Errorf(core.ReasonForbidden, "an agent changes only environments it created")
	if res, body := f.do("GET", app+"/", "", "Accept", html, "Cookie", "session=anna"); res.StatusCode != 403 || !strings.Contains(body, "an agent changes only") || strings.Contains(body, "http-equiv") {
		t.Errorf("not a member: %d %s", res.StatusCode, body)
	}
	f.startErr = nil

	res, body := f.do("GET", app+"/orders", "", "Accept", html, "Cookie", "session=anna")
	if res.StatusCode != 503 || len(f.started) != 1 || f.started[0].ID != "anna" {
		t.Fatalf("a visit: %d, started by %v", res.StatusCode, f.started)
	}
	for _, s := range []string{"shop is starting", `id="box"`, "<script>", `<noscript><meta http-equiv="refresh"`} {
		if !strings.Contains(body, s) {
			t.Errorf("the page lacks %q", s)
		}
	}
	csp := res.Header.Get("Content-Security-Policy")
	_, script, _ := strings.Cut(body, "<script>")
	script, _, _ = strings.Cut(script, "</script>")
	sum := sha256.Sum256([]byte(script))
	if !strings.Contains(csp, "script-src 'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'") || !strings.Contains(csp, "connect-src 'self'") {
		t.Errorf("the policy does not allow the script: %s", csp)
	}

	// Somebody pressed stop: only the button starts it.
	env.Asleep = false
	f.store.set(env, rev)
	if res, body := f.do("GET", app+"/", "", "Accept", html, "Cookie", "session=anna"); res.StatusCode != 503 || len(f.started) != 1 || !strings.Contains(body, "Start environment") {
		t.Errorf("stopped by a person: %d, started %d times", res.StatusCode, len(f.started))
	}
}

// observed is a pool whose host reports the state of the containers.
type observed struct {
	pool
	state *core.ProjectState
}

func (o observed) Observed(core.HostID, core.EnvID) (core.ProjectState, bool) { return *o.state, true }

func TestTheBoxFillsUntilTheEnvironmentIsReady(t *testing.T) {
	report := &core.ProjectState{Containers: []core.ContainerState{{Service: "api", State: "running", Health: "healthy"}}}
	f := setup(t, func(d *proxy.Deps) { d.Pool = observed{d.Pool.(pool), report} })
	env, rev := f.asleep()
	progress := func(url string, headers ...string) auth.Progress {
		t.Helper()
		res, body := f.do("GET", url+"/.bento/status", "", headers...)
		var p auth.Progress
		if err := json.Unmarshal([]byte(body), &p); err != nil || res.StatusCode != 200 {
			t.Fatalf("%d %s", res.StatusCode, body)
		}
		return p
	}
	states := func(p auth.Progress) string { return strings.Join(p.Cells, " ") }
	anna := []string{"Cookie", "session=anna"}

	env.Goal, env.State = core.GoalRunning, core.StateMigrating
	f.store.set(env, rev)
	// The report is still about the containers from before the stop.
	if p := progress(app, anna...); p.Over || p.Step != "Updating the databases" || states(p) != "waiting waiting waiting" {
		t.Errorf("migrating: %+v", p)
	}
	env.State, env.Applied.StartedRev = core.StateStarting, 1
	f.store.set(env, rev)
	report.Containers = append(report.Containers, core.ContainerState{Service: "gate_way", State: "running", Health: "starting"})
	if p := progress(app, anna...); p.Over || p.Step != "Waiting for admin and gate_way" || states(p) != "ready starting waiting" {
		t.Errorf("starting: %+v", p)
	}
	report.Containers[0].State = core.Asleep // the next request wakes it, so nobody waits for it here
	if p := progress(app); p.Step != "Starting the services" || states(p) != "ready starting waiting" {
		t.Errorf("a stranger sees %+v", p)
	}
	if res, _ := f.do("GET", admin+"/.bento/status", ""); res.StatusCode != 401 {
		t.Errorf("a stranger at an address for signed-in people: %d", res.StatusCode)
	}
	// Half an application is no use to people; programs decide for themselves.
	if res, body := f.do("GET", app+"/", "", "Accept", html); res.StatusCode != 503 || !strings.Contains(body, `id="box"`) {
		t.Errorf("a person while it starts: %d", res.StatusCode)
	}
	if res, _ := f.do("GET", app+"/", ""); res.StatusCode != 200 {
		t.Errorf("a program while it starts: %d", res.StatusCode)
	}
	env.State = core.StateReady
	f.store.set(env, rev)
	if res, body := f.do("GET", app+"/", "", "Accept", html); res.StatusCode != 200 || body != "backend /" {
		t.Errorf("ready: %d %s", res.StatusCode, body)
	}
	if p := progress(app, anna...); !p.Over || !p.Ready || p.Title != "shop is ready" || states(p) != "ready ready ready" {
		t.Errorf("ready: %+v", p)
	}
	// An update leaves the old containers running, so nobody waits.
	env.State = core.StateStarting
	f.store.set(env, rev)
	if res, _ := f.do("GET", app+"/", "", "Accept", html); res.StatusCode != 200 {
		t.Errorf("during an update: %d", res.StatusCode)
	}
}

func TestWebSocketAndStreaming(t *testing.T) {
	f := setup(t)
	release := make(chan struct{})
	f.backend = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stream" {
			_, _ = io.WriteString(w, "first\n")
			_ = http.NewResponseController(w).Flush()
			<-release
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		kind, msg, err := c.Read(r.Context())
		if err == nil {
			_ = c.Write(r.Context(), kind, append([]byte("echo "), msg...))
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, n, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, n, f.front.Listener.Addr().String())
	}}}
	c, _, err := websocket.Dial(ctx, "ws://app-shop.envs.example.test/ws", &websocket.DialOptions{HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	if err := c.Write(ctx, websocket.MessageText, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if _, msg, err := c.Read(ctx); err != nil || string(msg) != "echo hello" {
		t.Fatalf("%q %v", msg, err)
	}

	res, err := client.Get(app + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if line, err := bufio.NewReader(res.Body).ReadString('\n'); err != nil || line != "first\n" {
		t.Fatalf("%q %v", line, err)
	}
	close(release)
}

// A stopping server cancels its requests, but their browsers still listen.
func TestAnInterruptedRequestIsNoSuccess(t *testing.T) {
	f := setup(t)
	requests, end := context.WithCancel(t.Context())
	f.backend = func(_ http.ResponseWriter, r *http.Request) {
		end()
		<-r.Context().Done()
	}
	f.front = httptest.NewUnstartedServer(f.proxy)
	f.front.Config.BaseContext = func(net.Listener) context.Context { return requests }
	f.front.Start()
	defer f.front.Close()
	if res, body := f.do("GET", app+"/", ""); res.StatusCode != http.StatusBadGateway {
		t.Errorf("%d %q", res.StatusCode, body)
	}
}

func TestRoutesFollowTheStore(t *testing.T) {
	f := setup(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() { done <- f.proxy.Run(ctx) }()
	send := func(ev core.Event) { // the second send is received after the first was handled
		f.store.events <- ev
		f.store.events <- core.Event{}
	}
	f.do("GET", app+"/", "")
	env, rev := environment()
	rev.Number, rev.Descriptors = 2, map[string]core.Descriptor{"web": {Expose: &core.Expose{Name: "app", Port: 80, Auth: core.AuthSelf}}}
	env.Applied.StartedRev = 2
	f.store.set(env, rev)
	send(core.Event{Env: env.ID})
	f.do("GET", app+"/", "")
	if last := f.streams[len(f.streams)-1]; last != "k3f9q2 web 80" {
		t.Errorf("stream %q", last)
	}

	// The name moves to a new environment before the old one's last event is read.
	old := env
	old.State, old.Goal = core.StateDestroying, core.GoalDestroyed
	env2, rev2 := environment()
	env2.ID, rev2.Env = "zzzzz1", "zzzzz1"
	f.store.set(env2, rev2)
	send(core.Event{Env: env2.ID})
	f.store.set(old)
	send(core.Event{Env: old.ID})
	f.do("GET", app+"/", "")
	if last := f.streams[len(f.streams)-1]; last != "zzzzz1 gate_way 8080" {
		t.Errorf("while the old one is torn down: stream %q", last)
	}
	old.State = core.StateDestroyed
	f.store.set(old)
	send(core.Event{Env: old.ID, State: core.StateDestroyed, EnvName: "shop"})
	f.do("GET", app+"/", "")
	if last := f.streams[len(f.streams)-1]; last != "zzzzz1 gate_way 8080" {
		t.Errorf("stream %q", last)
	}
	f.store.mu.Lock()
	f.store.reads = 0
	f.store.mu.Unlock()
	for range 5 {
		f.do("GET", app+"/", "")
	}
	if f.store.reads != 0 {
		t.Errorf("%d reads of the store for a known route", f.store.reads)
	}
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
}

func TestRequestsAreCounted(t *testing.T) {
	f := setup(t)
	f.do("GET", app+"/", "")
	f.do("GET", app+"/", "")
	f.do("GET", admin+"/", "") // refused at the edge, never reached the environment
	want := "# HELP bento_proxy_requests_total Requests to environments, by environment and status class.\n# TYPE bento_proxy_requests_total counter\nbento_proxy_requests_total{class=\"2xx\",env=\"shop\"} 2\n"
	if err := testutil.GatherAndCompare(f.registry, strings.NewReader(want)); err != nil {
		t.Error(err)
	}
}

func TestLastUsed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &memory{envs: map[core.EnvID]core.Environment{}, revs: map[string]core.Revision{}, events: make(chan core.Event)}
		env, rev := environment()
		store.set(env, rev)
		runner := host{addr: func(core.EnvID, string, int) (string, bool) { return "", false }}
		p := proxy.New(proxy.Deps{Config: &config.Config{BaseDomain: "envs.example.test", ControlHost: "bento.envs.example.test"}, Store: store,
			Pool: pool{"host.a": runner}, Auth: &apitest.Auth{Users: users}, Metrics: prometheus.NewRegistry()})
		ctx, cancel := context.WithCancel(t.Context())
		go func() { _ = p.Run(ctx) }()
		start := time.Now()
		request := func(target string) {
			req := httptest.NewRequest("GET", target, nil)
			p.ServeHTTP(httptest.NewRecorder(), req)
		}
		lastUsed := func() time.Duration {
			e, _ := store.Environment(ctx, env.ID)
			if e.LastUsed.IsZero() {
				return -1
			}
			return e.LastUsed.Sub(start)
		}
		request(admin + "/") // refused at the edge
		time.Sleep(90 * time.Second)
		if lastUsed() != -1 {
			t.Error("a refused request counts as use")
		}
		for range 100 {
			request(app + "/")
		}
		version := func() int64 { e, _ := store.Environment(ctx, env.ID); return e.Version }
		before := version()
		time.Sleep(time.Minute)
		if got := lastUsed(); got != 90*time.Second {
			t.Errorf("last used after %s", got)
		}
		if writes := version() - before; writes != 1 {
			t.Errorf("%d writes for one minute", writes)
		}
		time.Sleep(time.Hour)
		if got := lastUsed(); got != 90*time.Second {
			t.Errorf("an idle environment was used after %s", got)
		}
		request(app + "/")
		cancel()
		synctest.Wait()
		if got := lastUsed(); got < time.Hour {
			t.Errorf("the last use is lost at shutdown: %s", got)
		}
	})
}

// Browser tests call the public address like a visitor does.
func TestRequestsDuringAnAutomaticRunAreNoUse(t *testing.T) {
	const minute = time.Minute
	for name, c := range map[string]struct {
		run      core.JobRun // its times are set below
		from, to time.Duration
		requests []time.Duration
		want     time.Duration // -1 for never
	}{
		"a run goes on while they are written":  {core.JobRun{Automatic: true}, 20 * time.Second, 10 * minute, []time.Duration{30 * time.Second, 50 * time.Second, 3 * minute}, -1},
		"a run ended before they are written":   {core.JobRun{Automatic: true}, 20 * time.Second, 40 * time.Second, []time.Duration{30 * time.Second}, -1},
		"a person came before the run":          {core.JobRun{Automatic: true}, 20 * time.Second, 40 * time.Second, []time.Duration{10 * time.Second, 30 * time.Second}, 10 * time.Second},
		"a person came after the run":           {core.JobRun{Automatic: true}, 20 * time.Second, 40 * time.Second, []time.Duration{30 * time.Second, 45 * time.Second}, 45 * time.Second},
		"a run that a person started is a use":  {core.JobRun{}, 20 * time.Second, 10 * minute, []time.Duration{30 * time.Second}, 30 * time.Second},
		"a person comes long after a night run": {core.JobRun{Automatic: true}, 20 * time.Second, 40 * time.Second, []time.Duration{30 * time.Second, 2 * time.Hour}, 2 * time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := &memory{envs: map[core.EnvID]core.Environment{}, revs: map[string]core.Revision{}, events: make(chan core.Event)}
				env, rev := environment()
				store.set(env, rev)
				p := proxy.New(proxy.Deps{Config: &config.Config{BaseDomain: "envs.example.test", ControlHost: "bento.envs.example.test"}, Store: store,
					Pool: pool{}, Auth: &apitest.Auth{Users: users}, Metrics: prometheus.NewRegistry()})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go func() { _ = p.Run(ctx) }()
				start := time.Now()
				at := func(d time.Duration, do func()) { time.AfterFunc(d, do) }
				record := func(finished *time.Time) {
					store.mu.Lock()
					defer store.mu.Unlock()
					c.run.StartedAt, c.run.FinishedAt = start.Add(c.from), finished
					store.runs = []core.JobRun{c.run}
				}
				at(c.from, func() { record(nil) })
				at(c.to, func() { now := time.Now(); record(&now) })
				for _, d := range c.requests {
					at(d, func() { p.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", app+"/", nil)) })
				}
				time.Sleep(3 * time.Hour)
				e, _ := store.Environment(ctx, env.ID)
				got := time.Duration(-1)
				if !e.LastUsed.IsZero() {
					got = e.LastUsed.Sub(start)
				}
				if got != c.want {
					t.Errorf("last used after %s, want %s", got, c.want)
				}
			})
		})
	}
}

func TestProbe(t *testing.T) {
	f := setup(t)
	env, rev := environment()
	expose := *rev.Descriptors["gate_way"].Expose
	var seen *http.Request
	status := http.StatusInternalServerError
	f.backend = func(w http.ResponseWriter, r *http.Request) { seen = r; w.WriteHeader(status) }

	if err := f.proxy.Probe(t.Context(), env, "gate_way", expose); err != nil {
		t.Errorf("an answer of the component is an answer: %v", err)
	}
	if seen == nil || seen.Host != "app-shop.envs.example.test" || seen.Header.Get("X-Forwarded-Proto") != "http" {
		t.Errorf("the component saw %+v", seen)
	}

	refused := func(name string, reason core.Reason, component string, x core.Expose) {
		t.Helper()
		if err := f.proxy.Probe(t.Context(), env, component, x); !core.IsReason(err, reason) {
			t.Errorf("%s: %v", name, err)
		}
	}
	refused("no route", core.ReasonRouteFailed, "gate_way", core.Expose{Name: "other", Port: 80})
	refused("another component's route", core.ReasonRouteFailed, "api", expose)
	f.pool["host.a"] = host{addr: func(core.EnvID, string, int) (string, bool) { return "", false }}
	env.Applied.StartedRev = 2 // new containers, new connections
	rev.Number = 2
	f.store.set(env, rev)
	refused("the gate refuses", core.ReasonRouteFailed, "gate_way", expose)
	delete(f.pool, "host.a")
	refused("host gone", core.ReasonRunnerUnavailable, "gate_way", expose)
	env.Goal, env.State = core.GoalStopped, core.StateStopped
	f.store.set(env)
	refused("stopped", core.ReasonRouteFailed, "gate_way", expose)
}

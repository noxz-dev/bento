// Package proxy is the one public entrance: it hands the control hostname to the
// API and dashboard, and every environment hostname through the runner's
// connection to a component of that environment.
package proxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"bento/internal/api/wire"
	"bento/internal/auth"
	"bento/internal/config"
	"bento/internal/core"
)

const (
	dialTimeout  = 10 * time.Second
	reloadEvery  = 30 * time.Second
	lastUsedStep = time.Minute
	usedApart    = time.Second // of two requests that are closer only the first is kept
	clockSkew    = 5 * time.Second
	runsRead     = 20 // the newest runs of an environment; more do not fit into lastUsedStep
)

// Store is the part of core.Store the proxy needs.
type Store interface {
	Environments(ctx context.Context, includeDestroyed bool) ([]core.Environment, error)
	Environment(ctx context.Context, id core.EnvID) (core.Environment, error)
	EnvironmentByName(ctx context.Context, name string) (core.Environment, error)
	Revision(ctx context.Context, id core.EnvID, number int) (core.Revision, error)
	UpdateEnvironment(ctx context.Context, id core.EnvID, fn func(e *core.Environment) (*core.Revision, []core.Event, error)) (core.Environment, error)
	JobRuns(ctx context.Context, env core.EnvID, limit int) ([]core.JobRun, error)
	Subscribe(ctx context.Context) <-chan core.Event
}

// Authenticator also tells credentials of Bento itself apart from those of the
// platform, which every environment receives from its visitors.
type Authenticator interface {
	core.Authenticator
	AuthenticateBento(r *http.Request) (core.Identity, bool, error)
}

type Deps struct {
	Config *config.Config
	Store  Store
	Pool   core.RunnerPool
	Auth   Authenticator
	// Control serves the control hostname; api.New builds it.
	Control http.Handler
	// Start is Operations.Start, for visits to a stopped environment.
	Start   func(ctx context.Context, actor core.Identity, env string, dryRun bool) (core.ChangeResult, error)
	Metrics prometheus.Registerer
	Log     *slog.Logger
}

type Proxy struct {
	Deps
	sites    auth.Sites
	table    *table
	reverse  *httputil.ReverseProxy
	origin   *http.CrossOriginProtection
	requests *prometheus.CounterVec

	mu   sync.Mutex
	used map[core.EnvID][]time.Time // oldest first, not written to the store yet
}

func New(d Deps) *Proxy {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	p := &Proxy{Deps: d, sites: auth.SitesOf(d.Config), table: newTable(d.Store), origin: http.NewCrossOriginProtection(), used: map[core.EnvID][]time.Time{},
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "bento_proxy_requests_total", Help: "Requests to environments, by environment and status class."}, []string{"env", "class"})}
	d.Metrics.MustRegister(p.requests)
	p.reverse = &httputil.ReverseProxy{
		Rewrite: p.rewrite,
		Transport: &http.Transport{
			DialContext: p.dial, DisableCompression: true,
			MaxIdleConnsPerHost: 16, IdleConnTimeout: 30 * time.Second,
		},
		FlushInterval: -1, // server-sent events and streamed answers arrive as they are written
		ModifyResponse: func(res *http.Response) error {
			if res.StatusCode == http.StatusSwitchingProtocols && !isWebSocket(res.Request) {
				return errors.New("the component switched protocols without being asked")
			}
			auth.StripSetCookies(res.Header)
			if p.wantsBar(res.Request.Context().Value(targetKey{}).(target).in) {
				addBar(res)
			}
			p.count(res.Request.Context().Value(targetKey{}).(target).env.Name, res.StatusCode)
			return nil
		},
		ErrorHandler: p.unreachable,
		ErrorLog:     slog.NewLogLogger(slog.DiscardHandler, slog.LevelDebug), // unreachable reports what matters
	}
	return p
}

// Run keeps the routes current and writes LastUsed until ctx ends.
func (p *Proxy) Run(ctx context.Context) error {
	events := p.Store.Subscribe(ctx)
	if err := p.table.all(ctx); err != nil {
		return err
	}
	reload := time.NewTicker(reloadEvery) // a slow reader of the subscription misses events
	defer reload.Stop()
	flush := time.NewTicker(lastUsedStep)
	defer flush.Stop()
	for {
		var err error
		select {
		case <-ctx.Done():
			last, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			p.flushUsed(last)
			return nil
		case ev, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			if ev.Env != "" {
				err = p.table.changed(ctx, ev.Env)
			}
			if ev.State == core.StateDestroyed {
				p.requests.DeletePartialMatch(prometheus.Labels{"env": ev.EnvName})
			}
		case <-reload.C:
			err = p.table.all(ctx)
		case <-flush.C:
			p.flushUsed(ctx)
		}
		if err != nil && ctx.Err() == nil {
			p.Log.ErrorContext(ctx, "routes not updated", "error", err)
		}
	}
}

// touch counts a request as use. Only the start of a request does: a connection
// that stays open keeps no environment awake.
func (p *Proxy) touch(id core.EnvID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now, times := time.Now(), p.used[id]
	if n := len(times); n == 0 || now.Sub(times[n-1]) >= usedApart {
		p.used[id] = append(times, now)
	}
}

func (p *Proxy) flushUsed(ctx context.Context) {
	p.mu.Lock()
	used := p.used
	p.used = map[core.EnvID][]time.Time{}
	p.mu.Unlock()
	for id, times := range used {
		at, ok := p.lastUse(ctx, id, times)
		if !ok {
			continue
		}
		_, err := p.Store.UpdateEnvironment(ctx, id, func(e *core.Environment) (*core.Revision, []core.Event, error) {
			if !at.After(e.LastUsed) {
				return nil, nil, core.ErrNoChange
			}
			e.LastUsed = at
			return nil, nil, nil
		})
		if err != nil && !core.IsReason(err, core.ReasonNotFound) {
			p.Log.ErrorContext(ctx, "last use not stored", "env", id, "error", err)
		}
	}
}

// lastUse is the last request that no automatic test can have sent. A test that
// calls the public address looks like a visitor, so requests during its run do not
// count, whoever sent them. It asks when they were sent and not what runs now,
// because the run may be over by the time they are written.
func (p *Proxy) lastUse(ctx context.Context, id core.EnvID, times []time.Time) (time.Time, bool) {
	runs, err := p.Store.JobRuns(ctx, id, runsRead)
	if err != nil {
		// Without the runs every request counts: too long awake is better than stopped in use.
		p.Log.ErrorContext(ctx, "job runs not read, so requests of tests count as use", "env", id, "error", err)
	}
	for _, at := range slices.Backward(times) {
		if !slices.ContainsFunc(runs, func(j core.JobRun) bool { return j.Automatic && during(j, at) }) {
			return at, true
		}
	}
	return time.Time{}, false
}

// during: the start of a finished run comes from the clock of its host.
func during(j core.JobRun, at time.Time) bool {
	return at.After(j.StartedAt.Add(-clockSkew)) && (j.FinishedAt == nil || !at.After(*j.FinishedAt))
}

func (p *Proxy) count(env string, status int) {
	p.requests.WithLabelValues(env, strconv.Itoa(status/100)+"xx").Inc()
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host := auth.Hostname(r)
	if p.sites.IsControl(host) {
		p.Control.ServeHTTP(w, r)
		return
	}
	if expose, env, ok := p.sites.Environment(host); ok {
		p.environment(w, r, expose, env)
		return
	}
	if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" { // probes often use the address of the server
		p.Control.ServeHTTP(w, r)
		return
	}
	p.answer(w, r, http.StatusMisdirectedRequest, core.Errorf(core.ReasonNotFound, "this server does not know the hostname %q", host),
		auth.Page{Title: "Unknown hostname", Lead: "This server is Bento, but it does not know " + host + ".",
			Links: []auth.Link{{Text: "Open the dashboard", URL: p.sites.URL(r, p.sites.Control, "/")}}})
}

func (p *Proxy) environment(w http.ResponseWriter, r *http.Request, expose, name string) {
	s, ok := p.table.cached(name)
	rt, routed := s.routes[expose]
	if !ok || !routed || s.cold || !s.forwards() {
		var err error
		if s, err = p.table.fresh(r.Context(), name); err != nil && !core.IsReason(err, core.ReasonNotFound) {
			p.Log.ErrorContext(r.Context(), "route not read", "env", name, "error", err)
			p.refuse(w, r, err)
			return
		}
		rt, routed = s.routes[expose]
	}
	if !routed {
		p.unknown(w, r, s, name)
		return
	}

	if path := r.URL.Path; strings.HasPrefix(path, auth.EnvPath) {
		if path == startPath {
			p.start(w, r, name)
			return
		}
		if path == auth.ProgressPath {
			p.progress(w, r, s, rt)
			return
		}
		if path == barScript || path == barFacts {
			p.bar(w, r, s, expose)
			return
		}
		p.Auth.Routes().ServeHTTP(w, r)
		return
	}
	if rt.auth != core.AuthSelf && !rt.isPublic(r.URL.EscapedPath()) {
		if _, ok := p.identify(w, r, p.sites.URL(r, auth.Hostname(r), r.URL.RequestURI())); !ok {
			return
		}
		if !p.sentBy(r, name) {
			p.refuse(w, r, core.Errorf(core.ReasonForbidden, "a page outside this environment sent this request"))
			return
		}
	}
	if s.env.Goal == core.GoalStopped && s.env.Asleep && isVisit(r) {
		p.wake(w, r, s)
		return
	}
	if !s.forwards() || s.cold && isNavigation(r) {
		p.status(w, r, s)
		return
	}
	if !isWebSocket(r) {
		r.Header.Del("Upgrade") // HTTP lets a server ignore it
	}
	p.touch(s.env.ID)
	// The deadlines of the server protect the API. An environment may stream for hours.
	out := http.NewResponseController(w)
	_ = out.SetReadDeadline(time.Time{})
	_ = out.SetWriteDeadline(time.Time{})
	p.reverse.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), targetKey{}, target{s, rt, r})))
}

// identify answers the request itself unless it comes from a person or an agent.
func (p *Proxy) identify(w http.ResponseWriter, r *http.Request, returnTo string) (core.Identity, bool) {
	id, ok, err := p.Auth.Authenticate(r)
	switch {
	case err != nil:
		p.Log.WarnContext(r.Context(), "edge authentication failed", "error", err)
		p.refuse(w, r, err)
	case !ok && isNavigation(r):
		p.Auth.Challenge(w, r, returnTo)
	case !ok:
		p.refuse(w, r, core.Errorf(core.ReasonUnauthorized, "sign in to Bento to open this environment"))
	case id.Kind != core.IdentityUser && id.Kind != core.IdentityAgent:
		p.refuse(w, r, core.Errorf(core.ReasonForbidden, "a token of kind %q may not open environments", id.Kind))
	default:
		return id, true
	}
	return core.Identity{}, false
}

// sentBy tells whether a request that a session cookie may have signed in was
// made for the environment. Environments are sibling sites, so SameSite cookies
// do not keep the page of one from writing into another as its visitor. A page
// cannot send a bearer token without asking the other site first.
func (p *Proxy) sentBy(r *http.Request, env string) bool {
	if _, bearer := auth.BearerToken(r); bearer {
		return true
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		if !isWebSocket(r) {
			return true
		}
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, ok := p.sites.ReturnTo(r, origin)
		if !ok {
			return false
		}
		_, from, ok := p.sites.Environment(u.Hostname())
		return ok && from == env
	}
	site := r.Header.Get("Sec-Fetch-Site")
	return site == "" || site == "same-origin" || site == "none"
}

func isWebSocket(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

type (
	targetKey struct{}
	target    struct {
		site
		route
		in *http.Request // as the browser sent it
	}
)

// address names a component of one started revision, so that connections to
// replaced containers are not used again. The transport passes it to dial.
func (t target) address() string {
	return net.JoinHostPort(fmt.Sprintf("%s.%s.%d.%s", t.component, t.env.ID, t.env.Applied.StartedRev, t.env.Host), strconv.Itoa(t.port))
}

func (p *Proxy) dial(ctx context.Context, _, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	part := strings.SplitN(host, ".", 4)
	number, err := strconv.Atoi(port)
	if len(part) != 4 || err != nil {
		return nil, fmt.Errorf("malformed address %q", addr)
	}
	runner, ok := p.Pool.Runner(core.HostID(part[3]))
	if !ok {
		return nil, core.Errorf(core.ReasonRunnerUnavailable, "the host %s is not connected", part[3])
	}
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	return runner.OpenStream(ctx, core.EnvID(part[1]), part[0], number)
}

func (p *Proxy) rewrite(pr *httputil.ProxyRequest) {
	out, t := pr.Out, pr.In.Context().Value(targetKey{}).(target)
	out.URL.Scheme, out.URL.Host = "http", t.address()
	out.URL.RawQuery = pr.In.URL.RawQuery // exactly as sent; Bento bases no decision on it
	out.Host = pr.In.Host                 // services build links and check origins with their public name
	if p.wantsBar(pr.In) {
		out.Header.Del("Accept-Encoding") // the bar is appended to plain text
	}
	auth.StripCredentials(out.Header)
	maps.DeleteFunc(out.Header, func(k string, _ []string) bool { return strings.HasPrefix(k, "X-Bento-") || k == "X-Real-Ip" })
	pr.SetXForwarded()
	out.Header.Set("X-Forwarded-Proto", p.sites.Scheme)
	if ip, _, err := net.SplitHostPort(pr.In.RemoteAddr); err == nil {
		out.Header.Set("X-Real-IP", ip)
	}
}

// unreachable runs when no answer came back from the component.
func (p *Proxy) unreachable(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, context.Canceled) && r.Context().Err() != nil {
		// Without a status a browser that still listens, because Bento stops, would read success.
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	t := r.Context().Value(targetKey{}).(target)
	p.Log.DebugContext(r.Context(), "environment did not answer", "env", t.env.ID, "component", t.component, "error", err)
	s := t.site
	if now, err := p.table.fresh(r.Context(), t.env.Name); err == nil {
		s = now
	}
	if s.forwards() && s.env.State.Settled() && s.env.State != core.StateFailed {
		p.silent(w, r, s, t.route, err)
		return
	}
	p.status(w, r, s)
}

func (p *Proxy) refuse(w http.ResponseWriter, r *http.Request, err error) {
	body := wire.Of(err)
	p.answer(w, r, body.Reason.Info().HTTP, err, auth.Page{Title: "This environment cannot be opened", Lead: body.Message, Text: body.Hint})
}

func isNavigation(r *http.Request) bool {
	mode := r.Header.Get("Sec-Fetch-Mode")
	return wantsHTML(r) && r.Method == http.MethodGet && r.Header.Get("Upgrade") == "" && (mode == "" || mode == "navigate")
}

// isVisit: somebody opens an address. A frame, or a browser that loads a page in
// case it is wanted, is none.
func isVisit(r *http.Request) bool {
	dest := r.Header.Get("Sec-Fetch-Dest")
	return isNavigation(r) && (dest == "" || dest == "document") && r.Header.Get("Sec-Purpose") == "" && r.Header.Get("Purpose") == ""
}

func wantsHTML(r *http.Request) bool { return strings.Contains(r.Header.Get("Accept"), "text/html") }

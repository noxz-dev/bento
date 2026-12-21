package auth

import (
	"crypto/sha256"
	"encoding/json"
	"io"
	"maps"
	"mime"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"bento/internal/core"
)

const (
	sharedCallback  = "/auth/shared/callback"
	authorizeMaxAge = 30 * time.Second
	authorizeCached = 10_000
)

// shared asks the platform's own authentication service, the catalog entry
// auth.service names.
//
// Bento calls GET <service><shared.authorize> with the headers of the original
// request, without Bento's own cookies and tokens, the way nginx does for
// auth_request. It adds X-Original-Method, X-Original-URL, X-Forwarded-Host,
// X-Forwarded-Proto and, for an environment's hostname, X-Bento-Environment.
//
// Expected answers:
//
//	2xx       signed in. Either a JSON body {"email": "...", "name": "...", "roles": ["..."]}
//	          or the headers X-Auth-Request-Email, X-Auth-Request-Preferred-Username and
//	          X-Auth-Request-Groups (comma separated), as oauth2-proxy sends them.
//	3xx, 401, 403  not signed in
//	other     the service is down; the request is refused with shared_server_down
//
// A browser without a session goes to <shared.sign_in>?return_to=<address>. The
// address is always https://<control host>/auth/shared/callback?state=..., so the
// service has one address to allow. It must come back with a credential that its
// authorize path accepts: a cookie that is sent to the control hostname, or a
// ticket parameter, which Bento passes on as Authorization: Bearer <ticket>.
type shared struct {
	*Service
	central func() core.Catalog
	address func(string, core.Descriptor) string
	http    *http.Client

	mu    sync.Mutex
	known map[[32]byte]knownIdentity
}

type knownIdentity struct {
	id    core.Identity
	until time.Time
}

func newShared(s *Service, o Options) *shared {
	client := *o.HTTP
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	m := &shared{Service: s, central: o.Central, address: o.SharedURL, http: &client, known: map[[32]byte]knownIdentity{}}
	if m.address == nil {
		m.address = m.publishedAddress
	}
	return m
}

func (m *shared) publishedAddress(name string, d core.Descriptor) string {
	if d.Shared.URL != "" {
		return d.Shared.URL
	}
	host := m.cfg.Shared.Bind
	if host == "" {
		host = "172.17.0.1"
		if runtime.GOOS == "darwin" {
			host = "127.0.0.1"
		}
	}
	port := d.Shared.Port
	if p := m.cfg.Shared.Ports[name][port]; p != 0 {
		port = p
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(port))
}

func (m *shared) descriptor() (core.Descriptor, error) {
	d, ok := m.central().Components[m.cfg.Auth.Service]
	if !ok || d.Shared == nil || d.Shared.Authorize == "" {
		return d, core.Errorf(core.ReasonCatalogInvalid, "auth.service %q must be a shared service with an authorize path in the central catalog", m.cfg.Auth.Service)
	}
	return d, nil
}

func (m *shared) register(mux *http.ServeMux) { mux.HandleFunc("GET "+sharedCallback, m.callback) }

func (m *shared) begin(w http.ResponseWriter, r *http.Request, returnTo string) {
	if id, ok, err := m.authorize(r, ""); err == nil && ok {
		m.openSession(w, r, id, sessionTTL, returnTo)
		return
	}
	d, err := m.descriptor()
	if err != nil {
		m.fail(w, r, err)
		return
	}
	target, err := url.Parse(d.Shared.SignIn)
	if err != nil || target.Host == "" {
		m.fail(w, r, core.Errorf(core.ReasonCatalogInvalid, "the shared service %q has no sign_in address", m.cfg.Auth.Service))
		return
	}
	f, err := m.startFlow(w, returnTo)
	if err != nil {
		m.fail(w, r, err)
		return
	}
	q := target.Query()
	q.Set("return_to", m.URL(r, m.Control, sharedCallback+"?state="+f.State))
	target.RawQuery = q.Encode()
	http.Redirect(w, r, target.String(), http.StatusFound)
}

func (m *shared) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f, ok := m.finishFlow(w, r, q.Get("state"))
	if !ok {
		writeExpired(w)
		return
	}
	id, ok, err := m.authorize(r, q.Get("ticket"))
	if err == nil && !ok { // sending the browser back would loop
		err = core.Errorf(core.ReasonUnauthorized, "the authentication service did not confirm the sign-in")
	}
	if err != nil {
		m.fail(w, r, err)
		return
	}
	m.openSession(w, r, id, sessionTTL, f.ReturnTo)
}

// hopHeaders and body headers describe the original connection, not this call.
var hopHeaders = []string{"Connection", "Upgrade", "Keep-Alive", "Te", "Trailer", "Transfer-Encoding", "Content-Length", "Content-Type",
	"Expect", "Proxy-Authorization", "Proxy-Connection", "Accept-Encoding", "Range", "If-None-Match", "If-Modified-Since", "If-Match", "If-Range", "If-Unmodified-Since"}

func (m *shared) authorize(r *http.Request, ticket string) (core.Identity, bool, error) {
	h := r.Header.Clone()
	StripCredentials(h)
	if ticket != "" {
		h.Set("Authorization", "Bearer "+ticket)
	}
	if h.Get("Authorization") == "" && h.Get("Cookie") == "" {
		return core.Identity{}, false, nil
	}
	_, env, _ := m.Environment(Hostname(r))
	key := sha256.Sum256([]byte(strings.Join([]string{h.Get("Authorization"), h.Get("Cookie"), env}, "\x00")))
	if id, ok := m.remembered(key); ok {
		return id, true, nil
	}

	d, err := m.descriptor()
	if err != nil {
		return core.Identity{}, false, err
	}
	for _, name := range hopHeaders {
		h.Del(name)
	}
	maps.DeleteFunc(h, func(k string, _ []string) bool {
		return strings.HasPrefix(k, "X-Bento-") || strings.HasPrefix(k, "X-Forwarded-") || strings.HasPrefix(k, "X-Original-")
	})
	h.Set("X-Original-Method", r.Method)
	h.Set("X-Original-Url", m.URL(r, Hostname(r), r.URL.RequestURI()))
	h.Set("X-Forwarded-Host", r.Host)
	h.Set("X-Forwarded-Proto", m.Scheme)
	if env != "" {
		h.Set("X-Bento-Environment", env)
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, strings.TrimSuffix(m.address(m.cfg.Auth.Service, d), "/")+d.Shared.Authorize, nil)
	if err != nil {
		return core.Identity{}, false, core.Wrap(core.ReasonCatalogInvalid, err, "the address of the authentication service is not valid")
	}
	req.Header = h
	res, err := m.http.Do(req)
	if err != nil {
		return core.Identity{}, false, core.Wrap(core.ReasonSharedServerDown, err, "the authentication service does not answer")
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode >= 300 && res.StatusCode < 400, res.StatusCode == http.StatusUnauthorized, res.StatusCode == http.StatusForbidden:
		return core.Identity{}, false, nil
	case res.StatusCode < 200 || res.StatusCode >= 300:
		return core.Identity{}, false, core.Errorf(core.ReasonSharedServerDown, "the authentication service answered with status %d", res.StatusCode)
	}
	id, err := m.parse(res)
	if err != nil {
		return core.Identity{}, false, err
	}
	m.remember(key, id)
	return id, true, nil
}

func (m *shared) parse(res *http.Response) (core.Identity, error) {
	email, name := res.Header.Get("X-Auth-Request-Email"), res.Header.Get("X-Auth-Request-Preferred-Username")
	var roles []string
	for role := range strings.SplitSeq(res.Header.Get("X-Auth-Request-Groups"), ",") {
		roles = append(roles, strings.TrimSpace(role))
	}
	if kind, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type")); kind == "application/json" {
		var body struct {
			Email string     `json:"email"`
			Name  string     `json:"name"`
			Roles stringList `json:"roles"`
		}
		if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&body); err == nil && body.Email != "" {
			email, name, roles = body.Email, body.Name, body.Roles
		}
	}
	if email == "" {
		return core.Identity{}, core.Errorf(core.ReasonSharedServerDown, "the authentication service accepted the request but named no e-mail address")
	}
	return m.user(email, name, roles), nil
}

// A page load is dozens of requests with the same credentials, so a positive
// answer is reused for a moment.
func (m *shared) remembered(key [32]byte) (core.Identity, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k, ok := m.known[key]
	return k.id, ok && time.Now().Before(k.until)
}

func (m *shared) remember(key [32]byte, id core.Identity) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	if len(m.known) >= authorizeCached {
		maps.DeleteFunc(m.known, func(_ [32]byte, k knownIdentity) bool { return !now.Before(k.until) })
	}
	if len(m.known) < authorizeCached {
		m.known[key] = knownIdentity{id, now.Add(authorizeMaxAge)}
	}
}

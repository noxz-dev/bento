package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"bento/internal/catalog"
	"bento/internal/core"
	"bento/internal/urls"
)

const (
	sharedCallback  = "/auth/shared/callback"
	authorizeMaxAge = 30 * time.Second
	authorizeCached = 10_000
)

// shared asks the platform's own authentication service, the catalog entry
// auth.service names. It does so in two places that never mix, because branch
// code sees the credentials of everybody who opens its environment:
//
//   - On an environment's hostname, GET <service><shared.authorize> decides who
//     sends a request.
//   - On the control hostname nothing but Bento's own sessions and tokens counts.
//     A session begins with a one-time ticket that the service issued for this
//     very sign-in, exchanged with POST <service><shared.redeem>.
//
// docs/ARCHITECTURE.md describes both calls, "Shared authentication service".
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

func newShared(s *Service, central func() core.Catalog) *shared {
	return &shared{Service: s, central: central, address: s.cfg.Shared.ServiceURL, known: map[[32]byte]knownIdentity{}, http: &http.Client{
		Timeout: 10 * time.Second, Transport: urls.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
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
	cat := m.central()
	if err := catalog.CheckSignIn(m.cfg.Auth.Service, cat); err != nil {
		m.fail(w, r, err)
		return
	}
	target, _ := url.Parse(cat.Components[m.cfg.Auth.Service].Shared.SignIn) // CheckSignIn has parsed it
	f, err := m.startFlow(w, returnTo)
	if err != nil {
		m.fail(w, r, err)
		return
	}
	q := target.Query()
	q.Set("return_to", m.returnAddress(r, f))
	target.RawQuery = q.Encode()
	http.Redirect(w, r, target.String(), http.StatusFound)
}

// returnAddress is what a ticket is issued for. The state in it is known only to
// the browser that began the sign-in, so a ticket works for that browser alone.
func (m *shared) returnAddress(r *http.Request, f flow) string {
	return m.URL(r, m.Control, sharedCallback+"?state="+f.State)
}

func (m *shared) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f, ok := m.finishFlow(w, r, q.Get("state"))
	if !ok {
		writeExpired(w, "/auth/login")
		return
	}
	id, ok, err := m.redeem(r.Context(), q.Get("ticket"), m.returnAddress(r, f))
	if err == nil && !ok { // sending the browser back would loop
		err = core.Errorf(core.ReasonUnauthorized, "the authentication service did not confirm the sign-in")
	}
	if err == nil {
		id, err = m.admit(r.Context(), id)
	}
	if err != nil {
		m.fail(w, r, err)
		return
	}
	m.openSession(w, r, id, sessionTTL, f.ReturnTo)
}

func (m *shared) redeem(ctx context.Context, ticket, returnTo string) (core.Identity, bool, error) {
	if ticket == "" {
		return core.Identity{}, false, nil
	}
	d, err := m.descriptor()
	if err != nil {
		return core.Identity{}, false, err
	}
	body, _ := json.Marshal(map[string]string{"ticket": ticket, "return_to": returnTo})
	req, err := m.request(ctx, http.MethodPost, d, d.Shared.Redeem, bytes.NewReader(body))
	if err != nil {
		return core.Identity{}, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	return m.identify(req)
}

// hopHeaders and body headers describe the original connection, not this call.
var hopHeaders = []string{"Connection", "Upgrade", "Keep-Alive", "Te", "Trailer", "Transfer-Encoding", "Content-Length", "Content-Type",
	"Expect", "Proxy-Authorization", "Proxy-Connection", "Accept-Encoding", "Range", "If-None-Match", "If-Modified-Since", "If-Match", "If-Range", "If-Unmodified-Since"}

// authorize asks who sends a request to an environment, the way nginx does for
// auth_request.
func (m *shared) authorize(r *http.Request, env string) (core.Identity, bool, error) {
	h := r.Header.Clone()
	StripCredentials(h)
	if h.Get("Authorization") == "" && h.Get("Cookie") == "" {
		return core.Identity{}, false, nil
	}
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
	h.Set(core.EnvHeader, env)
	req, err := m.request(r.Context(), http.MethodGet, d, d.Shared.Authorize, nil)
	if err != nil {
		return core.Identity{}, false, err
	}
	req.Header = h
	id, ok, err := m.identify(req)
	if ok {
		m.remember(key, id)
	}
	return id, ok, err
}

func (m *shared) request(ctx context.Context, method string, d core.Descriptor, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(m.address(m.cfg.Auth.Service, d), "/")+path, body)
	if err != nil {
		return nil, core.Wrap(core.ReasonCatalogInvalid, err, "the address of the authentication service is not valid")
	}
	return req, nil
}

// identify sends a question to the service. ok is false when it says nobody.
func (m *shared) identify(req *http.Request) (core.Identity, bool, error) {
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
	return id, err == nil, err
}

func (m *shared) parse(res *http.Response) (core.Identity, error) {
	email, name := res.Header.Get("X-Auth-Request-Email"), res.Header.Get("X-Auth-Request-Preferred-Username")
	var roles []string
	for role := range strings.SplitSeq(res.Header.Get("X-Auth-Request-Groups"), ",") {
		roles = append(roles, strings.TrimSpace(role))
	}
	var unread error
	if kind, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type")); kind == "application/json" {
		var body struct {
			Email string     `json:"email"`
			Name  string     `json:"name"`
			Roles stringList `json:"roles"`
		}
		if unread = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&body); unread == nil && body.Email != "" {
			email, name, roles = body.Email, body.Name, body.Roles
		}
	}
	switch {
	case email == "" && unread != nil:
		return core.Identity{}, core.Wrap(core.ReasonSharedServerDown, unread, "the answer of the authentication service cannot be read")
	case email == "":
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

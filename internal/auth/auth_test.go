package auth_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/auth"
	"bento/internal/auth/authtest"
	"bento/internal/config"
	"bento/internal/core"
)

const (
	control = "https://bento.example.test"
	envA    = "https://app-a.envs.example.test"
	envB    = "https://app-b.envs.example.test"
)

func testConfig(t *testing.T) *config.Config {
	cfg := &config.Config{BaseDomain: "envs.example.test", ControlHost: "bento.example.test", DataDir: t.TempDir()}
	cfg.ApplyDefaults(t.TempDir())
	return cfg
}

func newService(t *testing.T, cfg *config.Config, change ...func(*auth.Options)) (*auth.Service, *authtest.Store) {
	t.Helper()
	store := authtest.NewStore()
	o := auth.Options{Config: cfg, Store: store}
	for _, f := range change {
		f(&o)
	}
	s, err := auth.New(o)
	if err != nil {
		t.Fatal(err)
	}
	return s, store
}

// browser keeps cookies per hostname and follows redirects only when told to.
type browser struct {
	t       *testing.T
	jar     http.CookieJar
	handler http.Handler
}

func newBrowser(t *testing.T, h http.Handler) *browser {
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &browser{t, jar, h}
}

func (b *browser) do(req *http.Request) *http.Response {
	b.t.Helper()
	for _, c := range b.jar.Cookies(req.URL) {
		req.AddCookie(c)
	}
	req.Host = req.URL.Host
	rec := httptest.NewRecorder()
	b.handler.ServeHTTP(rec, req)
	res := rec.Result()
	for _, c := range res.Cookies() {
		if c.Domain != "" || !c.Secure || !c.HttpOnly || c.Path != "/" || !strings.HasPrefix(c.Name, "__Host-") {
			b.t.Errorf("cookie %q is not a secure host-only cookie: %v", c.Name, c)
		}
	}
	b.jar.SetCookies(req.URL, res.Cookies())
	return res
}

func (b *browser) get(u string) *http.Response {
	b.t.Helper()
	return b.do(httptest.NewRequest("GET", u, nil))
}

func (b *browser) post(u string, form url.Values, origin string) *http.Response {
	b.t.Helper()
	req := httptest.NewRequest("POST", u, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", origin)
	return b.do(req)
}

func location(t *testing.T, res *http.Response) string {
	t.Helper()
	l := res.Header.Get("Location")
	if l == "" {
		t.Fatalf("status %d without a redirect", res.StatusCode)
	}
	return l
}

// site is the auth service as the proxy uses it: every hostname, with a
// challenge for requests that carry no session.
func site(s *auth.Service) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/auth/") || strings.HasPrefix(r.URL.Path, auth.EnvPath) {
			s.Routes().ServeHTTP(w, r)
			return
		}
		id, ok, err := s.Authenticate(r)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if !ok {
			s.Challenge(w, r, r.URL.String())
			return
		}
		_ = json.NewEncoder(w).Encode(id)
	})
}

func whoami(t *testing.T, res *http.Response) core.Identity {
	t.Helper()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("not signed in: status %d, location %q", res.StatusCode, res.Header.Get("Location"))
	}
	var id core.Identity
	if err := json.NewDecoder(res.Body).Decode(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func signInAsAdmin(t *testing.T, cfg *config.Config, b *browser) {
	t.Helper()
	link, err := auth.CreateAdminLink(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if res := b.get(link); res.StatusCode != http.StatusOK {
		t.Fatalf("admin link page: %d", res.StatusCode)
	}
	u, _ := url.Parse(link)
	res := b.post(control+"/auth/admin", u.Query(), control)
	if got := location(t, res); got != control+"/" {
		t.Fatalf("after the admin link: %q", got)
	}
}

func TestAdminLinkWorksOnce(t *testing.T) {
	cfg := testConfig(t)
	s, _ := newService(t, cfg)
	link, err := auth.CreateAdminLink(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(link, control+"/auth/admin?token=") {
		t.Fatalf("link %q", link)
	}
	u, _ := url.Parse(link)
	raw, err := os.ReadFile(cfg.DataDir + "/admin-link.json")
	if err != nil || strings.Contains(string(raw), u.Query().Get("token")) {
		t.Fatalf("the data directory must hold the hash only: %s %v", raw, err)
	}

	first, second := newBrowser(t, site(s)), newBrowser(t, site(s))
	first.get(link)
	first.get(link) // a preview does not use the link up
	if res := second.post(control+"/auth/admin", url.Values{"token": {"bento_guess"}}, control); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a guess was answered with %d", res.StatusCode)
	}
	first.post(control+"/auth/admin", u.Query(), control)
	if id := whoami(t, first.get(control+"/x")); !id.Admin || id.Kind != core.IdentityUser {
		t.Fatalf("identity %+v", id)
	}
	if res := second.post(control+"/auth/admin", u.Query(), control); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("second use was answered with %d", res.StatusCode)
	}
}

func TestEnvironmentGetsItsOwnSession(t *testing.T) {
	cfg := testConfig(t)
	s, _ := newService(t, cfg)
	b := newBrowser(t, site(s))
	signInAsAdmin(t, cfg, b)

	toControl := location(t, b.get(envA+"/orders?page=2"))
	if !strings.HasPrefix(toControl, control+"/auth/env?") {
		t.Fatalf("challenge leads to %q", toControl)
	}
	toEnv := location(t, b.get(toControl))
	if !strings.HasPrefix(toEnv, envA+"/.bento/auth?") {
		t.Fatalf("code leads to %q", toEnv)
	}

	stranger := newBrowser(t, site(s))
	if res := stranger.get(toEnv); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("another browser used the code: %d", res.StatusCode)
	}
	if res := b.get(strings.Replace(toEnv, envA, envB, 1)); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("the code worked on another hostname: %d", res.StatusCode)
	}
	if got := location(t, b.get(toEnv)); got != "/orders?page=2" {
		t.Fatalf("return to %q", got)
	}
	if id := whoami(t, b.get(envA+"/orders")); !id.Admin {
		t.Fatalf("identity %+v", id)
	}
	if res := b.get(toEnv); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("the code worked twice: %d", res.StatusCode)
	}

	// The cookie of one hostname is worth nothing on another one.
	envURL, _ := url.Parse(envA)
	for _, target := range []string{envB + "/", control + "/"} {
		req := httptest.NewRequest("GET", target, nil)
		for _, c := range b.jar.Cookies(envURL) {
			req.AddCookie(c)
		}
		if _, ok, err := s.Authenticate(req); ok || err != nil {
			t.Errorf("the session of %s was accepted on %s (%v)", envA, target, err)
		}
	}

	if res := b.post(control+"/auth/logout", nil, control); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("sign out: %d", res.StatusCode)
	}
	if res := b.get(envA + "/"); res.StatusCode != http.StatusFound {
		t.Fatalf("the environment's session outlived the sign-out: %d", res.StatusCode)
	}
}

func TestSessionsAndCodesExpire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testConfig(t)
		s, store := newService(t, cfg)
		b := newBrowser(t, site(s))
		signInAsAdmin(t, cfg, b)
		code := location(t, b.get(location(t, b.get(envA+"/"))))
		time.Sleep(2 * time.Minute)
		if res := b.get(code); res.StatusCode != http.StatusBadRequest {
			t.Fatalf("an old code was answered with %d", res.StatusCode)
		}
		whoami(t, b.get(control+"/"))
		time.Sleep(31 * 24 * time.Hour)
		if _, ok, _ := s.Authenticate(withCookies(b, control+"/")); ok {
			t.Fatal("the session never expires")
		}
		signInAsAdmin(t, cfg, newBrowser(t, site(s)))
		if left, _ := store.Tokens(t.Context()); len(left) != 1 {
			t.Fatalf("expired tokens stay in the store: %d", len(left))
		}
	})
}

func withCookies(b *browser, target string) *http.Request {
	req := httptest.NewRequest("GET", target, nil)
	for _, c := range b.jar.Cookies(req.URL) {
		req.AddCookie(c)
	}
	return req
}

func TestReturnAddressStaysInsideTheInstallation(t *testing.T) {
	s, _ := newService(t, testConfig(t))
	r := httptest.NewRequest("GET", control+"/", nil)
	for raw, want := range map[string]string{
		"/environments/a?x=1":                          control + "/environments/a?x=1",
		envA + "/orders":                               envA + "/orders",
		control + "/audit":                             control + "/audit",
		"":                                             "",
		"//evil.test/":                                 "",
		"https://evil.test/":                           "",
		"http://app-a.envs.example.test/":              "",
		"https://envs.example.test.evil.test/":         "",
		"https://evilenvs.example.test/":               "",
		"https://x.app-a.envs.example.test/":           "",
		"https://app-a.envs.example.test:8443/":        "",
		"https://user@app-a.envs.example.test/":        "",
		"https://evil.test\\@app-a.envs.example.test/": "",
		"javascript:alert(1)":                          "",
		"/\\evil.test":                                 "",
		"/\tevil":                                      "",
	} {
		u, ok := s.ReturnTo(r, raw)
		got := ""
		if ok {
			got = u.String()
		}
		if got != want {
			t.Errorf("ReturnTo(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestSignInReturnsHomeForForeignAddresses(t *testing.T) {
	cfg := testConfig(t)
	s, _ := newService(t, cfg)
	b := newBrowser(t, site(s))
	signInAsAdmin(t, cfg, b)
	if got := location(t, b.get(control+"/auth/login?next=https://evil.test/")); got != control+"/" {
		t.Errorf("signed-in user is sent to %q", got)
	}
	if res := b.get(control + "/auth/env?state=" + strings.Repeat("a", 43) + "&return_to=https://evil.test/"); res.StatusCode != http.StatusBadRequest {
		t.Errorf("a code was issued for a foreign host: %d", res.StatusCode)
	}
	forged, _ := url.Parse(location(t, b.get(location(t, b.get(envA+"/")))))
	q := forged.Query()
	q.Set("to", "//evil.test/")
	forged.RawQuery = q.Encode()
	if page := text(t, newBrowser(t, site(s)).get(forged.String())); strings.Contains(page, "evil.test") {
		t.Errorf("the page of an expired sign-in links to a foreign address:\n%s", page)
	}
	if got := location(t, b.get(forged.String())); got != "/" {
		t.Errorf("a code leads to %q", got)
	}
}

func addToken(t *testing.T, store *authtest.Store, purpose string, id core.Identity, ttl time.Duration) string {
	t.Helper()
	secret, err := auth.NewSecret(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	end := time.Now().Add(ttl)
	if err := store.SaveToken(t.Context(), core.Token{ID: secret[6:18], Hash: core.HashToken(secret), Identity: id, Purpose: purpose, ExpiresAt: &end}); err != nil {
		t.Fatal(err)
	}
	return secret
}

func TestBearerTokens(t *testing.T) {
	s, store := newService(t, testConfig(t))
	agent := core.Identity{Kind: core.IdentityAgent, ID: "review-bot", Admin: true}
	runner := core.Identity{Kind: core.IdentityRunner, ID: "host-1"}
	addUser(t, store, "anna@example.test", core.RoleAdmin)
	user := core.Identity{Kind: core.IdentityUser, ID: "anna@example.test", Admin: true}
	for _, c := range []struct {
		name, token string
		ok, admin   bool
	}{
		{"login", addToken(t, store, "login", user, time.Hour), true, true},
		{"agent never admin", addToken(t, store, "agent", agent, time.Hour), true, false},
		{"expired", addToken(t, store, "agent", agent, -time.Second), false, false},
		{"runner", addToken(t, store, "runner", runner, time.Hour), false, false},
		{"join", addToken(t, store, "join", runner, time.Hour), false, false},
		{"session", addToken(t, store, "session", user, time.Hour), false, false},
		{"unknown", "bento_nothing", false, false},
		{"foreign", "eyJhbGciOi", false, false},
	} {
		for _, host := range []string{control, envA} {
			req := httptest.NewRequest("GET", host+"/", nil)
			req.Header.Set("Authorization", "Bearer "+c.token)
			id, ok, err := s.Authenticate(req)
			if err != nil || ok != c.ok || id.Admin != c.admin {
				t.Errorf("%s on %s: %+v, ok %v, err %v", c.name, host, id, ok, err)
			}
		}
	}
	if _, err := s.Tokens.Runner(t.Context(), addToken(t, store, "agent", runner, time.Hour)); !core.IsReason(err, core.ReasonUnauthorized) {
		t.Errorf("an agent token was accepted for a runner: %v", err)
	}
	if id, err := s.Tokens.Runner(t.Context(), addToken(t, store, "runner", core.Identity{Kind: core.IdentityRunner, ID: "h2"}, time.Hour)); err != nil || id.ID != "h2" {
		t.Errorf("runner token: %+v %v", id, err)
	}
}

func TestCommandLineLogin(t *testing.T) {
	cfg := testConfig(t)
	s, _ := newService(t, cfg)
	b := newBrowser(t, site(s))
	signInAsAdmin(t, cfg, b)
	const verifier, redirect = "a-long-random-verifier", "http://127.0.0.1:49152/callback"
	params := url.Values{"redirect_uri": {redirect}, "state": {"st"}, "code_challenge": {auth.CodeChallenge(verifier)}, "device": {"laptop"}}

	page := b.get(control + "/auth/cli?" + params.Encode())
	if page.StatusCode != http.StatusOK || !strings.Contains(page.Header.Get("Content-Security-Policy"), "form-action 'self' http://127.0.0.1:49152") {
		t.Fatalf("confirmation page: %d, %q", page.StatusCode, page.Header.Get("Content-Security-Policy"))
	}
	if res := b.post(control+"/auth/cli", params, envA); res.StatusCode != http.StatusForbidden {
		t.Fatalf("an environment's page confirmed the login: %d", res.StatusCode)
	}
	back, err := url.Parse(location(t, b.post(control+"/auth/cli", params, control)))
	if err != nil || !strings.HasPrefix(back.String(), redirect+"?") || back.Query().Get("state") != "st" {
		t.Fatalf("redirect %v, %v", back, err)
	}

	redeem := func(verifier string) (int, auth.LoginResponse) {
		body, _ := json.Marshal(auth.LoginRequest{Code: back.Query().Get("code"), Verifier: verifier})
		req := httptest.NewRequest("POST", control+"/auth/token", strings.NewReader(string(body)))
		rec := httptest.NewRecorder()
		s.Routes().ServeHTTP(rec, req)
		var out auth.LoginResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	if code, _ := redeem("another verifier"); code != http.StatusUnauthorized {
		t.Fatalf("the code worked without the verifier: %d", code)
	}
	code, login := redeem(verifier)
	if code != http.StatusOK || !login.Identity.Admin || login.ExpiresAt.Before(time.Now()) {
		t.Fatalf("login: %d %+v", code, login)
	}
	if code, _ := redeem(verifier); code != http.StatusUnauthorized {
		t.Fatalf("the code worked twice: %d", code)
	}
	req := httptest.NewRequest("GET", control+"/", nil)
	req.Header.Set("Authorization", "Bearer "+login.Token)
	if id, ok, err := s.Authenticate(req); !ok || err != nil || id.ID != "admin" {
		t.Fatalf("token: %+v %v %v", id, ok, err)
	}

	for _, bad := range []string{"https://evil.test/callback", "http://evil.test:80/callback", "http://127.0.0.1/callback", "http://localhost.evil.test:1/callback", "http://127.0.0.1:1/other"} {
		p := url.Values{"redirect_uri": {bad}, "state": {"st"}, "code_challenge": {auth.CodeChallenge(verifier)}}
		if res := b.get(control + "/auth/cli?" + p.Encode()); res.StatusCode != http.StatusBadRequest {
			t.Errorf("redirect address %q: status %d", bad, res.StatusCode)
		}
	}
}

func TestStripCredentials(t *testing.T) {
	h := http.Header{}
	h.Add("Cookie", `__Host-bento_session=bento_x; theme="dark; sid=1`)
	h.Add("Cookie", `bento_session=y;__Host-bento_signin_abc=z; other=2; __Host-bento_state=s`)
	h.Set("Authorization", "bearer bento_secret")
	auth.StripCredentials(h)
	if got := h.Values("Cookie"); len(got) != 1 || got[0] != `theme="dark; sid=1; other=2` {
		t.Errorf("cookies %q", got)
	}
	if h.Get("Authorization") != "" {
		t.Errorf("authorization %q", h.Get("Authorization"))
	}
	h = http.Header{"Authorization": {"Bearer bento_secret", "Bearer eyJhbGciOi"}, "Cookie": {"__Host-bento_session=x"}}
	auth.StripCredentials(h)
	if _, ok := h["Cookie"]; ok || !slices.Equal(h["Authorization"], []string{"Bearer eyJhbGciOi"}) {
		t.Errorf("headers %v", h)
	}
}

func TestStripSetCookies(t *testing.T) {
	h := http.Header{"Set-Cookie": {
		"__Host-bento_session=evil; Path=/; Secure",
		"sid=1; Domain=.envs.example.test; Path=/; HttpOnly",
		"own=2; Domain=app-a.envs.example.test",
		"parent=4; domain=example.test; Secure",
		"space=5; Domain =envs.example.test; Path=/",
		"tab=6; Domain\t=envs.example.test",
		"plain=3",
	}}
	auth.StripSetCookies(h)
	want := []string{"sid=1; Path=/; HttpOnly", "own=2", "parent=4; Secure", "space=5; Path=/", "tab=6", "plain=3"}
	if got := h.Values("Set-Cookie"); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got %q", got)
	}
}

var hiddenRE = regexp.MustCompile(`value="([^"]*)"`)

func TestPagesEscapeWhatTheyShow(t *testing.T) {
	rec := httptest.NewRecorder()
	auth.WritePage(rec, 200, auth.Page{Title: `<script>alert(1)</script>`, Links: []auth.Link{{Text: "x", URL: "javascript:alert(1)"}},
		Form: &auth.Form{Action: "/a", Button: "Go", Fields: map[string]string{"token": `"><script>`}}})
	body := rec.Body.String()
	if strings.Contains(body, "<script>") || strings.Contains(body, `href="javascript:`) || len(hiddenRE.FindStringSubmatch(body)) == 0 {
		t.Errorf("page not escaped:\n%s", body)
	}
}

func TestLocalRunnerIsAdoptedOnce(t *testing.T) {
	cfg := testConfig(t)
	s, store := newService(t, cfg)
	if err := auth.AdoptLocalRunner(t.Context(), cfg, store); err != nil {
		t.Fatalf("nothing to adopt: %v", err)
	}
	var tokens []string
	for range 2 { // installing again replaces the token
		token, err := auth.CreateLocalRunner(cfg, "server-1")
		if err != nil {
			t.Fatal(err)
		}
		if err := auth.AdoptLocalRunner(t.Context(), cfg, store); err != nil {
			t.Fatal(err)
		}
		tokens = append(tokens, token)
	}
	if id, err := s.Tokens.Runner(t.Context(), tokens[1]); err != nil || id.ID != "server-1" {
		t.Errorf("%+v %v", id, err)
	}
	if _, err := s.Tokens.Runner(t.Context(), tokens[0]); err == nil {
		t.Error("the replaced token still works")
	}
	if tok, err := store.TokenByHash(t.Context(), core.HashToken(tokens[1])); err != nil || !tok.Platform {
		t.Errorf("the installer's own runner is not the platform host: %+v %v", tok, err)
	}
}

// brokenTokens cannot look up what a cookie holds.
type brokenTokens struct{ *authtest.Store }

func (brokenTokens) TokenByHash(context.Context, string) (core.Token, error) {
	return core.Token{}, errors.New("disk I/O error")
}

func TestSignInSaysWhenTheSessionCannotBeRead(t *testing.T) {
	cfg := testConfig(t)
	s, store := newService(t, cfg)
	b := newBrowser(t, s.Routes())
	signInAsAdmin(t, cfg, b)
	broken, _ := newService(t, cfg, func(o *auth.Options) { o.Store = brokenTokens{store} })
	b.handler = broken.Routes()
	if res := b.get(control + "/auth/login"); res.StatusCode != http.StatusInternalServerError {
		t.Errorf("status %d, location %q", res.StatusCode, res.Header.Get("Location"))
	}
}

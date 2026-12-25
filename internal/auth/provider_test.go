package auth_test

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc/oidctest"

	"bento/internal/auth"
	"bento/internal/config"
	"bento/internal/core"
)

// identityProvider answers the code exchange with the claims a test sets, after
// checking what a real provider checks.
type identityProvider struct {
	*httptest.Server
	claims    map[string]any
	challenge string
}

func newIdentityProvider(t *testing.T) *identityProvider {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &identityProvider{}
	discovery := &oidctest.Server{PublicKeys: []oidctest.PublicKey{{PublicKey: key.Public(), KeyID: "k", Algorithm: "RS256"}}}
	mux := http.NewServeMux()
	mux.Handle("/", discovery)
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		if auth.CodeChallenge(r.FormValue("code_verifier")) != p.challenge || r.FormValue("code") != "good" {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		raw, _ := json.Marshal(p.claims)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "a", "token_type": "Bearer", "id_token": oidctest.SignIDToken(key, "k", "RS256", string(raw))})
	})
	p.Server = httptest.NewServer(mux)
	t.Cleanup(p.Close)
	discovery.SetIssuer(p.URL)
	return p
}

func TestOpenIDConnect(t *testing.T) {
	idp := newIdentityProvider(t)
	secretFile := t.TempDir() + "/secret"
	if err := os.WriteFile(secretFile, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(t)
	cfg.Auth = config.Auth{Kind: "oidc", Issuer: idp.URL, ClientID: "bento", ClientSecretFile: secretFile, AdminRole: "bento-admin", Admins: []string{"Boss@example.test"}}
	s, store := newService(t, cfg)

	begin := func(b *browser, start string) url.Values {
		t.Helper()
		u, err := url.Parse(location(t, b.get(start)))
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		if q.Get("redirect_uri") != control+"/auth/callback" || q.Get("code_challenge_method") != "S256" || q.Get("nonce") == "" {
			t.Fatalf("authorization request %v", q)
		}
		idp.challenge = q.Get("code_challenge")
		idp.claims = map[string]any{"iss": idp.URL, "aud": "bento", "sub": "1", "nonce": q.Get("nonce"), "exp": time.Now().Add(time.Hour).Unix(),
			"email": "Anna@Example.test", "name": "Anna"}
		return q
	}
	callback := func(b *browser, state string) *http.Response {
		t.Helper()
		return b.get(control + "/auth/callback?code=good&state=" + url.QueryEscape(state))
	}

	t.Run("signs in and returns", func(t *testing.T) {
		b := newBrowser(t, site(s))
		q := begin(b, control+"/environments/a")
		if got := location(t, callback(b, q.Get("state"))); got != control+"/environments/a" {
			t.Fatalf("returned to %q", got)
		}
		if id := whoami(t, b.get(control+"/")); id.ID != "anna@example.test" || id.Admin || id.Name != "Anna" {
			t.Fatalf("identity %+v", id)
		}
	})
	t.Run("environment hostname uses the same redirect address", func(t *testing.T) {
		b := newBrowser(t, site(s))
		toControl := location(t, b.get(envA+"/orders"))
		q := begin(b, toControl)
		again := location(t, callback(b, q.Get("state")))
		if got := location(t, b.get(location(t, b.get(again)))); got != "/orders" {
			t.Fatalf("returned to %q", got)
		}
		whoami(t, b.get(envA+"/orders"))
	})
	for name, change := range map[string]func(){
		"role as list":   func() { idp.claims["roles"] = []string{"x", "bento-admin"} },
		"role as string": func() { idp.claims["roles"] = "bento-admin" },
		"group":          func() { idp.claims["groups"] = []string{"bento-admin"} },
		"listed e-mail":  func() { idp.claims["email"] = "boss@example.test" },
	} {
		t.Run("admin by "+name, func(t *testing.T) {
			b := newBrowser(t, site(s))
			q := begin(b, control+"/")
			change()
			callback(b, q.Get("state"))
			if id := whoami(t, b.get(control+"/")); !id.Admin {
				t.Fatalf("identity %+v", id)
			}
		})
	}
	for name, change := range map[string]func(){
		"other nonce":      func() { idp.claims["nonce"] = "other" },
		"other audience":   func() { idp.claims["aud"] = "other" },
		"other issuer":     func() { idp.claims["iss"] = "https://evil.test" },
		"expired":          func() { idp.claims["exp"] = time.Now().Add(-time.Hour).Unix() },
		"unverified email": func() { idp.claims["email_verified"] = false },
		"no email":         func() { delete(idp.claims, "email") },
		"other challenge":  func() { idp.challenge = "x" },
	} {
		t.Run("refuses "+name, func(t *testing.T) {
			b := newBrowser(t, site(s))
			q := begin(b, control+"/")
			change()
			if res := callback(b, q.Get("state")); res.StatusCode < 400 {
				t.Fatalf("status %d", res.StatusCode)
			}
			if res := b.get(control + "/"); res.StatusCode != http.StatusFound {
				t.Fatalf("signed in anyway: %d", res.StatusCode)
			}
		})
	}
	t.Run("only invited people", func(t *testing.T) {
		if err := auth.SetInvitedOnly(t.Context(), store, true); err != nil {
			t.Fatal(err)
		}
		defer auth.SetInvitedOnly(t.Context(), store, false)
		enter := func(email string) *http.Response {
			b := newBrowser(t, site(s))
			q := begin(b, control+"/")
			idp.claims["email"] = email
			return callback(b, q.Get("state"))
		}
		if res := enter("eve@example.test"); res.StatusCode != http.StatusForbidden {
			t.Errorf("a stranger: %d", res.StatusCode)
		}
		addUser(t, store, "carl@example.test", core.RoleUser)
		for _, known := range []string{"carl@example.test", "anna@example.test", "boss@example.test"} {
			if res := enter(known); res.StatusCode >= 400 {
				t.Errorf("%s: %d", known, res.StatusCode)
			}
		}
		_, _ = store.UpdateUser(t.Context(), "carl@example.test", func(u *core.User, _ bool) error { u.Blocked = true; return nil })
		if res := enter("carl@example.test"); res.StatusCode != http.StatusForbidden {
			t.Errorf("a blocked person: %d", res.StatusCode)
		}
	})
	t.Run("state belongs to one browser", func(t *testing.T) {
		attacker, victim := newBrowser(t, site(s)), newBrowser(t, site(s))
		q := begin(attacker, control+"/")
		if res := callback(victim, q.Get("state")); res.StatusCode != http.StatusBadRequest {
			t.Fatalf("status %d", res.StatusCode)
		}
	})
}

func TestIdentityProviderDown(t *testing.T) {
	cfg := testConfig(t)
	cfg.Auth = config.Auth{Kind: "oidc", Issuer: "http://127.0.0.1:1", ClientID: "bento"}
	s, _ := newService(t, cfg)
	if res := newBrowser(t, site(s)).get(control + "/"); res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status %d", res.StatusCode)
	}
}

// signInService is a platform's authentication service: it accepts the
// credentials of its environments at /authorize, and at /redeem one ticket for
// the address it was issued for.
type signInService struct {
	*httptest.Server
	calls   int
	last    http.Header
	tickets map[string]string // ticket -> return address it was issued for
}

func newSignInService(t *testing.T) *signInService {
	p := &signInService{tickets: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /authorize", func(w http.ResponseWriter, r *http.Request) {
		p.calls++
		p.last = r.Header.Clone()
		switch r.Header.Get("Authorization") {
		case "Bearer json":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write([]byte(`{"email":"Anna@example.test","name":"Anna","roles":["bento-admin"]}`))
		case "Bearer unreadable":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"email":"ada@example.test","roles":[{"name":"dev"}]}`))
		case "Bearer headers":
			w.Header().Set("Content-Type", "application/json") // of an empty body
			w.Header().Set("X-Auth-Request-Email", "ben@example.test")
			w.Header().Set("X-Auth-Request-Groups", "dev, bento-admin")
		case "Bearer broken":
			w.WriteHeader(http.StatusInternalServerError)
		case "Bearer nameless":
		default:
			http.Redirect(w, r, "https://login.example.test", http.StatusFound)
		}
	})
	mux.HandleFunc("POST /redeem", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Error("the redeem call carries credentials of the browser")
		}
		var req struct {
			Ticket   string `json:"ticket"`
			ReturnTo string `json:"return_to"`
		}
		err := json.NewDecoder(r.Body).Decode(&req)
		address, ok := p.tickets[req.Ticket]
		if err != nil || !ok || address != req.ReturnTo {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		delete(p.tickets, req.Ticket)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"email":"Anna@example.test","name":"Anna","roles":["bento-admin"]}`))
	})
	p.Server = httptest.NewServer(mux)
	t.Cleanup(p.Close)
	return p
}

func (p *signInService) spec() *core.SharedSpec {
	return &core.SharedSpec{URL: p.URL, Authorize: "/authorize", Redeem: "/redeem", SignIn: "https://sso.example.test/start?app=bento"}
}

func (p *signInService) bento(t *testing.T, spec *core.SharedSpec) (*auth.Service, *config.Config) {
	cfg := testConfig(t)
	cfg.Auth.Kind, cfg.Auth.Service = "shared", "auth"
	s, _ := newService(t, cfg, func(o *auth.Options) {
		o.Central = func() core.Catalog {
			return core.Catalog{Components: map[string]core.Descriptor{"auth": {Scope: core.ScopeShared, Shared: spec}}}
		}
	})
	return s, cfg
}

func askWith(s *auth.Service, target, authorization string) (core.Identity, bool, error) {
	req := httptest.NewRequest("POST", target, strings.NewReader("body"))
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	req.Header.Set("Cookie", "__Host-bento_session=bento_mine; sso=1")
	req.Header.Set("X-Bento-Environment", "forged")
	return s.Authenticate(req)
}

func TestSharedServiceAtTheEdge(t *testing.T) {
	service := newSignInService(t)
	s, _ := service.bento(t, service.spec())

	id, ok, err := askWith(s, envA+"/orders?x=1", "Bearer json")
	if err != nil || !ok || id.ID != "anna@example.test" || !id.Admin {
		t.Fatalf("json answer: %+v %v %v", id, ok, err)
	}
	for name, want := range map[string]string{"X-Bento-Environment": "a", "X-Original-Method": "POST", "X-Original-Url": envA + "/orders?x=1", "Cookie": "sso=1", "X-Forwarded-Host": "app-a.envs.example.test"} {
		if service.last.Get(name) != want {
			t.Errorf("%s = %q, want %q", name, service.last.Get(name), want)
		}
	}
	_, _, _ = askWith(s, envA+"/other", "Bearer json")
	if service.calls != 1 {
		t.Errorf("%d calls for the same credentials", service.calls)
	}
	_, _, _ = askWith(s, envB+"/other", "Bearer json")
	if service.calls != 2 {
		t.Error("an answer for one environment was reused for another")
	}
	if id, ok, err := askWith(s, envA+"/", "Bearer headers"); err != nil || !ok || id.ID != "ben@example.test" || !id.Admin {
		t.Errorf("header answer: %+v %v %v", id, ok, err)
	}
	if _, ok, err := askWith(s, envA+"/", ""); ok || err != nil {
		t.Errorf("redirect answer: %v %v", ok, err)
	}
	for token, want := range map[string]string{"Bearer broken": "status 500", "Bearer nameless": "no e-mail address", "Bearer unreadable": "cannot be read"} {
		if _, ok, err := askWith(s, envA+"/", token); ok || !core.IsReason(err, core.ReasonSharedServerDown) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v %v", token, ok, err)
		}
	}
}

// Branch code holds the credentials of everyone who opens its environment, and
// an agent is given the test login. Neither may turn into a session with Bento.
func TestCredentialsOfEnvironmentsDoNotOpenBento(t *testing.T) {
	service := newSignInService(t)
	s, _ := service.bento(t, service.spec())

	for _, host := range []string{control, "https://unknown.example.test"} {
		if id, ok, err := askWith(s, host+"/api/v1/me", "Bearer json"); ok || err != nil {
			t.Errorf("%s accepted a credential of an environment: %+v %v", host, id, err)
		}
	}
	req := httptest.NewRequest("GET", envA+"/", nil)
	req.Header.Set("Authorization", "Bearer json")
	if _, ok, err := s.AuthenticateBento(req); ok || err != nil {
		t.Errorf("a credential of an environment counts as one of Bento: %v", err)
	}
	service.calls = 0
	start := func(authorization string) {
		t.Helper()
		req := httptest.NewRequest("GET", control+"/auth/login", nil)
		req.Header.Set("Authorization", authorization)
		req.Header.Set("Cookie", "sso=1")
		w := httptest.NewRecorder()
		s.Routes().ServeHTTP(w, req)
		to, _ := url.Parse(w.Header().Get("Location"))
		if to == nil || to.Host != "sso.example.test" {
			t.Fatalf("the sign-in did not go to the authentication service: %d %q", w.Code, w.Header().Get("Location"))
		}
	}
	start("Bearer json")
	if service.calls != 0 {
		t.Errorf("Bento asked the service about a credential on its own hostname %d times", service.calls)
	}

	b := newBrowser(t, site(s))
	open := func() string {
		t.Helper()
		u, _ := url.Parse(location(t, b.get(control+"/audit")))
		return u.Query().Get("return_to")
	}
	signedOut := func(name string, res *http.Response) {
		t.Helper()
		if res.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: status %d", name, res.StatusCode)
		}
		if again := b.get(control + "/"); again.StatusCode != http.StatusFound {
			t.Errorf("%s opened a session", name)
		}
	}
	signedOut("the test login's token", b.get(open()+"&ticket=json"))
	service.tickets["elsewhere"] = envA + "/auth/callback?to=/"
	signedOut("a ticket for an environment", b.get(open()+"&ticket=elsewhere"))
	service.tickets["earlier"] = open()
	signedOut("a ticket of another sign-in", b.get(open()+"&ticket=earlier"))
	signedOut("no ticket", b.get(open()))
}

func TestSharedSignIn(t *testing.T) {
	service := newSignInService(t)
	s, _ := service.bento(t, service.spec())
	b := newBrowser(t, site(s))
	u, _ := url.Parse(location(t, b.get(control+"/audit")))
	back := u.Query().Get("return_to")
	if u.Host != "sso.example.test" || u.Query().Get("app") != "bento" || !strings.HasPrefix(back, control+"/auth/shared/callback?state=") {
		t.Fatalf("sign-in address %v", u)
	}
	service.tickets["t1"] = back
	if res := newBrowser(t, site(s)).get(back + "&ticket=t1"); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("another browser finished the sign-in: %d", res.StatusCode)
	}
	if got := location(t, b.get(back+"&ticket=t1")); got != control+"/audit" {
		t.Fatalf("returned to %q", got)
	}
	if id := whoami(t, b.get(control+"/")); id.ID != "anna@example.test" || !id.Admin {
		t.Fatalf("identity %+v", id)
	}

}

func TestAdminLinkWorksWhileTheSharedSignInDoesNot(t *testing.T) {
	service := newSignInService(t)
	old := service.spec()
	old.Redeem = ""
	s, cfg := service.bento(t, old)
	b := newBrowser(t, site(s))
	if res := b.get(control + "/"); res.StatusCode != core.ReasonCatalogInvalid.Info().HTTP {
		t.Errorf("a service without a redeem path: status %d", res.StatusCode)
	}
	signInAsAdmin(t, cfg, b)
	if id := whoami(t, b.get(control+"/")); !id.Admin {
		t.Errorf("identity %+v", id)
	}
}

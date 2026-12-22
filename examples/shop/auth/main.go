// Command auth is the stand-in for the company's token-exchange middleware. It
// runs once for every environment. Where the real one sends people to Entra ID,
// this one shows a page with a few made-up people and no password.
//
// It answers under two kinds of hostname. On its own address a browser signs in.
// Below /auth/ of an application's hostname, where the gateway passes it on, it
// starts a sign-in and sets the session cookie, which is valid for that host only.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"shop.example/kit"
)

//go:embed VERSION
var version string

const (
	cookieName  = "shop_session" // on an environment's hostname
	signInName  = "shop_sign_in" // on this service's own hostname
	sessionTTL  = 12 * time.Hour
	ticketTTL   = time.Minute
	testTTL     = time.Hour
	internalTTL = 5 * time.Minute

	// Bento asks for a token under this name for environments on a person's own
	// machine. No environment can be called that.
	localMode = "~local"
)

type person struct {
	Email, Name, Workspace string
	Roles                  []string
}

var (
	people = []person{
		{"ada@shop.example", "Ada Example", "north", []string{"admin", "bento-admin"}},
		{"ben@shop.example", "Ben Sample", "north", []string{"clerk"}},
		{"cleo@shop.example", "Cleo Placeholder", "south", []string{"clerk"}},
	}
	tester = person{"test@shop.example", "Test Identity", "test", []string{"clerk"}}
)

type server struct {
	key        ed25519.PrivateKey
	public     string // address where browsers reach this service
	baseDomain string // environments live below it

	mu   sync.Mutex
	used map[string]int64  // tickets already redeemed -> expiry
	envs map[string]notice // by ID
}

func main() {
	kit.Main("auth", strings.TrimSpace(version), run)
}

func run(ctx context.Context) error {
	s := newService(nil, strings.TrimSuffix(kit.Env("PUBLIC_URL"), "/"), os.Getenv("BASE_DOMAIN"))
	if seed := os.Getenv("SIGNING_KEY"); seed != "" {
		raw, err := base64.StdEncoding.DecodeString(seed)
		if err != nil || len(raw) != ed25519.SeedSize {
			return errors.New("SIGNING_KEY must be 32 bytes in Base64")
		}
		s.key = ed25519.NewKeyFromSeed(raw)
	} else {
		slog.Warn("SIGNING_KEY is not set; a restart signs everyone out")
		_, s.key, _ = ed25519.GenerateKey(rand.Reader)
	}
	return kit.Serve(ctx, s.routes(), nil)
}

func newService(key ed25519.PrivateKey, public, baseDomain string) *server {
	return &server{key: key, public: public, baseDomain: baseDomain, used: map[string]int64{}, envs: map[string]notice{}}
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", kit.Healthy)
	mux.HandleFunc("GET /version", kit.Version("auth", version))
	mux.HandleFunc("GET /.well-known/jwks.json", func(w http.ResponseWriter, _ *http.Request) {
		kit.JSON(w, http.StatusOK, kit.PublicKeys(s.key.Public().(ed25519.PublicKey)))
	})
	mux.HandleFunc("GET /check", s.check)
	mux.HandleFunc("POST /redeem", s.redeem)
	mux.HandleFunc("/test-token", s.testToken)
	mux.HandleFunc("POST /hooks/environment", s.hook)
	mux.HandleFunc("GET /environments", s.environments)
	mux.HandleFunc("GET /sign-in", s.signInPage)
	mux.HandleFunc("POST /sign-in", s.signIn)
	mux.HandleFunc("GET /auth/start", s.start)
	mux.HandleFunc("GET /auth/callback", s.callback)
	mux.HandleFunc("GET /auth/sign-out", s.signOut)
	return mux
}

func (s *server) issue(p person, use string, ttl time.Duration, more ...func(*kit.Claims)) string {
	now := time.Now()
	c := kit.Claims{
		ID: rand.Text(), Issuer: "shop-auth", Use: use, Email: p.Email, Name: p.Name, Roles: p.Roles, Workspace: p.Workspace,
		IssuedAt: now.Unix(), Expires: now.Add(ttl).Unix(),
	}
	for _, set := range more {
		set(&c)
	}
	return kit.Sign(s.key, c)
}

func (s *server) claims(token, use string) (kit.Claims, person, bool) {
	c, err := kit.Verify(token, use, func(kid string) (ed25519.PublicKey, error) {
		if pub := s.key.Public().(ed25519.PublicKey); kid == kit.KeyID(pub) {
			return pub, nil
		}
		return nil, errors.New("unknown key")
	})
	return c, person{c.Email, c.Name, c.Workspace, c.Roles}, err == nil
}

func (s *server) verify(token string, uses ...string) (person, bool) {
	for _, use := range uses {
		if _, p, ok := s.claims(token, use); ok {
			return p, true
		}
	}
	return person{}, false
}

// spend accepts a ticket once, at the address it was issued for.
func (s *server) spend(ticket, returnTo string) (person, bool) {
	c, p, ok := s.claims(ticket, kit.UseTicket)
	if !ok || c.Audience != returnTo {
		return person{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().Unix()
	maps.DeleteFunc(s.used, func(_ string, until int64) bool { return until < now })
	if _, seen := s.used[c.ID]; seen {
		return person{}, false
	}
	s.used[c.ID] = c.Expires
	return p, true
}

// redeem is where bento exchanges the ticket of a sign-in to its own dashboard.
// It takes nothing that an environment gets to see.
func (s *server) redeem(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Ticket   string `json:"ticket"`
		ReturnTo string `json:"return_to"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		kit.Fail(w, http.StatusBadRequest, "want ticket and return_to")
		return
	}
	p, ok := s.spend(req.Ticket, req.ReturnTo)
	if !ok {
		kit.Fail(w, http.StatusUnauthorized, "the ticket is not valid here")
		return
	}
	kit.JSON(w, http.StatusOK, map[string]any{"email": p.Email, "name": p.Name, "roles": p.Roles})
}

// check is what nginx calls for auth_request, and bento for an environment that
// leaves the sign-in to it. It turns a session or a test token into an internal token.
func (s *server) check(w http.ResponseWriter, r *http.Request) {
	var p person
	ok := false
	if token, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); bearer {
		if p, ok = s.verify(token, kit.UseSession); !ok {
			var c kit.Claims
			c, p, ok = s.claims(token, kit.UseTest)
			ok = ok && (c.Environment == r.Header.Get("X-Bento-Environment") || c.Environment == localMode)
		}
	} else if c, err := r.Cookie(cookieName); err == nil {
		p, ok = s.verify(c.Value, kit.UseSession)
	}
	if !ok {
		kit.Fail(w, http.StatusUnauthorized, "sign in first")
		return
	}
	h := w.Header()
	h.Set("X-Internal-Token", s.issue(p, kit.UseInternal, internalTTL, func(c *kit.Claims) { c.Environment = r.Header.Get("X-Bento-Environment") }))
	h.Set("X-Auth-Request-Email", p.Email)
	h.Set("X-Auth-Request-Preferred-Username", p.Name)
	h.Set("X-Auth-Request-Groups", strings.Join(p.Roles, ","))
	kit.JSON(w, http.StatusOK, map[string]any{"email": p.Email, "name": p.Name, "roles": p.Roles, "workspace": p.Workspace})
}

// testToken signs in the test identity without a browser, for the environment that
// asks. Its code can ask as well, so the token opens no other one. The answer has the
// field names bento's describe uses.
func (s *server) testToken(w http.ResponseWriter, r *http.Request) {
	slog.Info("test token issued", "env", r.Header.Get("X-Bento-Environment"))
	kit.JSON(w, http.StatusOK, map[string]any{
		"username": tester.Email, "token": s.issue(tester, kit.UseTest, testTTL, func(c *kit.Claims) { c.Environment = r.Header.Get("X-Bento-Environment") }),
		"expires_at": time.Now().Add(testTTL).UTC().Format(time.RFC3339),
	})
}

type notice struct {
	Event     string            `json:"event"`
	Name      string            `json:"name"`
	ID        string            `json:"id"`
	Hostnames map[string]string `json:"hostnames"`
}

// hook is where bento reports environments. The real middleware could register
// their addresses with the identity provider here.
func (s *server) hook(w http.ResponseWriter, r *http.Request) {
	var n notice
	if err := json.NewDecoder(r.Body).Decode(&n); err != nil || n.ID == "" {
		kit.Fail(w, http.StatusBadRequest, "want event, name, id and hostnames")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if n.Event == "destroyed" {
		delete(s.envs, n.ID)
	} else {
		s.envs[n.ID] = n
	}
	slog.Info("environment "+n.Event, "env", n.Name, "id", n.ID)
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) environments(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kit.JSON(w, http.StatusOK, slices.SortedFunc(maps.Values(s.envs), func(a, b notice) int { return strings.Compare(a.Name, b.Name) }))
}

// ---- browser ------------------------------------------------------------------

// returnTo accepts environments, which live below the base domain, and .localhost
// names, which always lead to the person's own machine. Without the check the
// sign-in could send a person, with a ticket, to any site.
func (s *server) returnTo(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Scheme != "http" && u.Scheme != "https" {
		return nil, false
	}
	host := strings.ToLower(u.Hostname())
	below := func(domain string) bool { return domain != "" && strings.HasSuffix(host, "."+domain) }
	return u, below(s.baseDomain) || below("localhost")
}

var page = template.Must(template.New("").Parse(`<!doctype html>
<html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width">
<title>Shop sign-in</title>
<style>body{font:16px/1.5 system-ui;max-width:26rem;margin:4rem auto;padding:0 1rem}button{display:block;width:100%;margin:.5rem 0;padding:.7rem;font:inherit;text-align:left}small{color:#666}</style>
<h1>Shop sign-in</h1>
<p>This page stands in for the company's identity provider. Pick a person; there is no password.</p>
<form method="post" action="/sign-in"><input type="hidden" name="return_to" value="{{.ReturnTo}}">
{{range .People}}<button name="email" value="{{.Email}}">{{.Name}} <small>{{.Email}}, workspace {{.Workspace}}</small></button>
{{end}}</form>
<p><small>You return to {{.Host}}.</small></p></html>
`))

func (s *server) signInPage(w http.ResponseWriter, r *http.Request) {
	u, ok := s.returnTo(r.URL.Query().Get("return_to"))
	if !ok {
		http.Error(w, "This address does not belong to the shop, so the sign-in does not return to it.", http.StatusBadRequest)
		return
	}
	// The cookie of this host makes the next environment a redirect, not a page. The
	// session of an environment does not count: branch code could bring it here.
	if c, err := r.Cookie(signInName); err == nil {
		if p, ok := s.verify(c.Value, kit.UseSignIn); ok {
			s.back(w, r, u, p)
			return
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = page.Execute(w, map[string]any{"ReturnTo": u.String(), "Host": u.Host, "People": people})
}

func (s *server) signIn(w http.ResponseWriter, r *http.Request) {
	u, ok := s.returnTo(r.PostFormValue("return_to"))
	i := slices.IndexFunc(people, func(p person) bool { return p.Email == r.PostFormValue("email") })
	if !ok || i < 0 {
		http.Error(w, "The sign-in form is not valid.", http.StatusBadRequest)
		return
	}
	s.setCookie(w, r, signInName, s.issue(people[i], kit.UseSignIn, sessionTTL))
	s.back(w, r, u, people[i])
}

// back returns the browser with a ticket for that address. Cookies do not cross hosts.
func (s *server) back(w http.ResponseWriter, r *http.Request, u *url.URL, p person) {
	q := u.Query()
	q.Set("ticket", s.issue(p, kit.UseTicket, ticketTTL, func(c *kit.Claims) { c.Audience = u.String() }))
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusSeeOther)
}

func (s *server) setCookie(w http.ResponseWriter, r *http.Request, name, value string) {
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: int(sessionTTL.Seconds()),
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: r.Header.Get("X-Forwarded-Proto") == "https",
	})
}

// start is reached through a gateway when a page needs a session.
func (s *server) start(w http.ResponseWriter, r *http.Request) {
	callback := callbackURL(r, localPath(r.Header.Get("X-Original-URI")))
	http.Redirect(w, r, s.public+"/sign-in?"+url.Values{"return_to": {callback}}.Encode(), http.StatusFound)
}

func callbackURL(r *http.Request, to string) string {
	u := url.URL{
		Scheme: r.Header.Get("X-Forwarded-Proto"), Host: r.Header.Get("X-Forwarded-Host"), Path: "/auth/callback",
		RawQuery: url.Values{"to": {to}}.Encode(),
	}
	return u.String()
}

func (s *server) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p, ok := s.spend(q.Get("ticket"), callbackURL(r, q.Get("to")))
	if !ok {
		http.Error(w, "The sign-in took too long. Open the page again.", http.StatusBadRequest)
		return
	}
	s.setCookie(w, r, cookieName, s.issue(p, kit.UseSession, sessionTTL))
	http.Redirect(w, r, localPath(q.Get("to")), http.StatusSeeOther)
}

func (s *server) signOut(w http.ResponseWriter, _ *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Path: "/", MaxAge: -1})
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("Signed out here. The session at the sign-in page stays, as it would with a real identity provider.\n"))
}

// localPath keeps a redirect on the same host. Browsers read // and /\ as another host.
func localPath(p string) string {
	if u, err := url.Parse(p); err != nil || u.IsAbs() || u.Host != "" || !strings.HasPrefix(p, "/") || strings.HasPrefix(p, `/\`) {
		return "/"
	}
	return p
}

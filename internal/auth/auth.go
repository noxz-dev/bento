// Package auth decides who a request comes from. Service implements
// core.Authenticator for the control hostname and for environment hostnames.
//
// A person signs in on the control hostname only: with a one-time admin link,
// with a password, with OpenID Connect, or through the platform's shared
// authentication service. A record of each person says what the person may do, and
// every request looks it up.
// The browser then holds an opaque session token in a host-only cookie. An
// environment's hostname gets a session of its own through a one-time code, so
// no cookie is ever valid on two hostnames.
package auth

import (
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/urls"
)

const (
	sessionTTL      = 12 * time.Hour
	adminSessionTTL = 30 * 24 * time.Hour // long, because this may be the only sign-in that works
	envSessionTTL   = 8 * time.Hour
	codeTTL         = time.Minute
	loginTTL        = 24 * time.Hour
	signInTTL       = 10 * time.Minute
)

// EnvPath is reserved on every environment hostname. Requests below it are
// answered by Bento and never reach the environment.
const EnvPath = "/.bento/"

type Options struct {
	Config *config.Config
	Store  Store
	// Central is needed for auth.kind shared.
	Central func() core.Catalog
	Rand    io.Reader // default crypto/rand
	Log     *slog.Logger
}

// method is one way to sign in on the control hostname.
type method interface {
	begin(w http.ResponseWriter, r *http.Request, returnTo string)
	// register adds the addresses beside those of the admin link.
	register(mux *http.ServeMux)
}

type Service struct {
	Sites
	Tokens  *Tokens
	people  PeopleStore
	cfg     *config.Config
	rand    io.Reader
	log     *slog.Logger
	method  method
	shared  *shared // nil unless auth.kind is shared
	handler http.Handler
}

func New(o Options) (*Service, error) {
	if o.Rand == nil {
		o.Rand = rand.Reader
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	s := &Service{Sites: SitesOf(o.Config), Tokens: &Tokens{store: o.Store, rand: o.Rand}, people: o.Store, cfg: o.Config, rand: o.Rand, log: o.Log}
	switch o.Config.Auth.Kind {
	case "oidc":
		secret, err := config.Secret(o.Config.Auth.ClientSecretFile, "")
		if err != nil {
			return nil, core.Wrap(core.ReasonInternal, err, "read auth.client_secret_file")
		}
		s.method = &oidcMethod{Service: s, secret: secret, http: &http.Client{Timeout: 10 * time.Second, Transport: urls.Transport}}
	case "shared":
		s.shared = newShared(s, o.Central)
		s.method = s.shared
	default:
		m, err := newPasswords(s)
		if err != nil {
			return nil, err
		}
		s.method = m
	}
	s.handler = s.routes()
	return s, nil
}

// Authenticate accepts what AuthenticateBento does. On an environment's hostname
// it also accepts what the platform's shared authentication service accepts.
// Environments receive those credentials, so on the control hostname they prove
// nothing.
func (s *Service) Authenticate(r *http.Request) (core.Identity, bool, error) {
	id, ok, err := s.AuthenticateBento(r)
	if err != nil || ok || isBentoBearer(r) {
		return id, ok, err
	}
	if _, env, ok := s.Environment(Hostname(r)); ok && s.shared != nil {
		id, ok, err := s.shared.authorize(r, env)
		if err != nil || !ok {
			return id, false, err
		}
		return s.allowed(r.Context(), id)
	}
	return core.Identity{}, false, nil
}

func isBentoBearer(r *http.Request) bool {
	token, ok := BearerToken(r)
	return ok && strings.HasPrefix(token, TokenPrefix)
}

// AuthenticateBento accepts a Bento token, or Bento's session cookie of the
// hostname the request was sent to. No environment ever receives one of them.
func (s *Service) AuthenticateBento(r *http.Request) (core.Identity, bool, error) {
	if isBentoBearer(r) {
		token, _ := BearerToken(r)
		id, ok, err := s.Tokens.Bearer(r.Context(), token)
		if err != nil || !ok {
			return id, false, err
		}
		return s.present(r.Context(), id)
	}
	if secret := s.cookie(r, cookieSession); secret != "" {
		purpose, bind := s.sessionScope(Hostname(r))
		tok, ok, err := s.find(r.Context(), secret, []string{purpose}, bind...)
		return tok.Identity, ok, err
	}
	return core.Identity{}, false, nil
}

func (s *Service) sessionScope(host string) (purpose string, bind []string) {
	if s.IsControl(host) {
		return PurposeSession, nil
	}
	return purposeEnvSession, []string{host}
}

// Challenge starts the sign-in for a browser. returnTo is where it ends; an
// address outside the installation is replaced by the start page.
func (s *Service) Challenge(w http.ResponseWriter, r *http.Request, returnTo string) {
	if _, _, ok := s.Environment(Hostname(r)); ok {
		s.challengeEnv(w, r, returnTo)
		return
	}
	s.method.begin(w, r, s.safeReturn(r, returnTo))
}

func (s *Service) safeReturn(r *http.Request, raw string) string {
	u, ok := s.ReturnTo(r, raw)
	if !ok {
		return s.URL(r, s.Control, "/")
	}
	return u.String()
}

func (s *Service) Routes() http.Handler { return s.handler }

func (s *Service) routes() http.Handler {
	control := http.NewServeMux()
	control.HandleFunc("GET /auth/login", s.signIn)
	control.HandleFunc("POST /auth/logout", s.signOut)
	control.HandleFunc("GET /auth/signed-out", func(w http.ResponseWriter, r *http.Request) {
		WritePage(w, http.StatusOK, Page{Title: "Signed out", Lead: "Your Bento session has ended on this browser.", Links: []Link{{Text: "Sign in again", URL: "/auth/login"}}})
	})
	control.HandleFunc("GET /auth/env", s.issueEnvCode)
	control.HandleFunc("GET /auth/cli", s.confirmLogin)
	control.HandleFunc("POST /auth/cli", s.issueLoginCode)
	control.HandleFunc("POST /auth/token", s.redeemLoginCode)
	s.adminLinkRoutes(control)
	s.method.register(control)
	env := http.NewServeMux()
	env.HandleFunc("GET "+EnvPath+"auth", s.redeemEnvCode)

	return sameOrigin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		host := Hostname(r)
		if _, _, ok := s.Environment(host); ok {
			env.ServeHTTP(w, r)
			return
		}
		control.ServeHTTP(w, r)
	}))
}

// sameOrigin refuses form posts from other hostnames. Environments are siblings
// of the control hostname, so SameSite cookies alone do not stop them.
func sameOrigin(next http.Handler) http.Handler {
	p := http.NewCrossOriginProtection()
	p.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		WritePage(w, http.StatusForbidden, Page{Title: "Request refused", Lead: "This form was sent from another site. Open the page again and retry."})
	}))
	return p.Handler(next)
}

func (s *Service) signIn(w http.ResponseWriter, r *http.Request) {
	returnTo := s.safeReturn(r, r.URL.Query().Get("next"))
	_, ok, err := s.session(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if ok {
		http.Redirect(w, r, returnTo, http.StatusFound)
		return
	}
	s.method.begin(w, r, returnTo)
}

// session is the browser session of the control hostname, never a bearer token.
func (s *Service) session(r *http.Request) (core.Token, bool, error) {
	secret := s.cookie(r, cookieSession)
	if secret == "" {
		return core.Token{}, false, nil
	}
	return s.find(r.Context(), secret, []string{PurposeSession})
}

// openSession ends a successful sign-in on the control hostname.
func (s *Service) openSession(w http.ResponseWriter, r *http.Request, id core.Identity, ttl time.Duration, returnTo string) {
	secret, _, err := s.Tokens.issue(r.Context(), id, PurposeSession, ttl)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.setCookie(w, cookieSession, secret, ttl)
	next := s.safeReturn(r, returnTo)
	if r.Method == http.MethodPost && strings.HasPrefix(next, s.URL(r, s.Control, "/auth/env?")) {
		// Browsers apply the form-action policy to every redirect after a post, also
		// to those of the environment. A page that goes on by itself ends the post.
		w.Header().Set("Refresh", "0;url="+next)
		WritePage(w, http.StatusOK, Page{Title: "Signed in", Lead: "Bento takes you back to the environment.", Links: []Link{{Text: "Continue", URL: next, Main: true}}})
		return
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// signOut ends this session, and the person's sessions on every environment
// hostname, in all browsers.
func (s *Service) signOut(w http.ResponseWriter, r *http.Request) {
	s.clearCookie(w, cookieSession)
	tok, ok, err := s.session(r)
	if err == nil && ok {
		err = core.DeleteTokens(r.Context(), s.Tokens.store, func(t core.Token) bool {
			return t.ID == tok.ID || t.Purpose == purposeEnvSession && t.Identity.Same(tok.Identity)
		})
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/auth/signed-out", http.StatusSeeOther)
}

// user builds the identity of a person as a sign-in provider describes one.
func (s *Service) user(email, name string, roles []string) core.Identity {
	email = strings.ToLower(strings.TrimSpace(email))
	admin := slices.Contains(roles, s.cfg.Auth.AdminRole) || FixedAdmin(s.cfg, email)
	return core.Identity{Kind: core.IdentityUser, ID: email, Name: name, Admin: admin}
}

func (s *Service) fail(w http.ResponseWriter, r *http.Request, err error) {
	s.log.WarnContext(r.Context(), "sign-in failed", "path", r.URL.Path, "error", err)
	reason := core.ReasonOf(err)
	again := "/auth/login"
	if !s.IsControl(Hostname(r)) {
		again = "/" // paths below /auth/ belong to the environment there
	}
	page := Page{Title: "Sign-in failed", Lead: "Bento could not finish the sign-in.", Links: []Link{{Text: "Try again", URL: again}}}
	if e, ok := errors.AsType[*core.Error](err); ok {
		page.Lead = e.Message
		page.Text = reason.Info().Hint
	}
	WritePage(w, reason.Info().HTTP, page)
}

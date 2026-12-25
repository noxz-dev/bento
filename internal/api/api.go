// Package api serves the control hostname: the HTTP API under /api/v1, and the
// handlers of other packages beside it. It decides who may call what kind of
// operation; the rights within one environment are the control service's.
package api

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"

	"golang.org/x/time/rate"

	"bento/internal/api/wire"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/local/bundle"
)

const (
	Base = "/api/v1"
	// CSRFHeader must be set on every changing request that a cookie authenticates.
	// Browsers let no other origin set it, because the API answers no preflight.
	CSRFHeader = "X-Bento-CSRF"

	maxBody = 1 << 20
)

type Deps struct {
	Ops  core.Operations
	Auth core.Authenticator // identifies API callers and serves /auth/
	// Fixed takes the place of Auth: every request has this identity, without a
	// token and without the CSRF header. The permissions of a Unix socket are the
	// only protection then, so a request that came in any other way is refused.
	Fixed *core.Identity
	// Quota is what GET /me shows. nil shows none.
	Quota func(core.IdentityKind) config.Quota
	// Passwords: people sign in with a password of Bento's own.
	Passwords bool
	Version   string // of the control service, for GET /me
	// Webhook handles POST /webhooks/git. It may only trigger a poll.
	Webhook func(*http.Request) error
	// ImageHint handles POST /images. The caller's repository is checked already.
	ImageHint func(ctx context.Context, hint ImageHint) error

	Static  http.Handler // the dashboard
	MCP     http.Handler // /mcp, authenticates by itself
	Runner  http.Handler // /runner/v1/, authenticates by itself
	Health  http.Handler // /healthz
	Ready   http.Handler // /readyz
	Metrics http.Handler // /metrics, for admins

	Local Local // what a developer's machine asks for; nil: not offered
	// Preview limits calls that change nothing and make Bento ask other systems.
	Preview func(core.Identity) error

	// Secure says that clients use HTTPS.
	Secure bool
	Log    *slog.Logger
}

// Local gives a developer's machine what it needs to run a part of the platform.
type Local interface {
	Bundle(ctx context.Context, from string) (bundle.Bundle, error)
	TestToken(ctx context.Context) (core.Login, error)
}

// ImageHint is what a pipeline reports about one commit of its repository.
type ImageHint struct {
	Repository core.RepoName `json:"repository"`
	Commit     core.Commit   `json:"commit"`
	Branch     string        `json:"branch,omitempty"`
	Succeeded  bool          `json:"succeeded"`
}

type server struct {
	Deps
	webhooks *rate.Limiter
}

func New(d Deps) http.Handler {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	s := &server{Deps: d, webhooks: rate.NewLimiter(5, 20)}
	mux := http.NewServeMux()
	s.routes(mux)
	mux.HandleFunc(Base+"/", wire404)
	var signIn http.Handler
	if d.Fixed == nil {
		signIn = d.Auth.Routes()
	}
	for path, h := range map[string]http.Handler{
		"/auth/": signIn, "/mcp": d.MCP, "/runner/v1/": d.Runner,
		"/healthz": d.Health, "/readyz": d.Ready, "/": d.Static,
	} {
		if h != nil {
			mux.Handle(path, h)
		}
	}
	if d.Metrics != nil {
		mux.HandleFunc("GET /metrics", s.guard(admin, func(w http.ResponseWriter, r *http.Request, _ core.Identity) error {
			d.Metrics.ServeHTTP(w, r)
			return nil
		}))
	}
	return s.secure(mux)
}

// secure sets the headers every answer of the control hostname carries. The
// dashboard and the sign-in pages replace the content policy with their own.
func (s *server) secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		if s.Secure {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

// access is the kind of caller a route accepts.
type access int

const (
	person   access = iota // people
	caller                 // people and agents
	admin                  // people with the admin role
	pipeline               // pipeline tokens only
)

func (a access) check(id core.Identity) error {
	kind := id.Kind
	switch a {
	case caller:
		if kind == core.IdentityUser || kind == core.IdentityAgent {
			return nil
		}
	case person:
		if kind == core.IdentityUser {
			return nil
		}
	case admin:
		if kind == core.IdentityUser && id.Admin {
			return nil
		}
		return core.Errorf(core.ReasonForbidden, "only a person with the admin role may do this")
	case pipeline:
		if kind == core.IdentityPipeline {
			return nil
		}
	}
	return core.Errorf(core.ReasonForbidden, "a token of kind %q may not do this", kind)
}

// operation runs one API call. A nil result is answered with 204.
type operation func(actor core.Identity, r *http.Request) (any, error)

func (s *server) handle(mux *http.ServeMux, pattern string, a access, op operation) {
	s.handleRaw(mux, pattern, a, func(w http.ResponseWriter, r *http.Request, actor core.Identity) error {
		out, err := op(actor, r)
		if err != nil {
			return err
		}
		if out == nil {
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
		wire.WriteJSON(w, http.StatusOK, out)
		return nil
	})
}

func (s *server) handleRaw(mux *http.ServeMux, pattern string, a access, h func(http.ResponseWriter, *http.Request, core.Identity) error) {
	method, path, _ := strings.Cut(pattern, " ")
	mux.HandleFunc(method+" "+Base+path, s.guard(a, h))
}

// guard lets only callers of kind a reach h.
func (s *server) guard(a access, h func(http.ResponseWriter, *http.Request, core.Identity) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		actor, err := s.authenticate(r)
		if err == nil {
			err = a.check(actor)
		}
		if err == nil {
			err = h(w, r, actor)
		}
		if err != nil {
			s.fail(w, r, err)
		}
	}
}

func (s *server) authenticate(r *http.Request) (core.Identity, error) {
	if s.Fixed != nil {
		if at, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); !ok || at.Network() != "unix" {
			return core.Identity{}, core.Errorf(core.ReasonForbidden, "this API is open on its Unix socket only")
		}
		return *s.Fixed, nil
	}
	id, ok, err := s.Auth.Authenticate(r)
	if err != nil {
		return id, err
	}
	if !ok {
		return id, core.Errorf(core.ReasonUnauthorized, "no valid session or token")
	}
	// Browsers never add a Bearer header by themselves, so such a request was made
	// on purpose. Everything else may have been sent by another site.
	scheme, _, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if r.Method != http.MethodGet && r.Method != http.MethodHead && !strings.EqualFold(scheme, "Bearer") && r.Header.Get(CSRFHeader) != "1" {
		return id, core.Errorf(core.ReasonForbidden, "a request with a session cookie that changes something needs the header %s: 1", CSRFHeader)
	}
	return id, nil
}

func (s *server) fail(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		// Either the client left, or the service stops and the client still listens.
		wire.WriteError(w, core.Errorf(core.ReasonInternal, "the request was stopped before it was done"))
		return
	}
	if e, ok := errors.AsType[*core.Error](err); !ok || e.Reason == core.ReasonInternal {
		s.Log.ErrorContext(r.Context(), "request failed", "method", r.Method, "path", r.URL.Path, "error", err)
	} else if e.Cause != nil {
		s.Log.InfoContext(r.Context(), "request refused", "method", r.Method, "path", r.URL.Path, "error", err)
	}
	wire.WriteError(w, err)
}

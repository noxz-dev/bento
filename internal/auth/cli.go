package auth

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"bento/internal/api/wire"
	"bento/internal/core"
)

// The login of the command line:
//
//  1. bento login listens on a loopback port and opens
//     /auth/cli?redirect_uri=http://127.0.0.1:PORT/callback&state=S&code_challenge=C&device=NAME
//  2. The person signs in and confirms. The browser goes to the redirect address
//     with ?code=...&state=S.
//  3. bento login posts {"code","code_verifier"} to /auth/token and receives a
//     LoginResponse. C is the base64url SHA-256 of the verifier, as in PKCE, so the
//     code alone is worthless to another process on the machine.

// LoginResponse is the answer of POST /auth/token.
type LoginResponse struct {
	Token     string        `json:"token"`
	ExpiresAt time.Time     `json:"expires_at"`
	Identity  core.Identity `json:"identity"`
}

type LoginRequest struct {
	Code     string `json:"code"`
	Verifier string `json:"code_verifier"`
}

// CodeChallenge is what a verifier is announced as.
func CodeChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

type loginParams struct{ redirect, state, challenge, device string }

func parseLogin(v url.Values) (loginParams, bool) {
	p := loginParams{v.Get("redirect_uri"), v.Get("state"), v.Get("code_challenge"), v.Get("device")}
	if len(p.device) > 80 {
		p.device = p.device[:80]
	}
	u, err := url.Parse(p.redirect)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Path != "/callback" || u.RawQuery != "" || u.Fragment != "" {
		return p, false
	}
	addr, err := netip.ParseAddr(u.Hostname())
	return p, err == nil && addr.IsLoopback() && u.Port() != "" && p.state != "" && len(p.state) <= 200 && stateRE.MatchString(p.challenge)
}

var badLogin = Page{Title: "Sign-in link not valid", Lead: "Run bento login again and use the link it opens."}

func (s *Service) confirmLogin(w http.ResponseWriter, r *http.Request) {
	p, ok := parseLogin(r.URL.Query())
	if !ok {
		WritePage(w, http.StatusBadRequest, badLogin)
		return
	}
	tok, signedIn, err := s.session(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !signedIn {
		s.method.begin(w, r, s.URL(r, s.Control, r.URL.RequestURI()))
		return
	}
	device := "the command line on this computer"
	if p.device != "" {
		device = "the command line on " + p.device
	}
	WritePage(w, http.StatusOK, Page{
		Title: "Sign in the command line",
		Lead:  "Bento will sign in " + device + " as " + tok.Identity.ID + ".",
		Text:  "Continue only if you just ran bento login.",
		Form: &Form{Action: "/auth/cli", Button: "Continue", Fields: map[string]string{
			"redirect_uri": p.redirect, "state": p.state, "code_challenge": p.challenge, "device": p.device,
		}},
		formTargets: []string{"http://" + hostOf(p.redirect)},
	})
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return net.JoinHostPort(u.Hostname(), u.Port())
}

func (s *Service) issueLoginCode(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		WritePage(w, http.StatusBadRequest, badLogin)
		return
	}
	p, ok := parseLogin(r.PostForm)
	tok, signedIn, err := s.session(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !ok || !signedIn {
		WritePage(w, http.StatusBadRequest, badLogin)
		return
	}
	code, _, err := s.Tokens.issue(r.Context(), tok.Identity, purposeLoginCode, codeTTL, true, p.challenge)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	http.Redirect(w, r, p.redirect+"?"+url.Values{"code": {code}, "state": {p.state}}.Encode(), http.StatusSeeOther)
}

func (s *Service) redeemLoginCode(w http.ResponseWriter, r *http.Request) {
	var req LoginRequest
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req)
	if err != nil || !strings.HasPrefix(req.Code, TokenPrefix) || req.Verifier == "" {
		wire.WriteError(w, core.Errorf(core.ReasonInvalidRequest, "the body must hold code and code_verifier"))
		return
	}
	tok, ok, err := s.Tokens.redeem(r.Context(), req.Code, purposeLoginCode, CodeChallenge(req.Verifier))
	if err == nil && ok {
		tok.Identity, ok, err = s.present(r.Context(), tok.Identity)
	}
	if err != nil {
		wire.WriteError(w, err)
		return
	}
	if !ok {
		wire.WriteError(w, core.Errorf(core.ReasonUnauthorized, "the sign-in code is not valid any more"))
		return
	}
	secret, info, err := s.Tokens.issue(r.Context(), tok.Identity, PurposeLogin, loginTTL, false)
	if err != nil {
		wire.WriteError(w, err)
		return
	}
	wire.WriteJSON(w, http.StatusOK, LoginResponse{Token: secret, ExpiresAt: *info.ExpiresAt, Identity: info.Identity})
}

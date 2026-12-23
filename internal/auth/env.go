package auth

import (
	"net/http"
	"net/url"
	"regexp"

	"bento/internal/core"
)

var stateRE = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// challengeEnv sends a browser from an environment's hostname to the control
// hostname. The state cookie makes sure that the code that comes back was asked
// for by this browser, so nobody can sign someone else in as themselves.
func (s *Service) challengeEnv(w http.ResponseWriter, r *http.Request, returnTo string) {
	host := Hostname(r)
	to := "/"
	if u, ok := s.ReturnTo(r, returnTo); ok && u.Hostname() == host {
		to = LocalPath(u.RequestURI())
	}
	state := s.cookie(r, cookieState)
	if !stateRE.MatchString(state) { // a second tab shares the state of the first
		var err error
		if state, err = randomString(s.rand); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	s.setCookie(w, cookieState, state, signInTTL)
	q := url.Values{"state": {state}, "return_to": {s.URL(r, host, to)}}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, s.URL(r, s.Control, "/auth/env?"+q.Encode()), http.StatusFound)
}

// issueEnvCode runs on the control hostname and hands out a code that works once,
// within a minute, on one hostname and in one browser.
func (s *Service) issueEnvCode(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	target, ok := s.ReturnTo(r, q.Get("return_to"))
	state := q.Get("state")
	if ok {
		_, _, ok = s.Environment(target.Hostname())
	}
	if !ok || !stateRE.MatchString(state) {
		WritePage(w, http.StatusBadRequest, Page{Title: "Sign-in link not valid", Lead: "This link does not lead to an environment of this installation. Open the environment's address again."})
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
	host := target.Hostname()
	code, _, err := s.Tokens.issue(r.Context(), tok.Identity, purposeEnvCode, codeTTL, true, host, state)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	back := url.Values{"code": {code}, "state": {state}, "to": {LocalPath(target.RequestURI())}}
	http.Redirect(w, r, s.URL(r, host, EnvPath+"auth?"+back.Encode()), http.StatusFound)
}

func (s *Service) redeemEnvCode(w http.ResponseWriter, r *http.Request) {
	q, host := r.URL.Query(), Hostname(r)
	to := LocalPath(q.Get("to"))
	state := q.Get("state")
	var tok core.Token
	ok := stateRE.MatchString(state) && state == s.cookie(r, cookieState)
	if ok {
		var err error
		if tok, ok, err = s.Tokens.redeem(r.Context(), q.Get("code"), purposeEnvCode, host, state); err == nil && ok {
			tok.Identity, ok, err = s.present(r.Context(), tok.Identity)
		}
		if err != nil {
			s.fail(w, r, err)
			return
		}
	}
	if !ok {
		WritePage(w, http.StatusBadRequest, Page{Title: "Sign-in expired", Lead: "The sign-in took too long or was started in another browser.", Links: []Link{{Text: "Try again", URL: to}}})
		return
	}
	secret, _, err := s.Tokens.issue(r.Context(), tok.Identity, purposeEnvSession, envSessionTTL, false, host)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.setCookie(w, cookieSession, secret, envSessionTTL)
	s.clearCookie(w, cookieState)
	http.Redirect(w, r, to, http.StatusSeeOther)
}

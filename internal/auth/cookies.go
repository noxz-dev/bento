package auth

import (
	"net/http"
	"strings"
	"time"
)

// The __Host- prefix makes browsers refuse the cookie when it has a Domain or is
// not Secure, so no sibling hostname can set or replace it.
const hostPrefix = "__Host-"

const (
	cookieSession = "bento_session"
	cookieState   = "bento_state"
	cookieSignIn  = "bento_signin_"
	cookieAsked   = "bento_asked"
)

func (s Sites) cookieName(name string) string {
	if s.Scheme == "https" {
		return hostPrefix + name
	}
	return name
}

func (s Sites) setCookie(w http.ResponseWriter, name, value string, ttl time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name: s.cookieName(name), Value: value, Path: "/", MaxAge: int(ttl.Seconds()),
		HttpOnly: true, Secure: s.Scheme == "https",
		SameSite: http.SameSiteLaxMode, // Strict would drop it on the way back from the identity provider
	})
}

func (s Sites) clearCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{Name: s.cookieName(name), Path: "/", MaxAge: -1, HttpOnly: true, Secure: s.Scheme == "https", SameSite: http.SameSiteLaxMode})
}

func (s Sites) cookie(r *http.Request, name string) string {
	c, err := r.Cookie(s.cookieName(name))
	if err != nil {
		return ""
	}
	return c.Value
}

// MayAsk reports whether this browser was not sent to the sign-in by a page of
// this hostname within the last minute, and remembers that it is now. Without
// that, a sign-in that gives no session would send it in circles.
func (s Sites) MayAsk(w http.ResponseWriter, r *http.Request) bool {
	if s.cookie(r, cookieAsked) != "" {
		return false
	}
	s.setCookie(w, cookieAsked, "1", time.Minute)
	return true
}

func isBentoCookie(name string) bool {
	name = strings.TrimPrefix(name, hostPrefix)
	return name == cookieSession || name == cookieState || name == cookieAsked || strings.HasPrefix(name, cookieSignIn)
}

// StripCredentials removes everything that proves an identity to Bento, before a
// request is handed to code that Bento does not trust. Other cookies and tokens
// keep their exact bytes.
func StripCredentials(h http.Header) {
	if len(h["Cookie"]) > 0 {
		var kept []string
		for _, line := range h["Cookie"] {
			for part := range strings.SplitSeq(line, ";") {
				part = strings.TrimSpace(part)
				name, _, _ := strings.Cut(part, "=")
				if part != "" && !isBentoCookie(strings.TrimSpace(name)) {
					kept = append(kept, part)
				}
			}
		}
		h.Del("Cookie")
		if len(kept) > 0 {
			h.Set("Cookie", strings.Join(kept, "; "))
		}
	}
	if auths := h["Authorization"]; len(auths) > 0 {
		var kept []string
		for _, v := range auths {
			if !strings.Contains(v, TokenPrefix) {
				kept = append(kept, v)
			}
		}
		h.Del("Authorization")
		for _, v := range kept {
			h.Add("Authorization", v)
		}
	}
}

// StripSetCookies stops an environment from writing Bento's cookies and makes its
// own cookies valid for its hostname only. With a wider domain, such as the base
// domain or the one above it, every environment and Bento would receive them.
func StripSetCookies(h http.Header) {
	lines := h["Set-Cookie"]
	if len(lines) == 0 {
		return
	}
	h.Del("Set-Cookie")
	for _, line := range lines {
		c, err := http.ParseSetCookie(line)
		if err == nil && isBentoCookie(c.Name) || err != nil && strings.Contains(line, "bento_") {
			continue
		}
		if err != nil || c.Domain != "" {
			var kept []string
			for i, part := range strings.Split(line, ";") {
				name, _, _ := strings.Cut(strings.TrimSpace(part), "=")
				if i == 0 || !strings.EqualFold(name, "domain") {
					kept = append(kept, part)
				}
			}
			line = strings.Join(kept, ";")
		}
		h.Add("Set-Cookie", line)
	}
}

// BearerToken returns the token of an Authorization: Bearer header.
func BearerToken(r *http.Request) (string, bool) {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	return strings.TrimSpace(token), true
}

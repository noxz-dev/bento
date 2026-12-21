package apitest

import (
	"net/http"
	"strings"

	"bento/internal/core"
)

// Auth is a core.Authenticator that knows bearer tokens and "session" cookies.
type Auth struct {
	Users map[string]core.Identity
	Err   error
}

func (a *Auth) Authenticate(r *http.Request) (core.Identity, bool, error) {
	key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if c, err := r.Cookie("session"); key == "" && err == nil {
		key = c.Value
	}
	id, ok := a.Users[key]
	return id, ok, a.Err
}

func (a *Auth) Challenge(w http.ResponseWriter, r *http.Request, returnTo string) {
	http.Redirect(w, r, "/challenge?return_to="+returnTo, http.StatusFound)
}

func (a *Auth) Routes() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("auth " + r.URL.Path)) })
}

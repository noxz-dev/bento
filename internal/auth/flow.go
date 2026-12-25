package auth

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
)

// flow is one sign-in in progress. It lives in a host-only cookie, so it survives
// a restart of Bento and belongs to the browser that started it. Tabs do not
// disturb each other because the cookie is named after the state.
type flow struct {
	State    string `json:"s"`
	Nonce    string `json:"n,omitempty"`
	Verifier string `json:"v,omitempty"`
	ReturnTo string `json:"r"`
}

func flowCookie(state string) string { return cookieSignIn + state[:8] }

func (s *Service) startFlow(w http.ResponseWriter, returnTo string) (flow, error) {
	f := flow{ReturnTo: returnTo}
	for _, p := range []*string{&f.State, &f.Nonce, &f.Verifier} {
		v, err := randomString(s.rand)
		if err != nil {
			return f, err
		}
		*p = v
	}
	raw, err := json.Marshal(f)
	if err != nil {
		return f, err
	}
	s.setCookie(w, flowCookie(f.State), base64.RawURLEncoding.EncodeToString(raw), signInTTL)
	return f, nil
}

// finishFlow returns the flow that this browser started with the given state.
func (s *Service) finishFlow(w http.ResponseWriter, r *http.Request, state string) (flow, bool) {
	var f flow
	if !stateRE.MatchString(state) {
		return f, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(s.cookie(r, flowCookie(state)))
	if err != nil || json.Unmarshal(raw, &f) != nil || f.State != state {
		return f, false
	}
	s.clearCookie(w, flowCookie(state))
	return f, true
}

func writeExpired(w http.ResponseWriter, again string) {
	WritePage(w, http.StatusBadRequest, Page{Title: "Sign-in expired", Lead: "The sign-in took too long or was started in another browser.", Links: []Link{{Text: "Try again", URL: again}}})
}

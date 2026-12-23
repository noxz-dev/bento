package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"bento/internal/core"
)

const oidcCallback = "/auth/callback"

// oidcMethod signs people in with OpenID Connect. The provider knows one
// redirect address, https://<control host>/auth/callback, for every environment.
type oidcMethod struct {
	*Service
	secret string
	http   *http.Client

	mu       sync.Mutex
	provider *oidc.Provider
}

func (m *oidcMethod) register(mux *http.ServeMux) {
	mux.HandleFunc("GET "+oidcCallback, m.callback)
}

// discover asks the provider on first use, so Bento starts while it is down.
func (m *oidcMethod) discover(ctx context.Context) (*oidc.Provider, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.provider != nil {
		return m.provider, nil
	}
	p, err := oidc.NewProvider(oidc.ClientContext(ctx, m.http), m.cfg.Auth.Issuer)
	if err != nil {
		return nil, core.Wrap(core.ReasonSharedServerDown, err, "the identity provider does not answer")
	}
	m.provider = p
	return p, nil
}

func (m *oidcMethod) client(r *http.Request, p *oidc.Provider) *oauth2.Config {
	return &oauth2.Config{
		ClientID: m.cfg.Auth.ClientID, ClientSecret: m.secret, Endpoint: p.Endpoint(),
		RedirectURL: m.URL(r, m.Control, oidcCallback), Scopes: []string{oidc.ScopeOpenID, "profile", "email"},
	}
}

func (m *oidcMethod) begin(w http.ResponseWriter, r *http.Request, returnTo string) {
	p, err := m.discover(r.Context())
	if err != nil {
		m.fail(w, r, err)
		return
	}
	f, err := m.startFlow(w, returnTo)
	if err != nil {
		m.fail(w, r, err)
		return
	}
	http.Redirect(w, r, m.client(r, p).AuthCodeURL(f.State, oidc.Nonce(f.Nonce), oauth2.S256ChallengeOption(f.Verifier)), http.StatusFound)
}

func (m *oidcMethod) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f, ok := m.finishFlow(w, r, q.Get("state"))
	if !ok {
		writeExpired(w)
		return
	}
	if code := q.Get("error"); code != "" {
		m.log.WarnContext(r.Context(), "identity provider refused the sign-in", "error", code, "description", q.Get("error_description"))
		m.fail(w, r, core.Errorf(core.ReasonForbidden, "the identity provider refused the sign-in"))
		return
	}
	id, err := m.identify(r, q.Get("code"), f)
	if err != nil {
		m.fail(w, r, err)
		return
	}
	m.openSession(w, r, id, sessionTTL, f.ReturnTo)
}

func (m *oidcMethod) identify(r *http.Request, code string, f flow) (core.Identity, error) {
	ctx := oidc.ClientContext(r.Context(), m.http)
	p, err := m.discover(ctx)
	if err != nil {
		return core.Identity{}, err
	}
	token, err := m.client(r, p).Exchange(ctx, code, oauth2.VerifierOption(f.Verifier))
	if err != nil {
		return core.Identity{}, core.Wrap(core.ReasonUnauthorized, err, "the identity provider did not accept the sign-in code")
	}
	raw, _ := token.Extra("id_token").(string)
	idToken, err := p.VerifierContext(ctx, &oidc.Config{ClientID: m.cfg.Auth.ClientID}).Verify(ctx, raw)
	if err != nil {
		return core.Identity{}, core.Wrap(core.ReasonUnauthorized, err, "the identity provider's token is not valid")
	}
	if idToken.Nonce != f.Nonce {
		return core.Identity{}, core.Errorf(core.ReasonUnauthorized, "the identity provider's token belongs to another sign-in")
	}
	var c struct {
		Email    string     `json:"email"`
		Verified *bool      `json:"email_verified"`
		Username string     `json:"preferred_username"`
		UPN      string     `json:"upn"`
		Name     string     `json:"name"`
		Roles    stringList `json:"roles"`
		Groups   stringList `json:"groups"`
	}
	if err := idToken.Claims(&c); err != nil {
		return core.Identity{}, core.Wrap(core.ReasonUnauthorized, err, "the identity provider's token cannot be read")
	}
	if c.Verified != nil && !*c.Verified {
		return core.Identity{}, core.Errorf(core.ReasonForbidden, "the identity provider has not verified this e-mail address")
	}
	email := c.Email
	for _, v := range []string{c.Username, c.UPN} {
		if email == "" {
			email = v
		}
	}
	if email == "" {
		return core.Identity{}, core.Errorf(core.ReasonForbidden, "the identity provider sent no e-mail address")
	}
	return m.admit(ctx, m.user(email, c.Name, append(c.Roles, c.Groups...)))
}

// stringList reads a claim that some providers send as one string.
type stringList []string

func (l *stringList) UnmarshalJSON(b []byte) error {
	var many []string
	if err := json.Unmarshal(b, &many); err == nil {
		*l = many
		return nil
	}
	var one string
	if err := json.Unmarshal(b, &one); err != nil {
		return err
	}
	*l = stringList{one}
	return nil
}

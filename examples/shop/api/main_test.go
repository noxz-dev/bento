package main

import (
	"context"
	"crypto/ed25519"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"shop.example/kit"
)

// The page signs in again after a 401, which does not help when the keys cannot be read.
func TestSignedInTellsABadTokenFromMissingKeys(t *testing.T) {
	public, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	token := kit.Sign(key, kit.Claims{Use: kit.UseInternal, Expires: time.Now().Add(time.Hour).Unix()})
	working := func(w http.ResponseWriter, _ *http.Request) { kit.JSON(w, http.StatusOK, kit.PublicKeys(public)) }
	for name, tt := range map[string]struct {
		auth  http.HandlerFunc
		token string
		want  int
	}{
		"good token":   {working, token, http.StatusOK},
		"bad token":    {working, "made-up", http.StatusUnauthorized},
		"missing keys": {http.NotFound, token, http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			auth := httptest.NewServer(tt.auth)
			defer auth.Close()
			s := &server{auth: &kit.Verifier{URL: auth.URL}}
			h := s.signedIn(func(http.ResponseWriter, *http.Request, kit.Claims) {})
			gone, leave := context.WithCancel(t.Context())
			leave()
			// The first customer leaves at once, and the second request comes before the
			// keys are asked for again.
			for i, ctx := range []context.Context{gone, t.Context()} {
				r, w := httptest.NewRequestWithContext(ctx, "GET", "/me", nil), httptest.NewRecorder()
				r.Header.Set("X-Internal-Token", tt.token)
				if h(w, r); w.Code != tt.want {
					t.Errorf("request %d: status %d, want %d", i+1, w.Code, tt.want)
				}
			}
		})
	}
}

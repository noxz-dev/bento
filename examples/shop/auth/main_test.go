package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

const bento = "https://bento.shop.example/auth/shared/callback?state=s1"

func newServer(t *testing.T) http.Handler {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return newService(key, "https://auth.shop.example", "shop.example").routes()
}

func do(h http.Handler, r *http.Request) *http.Response {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Result()
}

func redeem(t *testing.T, h http.Handler, ticket, returnTo string) (int, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"ticket": ticket, "return_to": returnTo})
	res := do(h, httptest.NewRequest("POST", "/redeem", strings.NewReader(string(body))))
	var who struct{ Email string }
	_ = json.NewDecoder(res.Body).Decode(&who)
	return res.StatusCode, who.Email
}

// signIn picks a person on the sign-in page. It returns the ticket and the page's cookie.
func signIn(t *testing.T, h http.Handler, returnTo string) (string, *http.Cookie) {
	t.Helper()
	form := url.Values{"return_to": {returnTo}, "email": {"ada@shop.example"}}
	r := httptest.NewRequest("POST", "/sign-in", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res := do(h, r)
	to, err := res.Location()
	if err != nil || len(res.Cookies()) != 1 {
		t.Fatalf("sign-in: status %d, %v", res.StatusCode, err)
	}
	return to.Query().Get("ticket"), res.Cookies()[0]
}

func TestRedeemOpensOneSignIn(t *testing.T) {
	h := newServer(t)
	ticket, _ := signIn(t, h, bento)
	for _, other := range []string{"", strings.Replace(bento, "s1", "s2", 1), "https://app-x.shop.example/auth/callback?to=%2F"} {
		if status, _ := redeem(t, h, ticket, other); status != http.StatusUnauthorized {
			t.Errorf("ticket for %s redeemed for %q: status %d", bento, other, status)
		}
	}
	if status, who := redeem(t, h, ticket, bento); status != http.StatusOK || who != "ada@shop.example" {
		t.Fatalf("status %d for %q", status, who)
	}
	if status, _ := redeem(t, h, ticket, bento); status != http.StatusUnauthorized {
		t.Errorf("a used ticket: status %d", status)
	}
}

// Branch code can fetch the token of its own environment. It must not open another.
func TestTestTokenIsForOneEnvironment(t *testing.T) {
	h := newServer(t)
	ask := func(path, env, token string) *http.Response {
		r := httptest.NewRequest("GET", path, nil)
		if env != "" {
			r.Header.Set("X-Bento-Environment", env)
		}
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		return do(h, r)
	}
	for _, tt := range []struct {
		issued, used string
		want         int
	}{{"a", "a", 200}, {"a", "b", 401}, {"a", "", 401}, {"", "b", 401}, {"~local", "b", 200}} {
		var login struct{ Token string }
		if err := json.NewDecoder(ask("/test-token", tt.issued, "").Body).Decode(&login); err != nil {
			t.Fatal(err)
		}
		if got := ask("/check", tt.used, login.Token).StatusCode; got != tt.want {
			t.Errorf("a token for %q in %q: status %d, want %d", tt.issued, tt.used, got, tt.want)
		}
	}
}

// Whatever reaches an environment must not lead to a sign-in at Bento.
func TestCredentialsOfEnvironmentsStayThere(t *testing.T) {
	h := newServer(t)
	var login struct{ Token string }
	if err := json.NewDecoder(do(h, httptest.NewRequest("GET", "/test-token", nil)).Body).Decode(&login); err != nil {
		t.Fatal(err)
	}

	forwarded := func(path string) *http.Request {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set("X-Forwarded-Host", "app-x.shop.example")
		r.Header.Set("X-Original-URI", "/orders?page=2&x=a b")
		return r
	}
	start, err := do(h, forwarded("/auth/start")).Location()
	if err != nil {
		t.Fatal(err)
	}
	returnTo := start.Query().Get("return_to")
	ticket, page := signIn(t, h, returnTo)
	back, _ := url.Parse(returnTo)
	q := back.Query()
	q.Set("ticket", ticket)
	res := do(h, forwarded("/auth/callback?"+q.Encode()))
	if res.StatusCode != http.StatusSeeOther || len(res.Cookies()) != 1 {
		t.Fatalf("callback of an environment: status %d", res.StatusCode)
	}
	session := res.Cookies()[0]

	bearer := httptest.NewRequest("GET", "/check", nil)
	bearer.Header.Set("Authorization", "Bearer "+login.Token)
	cookie := httptest.NewRequest("GET", "/check", nil)
	cookie.AddCookie(session)
	for name, r := range map[string]*http.Request{"test token": bearer, "session": cookie} {
		if res := do(h, r); res.StatusCode != http.StatusOK {
			t.Errorf("/check refuses the %s of an environment: %d", name, res.StatusCode)
		}
	}

	for name, credential := range map[string]string{"test token": login.Token, "session": session.Value, "used ticket": ticket, "sign-in cookie": page.Value} {
		if status, _ := redeem(t, h, credential, bento); status != http.StatusUnauthorized {
			t.Errorf("/redeem accepts a %s: %d", name, status)
		}
		// The sign-in page hands out tickets for Bento to whoever it knows.
		if name == "sign-in cookie" {
			continue
		}
		for _, cookieName := range []string{page.Name, session.Name} {
			r := httptest.NewRequest("GET", "/sign-in?return_to="+url.QueryEscape(bento), nil)
			r.AddCookie(&http.Cookie{Name: cookieName, Value: credential})
			if res := do(h, r); res.StatusCode != http.StatusOK {
				t.Errorf("the sign-in page gives a ticket for a %s", name)
			}
		}
	}

	r := httptest.NewRequest("GET", "/sign-in?return_to="+url.QueryEscape(bento), nil)
	r.AddCookie(page)
	if to, err := do(h, r).Location(); err != nil {
		t.Error("a person who is signed in has to pick again")
	} else if status, _ := redeem(t, h, to.Query().Get("ticket"), bento); status != http.StatusOK {
		t.Errorf("ticket of a second sign-in: status %d", status)
	}
	r = httptest.NewRequest("GET", "/check", nil)
	unused, _ := signIn(t, h, bento)
	r.Header.Set("Authorization", "Bearer "+unused)
	if res := do(h, r); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("/check accepts a ticket for Bento: %d", res.StatusCode)
	}
}

// The address after a sign-in comes from a link, so anybody can choose it.
func TestCallbackStaysOnItsHost(t *testing.T) {
	h := newServer(t)
	for to, want := range map[string]string{
		"/orders?page=2":        "/orders?page=2",
		"https://evil.example/": "/",
		"//evil.example":        "/",
		`/\evil.example`:        "/",
		`/./\evil.example`:      "/",
		`/a/../\evil.example/x`: "/",
	} {
		callback := "https://app-x.shop.example/auth/callback?" + url.Values{"to": {to}}.Encode()
		ticket, _ := signIn(t, h, callback)
		r := httptest.NewRequest("GET", callback+"&ticket="+ticket, nil)
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set("X-Forwarded-Host", "app-x.shop.example")
		if got := do(h, r).Header.Get("Location"); got != want {
			t.Errorf("%s leads to %q, want %q", to, got, want)
		}
	}
}

package auth_test

import (
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"bento/internal/auth"
	"bento/internal/auth/authtest"
	"bento/internal/core"
)

func addUser(t *testing.T, store *authtest.Store, id string, role core.UserRole) {
	t.Helper()
	if _, err := store.UpdateUser(t.Context(), id, func(u *core.User, _ bool) error { u.Role = role; return nil }); err != nil {
		t.Fatal(err)
	}
}

func invite(t *testing.T, store *authtest.Store, id string) string {
	t.Helper()
	secret, err := auth.NewSecret(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	end := time.Now().Add(time.Hour)
	err = store.SaveToken(t.Context(), core.Token{ID: secret[6:18], Hash: auth.HashToken(secret), Purpose: auth.PurposeInvite, OneTime: true,
		Identity: core.Identity{Kind: core.IdentityUser, ID: id}, ExpiresAt: &end})
	if err != nil {
		t.Fatal(err)
	}
	return secret
}

func text(t *testing.T, res *http.Response) string {
	t.Helper()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestInviteAndPassword(t *testing.T) {
	cfg := testConfig(t)
	s, store := newService(t, cfg)
	addUser(t, store, "anna@example.test", core.RoleUser)
	token := invite(t, store, "anna@example.test")
	b := newBrowser(t, site(s))

	if page := text(t, b.get(control+"/auth/invite?token="+token)); !strings.Contains(page, "anna@example.test") || strings.Contains(page, "role=\"alert\"") {
		t.Fatalf("invite page:\n%s", page)
	}
	set := func(b *browser, password, again string) *http.Response {
		return b.post(control+"/auth/invite", url.Values{"token": {token}, "password": {password}, "again": {again}}, control)
	}
	for _, bad := range [][2]string{{"short", "short"}, {"long enough for it", "but not the same"}} {
		if res := set(b, bad[0], bad[1]); res.StatusCode != http.StatusBadRequest || !strings.Contains(text(t, res), "role=\"alert\"") {
			t.Errorf("%v was answered with %d", bad, res.StatusCode)
		}
	}
	const first = "correct horse battery"
	if got := location(t, set(b, first, first)); got != control+"/" {
		t.Fatalf("after the password: %q", got)
	}
	if id := whoami(t, b.get(control+"/x")); id.ID != "anna@example.test" || id.Admin {
		t.Fatalf("%+v", id)
	}
	if res := set(newBrowser(t, site(s)), first, first); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("the link worked twice: %d", res.StatusCode)
	}

	// Somebody who opened an environment gets back there.
	other := newBrowser(t, site(s))
	next := location(t, other.get(envA+"/orders"))
	res := other.get(next)
	if policy := res.Header.Get("Content-Security-Policy"); !strings.Contains(policy, "form-action 'self' "+envA) {
		t.Errorf("the browser would refuse the way back: %s", policy)
	}
	enter := func(b *browser, password string) *http.Response {
		return b.post(control+"/auth/login", url.Values{"email": {" Anna@Example.test"}, "password": {password}, "next": {next}}, control)
	}
	if res := enter(other, "wrong password"); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("a wrong password: %d", res.StatusCode)
	}
	if got := location(t, enter(other, first)); got != next {
		t.Errorf("after the sign-in: %q", got)
	}

	// A new password ends the other sessions.
	const second = "another good password"
	change := func(current string) *http.Response {
		return b.post(control+"/auth/password", url.Values{"current": {current}, "password": {second}, "again": {second}}, control)
	}
	if res := change("wrong password"); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("a wrong present password: %d", res.StatusCode)
	}
	location(t, change(first))
	whoami(t, b.get(control+"/x"))
	if res := other.get(control + "/x"); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("the old session still works: %d", res.StatusCode)
	}
	if res := enter(other, first); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("the old password still works: %d", res.StatusCode)
	}
}

func TestPasswordsAreNotGuessedQuickly(t *testing.T) {
	s, store := newService(t, testConfig(t))
	addUser(t, store, "anna@example.test", core.RoleUser)
	b := newBrowser(t, site(s))
	for i := range 8 {
		res := b.post(control+"/auth/login", url.Values{"email": {"anna@example.test"}, "password": {"guess"}}, control)
		want := http.StatusUnauthorized
		if i >= 6 {
			want = http.StatusTooManyRequests
		}
		if res.StatusCode != want {
			t.Errorf("attempt %d: %d, want %d", i+1, res.StatusCode, want)
		}
	}
}

func TestRightsCountAtOnce(t *testing.T) {
	cfg := testConfig(t)
	s, store := newService(t, cfg)
	b := newBrowser(t, site(s))
	signInAsAdmin(t, cfg, b)
	agent, err := auth.NewSecret(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_ = store.SaveToken(t.Context(), core.Token{ID: "a", Hash: auth.HashToken(agent), Purpose: "agent", Identity: core.Identity{Kind: core.IdentityAgent, ID: "bot", Responsible: "admin"}})
	asAgent := func() bool {
		req := httptest.NewRequest("GET", control+"/", nil)
		req.Header.Set("Authorization", "Bearer "+agent)
		_, ok, err := s.Authenticate(req)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	patch := func(fn func(*core.User)) {
		_, _ = store.UpdateUser(t.Context(), "admin", func(u *core.User, _ bool) error { fn(u); return nil })
	}
	if !whoami(t, b.get(control+"/x")).Admin || !asAgent() {
		t.Fatal("not an admin with an agent")
	}
	patch(func(u *core.User) { u.Role = core.RoleUser })
	if whoami(t, b.get(control+"/x")).Admin {
		t.Error("still an admin")
	}
	patch(func(u *core.User) { u.Blocked = true })
	if res := b.get(control + "/x"); res.StatusCode != http.StatusUnauthorized || asAgent() {
		t.Error("a blocked person or their agent gets in")
	}
	signInAsAdmin(t, cfg, b) // the way back in
	if !whoami(t, b.get(control+"/x")).Admin {
		t.Error("the admin link does not restore the role")
	}
	store.Forget("admin")
	if res := b.get(control + "/x"); res.StatusCode != http.StatusUnauthorized {
		t.Error("a removed person gets in")
	}
}

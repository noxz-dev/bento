package proxy_test

import (
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"bento/internal/api"
	"bento/internal/api/apitest"
	"bento/internal/auth"
	"bento/internal/auth/authtest"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/proxy"
	"bento/internal/urls"
)

// Plain HTTP on names below .localhost and a port of its own, with every real
// part in place and a client that keeps cookies the way a browser does.
func TestDevelopmentMode(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{BaseDomain: "envs.localhost", ControlHost: "bento.localhost", Listen: listener.Addr().String(), DataDir: t.TempDir(), InsecureTLS: true}
	cfg.ApplyDefaults(cfg.DataDir)
	service, err := auth.New(auth.Options{Config: cfg, Store: authtest.NewStore()})
	if err != nil {
		t.Fatal(err)
	}
	f := setup(t, func(d *proxy.Deps) {
		d.Config, d.Auth = cfg, service
		d.Control = api.New(api.Deps{Ops: apitest.New(), Auth: service, Static: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "dashboard") })})
	})
	front := &httptest.Server{Listener: listener, Config: &http.Server{Handler: f.proxy}}
	front.Start()
	defer front.Close()

	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar, Transport: urls.Transport}
	browser.CheckRedirect = func(r *http.Request, _ []*http.Request) error {
		for _, c := range r.Response.Cookies() {
			if c.Secure || c.Domain != "" || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || strings.HasPrefix(c.Name, "__") {
				t.Errorf("cookie of %s: %v", r.Response.Request.URL.Host, c)
			}
		}
		return nil
	}
	open := func(do func() (*http.Response, error)) (string, string) {
		t.Helper()
		res, err := do()
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.Request.URL.String(), string(body)
	}
	get := func(target string) (string, string) {
		t.Helper()
		return open(func() (*http.Response, error) {
			req, _ := http.NewRequest("GET", target, nil)
			req.Header.Set("Accept", html)
			return browser.Do(req)
		})
	}

	control, admin := urls.Control(cfg), urls.Environment(cfg, "admin", "shop")
	if at, body := get(admin + "/orders?page=2"); !strings.HasPrefix(at, control+"/auth/env?") || !strings.Contains(body, "one-time link") {
		t.Fatalf("signed out, the browser ends at %s:\n%s", at, body)
	}
	link, err := auth.CreateAdminLink(cfg, rand.Reader)
	if err != nil || !strings.HasPrefix(link, control+"/auth/admin?token=") {
		t.Fatalf("%s %v", link, err)
	}
	get(link)
	u, _ := url.Parse(link)
	if at, body := open(func() (*http.Response, error) { return browser.PostForm(control+"/auth/admin", u.Query()) }); at != control+"/" || body != "dashboard" {
		t.Fatalf("the sign-in ends at %s: %s", at, body)
	}
	if at, body := get(admin + "/orders?page=2"); at != admin+"/orders?page=2" || body != "backend /orders?page=2" {
		t.Fatalf("signed in, the browser ends at %s:\n%s", at, body)
	}
	controlURL, _ := url.Parse(control)
	adminURL, _ := url.Parse(admin)
	if a, b := jar.Cookies(controlURL), jar.Cookies(adminURL); len(a) != 1 || len(b) != 1 || a[0].Value == b[0].Value {
		t.Errorf("cookies: %v and %v", a, b)
	}

	// The API behind the same session, and the CSRF rule.
	if _, body := get(control + "/api/v1/me"); !strings.Contains(body, `"id":"admin"`) {
		t.Errorf("me: %s", body)
	}
	if _, body := open(func() (*http.Response, error) {
		return browser.Post(control+"/api/v1/environments", "application/json", strings.NewReader("{}"))
	}); !strings.Contains(body, string(core.ReasonForbidden)) {
		t.Errorf("a post without the CSRF header: %s", body)
	}
}

package urls_test

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"bento/internal/config"
	"bento/internal/urls"
)

func TestAddresses(t *testing.T) {
	for _, c := range []struct {
		name         string
		cfg          config.Config
		control, env string
	}{
		{"production", config.Config{ControlHost: "Bento.example.test", BaseDomain: "envs.example.test", Listen: ":443"},
			"https://bento.example.test", "https://app-shop.envs.example.test"},
		{"another port", config.Config{ControlHost: "bento.example.test", BaseDomain: "envs.example.test", Listen: "10.0.0.1:8443"},
			"https://bento.example.test:8443", "https://app-shop.envs.example.test:8443"},
		{"development", config.Config{ControlHost: "bento.localhost", BaseDomain: "envs.localhost", Listen: ":8080", InsecureTLS: true},
			"http://bento.localhost:8080", "http://app-shop.envs.localhost:8080"},
		{"development on port 80", config.Config{ControlHost: "bento.localhost", BaseDomain: "envs.localhost", Listen: ":80", InsecureTLS: true},
			"http://bento.localhost", "http://app-shop.envs.localhost"},
		{"forwarded port", config.Config{ControlHost: "bento.example.test:443", BaseDomain: "envs.example.test", Listen: ":8443"},
			"https://bento.example.test", "https://app-shop.envs.example.test"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := urls.Control(&c.cfg); got != c.control {
				t.Errorf("control %s, want %s", got, c.control)
			}
			if got := urls.Environment(&c.cfg, "app", "shop"); got != c.env {
				t.Errorf("environment %s, want %s", got, c.env)
			}
		})
	}
}

func TestNamesBelowLocalhostAreThisMachine(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.Host) }))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	host := "app-shop.envs.localhost:" + port
	res, err := (&http.Client{Transport: urls.Transport}).Get("http://" + host)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if body, _ := io.ReadAll(res.Body); string(body) != host {
		t.Errorf("the server was asked for %q", body)
	}
}

package registry_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/registry"
)

const (
	index    = `{"mediaType":"application/vnd.oci.image.index.v1+json"}`
	tag      = "4f9c2e1aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	password = "hush"
)

var want = func() core.Digest {
	s := sha256.Sum256([]byte(index))
	return core.Digest("sha256:" + hex.EncodeToString(s[:]))
}()

// manifests answers platform/api:<tag> with the index. digestHeader can be left out.
func manifests(digestHeader bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/platform/api/manifests/"+tag {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if !strings.HasPrefix(r.Header.Get("Accept"), "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json") {
			http.Error(w, "single-architecture manifest requested", http.StatusNotAcceptable)
			return
		}
		if digestHeader {
			w.Header().Set("Docker-Content-Digest", string(want))
		}
		if r.Method == http.MethodGet {
			w.Write([]byte(index))
		}
	}
}

func client(srv *httptest.Server, pass *string) (*registry.Client, string) {
	host := strings.TrimPrefix(srv.URL, "http://")
	cfg := config.Registry{URL: host + "/platform", User: "bento", Insecure: true}
	return registry.New(cfg, func() (string, error) { return *pass, nil }), host + "/platform/api"
}

func check(t *testing.T, c *registry.Client, image string) {
	t.Helper()
	d, found, err := c.Resolve(t.Context(), image, tag)
	if err != nil || !found || d != want {
		t.Errorf("got %s, %t, %v", d, found, err)
	}
	if d, found, err := c.Resolve(t.Context(), image, "0000"); err != nil || found || d != "" {
		t.Errorf("missing tag: %s, %t, %v", d, found, err)
	}
}

func TestAnonymous(t *testing.T) {
	for _, header := range []bool{true, false} {
		srv := httptest.NewServer(manifests(header))
		pass := ""
		c, image := client(srv, &pass)
		check(t, c, image)
		srv.Close()
	}
}

func TestBasic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); u != "bento" || p != password {
			w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		manifests(true)(w, r)
	}))
	defer srv.Close()
	pass := password
	c, image := client(srv, &pass)
	check(t, c, image)

	pass = "wrong"
	if _, _, err := c.Resolve(t.Context(), image, tag); !core.IsReason(err, core.ReasonRegistryUnavailable) {
		t.Errorf("wrong password: %v", err)
	}
	pass = password // rotated, no restart
	check(t, c, image)
}

func TestBearer(t *testing.T) {
	var issued atomic.Int32
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if _, p, _ := r.BasicAuth(); p != password || r.URL.Query().Get("scope") != "repository:platform/api:pull" || r.URL.Query().Get("service") != "reg" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprintf(w, `{"token":"t%d","expires_in":300}`, issued.Add(1))
	})
	valid := "t1"
	mux.HandleFunc("/v2/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+valid {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="reg",scope="repository:platform/api:pull"`, srv.URL))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		manifests(true)(w, r)
	})
	pass := password
	c, image := client(srv, &pass)
	check(t, c, image)
	if n := issued.Load(); n != 1 {
		t.Errorf("%d tokens for two lookups, want 1", n)
	}
	valid = "t2" // the registry revoked the first token
	check(t, c, image)

	valid, pass = "none", "wrong"
	if _, _, err := c.Resolve(t.Context(), image, tag); !core.IsReason(err, core.ReasonRegistryUnavailable) {
		t.Errorf("wrong password: %v", err)
	}
}

func TestEverythingButA404IsAnError(t *testing.T) {
	for _, status := range []int{400, 403, 429, 500, 503} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		pass := ""
		c, image := client(srv, &pass)
		if _, found, err := c.Resolve(t.Context(), image, tag); found || !core.IsReason(err, core.ReasonRegistryUnavailable) {
			t.Errorf("HTTP %d: %t, %v", status, found, err)
		}
		srv.Close()
		if _, _, err := c.Resolve(t.Context(), image, tag); !core.IsReason(err, core.ReasonRegistryUnavailable) {
			t.Errorf("closed server: %v", err)
		}
	}
}

func TestCredentialsStayWithTheirRegistry(t *testing.T) {
	leaked, asked := false, false
	foreign := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _, sent := r.BasicAuth()
		leaked, asked = leaked || sent, true
		w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer foreign.Close()
	old := http.DefaultTransport
	http.DefaultTransport = foreign.Client().Transport // trusts the test certificate
	defer func() { http.DefaultTransport = old }()
	own := httptest.NewServer(manifests(true))
	defer own.Close()
	pass := password
	c, _ := client(own, &pass)
	if _, _, err := c.Resolve(t.Context(), strings.TrimPrefix(foreign.URL, "https://")+"/x", tag); err == nil || leaked || !asked {
		t.Errorf("err = %v, leaked = %t, asked = %t", err, leaked, asked)
	}
}

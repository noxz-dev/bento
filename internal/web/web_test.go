package web

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func built(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{
		"index.html":           "<title>Bento</title>",
		"favicon.svg":          "<svg/>",
		".gitkeep":             "",
		"assets/app-abc123.js": "app()",
		"assets/a-123.woff2":   "font",
	} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func get(h http.Handler, method, target string, header ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, nil)
	for i := 0; i+1 < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestHandler(t *testing.T) {
	h := Handler(built(t))
	const immutable = "public, max-age=31536000, immutable"
	for _, tc := range []struct {
		method, path string
		status       int
		cache, body  string
	}{
		{"GET", "/", 200, "no-cache", "Bento"},
		{"GET", "/index.html", 200, "no-cache", "Bento"},
		{"GET", "/environments/checkout-v2/logs?component=api", 200, "no-cache", "Bento"},
		{"GET", "/join?env=a&repo=b&pr=1", 200, "no-cache", "Bento"},
		{"GET", "/favicon.svg", 200, "no-cache", "<svg/>"},
		{"GET", "/assets/app-abc123.js", 200, immutable, "app()"},
		{"HEAD", "/assets/app-abc123.js", 200, immutable, ""},
		{"GET", "/assets/app-old.js", 404, "no-store", "not found"},
		{"GET", "/assets", 404, "no-store", "not found"},
		{"GET", "/robots.txt", 404, "no-store", "not found"},
		{"GET", "/.gitkeep", 404, "no-store", "not found"},
		{"GET", "/../../etc/passwd.txt", 404, "no-store", "not found"},
		{"POST", "/", 405, "", "method not allowed"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			w := get(h, tc.method, tc.path)
			if w.Code != tc.status {
				t.Errorf("status = %d, want %d", w.Code, tc.status)
			}
			if got := w.Header().Get("Cache-Control"); got != tc.cache {
				t.Errorf("Cache-Control = %q, want %q", got, tc.cache)
			}
			if !strings.Contains(w.Body.String(), tc.body) {
				t.Errorf("body = %q, want it to contain %q", w.Body.String(), tc.body)
			}
		})
	}
}

func TestUnchangedPageIsNotSentAgain(t *testing.T) {
	h := Handler(built(t))
	etag := get(h, "GET", "/").Header().Get("ETag")
	if etag == "" {
		t.Fatal("index.html has no ETag")
	}
	if w := get(h, "GET", "/environments/x", "If-None-Match", etag); w.Code != http.StatusNotModified {
		t.Errorf("status = %d, want 304", w.Code)
	}
}

func TestPageAllowsOnlyItsOwnScripts(t *testing.T) {
	csp := get(Handler(built(t)), "GET", "/").Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'self'") || strings.Contains(csp, "unsafe") {
		t.Errorf("Content-Security-Policy = %q", csp)
	}
}

func TestFontType(t *testing.T) {
	if got := get(Handler(built(t)), "GET", "/assets/a-123.woff2").Header().Get("Content-Type"); got != "font/woff2" {
		t.Errorf("Content-Type = %q", got)
	}
}

func TestNotBuilt(t *testing.T) {
	dir := t.TempDir()
	w := get(Handler(dir), "GET", "/environments")
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
	for _, want := range []string{"pnpm build", dir} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("page does not mention %q:\n%s", want, w.Body)
		}
	}
}

// Whether or not the dashboard was built before this test, the embedded copy answers.
func TestEmbedded(t *testing.T) {
	if w := get(Handler(""), "GET", "/"); w.Code != 200 && w.Code != 503 {
		t.Errorf("status = %d", w.Code)
	}
}

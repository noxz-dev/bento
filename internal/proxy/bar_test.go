package proxy_test

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"bento/internal/core"
	"bento/internal/proxy"
)

var visit = []string{"Accept", html, "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document", "Accept-Encoding", "gzip"}

func TestOnlyPagesThatAPersonOpensHaveTheBar(t *testing.T) {
	f := setup(t)
	const page = "<!doctype html><title>Shop</title><p>Hello</p></html>"
	for _, c := range []struct {
		name    string
		request []string
		answer  []string
		status  int
		want    bool
	}{
		{"a page", visit, []string{"Content-Type", "text/html; charset=utf-8"}, 200, true},
		{"an error page", visit, []string{"Content-Type", "text/html"}, 404, true},
		{"a program", nil, []string{"Content-Type", "text/html"}, 200, false},
		{"an agent", append(slices.Clone(visit), "Authorization", "Bearer bot"), []string{"Content-Type", "text/html"}, 200, false},
		{"a frame", []string{"Accept", html, "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "iframe"}, []string{"Content-Type", "text/html"}, 200, false},
		{"a part of a page", []string{"Accept", "text/html", "Sec-Fetch-Mode", "cors", "Sec-Fetch-Dest", "empty"}, []string{"Content-Type", "text/html"}, 200, false},
		{"data", visit, []string{"Content-Type", "application/json"}, 200, false},
		{"a download", visit, []string{"Content-Type", "text/html", "Content-Disposition", "Attachment; filename=a.html"}, 200, false},
		{"packed anyway", visit, []string{"Content-Type", "text/html", "Content-Encoding", "br"}, 200, false},
		{"a redirect", visit, []string{"Content-Type", "text/html", "Location", "/x"}, 302, false},
	} {
		f.backend = func(w http.ResponseWriter, r *http.Request) {
			for i := 0; i < len(c.answer); i += 2 {
				w.Header().Set(c.answer[i], c.answer[i+1])
			}
			w.Header().Set("ETag", `"one"`)
			w.Header().Set("Content-Length", strconv.Itoa(len(page)))
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, page)
		}
		res, body := f.do("GET", app+"/", "", c.request...)
		rest, whole := strings.CutPrefix(body, page)
		if !whole || res.StatusCode != c.status || strings.Contains(rest, `<script src="/.bento/bar.js?`) != c.want || !c.want && rest != "" {
			t.Errorf("%s: %d %q", c.name, res.StatusCode, body)
		}
		if want := map[bool]string{true: `W/"one"`, false: `"one"`}[c.want]; res.Header.Get("ETag") != want || res.ContentLength != int64(len(body)) {
			t.Errorf("%s: ETag %s, length %d of %d", c.name, res.Header.Get("ETag"), res.ContentLength, len(body))
		}
	}
}

func TestTheBarLeavesThePolicyOfAPageAlone(t *testing.T) {
	f := setup(t)
	for policy, nonce := range map[string]string{
		"script-src 'nonce-abc+/9=' 'strict-dynamic'; style-src 'nonce-no'": ` nonce="abc+/9="`,
		"default-src 'self' 'nonce-x1'":                                     ` nonce="x1"`,
		"default-src 'self'; style-src 'nonce-no'":                          "",
		`script-src 'nonce-"><script>'`:                                     "",
	} {
		f.backend = func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Accept-Encoding") != "" {
				t.Error("the page may come packed")
			}
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Content-Security-Policy", policy)
			_, _ = io.WriteString(w, "<p>")
			_ = http.NewResponseController(w).Flush()
		}
		res, body := f.do("GET", app+"/", "", visit...)
		if !strings.HasSuffix(body, `" async`+nonce+`></script>`) || res.Header.Get("Content-Security-Policy") != policy {
			t.Errorf("%s: %q", policy, body)
		}
	}
}

func TestWhatTheBarKnows(t *testing.T) {
	f := setup(t)
	facts := func(headers ...string) map[string]any {
		t.Helper()
		res, body := f.do("GET", app+"/.bento/bar", "", headers...)
		var v map[string]any
		if err := json.Unmarshal([]byte(body), &v); err != nil || res.StatusCode != 200 || res.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%d %q %v", res.StatusCode, body, err)
		}
		return v
	}
	if v := facts("Authorization", "Bearer anna"); v["comment"] != nil || v["environment"] != "shop" || v["dashboard"] != "http://bento.envs.example.test/environments/shop" {
		t.Errorf("without a pull request: %v", v)
	}
	e, _ := environment()
	e.Layers.Members = map[string]core.Member{
		"web#1": {PRKey: core.PRKey{Repo: "web", Number: 1}, State: core.PROpen, Title: "Card form", URL: "https://git.test/1"},
		"api#2": {PRKey: core.PRKey{Repo: "api", Number: 2}, State: core.PRCompleted, Title: "Done"},
	}
	f.store.set(e)
	if _, body := f.do("GET", "http://nope-shop.envs.example.test/", ""); body == "" { // reads the store again
		t.Fatal("no answer")
	}
	v := facts("Authorization", "Bearer anna")
	if pulls, _ := v["pulls"].([]any); len(pulls) != 1 || v["comment"] != "http://bento.envs.example.test/comment?env=shop&expose=app" {
		t.Errorf("signed in: %v", v)
	}
	if v := facts(); v["pulls"] != nil || v["comment"] == nil {
		t.Errorf("a stranger: %v", v)
	}

	res, script := f.do("GET", app+"/.bento/bar.js", "")
	if !strings.HasPrefix(res.Header.Get("Content-Type"), "text/javascript") || !strings.Contains(script, "bento-bar") {
		t.Errorf("%d %.80q", res.StatusCode, script)
	}
}

func TestTheBarCanBeSwitchedOff(t *testing.T) {
	off := false
	f := setup(t, func(d *proxy.Deps) { d.Config.PreviewBar = &off })
	f.backend = func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Encoding") != "gzip" {
			t.Error("the request was changed")
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<p>")
	}
	if _, body := f.do("GET", app+"/", "", visit...); body != "<p>" {
		t.Errorf("%q", body)
	}
	for _, path := range []string{"/.bento/bar", "/.bento/bar.js"} {
		if res, _ := f.do("GET", app+path, ""); res.StatusCode != 404 {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}
}

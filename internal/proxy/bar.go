package proxy

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"bento/internal/api/wire"
	"bento/internal/auth"
	"bento/internal/core"
)

// The bar tells whoever opens a page of an environment what runs there, and lets
// them comment on it. Its script runs beside branch code, so it holds nothing
// that is worth stealing and can send nothing: it only opens the dashboard,
// where the person writes the comment.
const (
	barScript = auth.EnvPath + "bar.js"
	barFacts  = auth.EnvPath + "bar"
)

//go:embed bar.js
var barJS []byte

var barTag = func() string {
	sum := sha256.Sum256(barJS)
	return hex.EncodeToString(sum[:6])
}()

func (p *Proxy) barOn() bool { return p.Config.PreviewBar == nil || *p.Config.PreviewBar }

// wantsBar: a person opens a page in a browser. Programs, frames and agents get
// exactly what the service sends.
func (p *Proxy) wantsBar(r *http.Request) bool {
	_, bearer := auth.BearerToken(r)
	return p.barOn() && !bearer && isVisit(r) && r.Header.Get("Sec-Fetch-Dest") == "document"
}

// addBar appends the script to a page. After the end is where a browser takes it
// as well, and nothing has to be read or changed on the way there.
func addBar(res *http.Response) {
	h := res.Header
	kind, _, _ := mime.ParseMediaType(h.Get("Content-Type"))
	attachment := strings.HasPrefix(strings.ToLower(strings.TrimSpace(h.Get("Content-Disposition"))), "attachment")
	if kind != "text/html" || res.StatusCode == http.StatusNoContent || res.StatusCode == http.StatusNotModified || res.StatusCode == http.StatusPartialContent ||
		h.Get("Content-Encoding") != "" || attachment || res.StatusCode >= 300 && res.StatusCode < 400 {
		return
	}
	tag := `<script src="` + barScript + `?` + barTag + `" async` + nonceOf(h) + `></script>`
	res.Body = &appended{Reader: io.MultiReader(res.Body, strings.NewReader(tag)), Closer: res.Body}
	if res.ContentLength >= 0 {
		res.ContentLength += int64(len(tag))
		h.Set("Content-Length", strconv.FormatInt(res.ContentLength, 10))
	}
	// The bytes are not the ones that the service described.
	for _, name := range []string{"Digest", "Content-Digest", "Repr-Digest", "Content-Md5", "Accept-Ranges"} {
		h.Del(name)
	}
	if tag := h.Get("ETag"); tag != "" && !strings.HasPrefix(tag, "W/") {
		h.Set("ETag", "W/"+tag)
	}
}

type appended struct {
	io.Reader
	io.Closer
}

var nonceRE = regexp.MustCompile(`'nonce-([A-Za-z0-9+/_-]+={0,2})'`)

// nonceOf lets the script run under a policy that names scripts by a nonce. The
// policy itself stays as the service sent it, because it is part of what people
// test. One that forbids the script has no bar.
func nonceOf(h http.Header) string {
	for _, policy := range h.Values("Content-Security-Policy") {
		for directive := range strings.SplitSeq(policy, ";") {
			name, _, _ := strings.Cut(strings.TrimSpace(directive), " ")
			if !slices.Contains([]string{"script-src", "script-src-elem", "default-src"}, strings.ToLower(name)) {
				continue
			}
			if m := nonceRE.FindStringSubmatch(directive); m != nil {
				return ` nonce="` + m[1] + `"`
			}
		}
	}
	return ""
}

type barPull struct {
	Name  string `json:"name"`
	Title string `json:"title"`
	URL   string `json:"url,omitempty"`
}

type barView struct {
	Environment string    `json:"environment"`
	Dashboard   string    `json:"dashboard"`
	Comment     string    `json:"comment,omitempty"` // where a comment is written; missing when no pull request can take one
	Pulls       []barPull `json:"pulls,omitempty"`   // only for people who are signed in
}

func (p *Proxy) bar(w http.ResponseWriter, r *http.Request, s site, expose string) {
	if !p.barOn() || r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.URL.Path == barScript {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		if r.URL.RawQuery == barTag {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		w.Header().Set("ETag", `"`+barTag+`"`)
		http.ServeContent(w, r, "bar.js", time.Time{}, bytes.NewReader(barJS))
		return
	}
	v := barView{Environment: s.env.Name, Dashboard: p.dashboard(r, s.env.Name, "")}
	_, known, _ := p.Auth.Authenticate(r)
	keys := make([]string, 0, len(s.env.Layers.Members))
	for key, m := range s.env.Layers.Members {
		if m.State == core.PROpen {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	if len(keys) > 0 {
		v.Comment = p.sites.URL(r, p.sites.Control, "/comment?"+url.Values{"env": {s.env.Name}, "expose": {expose}}.Encode())
	}
	for _, key := range keys {
		if m := s.env.Layers.Members[key]; known {
			v.Pulls = append(v.Pulls, barPull{Name: key, Title: m.Title, URL: m.URL})
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	wire.WriteJSON(w, http.StatusOK, v)
}

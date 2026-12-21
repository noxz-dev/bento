// Package web serves the dashboard, whose source is in /web, from the binary.
package web

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"html/template"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"
	"time"
)

//go:embed all:dist
var embedded embed.FS

// Component logs, pull request titles and branch names reach the page, so it may
// run nothing but its own scripts.
const contentPolicy = "default-src 'self'; img-src 'self' data:; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// Handler serves the embedded dashboard, or the files in devDir when it is set.
func Handler(devDir string) http.Handler {
	if devDir != "" {
		return handler(os.DirFS(devDir), devDir)
	}
	dist, err := fs.Sub(embedded, "dist")
	if err != nil {
		panic(err) // the embed pattern above guarantees the directory
	}
	return handler(dist, "")
}

func handler(files fs.FS, dir string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")

		name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		asset := strings.HasPrefix(name+"/", "assets/")
		if name != "" && name != "index.html" && !hidden(name) {
			if content, err := fs.ReadFile(files, name); err == nil {
				if asset {
					h.Set("Cache-Control", "public, max-age=31536000, immutable")
				} else {
					h.Set("Cache-Control", "no-cache")
				}
				serve(w, r, name, content)
				return
			}
		}
		// Client routes never contain a dot: environment names forbid it.
		if asset || path.Ext(name) != "" && name != "index.html" {
			h.Set("Cache-Control", "no-store")
			http.NotFound(w, r)
			return
		}

		h.Set("Cache-Control", "no-cache")
		h.Set("Content-Security-Policy", contentPolicy)
		index, err := fs.ReadFile(files, "index.html")
		if err != nil {
			h.Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = notBuilt.Execute(w, dir)
			return
		}
		serve(w, r, "index.html", index)
	})
}

func hidden(name string) bool {
	return strings.HasPrefix(name, ".") || strings.Contains(name, "/.")
}

func serve(w http.ResponseWriter, r *http.Request, name string, content []byte) {
	if path.Ext(name) == ".woff2" { // not in Go's built-in table
		w.Header().Set("Content-Type", "font/woff2")
	}
	sum := sha256.Sum256(content)
	w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:8])+`"`)
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(content))
}

var notBuilt = template.Must(template.New("not-built").Parse(`<!doctype html>
<html lang="en">
<meta charset="utf-8">
<meta name="viewport" content="width=device-width">
<title>Dashboard not built</title>
<h1>The dashboard is not built</h1>
{{if .}}<p>There is no <code>index.html</code> in <code>{{.}}</code>. Run <code>pnpm install &amp;&amp; pnpm build</code> in <code>/web</code>, then reload this page.</p>
{{else}}<p>This binary was compiled without the dashboard files. Run <code>pnpm install &amp;&amp; pnpm build</code> in <code>/web</code>, then compile it again.</p>
{{end}}<p>The API, the CLI and the MCP server work without it.</p>
</html>
`))

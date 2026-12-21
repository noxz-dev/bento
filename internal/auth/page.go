package auth

import (
	"crypto/sha256"
	"encoding/base64"
	"html/template"
	"net/http"
	"strings"
)

type Link struct{ Text, URL string }

// Form posts to the hostname the page was served from.
type Form struct {
	Action string
	Button string
	Fields map[string]string
}

// Page is a complete small HTML page without scripts, for the moments when the
// dashboard is not there: signing in, and environments that cannot answer.
type Page struct {
	Title   string
	Lead    string
	Text    string
	Badge   string // state of an environment
	Tone    string // "", "busy" or "bad"; colours the badge
	Details []Detail
	Form    *Form
	Links   []Link
	Refresh int // seconds; 0 for never

	formTargets []string
}

type Detail struct{ Name, Value string }

func (p Page) CSS() template.CSS { return pageCSS }

const pageCSS template.CSS = `
:root{color-scheme:light dark;--bg:#f6f5f2;--card:#fff;--ink:#1d1c1a;--soft:#66625b;--line:#e2dfd8;--accent:#1d1c1a;--on:#fff;--busy:#8a5a00;--bad:#a8281c}
@media (prefers-color-scheme:dark){:root{--bg:#171614;--card:#201f1c;--ink:#f0eee9;--soft:#a5a097;--line:#35332e;--accent:#f0eee9;--on:#171614;--busy:#e7b45a;--bad:#f08a7d}}
*{box-sizing:border-box}
body{margin:0;min-height:100vh;display:grid;place-items:center;padding:24px;background:var(--bg);color:var(--ink);font:16px/1.5 system-ui,-apple-system,"Segoe UI",sans-serif}
main{width:100%;max-width:480px;background:var(--card);border:1px solid var(--line);border-radius:14px;padding:32px}
.badge{display:inline-block;margin:0 0 12px;font-size:13px;font-weight:600;color:var(--soft)}
.busy{color:var(--busy)}.bad{color:var(--bad)}
h1{margin:0 0 8px;font-size:24px;line-height:1.25;letter-spacing:-.01em;text-wrap:balance;overflow-wrap:anywhere}
p{margin:0 0 12px;text-wrap:pretty;overflow-wrap:anywhere}
.soft{color:var(--soft)}
dl{margin:20px 0;border-top:1px solid var(--line)}
dl div{display:flex;gap:16px;justify-content:space-between;padding:10px 0;border-bottom:1px solid var(--line)}
dt{color:var(--soft)}dd{margin:0;text-align:right;overflow-wrap:anywhere}
.actions{display:flex;flex-wrap:wrap;gap:16px;align-items:center;margin-top:24px}
button{font:inherit;font-weight:600;min-height:44px;padding:0 20px;border:0;border-radius:9px;background:var(--accent);color:var(--on);cursor:pointer}
a{color:inherit;text-underline-offset:3px}
:focus-visible{outline:2px solid currentColor;outline-offset:3px}
`

var pageTemplate = template.Must(template.New("page").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex">
{{if .Refresh}}<meta http-equiv="refresh" content="{{.Refresh}}">
{{end}}<title>{{.Title}} · Bento</title>
<style>{{.CSS}}</style>
</head>
<body>
<main>
{{if .Badge}}<p class="badge {{.Tone}}">{{.Badge}}</p>
{{end}}<h1>{{.Title}}</h1>
<p>{{.Lead}}</p>
{{if .Text}}<p class="soft">{{.Text}}</p>
{{end}}{{if .Details}}<dl>{{range .Details}}<div><dt>{{.Name}}</dt><dd>{{.Value}}</dd></div>{{end}}</dl>
{{end}}{{if or .Form .Links}}<div class="actions">
{{with .Form}}<form method="post" action="{{.Action}}">{{range $name, $value := .Fields}}<input type="hidden" name="{{$name}}" value="{{$value}}">{{end}}<button type="submit">{{.Button}}</button></form>
{{end}}{{range .Links}}<a href="{{.URL}}">{{.Text}}</a>
{{end}}</div>
{{end}}</main>
</body>
</html>
`))

var styleHash = func() string {
	sum := sha256.Sum256([]byte(pageCSS))
	return base64.StdEncoding.EncodeToString(sum[:])
}()

func WritePage(w http.ResponseWriter, status int, p Page) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "same-origin")
	// Browsers apply form-action to the redirect that follows a post as well.
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'sha256-"+styleHash+"'; base-uri 'none'; frame-ancestors 'none'; form-action "+strings.Join(append([]string{"'self'"}, p.formTargets...), " "))
	w.WriteHeader(status)
	_ = pageTemplate.Execute(w, p)
}

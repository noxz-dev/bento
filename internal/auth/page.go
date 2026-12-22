package auth

import (
	"crypto/sha256"
	"encoding/base64"
	"html/template"
	"net/http"
	"strings"
)

type Link struct {
	Text, URL string
	Main      bool // looks like a button
}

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

// The dashboard's look in one small sheet: zinc, one lime accent that carries dark
// text, the system's font.
const pageCSS template.CSS = `
:root{color-scheme:light dark;--page:#fafafa;--card:#fff;--ink:#18181b;--soft:#52525b;--line:#e4e4e7;--chip:#f4f4f5;--link:#4d7c0f;--focus:#65a30d;--busy:#92400e;--busy-bg:#fef3c7;--bad:#b91c1c;--bad-bg:#fee2e2}
@media (prefers-color-scheme:dark){:root{--page:#09090b;--card:#18181b;--ink:#f4f4f5;--soft:#a1a1aa;--line:#27272a;--chip:#27272a;--link:#a3e635;--focus:#a3e635;--busy:#fcd34d;--busy-bg:#451a03;--bad:#fca5a5;--bad-bg:#450a0a}}
*{box-sizing:border-box}
body{margin:0;min-height:100vh;display:grid;place-items:center;padding:16px;background:var(--page);color:var(--ink);font:14px/1.5 ui-sans-serif,system-ui,-apple-system,"Segoe UI",sans-serif;-webkit-font-smoothing:antialiased;-webkit-text-size-adjust:100%}
main{width:100%;max-width:400px;background:var(--card);border:1px solid var(--line);border-radius:8px;padding:20px}
.badge{display:inline-block;margin:0 0 10px;padding:1px 8px;border-radius:999px;font-size:12px;font-weight:500;background:var(--chip);color:var(--soft)}
.busy{background:var(--busy-bg);color:var(--busy)}.bad{background:var(--bad-bg);color:var(--bad)}
h1{margin:0 0 4px;font-size:16px;font-weight:600;line-height:1.35;text-wrap:balance;overflow-wrap:anywhere}
p{margin:0 0 8px;text-wrap:pretty;overflow-wrap:anywhere}
p:last-child{margin-bottom:0}
.soft,dt{color:var(--soft)}
dl{margin:14px 0 0;border-top:1px solid var(--line)}
dl div{display:flex;gap:16px;justify-content:space-between;padding:6px 0;border-bottom:1px solid var(--line)}
dd{margin:0;text-align:right;overflow-wrap:anywhere}
.actions{display:flex;flex-wrap:wrap;gap:8px 16px;align-items:center;margin-top:16px}
form{margin:0}
button,.main{display:inline-flex;align-items:center;min-height:32px;padding:0 14px;border:0;border-radius:8px;background:#84cc16;color:#1a2e05;font:inherit;font-weight:500;text-decoration:none;cursor:pointer}
@media (hover:hover){button:hover,.main:hover{background:#a3e635}}
@media (pointer:coarse){button,.main{min-height:44px}}
.quiet{color:var(--link);text-underline-offset:3px}
:focus-visible{outline:2px solid var(--focus);outline-offset:2px;border-radius:4px}
button:focus-visible,.main:focus-visible{border-radius:8px}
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
{{end}}{{range .Links}}<a class="{{if .Main}}main{{else}}quiet{{end}}" href="{{.URL}}">{{.Text}}</a>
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

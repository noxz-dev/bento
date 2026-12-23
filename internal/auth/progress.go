package auth

import (
	"fmt"
	"html/template"
	"net/http"
)

// Progress is a starting environment. Its page is Bento's logo, a box, that
// fills with one piece per service. The page asks ProgressPath for a new one and
// loads its address again when it is over.
type Progress struct {
	Title string   `json:"title"`
	Step  string   `json:"step"`  // what happens now
	Cells []string `json:"cells"` // "ready", "starting" and "waiting", in this order
	Ready bool     `json:"ready"`
	Over  bool     `json:"over"` // ready, or there is another page to see
}

const (
	ProgressPath = EnvPath + "status"
	maxCells     = 5 // more would be crumbs
)

// Cells turns numbers of services into pieces.
func Cells(ready, starting, total int) []string {
	n := min(max(total, 1), maxCells)
	out := make([]string, n)
	for i := range out {
		switch at := i * total / n; {
		case total == 0:
			out[i] = "waiting"
		// A piece that stands for several services is there when all of them are.
		case (i+1)*total/n <= ready:
			out[i] = "ready"
		case at < ready+starting:
			out[i] = "starting"
		default:
			out[i] = "waiting"
		}
	}
	return out
}

// piece is a rectangle in the units of the logo, with a radius for each corner
// from the top left clockwise.
type piece struct {
	State      string
	X, Y, W, H float64
	Corners    [4]float64
}

// The room for pieces: inside the thin walls of the box, with some air. Corners
// at the walls follow them.
const (
	roomX, roomY, roomW, roomH = 4.25, 7.25, 7.5, 5.5
	gap                        = 0.42
	outerCorner, innerCorner   = 1.25, 0.42
)

// Pieces lays the cells out in the box of the logo's b: a tall one on the
// left, the others in rows beside it whose joints do not line up.
func (p Progress) Pieces() []piece {
	const x, y, w, h = roomX, roomY, roomW, roomH
	n := len(p.Cells)
	if n == 0 {
		return nil
	}
	if n == 1 {
		return round([]piece{{State: p.Cells[0], X: x, Y: y, W: w, H: h}})
	}
	first := w * 0.58
	if n > 2 {
		first = w * (0.46 - 0.04*float64(n-3))
	}
	out := []piece{{State: p.Cells[0], X: x, Y: y, W: first, H: h}}
	rest := p.Cells[1:]
	rows := min(2, len(rest))
	height := (h - gap*float64(rows-1)) / float64(rows)
	for r := range rows {
		k := len(rest) / (rows - r)
		var row []string
		row, rest = rest[:k], rest[k:]
		sum := 0.0
		weight := func(i int) float64 {
			if (i+r)%2 == 0 {
				return 1.45
			}
			return 1
		}
		for i := range row {
			sum += weight(i)
		}
		at, room := x+first+gap, w-first-gap*float64(k)
		for i, state := range row {
			width := room * weight(i) / sum
			out = append(out, piece{State: state, X: at, Y: y + float64(r)*(height+gap), W: width, H: height})
			at += width + gap
		}
	}
	return round(out)
}

func round(pieces []piece) []piece {
	for i := range pieces {
		p := &pieces[i]
		left, right := p.X < roomX+0.01, p.X+p.W > roomX+roomW-0.01
		top, bottom := p.Y < roomY+0.01, p.Y+p.H > roomY+roomH-0.01
		for c, atWall := range []bool{top && left, top && right, bottom && right, bottom && left} {
			p.Corners[c] = innerCorner
			if atWall {
				p.Corners[c] = outerCorner
			}
		}
	}
	return pieces
}

func (p piece) Path() string {
	a, b, c, d := p.Corners[0], p.Corners[1], p.Corners[2], p.Corners[3]
	return fmt.Sprintf("M%.3f %.3fh%.3fa%g %g 0 0 1 %g %gv%.3fa%g %g 0 0 1 %g %gh%.3fa%g %g 0 0 1 %g %gv%.3fa%g %g 0 0 1 %g %gz",
		p.X+a, p.Y, p.W-a-b, b, b, b, b, p.H-b-c, c, c, -c, c, -(p.W - c - d), d, d, -d, -d, -(p.H - d - a), a, a, a, -a)
}

const progressCSS template.CSS = `
:root{color-scheme:light dark;--page:#fff;--ink:#18181b;--soft:#71717a;--piece:#7ccf00;--ease:cubic-bezier(.2,0,0,1)}
@media (prefers-color-scheme:dark){:root{--page:#18181b;--ink:#f4f4f5;--soft:#a1a1aa}}
*{box-sizing:border-box;margin:0}
body{min-height:100vh;min-height:100dvh;display:grid;grid-template-rows:1fr auto;justify-items:center;padding:24px;background:var(--page);color:var(--ink);font:15px/1.5 ui-sans-serif,system-ui,-apple-system,"Segoe UI",sans-serif;-webkit-font-smoothing:antialiased;-webkit-text-size-adjust:100%}
main{align-self:center;display:grid;justify-items:center;text-align:center;max-width:100%}
.mark{display:block;width:182px;height:208px;margin-bottom:32px;overflow:visible}
.wall{fill:none;stroke:currentColor;stroke-width:.9;stroke-linecap:round;stroke-linejoin:round;transition:stroke-width .7s var(--ease) .25s}
.done .wall{stroke-width:2.6}
.food{transform-origin:8px 10px;transition:transform .7s var(--ease) .25s}
.done .food{transform:scale(.907,.873)}
h1{font-size:20px;font-weight:600;line-height:1.3;letter-spacing:-.012em;text-wrap:balance;overflow-wrap:anywhere}
.step{min-height:24px;margin-top:6px;color:var(--soft);text-wrap:balance;overflow-wrap:anywhere;transition:opacity .22s ease-out,transform .22s ease-out,filter .22s ease-out}
.step.out{opacity:0;transform:translateY(-4px);filter:blur(4px)}
.step.in{opacity:0;transform:translateY(4px);filter:blur(4px);transition:none}
.quiet{padding:8px;border-radius:6px;color:var(--soft);font-size:13px;text-decoration:none;transition:color .15s}
.quiet:hover{color:var(--ink)}
.quiet:focus-visible{outline:2px solid var(--piece);outline-offset:0}
.bed{fill:currentColor;opacity:.09}
.fill{fill:var(--piece);opacity:0;transform:translateY(-1.1px) scale(.86);transform-box:fill-box;transform-origin:50% 100%;transition:transform .7s var(--ease),opacity .5s ease-out}
.starting .fill{opacity:.3;transform:none;animation:breathe 1.4s ease-in-out infinite alternate}
.ready .fill{opacity:1;transform:none}
.whole{fill:var(--piece);opacity:0;transition:opacity .4s ease-out .3s}
.done .whole{opacity:1}
.idle .bed{animation:wave 2.4s ease-in-out infinite}
g:nth-of-type(2)>*{animation-delay:.12s;transition-delay:.07s}g:nth-of-type(3)>*{animation-delay:.24s;transition-delay:.14s}
g:nth-of-type(4)>*{animation-delay:.36s;transition-delay:.21s}g:nth-of-type(5)>*{animation-delay:.48s;transition-delay:.28s}

g>.fill{animation-delay:1.2s}
@keyframes breathe{from{opacity:.3}to{opacity:.55}}
@keyframes wave{0%,60%,100%{opacity:.09}30%{opacity:.24}}
@keyframes enter{from{opacity:0;transform:translateY(8px)}}
@media (scripting:enabled){.mark,h1,.hold{animation:enter .6s var(--ease) backwards}h1{animation-delay:.1s}.hold{animation-delay:.2s}}
body{transition:opacity .25s ease-out}
body.leave{opacity:0}
@media (prefers-reduced-motion:reduce){.mark,h1,.hold,.bed,.fill{animation:none!important}.fill,.step.out,.step.in{transform:none;filter:none}}
@media (max-height:420px){.mark{width:112px;height:128px;margin-bottom:16px}}
`

const progressScript template.JS = `
(() => {
  const box = document.getElementById("box"), title = document.querySelector("h1"), step = document.getElementById("step")
  const cells = [...box.querySelectorAll("g[data-cell]")]
  const later = (ms) => new Promise((done) => setTimeout(done, ms))
  let said = step.textContent, saying = Promise.resolve()
  const say = (text) => {
    if (text === said) return
    said = text
    saying = saying.then(async () => {
      if (text !== said) return
      step.classList.add("out")
      await later(220)
      step.textContent = text
      step.classList.replace("out", "in")
      step.getBoundingClientRect()
      step.classList.remove("in")
      await later(220)
    })
  }
  const show = (p) => {
    if (title.textContent !== p.title) title.textContent = p.title
    say(p.step)
    cells.forEach((cell, i) => cell.setAttribute("class", p.cells[i] ?? "waiting"))
    box.classList.toggle("idle", p.cells.every((c) => c === "waiting"))
    box.setAttribute("aria-valuenow", p.cells.filter((c) => c === "ready").length)
  }
  const ask = async () => {
    let wait = 1000
    try {
      const res = await fetch("` + ProgressPath + `", { cache: "no-store", headers: { Accept: "application/json" } })
      if (res.ok) {
        const p = await res.json()
        if (p.over && !p.ready) return location.reload()
        show(p)
        if (p.over) {
          box.classList.add("done")
          await later(1300)
          document.body.classList.add("leave")
          await later(250)
          return location.reload()
        }
      } else if (res.status < 500) {
        await later(5000)
        return location.reload()
      }
    } catch { wait = 3000 }
    setTimeout(ask, wait)
  }
  setTimeout(ask, 900)
  addEventListener("pageshow", (e) => { if (e.persisted) location.reload() })
})()
`

// The tab shows the same mark as the dashboard.
const progressIcon template.URL = "data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 32 32'%3E%3Crect width='32' height='32' rx='7' fill='%2318181b'/%3E%3Cg transform='translate(4 4) scale(1.5)'%3E%3Cpath fill='%23f4f4f5' d='M3.5 1A1.5 1.5 0 0 1 5 2.5V5h5.5A3.5 3.5 0 0 1 14 8.5v3a3.5 3.5 0 0 1-3.5 3.5h-5A3.5 3.5 0 0 1 2 11.5v-9A1.5 1.5 0 0 1 3.5 1z'/%3E%3Crect x='5' y='8' width='6' height='4' rx='1' fill='%237ccf00'/%3E%3C/g%3E%3C/svg%3E"

// The walls lie over the pieces, and at the end the lime reaches under them, so
// that no gap shows while they grow. The second wall rounds the inside of the box.
var progressTemplate = template.Must(template.New("progress").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex">
<meta name="theme-color" content="#ffffff" media="(prefers-color-scheme: light)">
<meta name="theme-color" content="#18181b" media="(prefers-color-scheme: dark)">
{{if .Page.Refresh}}<noscript><meta http-equiv="refresh" content="{{.Page.Refresh}}"></noscript>
{{end}}<title>{{.Title}} · Bento</title>
<link rel="icon" href="{{.Icon}}">
<style>{{.CSS}}</style>
</head>
<body>
<main>
<svg id="box" class="mark{{if .Idle}} idle{{end}}" viewBox="1 0 14 16" role="progressbar" aria-label="Services that are ready" aria-valuemin="0" aria-valuemax="{{len .Cells}}" aria-valuenow="{{.Done}}">
<clipPath id="hollow"><rect x="3.75" y="6.75" width="8.5" height="6.5" rx="1.75"/></clipPath>
<g class="food" clip-path="url(#hollow)">
{{range .Pieces}}<g data-cell class="{{.State}}"><path class="bed" d="{{.Path}}"/><path class="fill" d="{{.Path}}"/></g>
{{end}}<rect class="whole" x="3.9" y="6.9" width="8.2" height="6.2" rx="1.6"/>
</g>
<path class="wall" d="M3.3 2.3v9.2a2.2 2.2 0 0 0 2.2 2.2h5a2.2 2.2 0 0 0 2.2-2.2v-3a2.2 2.2 0 0 0-2.2-2.2H3.3"/>
<rect class="wall" x="3.3" y="6.3" width="9.4" height="7.4" rx="2.5"/>
</svg>
<h1>{{.Title}}</h1>
<div class="hold"><p id="step" class="step" role="status">{{.Step}}</p></div>
</main>
{{range .Page.Links}}<a class="quiet" href="{{.URL}}">{{.Text}}</a>
{{end}}<script>{{.Script}}</script>
</body>
</html>
`))

type progressView struct {
	Progress
	Page   Page
	CSS    template.CSS
	Script template.JS
	Icon   template.URL
	Done   int
	Idle   bool
}

var progressPolicy = "default-src 'none'; style-src " + cspHash(string(progressCSS)) + "; script-src " + cspHash(string(progressScript)) +
	"; connect-src 'self'; img-src data:; base-uri 'none'; frame-ancestors 'none'; form-action 'none'"

func writeProgress(w http.ResponseWriter, p Page) {
	v := progressView{Progress: *p.Progress, Page: p, CSS: progressCSS, Script: progressScript, Icon: progressIcon, Idle: true}
	for _, c := range v.Cells {
		if c == "ready" {
			v.Done++
		}
		v.Idle = v.Idle && c == "waiting"
	}
	_ = progressTemplate.Execute(w, v)
}

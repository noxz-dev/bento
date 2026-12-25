package proxy

import (
	"net/http"
	"net/url"
	"strings"

	"bento/internal/api/wire"
	"bento/internal/auth"
	"bento/internal/core"
)

const startPath = auth.EnvPath + "start"

// answer sends a page to browsers and a Bento error to programs.
func (p *Proxy) answer(w http.ResponseWriter, r *http.Request, status int, err error, page auth.Page) {
	if status >= 500 {
		w.Header().Set("Retry-After", "10")
	}
	if wantsHTML(r) {
		auth.WritePage(w, status, page)
		return
	}
	wire.WriteJSON(w, status, wire.ErrorBody{Error: wire.Of(err)})
}

func (p *Proxy) dashboard(r *http.Request, name, view string) string {
	return p.sites.URL(r, p.sites.Control, "/environments/"+name+view)
}

func (p *Proxy) unknown(w http.ResponseWriter, r *http.Request, s site, name string) {
	links := []auth.Link{{Text: "See all environments", URL: p.sites.URL(r, p.sites.Control, "/environments")}}
	if s.env.ID == "" {
		p.answer(w, r, http.StatusNotFound, core.Errorf(core.ReasonNotFound, "there is no environment %q", name),
			auth.Page{Title: "No environment " + name, Lead: "It was removed, or the address has a typo.", Text: "To create it from your branch, run bento up " + name + " in the repository.", Links: links})
		return
	}
	links[0] = auth.Link{Text: "Open " + name + " in the dashboard", URL: p.dashboard(r, name, "")}
	p.answer(w, r, http.StatusNotFound, core.Errorf(core.ReasonNotFound, "environment %q has no such address", name),
		auth.Page{Title: "No such address in " + name, Lead: "The environment exists, but none of its components is exposed under this name.", Links: links})
}

// status is the page of an environment that has no containers to answer.
func (p *Proxy) status(w http.ResponseWriter, r *http.Request, s site) {
	env := s.env
	page := auth.Page{Badge: string(env.State), Links: []auth.Link{{Text: "Open in the dashboard", URL: p.dashboard(r, env.Name, "")}}}
	err := core.Errorf(core.ReasonConflict, "environment %q is %s", env.Name, env.State)
	code := http.StatusServiceUnavailable
	// Paths and components that do not sign people in at the edge lead here too.
	_, known, _ := p.Auth.Authenticate(r)
	_, mayStart, _ := p.Auth.AuthenticateBento(r)

	switch {
	case env.Goal == core.GoalDestroyed:
		code = http.StatusGone
		page.Title, page.Lead, page.Links = env.Name+" is being removed", "Its containers and data are being deleted.", nil
	case env.Goal == core.GoalStopped:
		err = core.Errorf(core.ReasonConflict, "environment %q is stopped; start it with bento start %s", env.Name, env.Name)
		page.Badge, page.Title, page.Lead = "stopped", env.Name+" is stopped", "Its data is kept. Start it to continue where you left off."
		page.Text = "Start it here or with bento start " + env.Name + "."
		if env.Asleep {
			page.Badge, page.Title, page.Lead = "asleep", env.Name+" is asleep", "Nobody used it for a while, so Bento stopped it. Its data is kept."
		}
		to := auth.LocalPath(r.URL.RequestURI())
		if mayStart {
			page.Form = &auth.Form{Action: startPath, Button: "Start environment", Fields: map[string]string{"to": to}}
		} else {
			page.Links = append([]auth.Link{signInLink(to)}, page.Links...)
		}
	case env.State == core.StateFailed:
		page.Tone, page.Title, page.Lead = "bad", env.Name+" did not start", "The dashboard shows which step failed and what to do."
		if env.Problem != nil {
			err = &core.Error{Reason: env.Problem.Reason, Message: env.Problem.Message, Component: env.Problem.Component}
			if known {
				page.Lead, page.Text = env.Problem.Message, env.Problem.Reason.Info().Hint
				page.Details = append(page.Details, auth.Detail{Name: "Step", Value: string(env.Problem.Step)})
				if env.Problem.Component != "" {
					page.Details = append(page.Details, auth.Detail{Name: "Component", Value: env.Problem.Component})
				}
			} else {
				err = core.Errorf(core.ReasonConflict, "environment %q did not start", env.Name)
			}
		}
	default:
		page.Tone, page.Refresh = "busy", 5
		page.Title, page.Lead = env.Name+" is starting", "This page opens it as soon as it is ready."
		if env.QueuedAt != nil {
			page.Title, page.Lead = env.Name+" is waiting for memory", "It starts as soon as another environment stops or is removed."
		}
		if s.starting() {
			page.Progress = p.box(s, known)
		}
	}
	p.count(env.Name, code)
	p.answer(w, r, code, err, page)
}

// wake starts an environment that sleeps because nobody used it, for a visitor
// who may start it.
func (p *Proxy) wake(w http.ResponseWriter, r *http.Request, s site) {
	id, ok, err := p.Auth.AuthenticateBento(r)
	if err != nil {
		p.refuse(w, r, err)
		return
	}
	if !ok {
		// Whoever is signed in to the dashboard comes back at once.
		if p.sites.MayAsk(w, r) {
			p.Auth.Challenge(w, r, p.sites.URL(r, auth.Hostname(r), r.URL.RequestURI()))
			return
		}
		p.status(w, r, s)
		return
	}
	name := s.env.Name
	if _, err := p.Start(r.Context(), id, name, false); err != nil {
		p.notStarted(w, r, name, auth.Link{Text: "Try again", URL: auth.LocalPath(r.URL.RequestURI()), Main: true}, err)
		return
	}
	p.Log.InfoContext(r.Context(), "a visit started an environment", "env", name, "by", id.String())
	if s, err = p.table.fresh(r.Context(), name); err != nil {
		p.refuse(w, r, err)
		return
	}
	p.status(w, r, s)
}

func (p *Proxy) notStarted(w http.ResponseWriter, r *http.Request, name string, back auth.Link, err error) {
	body := wire.Of(err)
	p.answer(w, r, body.Reason.Info().HTTP, err, auth.Page{Title: name + " was not started", Lead: body.Message, Text: body.Hint,
		Links: []auth.Link{back, {Text: "Open in the dashboard", URL: p.dashboard(r, name, "")}}})
}

// box is how far a starting environment is. Only people who are signed in learn
// the names of services.
func (p *Proxy) box(s site, named bool) *auth.Progress {
	state := s.env.State
	out := &auth.Progress{Title: s.env.Name + " is starting", Over: !s.starting()}
	out.Ready = out.Over && s.forwards() && state != core.StateFailed
	health := map[string]string{}
	if s.forwards() { // before that, a report is about the containers of last time
		seen, _ := p.Pool.Observed(s.env.Host, s.env.ID)
		for _, c := range seen.Containers {
			health[c.Service] = "starting"
			if c.State == "running" && c.Health == core.Healthy || c.State == core.Asleep {
				health[c.Service] = "ready"
			}
		}
	}
	ready, starting := 0, 0
	var missing []string
	for _, name := range s.parts {
		switch health[name] {
		case "ready":
			ready++
			continue
		case "starting":
			starting++
		}
		missing = append(missing, name)
	}
	if out.Ready {
		ready, starting = len(s.parts), 0
	}
	out.Cells = auth.Cells(ready, starting, len(s.parts))
	switch {
	case out.Ready:
		out.Title, out.Step = s.env.Name+" is ready", "Opening it now"
	case s.env.QueuedAt != nil:
		out.Title, out.Step = s.env.Name+" is waiting for memory", "It starts as soon as another environment stops"
	case state == core.StateProvisioning:
		out.Step = "Preparing the databases"
	case state == core.StateMigrating:
		out.Step = "Updating the databases"
	case state == core.StateStarting && len(missing) == 0:
		out.Step = "Checking that everything works"
	case state == core.StateStarting && named && len(missing) == 1:
		out.Step = "Waiting for " + missing[0]
	case state == core.StateStarting && named && len(missing) == 2:
		out.Step = "Waiting for " + missing[0] + " and " + missing[1]
	case state == core.StateStarting:
		out.Step = "Starting the services"
	default:
		out.Step = "Getting everything ready"
	}
	return out
}

// progress answers the script of the page that people wait on. It is no use of
// the environment.
func (p *Proxy) progress(w http.ResponseWriter, r *http.Request, s site, rt route) {
	_, known, err := p.Auth.Authenticate(r)
	if err != nil {
		p.refuse(w, r, err)
		return
	}
	if !known && rt.auth != core.AuthSelf {
		p.refuse(w, r, core.Errorf(core.ReasonUnauthorized, "sign in to Bento to see this environment"))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	wire.WriteJSON(w, http.StatusOK, p.box(s, known))
}

// silent is the page of a running environment whose component does not answer.
func (p *Proxy) silent(w http.ResponseWriter, r *http.Request, s site, rt route, cause error) {
	name := s.env.Name
	page := auth.Page{Badge: string(s.env.State), Tone: "bad", Refresh: 10}
	err := core.Errorf(core.ReasonServiceUnhealthy, "the component %q does not answer", rt.component)
	code := http.StatusBadGateway
	if core.IsReason(cause, core.ReasonRunnerUnavailable) {
		code = http.StatusServiceUnavailable
		err = core.Errorf(core.ReasonRunnerUnavailable, "the host of environment %q is not connected", name)
		page.Title, page.Lead = name+" cannot be reached", "The host it runs on is not connected to Bento right now. This page tries again by itself."
	} else {
		page.Title, page.Lead = name+" does not answer", "The component "+rt.component+" is running but gave no answer. This page tries again by itself."
		page.Links = []auth.Link{{Text: "Read its log", URL: p.dashboard(r, name, "/logs?component="+rt.component)}}
	}
	p.count(name, code)
	p.answer(w, r, code, err, page)
}

// signInLink leads to the sign-in and back. It is a link and not a form, because
// browsers apply the form-action policy to every redirect after a post, and the
// sign-in redirects to other hostnames.
func signInLink(to string) auth.Link {
	return auth.Link{Text: "Sign in to start it", URL: startPath + "?" + url.Values{"to": {to}}.Encode(), Main: true}
}

// start handles the button and the link of a stopped environment. The post comes
// from this hostname, because the API on the control hostname accepts no forms of
// other hostnames. Only Bento's own credentials count: another environment may
// have captured any other one.
func (p *Proxy) start(w http.ResponseWriter, r *http.Request, name string) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	to := auth.LocalPath(r.FormValue("to"))
	if strings.HasPrefix(to, auth.EnvPath) {
		to = "/"
	}
	post := r.Method == http.MethodPost
	if post && p.origin.Check(r) != nil {
		p.refuse(w, r, core.Errorf(core.ReasonForbidden, "this form was sent from another site"))
		return
	}
	id, ok, err := p.Auth.AuthenticateBento(r)
	switch {
	case err != nil:
		p.refuse(w, r, err)
	case !ok && post: // the session ended while the page was open
		p.answer(w, r, http.StatusUnauthorized, core.Errorf(core.ReasonUnauthorized, "sign in to Bento to start this environment"),
			auth.Page{Title: "You are signed out", Lead: "Your session ended before " + name + " was started.", Links: []auth.Link{signInLink(to)}})
	case !ok:
		p.Auth.Challenge(w, r, p.sites.URL(r, auth.Hostname(r), to))
	case !post:
		http.Redirect(w, r, to, http.StatusSeeOther)
	default:
		if _, err := p.Start(r.Context(), id, name, false); err != nil {
			p.notStarted(w, r, name, auth.Link{Text: "Back", URL: to}, err)
			return
		}
		http.Redirect(w, r, to, http.StatusSeeOther)
	}
}

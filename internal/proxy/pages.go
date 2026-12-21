package proxy

import (
	"net/http"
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
func (p *Proxy) status(w http.ResponseWriter, r *http.Request, s site, rt route) {
	env := s.env
	page := auth.Page{Badge: string(env.State), Links: []auth.Link{{Text: "Open in the dashboard", URL: p.dashboard(r, env.Name, "")}}}
	err := core.Errorf(core.ReasonConflict, "environment %q is %s", env.Name, env.State)
	code := http.StatusServiceUnavailable

	switch {
	case env.Goal == core.GoalDestroyed:
		code = http.StatusGone
		page.Title, page.Lead, page.Links = env.Name+" is being removed", "Its containers and data are being deleted.", nil
	case env.Goal == core.GoalStopped:
		err = core.Errorf(core.ReasonConflict, "environment %q is stopped; start it with bento start %s", env.Name, env.Name)
		page.Badge, page.Title, page.Lead = "stopped", env.Name+" is stopped", "Its data is kept. Start it to continue where you left off."
		page.Text = "Owners and members can start it here or with bento start " + env.Name + "."
		page.Form = &auth.Form{Action: startPath, Button: "Start environment", Fields: map[string]string{"to": auth.LocalPath(r.URL.RequestURI())}}
	case env.State == core.StateFailed:
		page.Tone, page.Title, page.Lead = "bad", env.Name+" did not start", "The dashboard shows which step failed and what to do."
		if env.Problem != nil {
			err = &core.Error{Reason: env.Problem.Reason, Message: env.Problem.Message, Component: env.Problem.Component}
			// Without a sign-in at the edge anyone may see this page.
			if rt.auth != core.AuthSelf {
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
	}
	p.count(env.Name, code)
	p.answer(w, r, code, err, page)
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

// start handles the button. The post comes from this hostname, because the API on
// the control hostname accepts no forms of other hostnames.
func (p *Proxy) start(w http.ResponseWriter, r *http.Request, name string) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if p.origin.Check(r) != nil {
		p.refuse(w, r, core.Errorf(core.ReasonForbidden, "this form was sent from another site"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	to := auth.LocalPath(r.PostFormValue("to"))
	id, ok, err := p.Auth.Authenticate(r)
	if err != nil {
		p.refuse(w, r, err)
		return
	}
	if !ok { // back to the page with the button, now signed in
		p.Auth.Challenge(w, r, p.sites.URL(r, auth.Hostname(r), to))
		return
	}
	if _, err := p.Start(r.Context(), id, name); err != nil {
		body := wire.Of(err)
		p.answer(w, r, body.Reason.Info().HTTP, err, auth.Page{Title: name + " was not started", Lead: body.Message, Text: body.Hint,
			Links: []auth.Link{{Text: "Back", URL: to}, {Text: "Open in the dashboard", URL: p.dashboard(r, name, "")}}})
		return
	}
	if strings.HasPrefix(to, auth.EnvPath) {
		to = "/"
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

package api

import (
	"mime"
	"net/http"
	"slices"
	"time"

	"bento/internal/config"
	"bento/internal/core"
)

const (
	defaultWait = time.Minute
	maxWait     = 5 * time.Minute

	defaultTail = 200
	maxTail     = 5000
	maxLogBytes = 4 << 20
	maxLine     = 64 << 10

	defaultEvents = 100
	maxEvents     = 500
)

// Bodies of requests whose operation takes plain arguments.
type (
	dryRunRequest struct {
		DryRun bool `json:"dry_run,omitempty"`
	}
	rollbackRequest struct {
		Revision int `json:"revision"`
		core.ConfirmRequest
	}
	extendRequest struct {
		By core.Duration `json:"by"`
		dryRunRequest
	}
	joinRequest struct {
		core.PRKey
		dryRunRequest
	}
	drainRequest struct {
		Drain bool `json:"drain"`
	}
	emptyRequest struct{}
)

// Me is the answer of GET /me.
type Me struct {
	Identity core.Identity `json:"identity"`
	Quota    Quota         `json:"quota"`
	// Password: the person signs in with one and can change it at /auth/password.
	Password bool   `json:"password,omitempty"`
	Version  string `json:"version,omitempty"` // of the control service
}

type Quota struct {
	Lifetime         core.Duration `json:"lifetime,omitempty"`
	MaxLifetime      core.Duration `json:"max_lifetime,omitempty"`
	IdleStop         core.Duration `json:"idle_stop,omitempty"`
	ChangesPerMinute int           `json:"changes_per_minute,omitempty"`
}

func quota(q config.Quota) Quota { return Quota(q) }

// change adapts an operation on one environment that takes a JSON body.
func change[T any](op func(r *http.Request, actor core.Identity, env string, req T) (core.ChangeResult, error)) operation {
	return func(actor core.Identity, r *http.Request) (any, error) {
		req, err := body[T](r)
		if err != nil {
			return nil, err
		}
		return result(op(r, actor, r.PathValue("env"), req))
	}
}

// result keeps a typed value from being sent when there is an error.
func result[T any](v T, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return v, nil
}

// list answers an empty list as [] and not as null.
func list[T any](v []T, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	if v == nil {
		v = []T{}
	}
	return v, nil
}

func (s *server) routes(mux *http.ServeMux) {
	ops := s.Ops

	s.handle(mux, "GET /me", caller, func(actor core.Identity, r *http.Request) (any, error) {
		me := Me{Identity: actor, Password: s.Passwords && actor.Kind == core.IdentityUser, Version: s.Version}
		if s.Quota != nil {
			me.Quota = quota(s.Quota(actor.Kind))
		}
		return me, nil
	})

	if s.Local != nil {
		s.handle(mux, "GET /local/bundle", caller, func(actor core.Identity, r *http.Request) (any, error) {
			q := query(r, "from")
			from := q.str("from")
			if q.err != nil {
				return nil, q.err
			}
			if err := s.Preview(actor); err != nil {
				return nil, err
			}
			return result(s.Local.Bundle(r.Context(), from))
		})
		s.handle(mux, "POST /local/test-token", caller, func(actor core.Identity, r *http.Request) (any, error) {
			if err := s.Preview(actor); err != nil {
				return nil, err
			}
			return result(s.Local.TestToken(r.Context()))
		})
	}

	s.handle(mux, "GET /environments", caller, func(actor core.Identity, r *http.Request) (any, error) {
		return list(ops.List(r.Context(), actor))
	})
	s.handle(mux, "POST /environments", caller, func(actor core.Identity, r *http.Request) (any, error) {
		req, err := body[core.CreateRequest](r)
		if err != nil {
			return nil, err
		}
		return result(ops.Create(r.Context(), actor, req))
	})
	s.handle(mux, "GET /environments/{env}", caller, func(actor core.Identity, r *http.Request) (any, error) {
		return result(ops.Describe(r.Context(), actor, r.PathValue("env")))
	})
	s.handle(mux, "PATCH /environments/{env}", caller, change(func(r *http.Request, actor core.Identity, env string, req core.UpdateRequest) (core.ChangeResult, error) {
		return ops.Update(r.Context(), actor, env, req)
	}))
	s.handle(mux, "DELETE /environments/{env}", caller, func(actor core.Identity, r *http.Request) (any, error) {
		q := query(r, "confirm", "dry_run")
		req := core.ConfirmRequest{Confirm: q.flag("confirm"), DryRun: q.flag("dry_run")}
		if q.err != nil {
			return nil, q.err
		}
		return result(ops.Destroy(r.Context(), actor, r.PathValue("env"), req))
	})
	s.handleRaw(mux, "POST /environments/{env}/wait", caller, s.wait)

	s.handleRaw(mux, "GET /events", caller, s.events)
	s.handleRaw(mux, "GET /environments/{env}/events", caller, s.events)
	s.handle(mux, "GET /audit", caller, func(actor core.Identity, r *http.Request) (any, error) {
		q := query(r, "env", "actor", "type", "before", "limit")
		f := core.AuditFilter{Env: q.str("env"), Actor: q.str("actor"), Type: q.str("type"), Before: q.number("before"),
			Limit: bounded(q.number("limit"), defaultEvents, maxEvents)}
		if q.err != nil {
			return nil, q.err
		}
		return list(ops.Timeline(r.Context(), actor, f))
	})
	s.handle(mux, "GET /environments/{env}/revisions", caller, func(actor core.Identity, r *http.Request) (any, error) {
		return list(ops.Revisions(r.Context(), actor, r.PathValue("env")))
	})

	s.handle(mux, "GET /environments/{env}/logs", caller, func(actor core.Identity, r *http.Request) (any, error) {
		q := query(r, "component", "instance", "revision", "since", "until", "tail")
		req := core.LogsRequest{Component: q.str("component"), Instance: q.str("instance"), Revision: int(q.number("revision")),
			Since: q.time("since"), Until: q.time("until"), Tail: bounded(q.number("tail"), defaultTail, maxTail)}
		if q.err == nil && req.Component == "" && req.Instance == "" {
			q.err = invalid("query parameter component is missing")
		}
		if q.err != nil {
			return nil, q.err
		}
		page, err := ops.Logs(r.Context(), actor, r.PathValue("env"), req)
		if err != nil {
			return nil, err
		}
		return boundLogs(page), nil
	})
	s.handle(mux, "GET /environments/{env}/logs/instances", caller, func(actor core.Identity, r *http.Request) (any, error) {
		q := query(r, "component")
		if q.err != nil {
			return nil, q.err
		}
		return list(ops.LogInstances(r.Context(), actor, r.PathValue("env"), q.str("component")))
	})

	s.handle(mux, "GET /environments/{env}/jobs", caller, func(actor core.Identity, r *http.Request) (any, error) {
		return list(ops.JobRuns(r.Context(), actor, r.PathValue("env")))
	})
	s.handle(mux, "POST /environments/{env}/jobs", caller, func(actor core.Identity, r *http.Request) (any, error) {
		req, err := body[core.RunJobRequest](r)
		if err != nil {
			return nil, err
		}
		return result(ops.RunJob(r.Context(), actor, r.PathValue("env"), req))
	})
	s.handle(mux, "GET /environments/{env}/jobs/{id}", caller, func(actor core.Identity, r *http.Request) (any, error) {
		return result(ops.JobRun(r.Context(), actor, r.PathValue("env"), r.PathValue("id")))
	})
	s.handleRaw(mux, "GET /environments/{env}/jobs/{id}/report", caller, func(w http.ResponseWriter, r *http.Request, actor core.Identity) error {
		name, content, err := ops.JobReport(r.Context(), actor, r.PathValue("env"), r.PathValue("id"))
		if err != nil {
			return err
		}
		// A job writes the report, so it must never run as a page of this hostname.
		h := w.Header()
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
		h.Set("Cache-Control", "no-store")
		_, _ = w.Write(content)
		return nil
	})

	s.handle(mux, "POST /environments/{env}/redeploy", caller, change(func(r *http.Request, actor core.Identity, env string, req core.RedeployRequest) (core.ChangeResult, error) {
		return ops.Redeploy(r.Context(), actor, env, req)
	}))
	s.handle(mux, "POST /environments/{env}/refresh", caller, change(func(r *http.Request, actor core.Identity, env string, req dryRunRequest) (core.ChangeResult, error) {
		return ops.Refresh(r.Context(), actor, env, req.DryRun)
	}))
	s.handle(mux, "POST /environments/{env}/rollback", caller, change(func(r *http.Request, actor core.Identity, env string, req rollbackRequest) (core.ChangeResult, error) {
		if req.Revision < 1 {
			return core.ChangeResult{}, invalid("revision is missing")
		}
		return ops.Rollback(r.Context(), actor, env, req.Revision, req.ConfirmRequest)
	}))
	s.handle(mux, "POST /environments/{env}/stop", caller, change(func(r *http.Request, actor core.Identity, env string, req dryRunRequest) (core.ChangeResult, error) {
		return ops.Stop(r.Context(), actor, env, req.DryRun)
	}))
	s.handle(mux, "POST /environments/{env}/start", caller, change(func(r *http.Request, actor core.Identity, env string, req dryRunRequest) (core.ChangeResult, error) {
		return ops.Start(r.Context(), actor, env, req.DryRun)
	}))
	s.handle(mux, "POST /environments/{env}/reset-data", caller, change(func(r *http.Request, actor core.Identity, env string, req core.ResetRequest) (core.ChangeResult, error) {
		return ops.ResetData(r.Context(), actor, env, req)
	}))
	s.handle(mux, "POST /environments/{env}/save-data", caller, change(func(r *http.Request, actor core.Identity, env string, req core.SaveDataRequest) (core.ChangeResult, error) {
		if req.Name == "" {
			return core.ChangeResult{}, invalid("name is missing")
		}
		return ops.SaveData(r.Context(), actor, env, req)
	}))
	s.handle(mux, "POST /environments/{env}/move", caller, change(func(r *http.Request, actor core.Identity, env string, req core.MoveRequest) (core.ChangeResult, error) {
		return ops.Move(r.Context(), actor, env, req)
	}))
	s.handle(mux, "GET /saved-data", caller, func(actor core.Identity, r *http.Request) (any, error) {
		return list(ops.SavedData(r.Context(), actor))
	})
	s.handle(mux, "DELETE /saved-data/{name}", caller, func(actor core.Identity, r *http.Request) (any, error) {
		return nil, ops.DeleteSavedData(r.Context(), actor, r.PathValue("name"))
	})
	s.handle(mux, "POST /environments/{env}/extend", caller, change(func(r *http.Request, actor core.Identity, env string, req extendRequest) (core.ChangeResult, error) {
		if req.By <= 0 {
			return core.ChangeResult{}, invalid("by must be a duration such as 24h")
		}
		return ops.Extend(r.Context(), actor, env, req.By, req.DryRun)
	}))
	s.handle(mux, "POST /environments/{env}/join", caller, change(func(r *http.Request, actor core.Identity, env string, req joinRequest) (core.ChangeResult, error) {
		if req.Repo == "" || req.Number < 1 {
			return core.ChangeResult{}, invalid("repo and number are required")
		}
		return ops.JoinPullRequest(r.Context(), actor, env, req.PRKey, req.DryRun)
	}))
	s.handle(mux, "POST /environments/{env}/leave", caller, change(func(r *http.Request, actor core.Identity, env string, req joinRequest) (core.ChangeResult, error) {
		if req.Repo == "" || req.Number < 1 {
			return core.ChangeResult{}, invalid("repo and number are required")
		}
		return ops.LeavePullRequest(r.Context(), actor, env, req.PRKey, req.DryRun)
	}))
	s.handle(mux, "POST /environments/{env}/comments", caller, func(actor core.Identity, r *http.Request) (any, error) {
		req, err := body[core.PreviewComment](r)
		if err != nil {
			return nil, err
		}
		if req.Repo == "" || req.Number < 1 {
			return nil, invalid("repo and number are required")
		}
		return result(ops.CommentOnPreview(r.Context(), actor, r.PathValue("env"), req))
	})
	s.handle(mux, "GET /pull-requests", caller, func(actor core.Identity, r *http.Request) (any, error) {
		view, err := ops.PullRequests(r.Context(), actor)
		if err != nil {
			return nil, err
		}
		if view.PullRequests == nil {
			view.PullRequests = []core.PullRequestView{}
		}
		return view, nil
	})

	s.handle(mux, "GET /catalog", caller, func(actor core.Identity, r *http.Request) (any, error) {
		return result(ops.Catalog(r.Context(), actor))
	})
	s.handle(mux, "GET /capacity", caller, func(actor core.Identity, r *http.Request) (any, error) {
		return result(ops.Capacity(r.Context(), actor))
	})
	s.handle(mux, "GET /schema", caller, func(core.Identity, *http.Request) (any, error) { return schemas() })

	s.handle(mux, "POST /hosts/{host}/drain", admin, func(actor core.Identity, r *http.Request) (any, error) {
		req, err := body[drainRequest](r)
		if err != nil {
			return nil, err
		}
		return nil, ops.DrainHost(r.Context(), actor, core.HostID(r.PathValue("host")), req.Drain)
	})
	s.handle(mux, "DELETE /hosts/{host}", admin, func(actor core.Identity, r *http.Request) (any, error) {
		return nil, ops.RemoveHost(r.Context(), actor, core.HostID(r.PathValue("host")))
	})
	s.handle(mux, "GET /secrets", admin, func(actor core.Identity, r *http.Request) (any, error) {
		return list(ops.Secrets(r.Context(), actor))
	})
	s.handle(mux, "PUT /secrets/{name}", admin, func(actor core.Identity, r *http.Request) (any, error) {
		req, err := body[core.SecretRequest](r)
		if err != nil {
			return nil, err
		}
		return nil, ops.SetSecret(r.Context(), actor, r.PathValue("name"), req)
	})
	s.handle(mux, "DELETE /secrets/{name}", admin, func(actor core.Identity, r *http.Request) (any, error) {
		return nil, ops.DeleteSecret(r.Context(), actor, r.PathValue("name"))
	})
	s.handle(mux, "GET /tokens", person, func(actor core.Identity, r *http.Request) (any, error) {
		return list(ops.Tokens(r.Context(), actor))
	})
	s.handle(mux, "POST /tokens", person, func(actor core.Identity, r *http.Request) (any, error) {
		req, err := body[core.TokenRequest](r)
		if err != nil {
			return nil, err
		}
		if !slices.Contains([]core.IdentityKind{core.IdentityAgent, core.IdentityPipeline, core.IdentityRunner}, req.Kind) {
			return nil, invalid("kind must be agent, pipeline or runner")
		}
		if req.Kind != core.IdentityAgent {
			if err := admin.check(actor); err != nil {
				return nil, err
			}
		}
		return result(ops.CreateToken(r.Context(), actor, req))
	})
	s.handle(mux, "DELETE /tokens/{id}", person, func(actor core.Identity, r *http.Request) (any, error) {
		return nil, ops.DeleteToken(r.Context(), actor, r.PathValue("id"))
	})
	s.handle(mux, "GET /egress", caller, func(actor core.Identity, r *http.Request) (any, error) {
		return list(ops.RefusedEgress(r.Context(), actor))
	})
	s.handle(mux, "POST /egress", admin, func(actor core.Identity, r *http.Request) (any, error) {
		req, err := body[core.EgressRequest](r)
		if err != nil {
			return nil, err
		}
		if req.Component == "" || req.Host == "" {
			return nil, invalid("component and host are required")
		}
		return nil, ops.AllowEgress(r.Context(), actor, req)
	})
	s.handle(mux, "POST /sweep/confirm", admin, func(actor core.Identity, r *http.Request) (any, error) {
		if _, err := body[emptyRequest](r); err != nil {
			return nil, err
		}
		return result(ops.ConfirmSweep(r.Context(), actor))
	})
	s.handle(mux, "POST /baseline/verify", admin, func(actor core.Identity, r *http.Request) (any, error) {
		if _, err := body[emptyRequest](r); err != nil {
			return nil, err
		}
		return nil, ops.VerifyBaseline(r.Context(), actor)
	})

	s.handle(mux, "GET /system", admin, func(actor core.Identity, r *http.Request) (any, error) {
		return result(ops.System(r.Context(), actor))
	})
	s.handleRaw(mux, "POST /hosts/{host}/update", admin, func(w http.ResponseWriter, r *http.Request, actor core.Identity) error {
		if _, err := body[emptyRequest](r); err != nil {
			return err
		}
		// The runner downloads the program before it answers.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(maxWait * 2))
		if err := ops.UpdateHost(r.Context(), actor, core.HostID(r.PathValue("host"))); err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	s.handle(mux, "POST /snapshot", admin, func(actor core.Identity, r *http.Request) (any, error) {
		if _, err := body[emptyRequest](r); err != nil {
			return nil, err
		}
		return nil, ops.Snapshot(r.Context(), actor)
	})
	s.handle(mux, "GET /users", admin, func(actor core.Identity, r *http.Request) (any, error) {
		return result(ops.Users(r.Context(), actor))
	})
	s.handle(mux, "POST /users", admin, func(actor core.Identity, r *http.Request) (any, error) {
		req, err := body[core.InviteRequest](r)
		if err != nil {
			return nil, err
		}
		return result(ops.InviteUser(r.Context(), actor, req))
	})
	s.handle(mux, "PATCH /users/{id}", admin, func(actor core.Identity, r *http.Request) (any, error) {
		req, err := body[core.UserPatch](r)
		if err != nil {
			return nil, err
		}
		return result(ops.ChangeUser(r.Context(), actor, r.PathValue("id"), req))
	})
	s.handle(mux, "DELETE /users/{id}", admin, func(actor core.Identity, r *http.Request) (any, error) {
		return nil, ops.RemoveUser(r.Context(), actor, r.PathValue("id"))
	})
	s.handle(mux, "POST /users/{id}/link", admin, func(actor core.Identity, r *http.Request) (any, error) {
		if _, err := body[emptyRequest](r); err != nil {
			return nil, err
		}
		return result(ops.UserLink(r.Context(), actor, r.PathValue("id")))
	})
	s.handle(mux, "POST /users/{id}/sign-out", person, func(actor core.Identity, r *http.Request) (any, error) {
		if _, err := body[emptyRequest](r); err != nil {
			return nil, err
		}
		return nil, ops.SignOutUser(r.Context(), actor, r.PathValue("id"))
	})
	s.handle(mux, "PUT /access", admin, func(actor core.Identity, r *http.Request) (any, error) {
		req, err := body[core.AccessRequest](r)
		if err != nil {
			return nil, err
		}
		return nil, ops.SetAccess(r.Context(), actor, req)
	})

	s.handle(mux, "POST /images", pipeline, func(actor core.Identity, r *http.Request) (any, error) {
		req, err := body[ImageHint](r)
		if err != nil {
			return nil, err
		}
		if string(req.Repository) != actor.ID {
			return nil, core.Errorf(core.ReasonForbidden, "this token may only report images of the repository %q", actor.ID)
		}
		if !commitRE.MatchString(string(req.Commit)) {
			return nil, invalid("commit must be a full commit hash")
		}
		if s.ImageHint == nil {
			return nil, core.Errorf(core.ReasonNotFound, "image hints are not used by this installation")
		}
		return nil, s.ImageHint(r.Context(), req)
	})
	mux.HandleFunc("POST "+Base+"/webhooks/git", s.webhook)
}

// webhook has no caller to identify: everything in it is untrusted, and all it
// can do is make the next poll happen now.
func (s *server) webhook(w http.ResponseWriter, r *http.Request) {
	if s.Webhook == nil {
		wire404(w, r)
		return
	}
	if !s.webhooks.Allow() {
		s.fail(w, r, core.Errorf(core.ReasonRateLimited, "too many webhooks"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if err := s.Webhook(r); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) wait(w http.ResponseWriter, r *http.Request, actor core.Identity) error {
	req, err := body[core.WaitRequest](r)
	if err != nil {
		return err
	}
	switch {
	case req.Timeout <= 0:
		req.Timeout = core.Duration(defaultWait)
	case req.Timeout.D() > maxWait:
		req.Timeout = core.Duration(maxWait)
	}
	// The server's write timeout is shorter than a wait may be.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(req.Timeout.D() + writeGrace))
	res, err := s.Ops.Wait(r.Context(), actor, r.PathValue("env"), req)
	if err != nil {
		return err
	}
	writeOK(w, res)
	return nil
}

func bounded(n int64, def, limit int) int {
	switch {
	case n == 0:
		return def
	case n > int64(limit):
		return limit
	}
	return int(n)
}

// boundLogs drops the oldest lines until the page fits.
func boundLogs(p core.LogPage) core.LogPage {
	if p.Lines == nil {
		p.Lines = []core.LogLine{}
	}
	size := 0
	for i := len(p.Lines) - 1; i >= 0; i-- {
		if len(p.Lines[i].Text) > maxLine {
			p.Lines[i].Text = p.Lines[i].Text[:maxLine] + "... (cut)"
		}
		if size += len(p.Lines[i].Text) + 80; size > maxLogBytes {
			p.Lines, p.Truncated = p.Lines[i+1:], true
			break
		}
	}
	return p
}

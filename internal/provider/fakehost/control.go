package fakehost

import (
	"encoding/json"
	"net/http"
	"strconv"

	"bento/internal/core"
)

// control is the plain-HTTP surface for scripts. Requests and answers are JSON.
//
//	POST  /control/state                                 {"down": bool, "reject_token": bool, "token": "..."}
//	PUT   /control/repos/{repo}
//	POST  /control/repos/{repo}/commits                  {"branch", "files": {path: text or null}}   -> {"commit"}
//	GET   /control/repos/{repo}/head?branch=main                                                     -> {"commit"}
//	POST  /control/repos/{repo}/pulls                    PR                                          -> PullRequest
//	GET   /control/repos/{repo}/pulls/{n}                                                            -> PullRequest
//	PATCH /control/repos/{repo}/pulls/{n}                {"title"}                                   -> PullRequest
//	POST  /control/repos/{repo}/pulls/{n}/comments       {"author": User, "text", "thread"}          -> Comment
//	POST  /control/repos/{repo}/pulls/{n}/merge          {"squash": bool}                            -> PullRequest
//	POST  /control/repos/{repo}/pulls/{n}/abandon, .../reactivate                                    -> PullRequest
func (h *Host) control(w http.ResponseWriter, r *http.Request) {
	mux := http.NewServeMux()
	type handler func(repo core.RepoName, n int, in input) (any, error)
	handle := func(pattern string, fn handler) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			var in input
			if r.ContentLength != 0 {
				if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
					writeJSON(w, http.StatusBadRequest, object{"error": err.Error()})
					return
				}
			}
			n, _ := strconv.Atoi(r.PathValue("n"))
			out, err := fn(core.RepoName(r.PathValue("repo")), n, in)
			if err != nil {
				writeJSON(w, core.ReasonOf(err).Info().HTTP, object{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, out)
		})
	}
	// then answers with the pull request after a change.
	then := func(change func(core.RepoName, int, input) error) handler {
		return func(repo core.RepoName, n int, in input) (any, error) {
			if err := change(repo, n, in); err != nil {
				return nil, err
			}
			return h.PullRequest(repo, n)
		}
	}

	handle("POST /control/state", func(_ core.RepoName, _ int, in input) (any, error) {
		if in.Down != nil {
			h.SetDown(*in.Down)
		}
		if in.RejectToken != nil {
			h.RejectToken(*in.RejectToken)
		}
		if in.Token != nil {
			h.SetToken(*in.Token)
		}
		return object{"ok": true}, nil
	})
	handle("PUT /control/repos/{repo}", func(repo core.RepoName, _ int, _ input) (any, error) {
		h.CreateRepository(repo)
		c, err := h.Head(repo, "main")
		return object{"commit": c}, err
	})
	handle("POST /control/repos/{repo}/commits", func(repo core.RepoName, _ int, in input) (any, error) {
		files := map[string][]byte{}
		for p, text := range in.Files {
			files[p] = nil
			if text != nil {
				files[p] = []byte(*text)
			}
		}
		c, err := h.Commit(repo, in.Branch, files)
		return object{"commit": c}, err
	})
	mux.HandleFunc("GET /control/repos/{repo}/head", func(w http.ResponseWriter, r *http.Request) {
		branch := r.URL.Query().Get("branch")
		if branch == "" {
			branch = "main"
		}
		c, err := h.Head(core.RepoName(r.PathValue("repo")), branch)
		if err != nil {
			writeJSON(w, http.StatusNotFound, object{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, object{"commit": c})
	})
	handle("POST /control/repos/{repo}/pulls", func(repo core.RepoName, _ int, in input) (any, error) {
		n, err := h.OpenPullRequest(repo, PR{Title: in.Title, Source: in.Source, Target: in.Target, Author: in.Author, Draft: in.Draft})
		if err != nil {
			return nil, err
		}
		return h.PullRequest(repo, n)
	})
	handle("GET /control/repos/{repo}/pulls/{n}", then(func(core.RepoName, int, input) error { return nil }))
	handle("PATCH /control/repos/{repo}/pulls/{n}", then(func(repo core.RepoName, n int, in input) error { return h.Retitle(repo, n, in.Title) }))
	handle("POST /control/repos/{repo}/pulls/{n}/comments", func(repo core.RepoName, n int, in input) (any, error) {
		return h.CommentOn(repo, n, in.Thread, in.Author, in.Text)
	})
	handle("POST /control/repos/{repo}/pulls/{n}/merge", then(func(repo core.RepoName, n int, in input) error {
		_, err := h.Merge(repo, n, in.Squash)
		return err
	}))
	handle("POST /control/repos/{repo}/pulls/{n}/abandon", then(func(repo core.RepoName, n int, _ input) error { return h.Abandon(repo, n) }))
	handle("POST /control/repos/{repo}/pulls/{n}/reactivate", then(func(repo core.RepoName, n int, _ input) error { return h.Reactivate(repo, n) }))
	mux.ServeHTTP(w, r)
}

// input is the union of all request bodies.
type input struct {
	Down        *bool   `json:"down"`
	RejectToken *bool   `json:"reject_token"`
	Token       *string `json:"token"`

	Branch string             `json:"branch"`
	Files  map[string]*string `json:"files"`

	Title  string `json:"title"`
	Source string `json:"source"`
	Target string `json:"target"`
	Draft  bool   `json:"draft"`
	Author User   `json:"author"`
	Text   string `json:"text"`
	Thread int    `json:"thread"`
	Squash bool   `json:"squash"`
}

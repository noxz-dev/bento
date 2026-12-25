package fakehost

import (
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"time"

	"bento/internal/core"
)

const apiPrefix = "/_apis/git/repositories/"

// restError is the error body of the real server.
type restError struct {
	status  int
	TypeKey string `json:"typeKey"`
	Message string `json:"message"`
}

func (e *restError) Error() string { return e.Message }

func missing(typeKey, message string) *restError {
	return &restError{status: http.StatusNotFound, TypeKey: typeKey, Message: message}
}

type object = map[string]any

func listOf[T any](v []T) object {
	if v == nil {
		v = []T{}
	}
	return object{"count": len(v), "value": v}
}

// ServeHTTP answers the REST API below any collection and project, and the
// control surface below /control/.
func (h *Host) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/control/") {
		h.control(w, r)
		return
	}
	_, rest, ok := strings.Cut(r.URL.Path+"/", apiPrefix)
	rest = strings.TrimSuffix(rest, "/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requests = append(h.requests, r.Method+" "+r.URL.Path)
	_, token, _ := r.BasicAuth()
	switch {
	case h.down:
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	case h.rejected || (h.token != "" && token != h.token):
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusNonAuthoritativeInfo)
		io.WriteString(w, "<html><title>Sign In</title></html>")
		return
	case r.URL.Query().Get("api-version") == "":
		writeJSON(w, http.StatusBadRequest, restError{TypeKey: "VssVersionNotSpecifiedException", Message: "No api-version was supplied."})
		return
	}
	if rest == "" {
		var all []object
		for _, name := range slices.Sorted(maps.Keys(h.repos)) {
			all = append(all, object{"id": name, "name": name})
		}
		writeJSON(w, http.StatusOK, listOf(all))
		return
	}
	name, tail, _ := strings.Cut(rest, "/")
	body, err := h.route(w, r, name, strings.Split(tail, "/"))
	if err != nil {
		re, ok := errors.AsType[*restError](err)
		if !ok {
			re = &restError{status: http.StatusBadRequest, TypeKey: "ArgumentException", Message: err.Error()}
		}
		writeJSON(w, re.status, re)
		return
	}
	if raw, ok := body.([]byte); ok {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write(raw)
		return
	}
	writeJSON(w, http.StatusOK, body)
}

// RoundTrip answers a request in process, without a network or a goroutine.
func (h *Host) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	if r.Body == nil {
		r.Body = http.NoBody
	}
	defer r.Body.Close()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	resp := w.Result()
	resp.Request = r
	return resp, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (h *Host) route(w http.ResponseWriter, r *http.Request, name string, parts []string) (any, error) {
	rp, err := h.repo(core.RepoName(name))
	if err != nil {
		return nil, missing("GitRepositoryNotFoundException", "TF401019: The Git repository with name or identifier "+name+" does not exist or you do not have permissions for the operation you are attempting.")
	}
	q := r.URL.Query()
	get := r.Method == http.MethodGet
	switch head := strings.ToLower(parts[0]); {
	case head == "" && get:
		return object{"id": name, "name": rp.name, "defaultBranch": "refs/heads/" + rp.def}, nil
	case head == "refs" && get:
		return h.refs(w, rp, q.Get("filter"), q.Get("$top"), q.Get("continuationToken")), nil
	case head == "items" && get:
		return items(rp, core.Commit(q.Get("versionDescriptor.version")), q.Get("scopePath"))
	case head == "blobs" && len(parts) == 2 && get:
		b, ok := h.blobs[parts[1]]
		if !ok {
			return nil, missing("GitObjectDoesNotExistException", "TF401035: The object does not exist.")
		}
		return b, nil
	case head == "diffs" && get:
		return diff(rp, core.Commit(q.Get("baseVersion")), core.Commit(q.Get("targetVersion")))
	case head == "pullrequests" && len(parts) == 1 && get:
		return h.listPulls(rp, q.Get("searchCriteria.status"), q.Get("$top"), q.Get("$skip")), nil
	case head == "pullrequests" && len(parts) > 1:
		n, _ := strconv.Atoi(parts[1])
		_, p, err := h.pull(rp.name, n)
		if err != nil {
			return nil, missing("GitPullRequestNotFoundException", "TF401180: The requested pull request was not found.")
		}
		return h.pullRoute(r, p, parts[2:])
	}
	return nil, missing("", "no such resource")
}

func (h *Host) pullRoute(r *http.Request, p *pull, parts []string) (any, error) {
	if len(parts) == 0 {
		return wirePull(p), nil
	}
	if r.Method == http.MethodPost && parts[0] == "attachments" && len(parts) == 2 {
		return h.attach(r, p, parts[1])
	}
	num := func(i int) int { n, _ := strconv.Atoi(parts[i]); return n }
	var in struct {
		State       string `json:"state"`
		Description string `json:"description"`
		TargetURL   string `json:"targetUrl"`
		Content     string `json:"content"`
		Context     struct {
			Name  string `json:"name"`
			Genre string `json:"genre"`
		} `json:"context"`
		Comments []struct {
			Content string `json:"content"`
		} `json:"comments"`
	}
	if r.Method != http.MethodGet {
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			return nil, err
		}
	}
	switch route := r.Method + " " + parts[0]; {
	case route == "POST statuses":
		if !slices.Contains([]string{"succeeded", "failed", "pending", "error", "notSet", "notApplicable"}, in.State) || in.Context.Name == "" {
			return nil, errInvalid("a status needs a known state and a context name")
		}
		p.Statuses = append(p.Statuses, Status{State: in.State, Description: in.Description, TargetURL: in.TargetURL, Genre: in.Context.Genre, Name: in.Context.Name})
		return object{"id": len(p.Statuses), "state": in.State}, nil
	case route == "GET threads":
		return listOf(wireThreads(p)), nil
	case route == "POST threads" && len(parts) == 1:
		if len(in.Comments) != 1 {
			return nil, errInvalid("a thread starts with one comment")
		}
		c, err := p.comment(0, h.botUser, in.Comments[0].Content)
		return object{"id": c.Thread, "comments": []object{wireComment(c)}}, err
	case route == "POST threads" && len(parts) == 3:
		c, err := p.comment(num(1), h.botUser, in.Content)
		return wireComment(c), err
	case route == "PATCH threads" && len(parts) == 4:
		c := p.find(num(1), num(3))
		if c == nil {
			return nil, missing("GitPullRequestCommentThreadNotFoundException", "the comment does not exist")
		}
		if c.Author.Name != h.botUser.Name {
			return nil, &restError{status: http.StatusForbidden, TypeKey: "GitNeedsPermissionException", Message: "only the author can edit a comment"}
		}
		err := p.editComment(num(1), num(3), in.Content)
		return wireComment(*c), err
	}
	return nil, missing("", "no such resource")
}

func (h *Host) attach(r *http.Request, p *pull, name string) (any, error) {
	if h.readOnly {
		return nil, &restError{status: http.StatusForbidden, TypeKey: "GitNeedsPermissionException", Message: "TF401027: You need the Git 'PullRequestContribute' permission to perform this action."}
	}
	if r.Header.Get("Content-Type") != "application/octet-stream" {
		return nil, errInvalid("a file is sent as application/octet-stream")
	}
	content, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	if p.files == nil {
		p.files = map[string][]byte{}
	}
	if _, taken := p.files[name]; taken {
		return nil, errInvalid("an attachment named %s exists", name)
	}
	p.files[name] = content
	return object{"id": len(p.files), "displayName": name, "url": "https://" + r.Host + r.URL.Path}, nil
}

func (h *Host) refs(w http.ResponseWriter, r *repo, filter, top, token string) object {
	var names []string
	for b := range r.branches {
		if n := "refs/heads/" + b; strings.HasPrefix(n, "refs/"+filter) && n > token {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	if n, _ := strconv.Atoi(top); n > 0 && len(names) > n {
		names = names[:n]
		w.Header().Set("x-ms-continuationtoken", names[n-1])
	}
	out := make([]object, len(names))
	for i, n := range names {
		out[i] = object{"name": n, "objectId": r.branches[strings.TrimPrefix(n, "refs/heads/")]}
	}
	return listOf(out)
}

func items(r *repo, at core.Commit, scope string) (object, error) {
	c := r.commits[at]
	if c == nil {
		return nil, missing("GitUnresolvableToCommitException", "TF401175: The version descriptor <Commit: "+string(at)+" > could not be resolved to a version in the repository "+string(r.name))
	}
	scope = strings.TrimPrefix(scope, "/")
	var out []object
	for p, id := range c.files {
		if p == scope {
			return listOf([]object{{"objectId": id, "gitObjectType": "blob", "commitId": at, "path": "/" + p}}), nil
		}
		if scope == "" || strings.HasPrefix(p, scope+"/") {
			out = append(out, object{"objectId": id, "gitObjectType": "blob", "commitId": at, "path": "/" + p})
		}
	}
	if len(out) == 0 {
		return nil, missing("GitItemNotFoundException", "TF401174: The item '/"+scope+"' could not be found in the repository '"+string(r.name)+"' at the version specified by '<Commit: "+string(at)+" >'")
	}
	return listOf(append(out, object{"objectId": "tree", "gitObjectType": "tree", "commitId": at, "path": "/" + scope, "isFolder": true})), nil
}

func diff(r *repo, base, target core.Commit) (object, error) {
	for _, c := range []core.Commit{base, target} {
		if r.commits[c] == nil {
			return nil, missing("GitUnresolvableToCommitException", "TF401175: The version descriptor <Commit: "+string(c)+" > could not be resolved")
		}
	}
	inBase, inTarget := r.ancestors(base), r.ancestors(target)
	ahead, behind := 0, 0
	for c := range inTarget {
		if !inBase[c] {
			ahead++
		}
	}
	for c := range inBase {
		if !inTarget[c] {
			behind++
		}
	}
	return object{"baseCommit": base, "targetCommit": target, "commonCommit": r.mergeBase(target, base), "aheadCount": ahead, "behindCount": behind, "changes": []object{}}, nil
}

func (h *Host) listPulls(r *repo, status, top, skip string) object {
	if status == "" {
		status = "active"
	}
	var out []object
	for i := len(h.pulls); i > 0; i-- { // newest first
		_, p, err := h.pull(r.name, i)
		if err != nil || (status != "all" && wireState(p.State) != status) {
			continue
		}
		out = append(out, wirePull(p))
	}
	if n, _ := strconv.Atoi(skip); n > 0 {
		out = out[min(n, len(out)):]
	}
	if n, _ := strconv.Atoi(top); n > 0 && len(out) > n {
		out = out[:n]
	}
	return listOf(out)
}

func wireState(s core.PRState) string {
	if s == core.PROpen {
		return "active"
	}
	return string(s)
}

func wireUser(u User) object {
	return object{"id": u.Name, "uniqueName": u.Name, "displayName": cmp.Or(u.Display, u.Name)}
}

func wirePull(p *pull) object {
	o := object{
		"pullRequestId": p.Number, "codeReviewId": p.Number, "status": wireState(p.State),
		"repository": object{"name": p.Repo}, "createdBy": wireUser(p.Author), "creationDate": p.CreatedAt.Format(time.RFC3339Nano),
		"title": p.Title, "isDraft": p.Draft,
		"sourceRefName": "refs/heads/" + p.Source, "targetRefName": "refs/heads/" + p.Target,
		"lastMergeSourceCommit": object{"commitId": p.Head},
	}
	if p.MergeCommit != "" {
		o["lastMergeCommit"] = object{"commitId": p.MergeCommit}
	}
	return o
}

func wireComment(c Comment) object {
	kind := "text"
	if c.System {
		kind = "system"
	}
	return object{"id": c.ID, "parentCommentId": min(c.ID-1, 1), "author": wireUser(c.Author), "content": c.Text,
		"publishedDate": c.Published.Format(time.RFC3339Nano), "commentType": kind, "isDeleted": c.Deleted}
}

func wireThreads(p *pull) []object {
	var out []object
	for id := 1; id <= p.threads; id++ {
		var cs []object
		for _, c := range p.Comments {
			if c.Thread == id {
				cs = append(cs, wireComment(c))
			}
		}
		out = append(out, object{"id": id, "comments": cs, "isDeleted": false})
	}
	return out
}

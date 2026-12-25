// Package azuredevops is the Git host adapter for Azure DevOps Server. It uses
// only the documented Git REST API with a personal access token.
package azuredevops

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"bento/internal/config"
	"bento/internal/core"
)

const (
	pageSize      = 100
	headsPrefix   = "refs/heads/"
	statusGenre   = "bento"
	statusName    = "environment"
	downloadLimit = 4
	// WebhookSecretHeader carries the webhook secret when the service hook does not use basic authentication.
	WebhookSecretHeader = "X-Bento-Webhook-Secret"
)

type Provider struct {
	base       string // collection/project
	apiVersion string
	token      func() (string, error)
	secretFile string
	http       *http.Client
}

var _ core.Provider = (*Provider)(nil)

// New builds the adapter. token is called for every request, so a rotated token
// is used at once.
func New(cfg config.Git, token func() (string, error)) (*Provider, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("git.url %q must be the http(s) address of the collection and project", cfg.URL)
	}
	v := cfg.APIVersion
	if v == "" {
		v = "7.0"
	}
	return &Provider{
		base:       strings.TrimRight(cfg.URL, "/"),
		apiVersion: v,
		token:      token,
		secretFile: cfg.WebhookSecretFile,
		http: &http.Client{
			Timeout: 30 * time.Second,
			// A redirect leads to the sign-in page. Following it would hide the rejected token.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// WithTransport replaces the network and returns p. Simulated worlds pass a
// fakehost.Host, which also works inside a testing/synctest bubble.
func (p *Provider) WithTransport(rt http.RoundTripper) *Provider {
	p.http.Transport = rt
	return p
}

// ---- wire types -------------------------------------------------------------

type list[T any] struct {
	Value []T `json:"value"`
}

type commitRef struct {
	CommitID string `json:"commitId"`
}

type identityRef struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
	UniqueName  string `json:"uniqueName"`
}

func (i identityRef) user() core.GitUser {
	u := core.GitUser{ID: i.UniqueName, Name: i.DisplayName}
	if u.ID == "" {
		u.ID = i.ID
	}
	if strings.Contains(i.UniqueName, "@") {
		u.Email = i.UniqueName
	}
	return u
}

type repository struct {
	Name          string `json:"name"`
	DefaultBranch string `json:"defaultBranch"`
}

type pullRequest struct {
	ID           int         `json:"pullRequestId"`
	Status       string      `json:"status"`
	CreatedBy    identityRef `json:"createdBy"`
	CreationDate time.Time   `json:"creationDate"`
	Title        string      `json:"title"`
	SourceRef    string      `json:"sourceRefName"`
	TargetRef    string      `json:"targetRefName"`
	IsDraft      bool        `json:"isDraft"`
	SourceCommit commitRef   `json:"lastMergeSourceCommit"`
	MergeCommit  commitRef   `json:"lastMergeCommit"`
}

type item struct {
	ObjectID string `json:"objectId"`
	Type     string `json:"gitObjectType"`
	Path     string `json:"path"`
	IsFolder bool   `json:"isFolder"`
}

type thread struct {
	ID        int       `json:"id"`
	Comments  []comment `json:"comments"`
	IsDeleted bool      `json:"isDeleted"`
}

type comment struct {
	ID        int         `json:"id"`
	Author    identityRef `json:"author"`
	Content   string      `json:"content"`
	Published time.Time   `json:"publishedDate"`
	Type      string      `json:"commentType"`
	IsDeleted bool        `json:"isDeleted"`
}

// newComment is the request shape; the server fills in everything else.
type newComment struct {
	Parent  int    `json:"parentCommentId"`
	Content string `json:"content"`
	Type    int    `json:"commentType"` // 1: text
}

// ---- pull requests ----------------------------------------------------------

func (p *Provider) ListPullRequests(ctx context.Context, repo core.RepoName) ([]core.PullRequest, error) {
	var out []core.PullRequest
	seen := map[int]bool{} // a pull request closed while paging shifts the pages
	for skip := 0; ; skip += pageSize {
		var page list[pullRequest]
		q := url.Values{
			"searchCriteria.status": {"active"},
			"$top":                  {strconv.Itoa(pageSize)},
			"$skip":                 {strconv.Itoa(skip)},
		}
		if _, err := p.getJSON(ctx, p.repoURL(repo, "/pullrequests"), q, &page); err != nil {
			return nil, wrapMissing(err, repo, "the pull requests")
		}
		for _, w := range page.Value {
			if seen[w.ID] {
				continue
			}
			seen[w.ID] = true
			pr, err := p.convert(ctx, repo, w)
			if err != nil {
				return nil, err
			}
			out = append(out, pr)
		}
		if len(page.Value) < pageSize {
			return out, nil
		}
	}
}

func (p *Provider) GetPullRequest(ctx context.Context, key core.PRKey) (core.PullRequest, error) {
	var w pullRequest
	if _, err := p.getJSON(ctx, p.prURL(key, ""), nil, &w); err != nil {
		return core.PullRequest{}, wrapMissing(err, key.Repo, prName(key.Number))
	}
	return p.convert(ctx, key.Repo, w)
}

func (p *Provider) prURL(key core.PRKey, path string) string {
	return p.repoURL(key.Repo, "/pullRequests/"+strconv.Itoa(key.Number)+path)
}

func (p *Provider) convert(ctx context.Context, repo core.RepoName, w pullRequest) (core.PullRequest, error) {
	pr := core.PullRequest{
		PRKey:        core.PRKey{Repo: repo, Number: w.ID},
		Title:        w.Title,
		SourceBranch: strings.TrimPrefix(w.SourceRef, headsPrefix),
		TargetBranch: strings.TrimPrefix(w.TargetRef, headsPrefix),
		Head:         core.Commit(w.SourceCommit.CommitID),
		Draft:        w.IsDraft,
		Author:       w.CreatedBy.user(),
		URL:          p.base + "/_git/" + url.PathEscape(string(repo)) + "/pullrequest/" + strconv.Itoa(w.ID),
		CreatedAt:    w.CreationDate,
	}
	switch w.Status {
	case "active":
		pr.State = core.PROpen
	case "completed":
		pr.State = core.PRCompleted
		pr.MergeCommit = core.Commit(w.MergeCommit.CommitID)
	case "abandoned":
		pr.State = core.PRAbandoned
	default:
		return pr, core.Errorf(core.ReasonGitUnavailable, "pull request %s has the unknown status %q", pr.PRKey, w.Status)
	}
	// The merge commit fields stay empty until the server has tried the first merge.
	if pr.Head == "" && pr.State == core.PROpen {
		head, err := p.ResolveRef(ctx, repo, pr.SourceBranch)
		if err != nil {
			return pr, err
		}
		pr.Head = head
	}
	return pr, nil
}

// ParseWebhook reads only the repository name; every other field of a payload
// is untrusted and unused.
func (p *Provider) ParseWebhook(r *http.Request) (core.RepoName, error) {
	if err := p.checkWebhookSecret(r); err != nil {
		return "", err
	}
	var payload struct {
		Resource struct {
			Repository  repository `json:"repository"`
			PullRequest struct {
				Repository repository `json:"repository"`
			} `json:"pullRequest"`
		} `json:"resource"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&payload); err != nil {
		return "", core.Wrap(core.ReasonInvalidRequest, err, "the webhook payload is not valid JSON")
	}
	name := payload.Resource.Repository.Name
	if name == "" { // comment events nest it
		name = payload.Resource.PullRequest.Repository.Name
	}
	if name == "" {
		return "", core.Errorf(core.ReasonInvalidRequest, "the webhook payload names no repository")
	}
	return core.RepoName(name), nil
}

func (p *Provider) checkWebhookSecret(r *http.Request) error {
	if p.secretFile == "" {
		return nil
	}
	b, err := os.ReadFile(p.secretFile)
	if err != nil {
		return core.Wrap(core.ReasonInternal, err, "read the webhook secret")
	}
	want := []byte(strings.TrimSpace(string(b)))
	_, pass, _ := r.BasicAuth()
	bearer, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	for _, got := range []string{pass, bearer, r.Header.Get(WebhookSecretHeader)} {
		if got != "" && subtle.ConstantTimeCompare([]byte(got), want) == 1 {
			return nil
		}
	}
	return core.Errorf(core.ReasonUnauthorized, "the webhook does not carry the configured secret")
}

// ---- refs, files, comparison --------------------------------------------------

func (p *Provider) ResolveRef(ctx context.Context, repo core.RepoName, branch string) (core.Commit, error) {
	branch = strings.TrimPrefix(branch, headsPrefix)
	// filter is a prefix match, so an exact name can sit behind many longer ones.
	q := url.Values{"filter": {"heads/" + branch}, "$top": {"1000"}}
	for {
		var page list[struct {
			Name     string `json:"name"`
			ObjectID string `json:"objectId"`
		}]
		h, err := p.getJSON(ctx, p.repoURL(repo, "/refs"), q, &page)
		if err != nil {
			return "", wrapMissing(err, repo, "branch "+branch)
		}
		for _, r := range page.Value {
			if r.Name == headsPrefix+branch {
				return core.Commit(r.ObjectID), nil
			}
		}
		next := h.Get("x-ms-continuationtoken")
		if next == "" {
			return "", core.Errorf(core.ReasonRefNotFound, "branch %s does not exist in repository %s", branch, repo)
		}
		q.Set("continuationToken", next)
	}
}

func (p *Provider) DefaultBranch(ctx context.Context, repo core.RepoName) (string, error) {
	var r repository
	if _, err := p.getJSON(ctx, p.repoURL(repo, ""), nil, &r); err != nil {
		return "", wrapMissing(err, repo, "the repository")
	}
	if r.DefaultBranch == "" {
		return "", core.Errorf(core.ReasonRefNotFound, "repository %s has no default branch yet", repo)
	}
	return strings.TrimPrefix(r.DefaultBranch, headsPrefix), nil
}

// items lists the blobs at or below path. A missing path is an empty list; a
// missing commit or repository is an error.
func (p *Provider) items(ctx context.Context, repo core.RepoName, at core.Commit, path string) ([]item, error) {
	q := url.Values{
		"scopePath":                     {"/" + strings.Trim(path, "/")},
		"recursionLevel":                {"Full"},
		"versionDescriptor.version":     {string(at)},
		"versionDescriptor.versionType": {"commit"},
	}
	var all list[item]
	if _, err := p.getJSON(ctx, p.repoURL(repo, "/items"), q, &all); err != nil {
		if strings.Contains(missingKey(err), "GitItemNotFound") {
			return nil, nil
		}
		return nil, wrapMissing(err, repo, "commit "+at.Short())
	}
	blobs := slices.DeleteFunc(all.Value, func(i item) bool { return i.IsFolder || i.Type != "blob" })
	slices.SortFunc(blobs, func(a, b item) int { return strings.Compare(a.Path, b.Path) })
	return blobs, nil
}

// ReadFiles returns contents keyed by the path from the repository root,
// without a leading slash.
func (p *Provider) ReadFiles(ctx context.Context, repo core.RepoName, at core.Commit, path string) (map[string][]byte, error) {
	blobs, err := p.items(ctx, repo, at, path)
	if err != nil {
		return nil, err
	}
	contents := make([][]byte, len(blobs))
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(downloadLimit)
	for i, b := range blobs {
		g.Go(func() error {
			_, err := p.do(ctx, http.MethodGet, p.repoURL(repo, "/blobs/"+url.PathEscape(b.ObjectID)), url.Values{"$format": {"octetstream"}}, nil, &contents[i])
			return wrapMissing(err, repo, "file "+b.Path)
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	out := make(map[string][]byte, len(blobs))
	for i, b := range blobs {
		out[strings.TrimPrefix(b.Path, "/")] = contents[i]
	}
	return out, nil
}

// ListHashes uses the blob object IDs, so no content is downloaded.
func (p *Provider) ListHashes(ctx context.Context, repo core.RepoName, at core.Commit, dir string) ([]core.FileHash, error) {
	blobs, err := p.items(ctx, repo, at, dir)
	if err != nil {
		return nil, err
	}
	out := make([]core.FileHash, len(blobs))
	for i, b := range blobs {
		out[i] = core.FileHash{Path: strings.TrimPrefix(b.Path, "/"), Hash: b.ObjectID}
	}
	return out, nil
}

func (p *Provider) Compare(ctx context.Context, repo core.RepoName, base, head core.Commit) (core.Comparison, error) {
	if base == head {
		return core.Comparison{Contains: true}, nil
	}
	q := url.Values{
		"baseVersion": {string(base)}, "baseVersionType": {"commit"},
		"targetVersion": {string(head)}, "targetVersionType": {"commit"},
		"$top": {"1"}, // only the counts matter
	}
	var d struct {
		Common string `json:"commonCommit"`
		Ahead  int    `json:"aheadCount"`
		Behind int    `json:"behindCount"`
	}
	if _, err := p.getJSON(ctx, p.repoURL(repo, "/diffs/commits"), q, &d); err != nil {
		return core.Comparison{}, wrapMissing(err, repo, "commit "+base.Short()+" or "+head.Short())
	}
	switch d.Common {
	case string(base):
		return core.Comparison{Contains: true}, nil
	case string(head): // head is an ancestor of base, so one count is zero
		return core.Comparison{Behind: max(d.Ahead, d.Behind)}, nil
	}
	return core.Comparison{Behind: d.Behind}, nil
}

// ---- comments and reports -----------------------------------------------------

func (p *Provider) threads(ctx context.Context, key core.PRKey) ([]thread, error) {
	var l list[thread]
	if _, err := p.getJSON(ctx, p.prURL(key, "/threads"), nil, &l); err != nil {
		return nil, wrapMissing(err, key.Repo, prName(key.Number))
	}
	return slices.DeleteFunc(l.Value, func(t thread) bool { return t.IsDeleted }), nil
}

// commentID joins thread and comment, because comment numbers restart in every thread.
func commentID(t thread, c comment) string { return strconv.Itoa(t.ID) + "/" + strconv.Itoa(c.ID) }

// ListComments leaves out what the server writes itself and deleted comments.
func (p *Provider) ListComments(ctx context.Context, key core.PRKey) ([]core.PRComment, error) {
	ts, err := p.threads(ctx, key)
	if err != nil {
		return nil, err
	}
	var out []core.PRComment
	for _, t := range ts {
		for i, c := range t.Comments {
			if c.IsDeleted || c.Type == "system" {
				continue
			}
			pc := core.PRComment{ID: commentID(t, c), ThreadID: strconv.Itoa(t.ID), Author: c.Author.user(), Text: c.Content, CreatedAt: c.Published}
			if i > 0 {
				pc.ParentID = commentID(t, t.Comments[0])
			}
			out = append(out, pc)
		}
	}
	slices.SortStableFunc(out, func(a, b core.PRComment) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out, nil
}

func (p *Provider) Reply(ctx context.Context, key core.PRKey, threadID, text string) error {
	var err error
	if threadID == "" {
		body := map[string]any{"comments": []newComment{{Content: text, Type: 1}}, "status": 1}
		_, err = p.do(ctx, http.MethodPost, p.prURL(key, "/threads"), nil, body, nil)
	} else {
		body := newComment{Parent: 1, Content: text, Type: 1}
		_, err = p.do(ctx, http.MethodPost, p.prURL(key, "/threads/"+url.PathEscape(threadID)+"/comments"), nil, body, nil)
	}
	return wrapMissing(err, key.Repo, prName(key.Number))
}

// Attach needs a token that may write code: Azure DevOps has no smaller scope
// for the files of a pull request.
func (p *Provider) Attach(ctx context.Context, key core.PRKey, name string, content []byte) (string, error) {
	var out struct {
		URL string `json:"url"`
	}
	if _, err := p.do(ctx, http.MethodPost, p.prURL(key, "/attachments/"+url.PathEscape(name)), nil, content, &out); err != nil {
		return "", wrapMissing(err, key.Repo, prName(key.Number))
	}
	if out.URL == "" {
		return "", core.Errorf(core.ReasonGitUnavailable, "the Git host gave the file no address")
	}
	return out.URL, nil
}

// signature is the last line of a report. Every version of the comment ends
// with it, which is how the comment is found again.
func signature(text string) string {
	text = strings.TrimSpace(text)
	return strings.TrimSpace(text[strings.LastIndex(text, "\n")+1:])
}

// Report posts a status, and writes the one updatable comment. The comment is
// recognised by its signature line, not by its author: the token's owner may
// write comments of their own.
func (p *Provider) Report(ctx context.Context, key core.PRKey, _ core.Commit, r core.PRReport) error {
	body := map[string]any{
		"state":       string(r.State),
		"description": r.Summary,
		"context":     map[string]string{"genre": statusGenre, "name": statusName},
	}
	if r.URL != "" {
		body["targetUrl"] = r.URL
	}
	if _, err := p.do(ctx, http.MethodPost, p.prURL(key, "/statuses"), nil, body, nil); err != nil {
		return wrapMissing(err, key.Repo, prName(key.Number))
	}
	if r.Comment == "" {
		return nil
	}
	ts, err := p.threads(ctx, key)
	if err != nil {
		return err
	}
	for _, t := range ts {
		for _, c := range t.Comments {
			if c.IsDeleted || c.Type == "system" || signature(c.Content) != signature(r.Comment) {
				continue
			}
			if c.Content == r.Comment {
				return nil
			}
			u := p.prURL(key, fmt.Sprintf("/threads/%d/comments/%d", t.ID, c.ID))
			if _, err := p.do(ctx, http.MethodPatch, u, nil, map[string]string{"content": r.Comment}, nil); err == nil {
				return nil
			} else if missingKey(err) == "" && !errors.Is(err, errRefused) {
				return err
			}
			// Someone else pasted the line, or the token changed hands: only an
			// author can edit a comment. Look for another one, else start a new one.
		}
	}
	return p.Reply(ctx, key, "", r.Comment)
}

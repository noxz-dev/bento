package azuredevops_test

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/provider/azuredevops"
	"bento/internal/provider/fakehost"
)

var anna = fakehost.User{Name: "anna@example.test", Display: "Anna"}

func setup(t *testing.T) (*fakehost.Host, *azuredevops.Provider) {
	t.Helper()
	h := fakehost.New("secret")
	h.CreateRepository("api")
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return h, adapter(t, srv.URL+"/DefaultCollection/platform", "secret")
}

func adapter(t *testing.T, url, token string) *azuredevops.Provider {
	t.Helper()
	p, err := azuredevops.New(config.Git{URL: url}, func() (string, error) { return token, nil })
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func open(t *testing.T, h *fakehost.Host, branch, title string) int {
	t.Helper()
	must(h.Commit("api", branch, map[string][]byte{branch + ".txt": []byte(branch)}))
	return must(h.OpenPullRequest("api", fakehost.PR{Title: title, Source: branch, Author: anna}))
}

func TestPullRequests(t *testing.T) {
	h, p := setup(t)
	n := open(t, h, "feature/Checkout", "[env] Checkout")
	prs := must(p.ListPullRequests(t.Context(), "api"))
	if len(prs) != 1 {
		t.Fatalf("got %d pull requests, want 1", len(prs))
	}
	pr := prs[0]
	head := must(h.Head("api", "feature/Checkout"))
	if pr.Number != n || pr.Title != "[env] Checkout" || pr.SourceBranch != "feature/Checkout" || pr.TargetBranch != "main" ||
		pr.Head != head || pr.State != core.PROpen || pr.Author.Email != anna.Name || pr.Author.Name != "Anna" || pr.CreatedAt.IsZero() {
		t.Errorf("unexpected pull request %+v", pr)
	}
	if !strings.HasSuffix(pr.URL, fmt.Sprintf("/DefaultCollection/platform/_git/api/pullrequest/%d", n)) {
		t.Errorf("URL = %s", pr.URL)
	}

	merge := must(h.Merge("api", n, true))
	if prs := must(p.ListPullRequests(t.Context(), "api")); len(prs) != 0 {
		t.Errorf("a completed pull request is still listed: %+v", prs)
	}
	pr = must(p.GetPullRequest(t.Context(), core.PRKey{Repo: "api", Number: n}))
	if pr.State != core.PRCompleted || pr.MergeCommit != merge || pr.Head != head {
		t.Errorf("completed pull request = %+v, want merge commit %s", pr, merge)
	}

	n = open(t, h, "other", "other")
	if err := h.Abandon("api", n); err != nil {
		t.Fatal(err)
	}
	if pr = must(p.GetPullRequest(t.Context(), core.PRKey{Repo: "api", Number: n})); pr.State != core.PRAbandoned {
		t.Errorf("state = %s, want abandoned", pr.State)
	}
}

func TestListPullRequestsReadsEveryPage(t *testing.T) {
	h, p := setup(t)
	for i := range 230 {
		open(t, h, fmt.Sprintf("b%d", i), "x")
	}
	if got := len(must(p.ListPullRequests(t.Context(), "api"))); got != 230 {
		t.Errorf("got %d pull requests, want 230", got)
	}
}

func TestResolveRefWantsTheExactName(t *testing.T) {
	h, p := setup(t)
	want := must(h.Commit("api", "fix", map[string][]byte{"a": []byte("a")}))
	for i := range 1100 { // more than one page of refs that share the prefix and sort first
		if err := h.CreateBranch("api", fmt.Sprintf("fix!%04d", i), "main"); err != nil {
			t.Fatal(err)
		}
	}
	if got := must(p.ResolveRef(t.Context(), "api", "fix")); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	if got := must(p.ResolveRef(t.Context(), "api", "fix!1099")); got == "" {
		t.Error("the last branch of the second page was not found")
	}
	if _, err := p.ResolveRef(t.Context(), "api", "fi"); !core.IsReason(err, core.ReasonRefNotFound) {
		t.Errorf("a prefix resolved: %v", err)
	}
	if b := must(p.DefaultBranch(t.Context(), "api")); b != "main" {
		t.Errorf("default branch = %s", b)
	}
}

func TestReadFilesAndHashes(t *testing.T) {
	h, p := setup(t)
	c := must(h.Commit("api", "main", map[string][]byte{
		".bento/api.yaml": []byte("kind: service\n"), ".bento/sub/nginx.conf": []byte("x"), "db/1.sql": []byte("create"), "db/2.sql": {},
	}))
	got := must(p.ReadFiles(t.Context(), "api", c, ".bento"))
	if len(got) != 2 || string(got[".bento/api.yaml"]) != "kind: service\n" || string(got[".bento/sub/nginx.conf"]) != "x" {
		t.Errorf("folder = %q", got)
	}
	if got := must(p.ReadFiles(t.Context(), "api", c, "/db/1.sql")); len(got) != 1 || string(got["db/1.sql"]) != "create" {
		t.Errorf("single file = %q", got)
	}

	before := len(h.Requests())
	hashes := must(p.ListHashes(t.Context(), "api", c, "db"))
	// Object IDs as `git hash-object` prints them for "create" and for the empty file.
	want := []core.FileHash{{Path: "db/1.sql", Hash: "f4ab424cbbfec1bdb61eb5678e872df297c3b24d"}, {Path: "db/2.sql", Hash: "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"}}
	if !slices.Equal(hashes, want) {
		t.Errorf("hashes = %v", hashes)
	}
	for _, r := range h.Requests()[before:] {
		if strings.Contains(r, "/blobs/") {
			t.Errorf("ListHashes downloaded content: %s", r)
		}
	}
}

func TestMissingPathIsEmptyButMissingCommitIsAnError(t *testing.T) {
	h, p := setup(t)
	c := must(h.Head("api", "main"))
	if got, err := p.ReadFiles(t.Context(), "api", c, ".bento"); err != nil || len(got) != 0 {
		t.Errorf("missing folder: %v, %v", got, err)
	}
	if got, err := p.ListHashes(t.Context(), "api", c, "db"); err != nil || len(got) != 0 {
		t.Errorf("missing folder: %v, %v", got, err)
	}
	if _, err := p.ReadFiles(t.Context(), "api", "0000000000000000000000000000000000000000", ".bento"); !core.IsReason(err, core.ReasonRefNotFound) {
		t.Errorf("missing commit: %v", err)
	}
	if _, err := p.ReadFiles(t.Context(), "nope", c, ".bento"); !core.IsReason(err, core.ReasonNotFound) {
		t.Errorf("missing repository: %v", err)
	}
	if _, err := p.ListPullRequests(t.Context(), "nope"); !core.IsReason(err, core.ReasonNotFound) {
		t.Errorf("missing repository: %v", err)
	}
}

func TestCompare(t *testing.T) {
	h, p := setup(t)
	n := open(t, h, "f", "x")
	branch := must(h.Head("api", "f"))
	must(h.Commit("api", "main", map[string][]byte{"m1": []byte("1")}))
	old := must(h.Head("api", "main"))
	must(h.Commit("api", "main", map[string][]byte{"m2": []byte("2")}))
	main := must(h.Head("api", "main"))
	merge := must(h.Merge("api", n, true))

	for _, c := range []struct {
		name       string
		base, head core.Commit
		want       core.Comparison
	}{
		{"same commit", main, main, core.Comparison{Contains: true}},
		{"head is newer", old, main, core.Comparison{Contains: true}},
		{"head is older", main, old, core.Comparison{Behind: 1}},
		{"diverged", main, branch, core.Comparison{Behind: 2}},
		{"squash merge does not contain the branch", branch, merge, core.Comparison{Behind: 1}},
	} {
		if got := must(p.Compare(t.Context(), "api", c.base, c.head)); got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestComments(t *testing.T) {
	h, p := setup(t)
	n := open(t, h, "f", "x")
	key := core.PRKey{Repo: "api", Number: n}
	must(h.CommentOn("api", n, 0, anna, "first"))
	must(h.CommentOn("api", n, 1, anna, "answer"))
	must(h.CommentOn("api", n, 0, anna, "second"))
	must(h.CommentOn("api", n, 0, anna, "gone"))
	if err := h.DeleteComment("api", n, 3, 1); err != nil {
		t.Fatal(err)
	}
	if err := p.Reply(t.Context(), key, "2", "from bento"); err != nil {
		t.Fatal(err)
	}
	must(h.Merge("api", n, false)) // adds a system comment

	cs := must(p.ListComments(t.Context(), key))
	var got []string
	ids := map[string]string{}
	for _, c := range cs {
		got = append(got, c.Text)
		ids[c.Text] = c.ID
	}
	if want := []string{"first", "answer", "second", "from bento"}; !slices.Equal(got, want) {
		t.Fatalf("comments = %q, want %q", got, want)
	}
	if len(ids) != 4 || ids["first"] == ids["second"] {
		t.Errorf("IDs are not unique: %v", ids)
	}
	if cs[0].ParentID != "" || cs[1].ParentID != cs[0].ID || cs[1].ThreadID != cs[0].ThreadID {
		t.Errorf("thread is wrong: %+v", cs[:2])
	}
}

func TestReportUpdatesItsOneComment(t *testing.T) {
	h, p := setup(t)
	n := open(t, h, "f", "x")
	key := core.PRKey{Repo: "api", Number: n}
	report := func(state core.StatusState, text string) {
		t.Helper()
		err := p.Report(t.Context(), key, core.PRReport{State: state, Summary: text, URL: "https://bento.test/x", Comment: text + "\n\n_signature_"})
		if err != nil {
			t.Fatal(err)
		}
	}
	must(h.CommentOn("api", n, 0, anna, "I like _signature_ lines")) // not a signature line
	report(core.StatusPending, "starting")
	report(core.StatusSucceeded, "ready")

	pr := must(h.PullRequest("api", n))
	if len(pr.Comments) != 2 || pr.Comments[1].Text != "ready\n\n_signature_" {
		t.Errorf("comments = %+v, want one updated comment", pr.Comments)
	}
	if len(pr.Statuses) != 2 || pr.Statuses[1].State != "succeeded" || pr.Statuses[1].Description != "ready" || pr.Statuses[1].TargetURL != "https://bento.test/x" {
		t.Errorf("statuses = %+v", pr.Statuses)
	}

	// The token now belongs to someone who cannot edit the old comment.
	h.SetTokenOwner(fakehost.User{Name: "robot"})
	report(core.StatusFailed, "failed")
	report(core.StatusFailed, "failed again")
	pr = must(h.PullRequest("api", n))
	if len(pr.Comments) != 3 || pr.Comments[2].Text != "failed again\n\n_signature_" {
		t.Errorf("comments = %+v, want exactly one new comment", pr.Comments)
	}
}

func TestTheTestsHaveTheirOwnStatus(t *testing.T) {
	h, p := setup(t)
	n := open(t, h, "f", "x")
	for _, r := range []core.PRReport{
		{State: core.StatusSucceeded, Summary: "ready", Comment: "ready\n\n_signature_"},
		{Name: core.StatusTests, State: core.StatusPending, Summary: "running", URL: "https://bento.test/x"},
		{Comment: "running\n\n_signature_"}, // no status
		{Name: core.StatusTests, State: core.StatusFailed, Summary: "2 of 41 tests broke"},
		{Name: core.StatusTests, State: core.StatusNotApplicable, Summary: "No environment"},
	} {
		if err := p.Report(t.Context(), core.PRKey{Repo: "api", Number: n}, r); err != nil {
			t.Fatal(err)
		}
	}
	pr := must(h.PullRequest("api", n))
	want := []fakehost.Status{
		{State: "succeeded", Description: "ready", Genre: "bento", Name: "environment"},
		{State: "pending", Description: "running", Genre: "bento", Name: "tests", TargetURL: "https://bento.test/x"},
		{State: "failed", Description: "2 of 41 tests broke", Genre: "bento", Name: "tests"},
		{State: "notApplicable", Description: "No environment", Genre: "bento", Name: "tests"},
	}
	if !slices.Equal(pr.Statuses, want) {
		t.Errorf("statuses = %+v", pr.Statuses)
	}
	if len(pr.Comments) != 1 || pr.Comments[0].Text != "running\n\n_signature_" {
		t.Errorf("comments = %+v", pr.Comments)
	}
}

func TestReportWhenTheCommentCannotBeChanged(t *testing.T) {
	h := fakehost.New("secret")
	h.CreateRepository("api")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			http.NotFound(w, r) // a proxy
			return
		}
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	p := adapter(t, srv.URL+"/DefaultCollection/platform", "secret")
	key := core.PRKey{Repo: "api", Number: open(t, h, "f", "x")}
	if err := p.Report(t.Context(), key, core.PRReport{State: core.StatusPending, Comment: "starting\n\n_signature_"}); err != nil {
		t.Fatal(err)
	}
	if err := p.Report(t.Context(), key, core.PRReport{State: core.StatusPending, Comment: "ready\n\n_signature_"}); !core.IsReason(err, core.ReasonGitUnavailable) {
		t.Errorf("got %v", err)
	}
}

func TestRejectedTokenAndOutage(t *testing.T) {
	h, p := setup(t)
	h.RejectToken(true)
	_, err := p.ListPullRequests(t.Context(), "api")
	if !core.IsReason(err, core.ReasonGitUnavailable) || !errors.Is(err, core.ErrTokenRejected) {
		t.Errorf("sign-in page: %v", err)
	}
	h.RejectToken(false)
	h.SetDown(true)
	_, err = p.ListPullRequests(t.Context(), "api")
	if !core.IsReason(err, core.ReasonGitUnavailable) || errors.Is(err, core.ErrTokenRejected) {
		t.Errorf("outage: %v", err)
	}

	for name, answer := range map[string]http.HandlerFunc{
		"401":                 func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(401) },
		"redirect to sign-in": func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/_signin", http.StatusFound) },
		"200 with an HTML page": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte("<html>"))
		},
	} {
		srv := httptest.NewServer(answer)
		_, err := adapter(t, srv.URL, "x").ListPullRequests(t.Context(), "api")
		if !errors.Is(err, core.ErrTokenRejected) {
			t.Errorf("%s: %v", name, err)
		}
		srv.Close()
	}

	// A plain 404, for example from a proxy, must not look like a missing repository.
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	if _, err := adapter(t, srv.URL, "x").ReadFiles(t.Context(), "api", "c", ".bento"); !core.IsReason(err, core.ReasonGitUnavailable) {
		t.Errorf("plain 404: %v", err)
	}
}

func TestTokenRotation(t *testing.T) {
	h := fakehost.New("one")
	h.CreateRepository("api")
	srv := httptest.NewServer(h)
	defer srv.Close()
	token := "one"
	p := must(azuredevops.New(config.Git{URL: srv.URL + "/c/p"}, func() (string, error) { return token, nil }))
	must(p.ListPullRequests(t.Context(), "api"))
	h.SetToken("two")
	if _, err := p.ListPullRequests(t.Context(), "api"); !errors.Is(err, core.ErrTokenRejected) {
		t.Fatalf("old token: %v", err)
	}
	token = "two"
	must(p.ListPullRequests(t.Context(), "api"))
}

func TestParseWebhook(t *testing.T) {
	p := adapter(t, "https://git.example.test/c/p", "x")
	for name, c := range map[string]struct {
		body string
		want core.RepoName
	}{
		"push":     {`{"eventType":"git.push","resource":{"repository":{"name":"api"}}}`, "api"},
		"updated":  {`{"eventType":"git.pullrequest.updated","resource":{"repository":{"name":"web"},"pullRequestId":1}}`, "web"},
		"comment":  {`{"eventType":"ms.vss-code.git-pullrequest-comment-event","resource":{"comment":{"id":2},"pullRequest":{"repository":{"name":"api"}}}}`, "api"},
		"unknown":  {`{"eventType":"build.complete","resource":{}}`, ""},
		"not JSON": {`<x>`, ""},
	} {
		got, err := p.ParseWebhook(httptest.NewRequest("POST", "/", strings.NewReader(c.body)))
		if got != c.want || (c.want == "") != (err != nil) {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
}

func TestWebhookSecret(t *testing.T) {
	file := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(file, []byte("hush\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := must(azuredevops.New(config.Git{URL: "https://git.example.test/c/p", WebhookSecretFile: file}, nil))
	for name, c := range map[string]struct {
		set func(*http.Request)
		ok  bool
	}{
		"none":   {func(*http.Request) {}, false},
		"wrong":  {func(r *http.Request) { r.SetBasicAuth("bento", "nope") }, false},
		"basic":  {func(r *http.Request) { r.SetBasicAuth("bento", "hush") }, true},
		"header": {func(r *http.Request) { r.Header.Set(azuredevops.WebhookSecretHeader, "hush") }, true},
		"bearer": {func(r *http.Request) { r.Header.Set("Authorization", "Bearer hush") }, false},
	} {
		r := httptest.NewRequest("POST", "/", strings.NewReader(`{"resource":{"repository":{"name":"api"}}}`))
		c.set(r)
		if _, err := p.ParseWebhook(r); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAttachments(t *testing.T) {
	h, p := setup(t)
	key := core.PRKey{Repo: "api", Number: open(t, h, "f", "x")}
	content := []byte("\x89PNG\r\n\x1a\n{}")
	if url := must(p.Attach(t.Context(), key, "a.png", content)); !strings.HasSuffix(url, "/attachments/a.png") || !strings.HasPrefix(url, "https://") {
		t.Errorf("url %q", url)
	}
	if got := h.Attachment("api", key.Number, "a.png"); !bytes.Equal(got, content) {
		t.Errorf("stored %q", got)
	}
	h.RefuseFiles(true)
	if _, err := p.Attach(t.Context(), key, "b.png", content); err == nil {
		t.Error("a refused file counts as attached")
	}
}

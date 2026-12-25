package fakehost_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"bento/internal/core"
	"bento/internal/provider/fakehost"
)

// The control surface is driven here the way a shell script does it.
func TestControlSurface(t *testing.T) {
	h := fakehost.New("")
	srv := httptest.NewServer(h)
	defer srv.Close()
	call := func(want int, method, path, body string, out any) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+"/control/"+path, strings.NewReader(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s %s: HTTP %d, want %d", method, path, resp.StatusCode, want)
		}
		if out != nil {
			if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
				t.Fatal(err)
			}
		}
	}
	var commit struct{ Commit core.Commit }
	var pr fakehost.PullRequest
	call(200, "PUT", "repos/api", "", nil)
	call(200, "POST", "repos/api/commits", `{"branch":"feature/x","files":{"a.txt":"hello","README.md":null}}`, &commit)
	call(200, "POST", "repos/api/pulls", `{"title":"[env] x","source":"feature/x","author":{"name":"anna@example.test"}}`, &pr)
	if pr.Head != commit.Commit || pr.State != core.PROpen || pr.Target != "main" {
		t.Errorf("opened %+v", pr)
	}
	call(200, "PATCH", "repos/api/pulls/1", `{"title":"x"}`, &pr)
	if pr.Title != "x" {
		t.Errorf("title = %q", pr.Title)
	}
	call(200, "POST", "repos/api/pulls/1/comments", `{"author":{"name":"anna@example.test"},"text":"/bento up"}`, nil)
	call(200, "POST", "repos/api/pulls/1/merge", `{"squash":true}`, &pr)
	if pr.State != core.PRCompleted || pr.MergeCommit == "" || pr.Comments[0].Text != "/bento up" {
		t.Errorf("merged %+v", pr)
	}
	call(200, "GET", "repos/api/head?branch=main", "", &commit)
	if commit.Commit != pr.MergeCommit {
		t.Errorf("main is at %s, want the merge commit %s", commit.Commit, pr.MergeCommit)
	}
	call(422, "POST", "repos/api/pulls/1/abandon", "", nil)
	call(404, "GET", "repos/api/pulls/9", "", nil)
	call(404, "GET", "repos/nope/head", "", nil)

	call(200, "POST", "state", `{"down":true}`, nil)
	resp, err := http.Get(srv.URL + "/c/p/_apis/git/repositories/api?api-version=7.0")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("HTTP %d while down", resp.StatusCode)
	}
}

func TestEditOfACommentAnswersWithTheNewText(t *testing.T) {
	h := fakehost.New("")
	h.CreateRepository("api")
	if _, err := h.OpenPullRequest("api", fakehost.PR{Source: "main"}); err != nil {
		t.Fatal(err)
	}
	threads := "/c/p/_apis/git/repositories/api/pullRequests/1/threads"
	for _, call := range []struct{ method, path, body string }{
		{"POST", threads, `{"comments":[{"content":"old"}]}`},
		{"PATCH", threads + "/1/comments/1", `{"content":"new"}`},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(call.method, call.path+"?api-version=7.0", strings.NewReader(call.body)))
		if w.Code != http.StatusOK {
			t.Fatalf("%s: HTTP %d %s", call.method, w.Code, w.Body)
		}
		if call.method == "PATCH" && !strings.Contains(w.Body.String(), `"content":"new"`) {
			t.Errorf("the answer to the edit is %s", w.Body)
		}
	}
}

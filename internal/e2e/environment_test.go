package e2e_test

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"bento/internal/core"
	"bento/internal/lab/labtest"
)

var nobody core.Identity // the token says who the caller is

const (
	poll = 100 * time.Millisecond
	// settle is enough for an environment to start or to change, also while
	// others do the same.
	settle = 90 * time.Second
)

// eventually calls check until it returns nil.
func (s *stack) eventually(t *testing.T, what string, within time.Duration, check func() error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(s.ctx, within)
	defer cancel()
	tick := time.NewTicker(poll)
	defer tick.Stop()
	for {
		err := check()
		if err == nil {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("not within %s: %s: %v", within, what, err)
		case <-tick.C:
		}
	}
}

// watch prints what a reader needs to know about an environment when the test fails.
func (s *stack) watch(t *testing.T, name string) {
	t.Helper()
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		st, err := s.admin.Describe(ctx, nobody, name)
		if err != nil {
			t.Logf("describe %s: %v\n%s", name, err, s.log("control", 40))
			return
		}
		st.Login = nil
		raw, _ := json.MarshalIndent(st, "", "  ")
		t.Logf("%s\n%s", name, raw)
		events, err := s.admin.Timeline(ctx, nobody, core.AuditFilter{Env: string(st.ID), Limit: 60})
		if err != nil {
			t.Logf("history: %v", err)
		}
		var history strings.Builder
		for _, e := range slices.Backward(events) {
			fmt.Fprintf(&history, "%s %s %s/%s r%d %s\n", e.At.Local().Format("15:04:05.0"), e.Type, e.State, e.Step, e.Revision, e.Message)
		}
		t.Logf("history of %s:\n%s", name, &history)
		for _, c := range slices.Sorted(maps.Keys(st.Components)) {
			page, err := s.admin.Logs(ctx, nobody, name, core.LogsRequest{Component: c, Tail: 15})
			if err != nil {
				t.Logf("log of %s: %v", c, err)
				continue
			}
			t.Logf("log of %s:\n%s", c, text(page))
		}
		for _, process := range []string{"control", string(platformHost), string(secondHost)} {
			t.Log(s.log(process, 40, string(st.ID)))
		}
	})
}

// log is the end of a process's log, of the lines that contain one of the words.
func (s *stack) log(process string, lines int, words ...string) string {
	raw, err := os.ReadFile(s.logPath(process))
	if err != nil {
		return err.Error()
	}
	var keep []string
	for line := range strings.Lines(string(raw)) {
		if len(words) == 0 || slices.ContainsFunc(words, func(w string) bool { return strings.Contains(line, w) }) {
			keep = append(keep, line)
		}
	}
	return "log of " + process + ":\n" + strings.Join(keep[max(0, len(keep)-lines):], "")
}

func text(p core.LogPage) string {
	var b strings.Builder
	for _, l := range p.Lines {
		b.WriteString(l.Text + "\n")
	}
	return b.String()
}

// find waits until an environment of this name exists.
func (s *stack) find(t *testing.T, name string) core.Status {
	t.Helper()
	var st core.Status
	s.eventually(t, name+" exists", 20*time.Second, func() (err error) {
		st, err = s.admin.Describe(s.ctx, nobody, name)
		return err
	})
	return st
}

type commits map[core.RepoName]core.Commit

// settled waits until the environment is ready or has failed at the commits.
func (s *stack) settled(t *testing.T, name string, at commits) core.Status {
	t.Helper()
	var res core.WaitResult
	s.eventually(t, name+" settles", settle, func() (err error) {
		res, err = s.admin.Wait(s.ctx, nobody, name, core.WaitRequest{Commits: at, Timeout: core.Duration(10 * time.Second)})
		if err == nil && !res.Done {
			err = fmt.Errorf("%s at step %q %s %s", res.Status.State, res.Status.Step, res.Status.Reason, res.Status.Message)
		}
		return err
	})
	return res.Status
}

func (s *stack) ready(t *testing.T, name string, at commits) core.Status {
	t.Helper()
	st := s.settled(t, name, at)
	if st.State != core.StateReady || st.Reason != "" {
		t.Fatalf("%s is %s at step %q: %s %s", name, st.State, st.Step, st.Reason, st.Message)
	}
	return st
}

func (s *stack) create(t *testing.T, name string, branches map[core.RepoName]string) {
	t.Helper()
	s.watch(t, name)
	if _, err := s.admin.Create(s.ctx, nobody, core.CreateRequest{Name: name, Repositories: branches, Overrides: map[string]core.Override{}}); err != nil {
		t.Fatal(err)
	}
}

// push commits text files to a branch.
func (s *stack) push(t *testing.T, repo core.RepoName, branch string, files map[string]string) core.Commit {
	t.Helper()
	raw := map[string][]byte{}
	for name, content := range files {
		raw[name] = []byte(content)
		if content == "" {
			raw[name] = nil
		}
	}
	commit, err := s.lab.Push(repo, branch, raw)
	if err != nil {
		t.Fatal(err)
	}
	return commit
}

func (s *stack) openPR(t *testing.T, repo core.RepoName, branch, title, author string) int {
	t.Helper()
	n, err := s.lab.OpenPR(repo, branch, title, author)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

type answer struct {
	status   int
	location string
	body     string
}

// request calls an address of an environment, with the token when there is one.
// It does not follow redirects.
func (s *stack) request(t *testing.T, method, address, token, body string) (answer, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(s.ctx, method, address, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	web := labtest.Browser(nil)
	web.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := web.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	return answer{res.StatusCode, res.Header.Get("Location"), string(raw)}, err
}

// get expects status 200.
func (s *stack) get(t *testing.T, st core.Status, path string) string {
	t.Helper()
	return s.call(t, st, http.MethodGet, path, "")
}

func (s *stack) call(t *testing.T, st core.Status, method, path, body string) string {
	t.Helper()
	if st.Login == nil || st.URLs["app"] == "" {
		t.Fatalf("%s has no login or no address: %v", st.Name, st.URLs)
	}
	a, err := s.request(t, method, st.URLs["app"]+path, st.Login.Token, body)
	if err != nil || a.status >= 300 {
		t.Fatalf("%s %s%s: status %d, %v\n%s", method, st.URLs["app"], path, a.status, err, a.body)
	}
	return a.body
}

// placeOrder orders a teapot and returns the order's address below the app's.
func (s *stack) placeOrder(t *testing.T, st core.Status) string {
	t.Helper()
	return s.placeOrderOf(t, st, 1)
}

func (s *stack) placeOrderOf(t *testing.T, st core.Status, quantity int) string {
	t.Helper()
	var o struct {
		ID any `json:"id"`
	}
	raw := s.call(t, st, http.MethodPost, "/api/orders", fmt.Sprintf(`{"product":"teapot","quantity":%d}`, quantity))
	if err := json.Unmarshal([]byte(raw), &o); err != nil || o.ID == nil {
		t.Fatalf("no order: %v\n%s", err, raw)
	}
	return fmt.Sprintf("/api/orders/%v", o.ID)
}

// apiVersion is the version that the running API reports.
func (s *stack) apiVersion(t *testing.T, st core.Status) string {
	t.Helper()
	var v struct {
		Version string `json:"version"`
	}
	raw := s.get(t, st, "/api/version")
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	return cmp.Or(v.Version, raw)
}

// destroy removes an environment and waits until nothing of it is left.
func (s *stack) destroy(t *testing.T, name string) {
	t.Helper()
	st := s.find(t, name)
	s.cli(t, "rm", name, "--yes")
	s.gone(t, st)
}

func (s *stack) gone(t *testing.T, st core.Status) {
	t.Helper()
	s.eventually(t, st.Name+" is gone", settle, func() error {
		all, err := s.admin.List(s.ctx, nobody)
		if err != nil {
			return err
		}
		if i := slices.IndexFunc(all, func(e core.Summary) bool { return e.ID == st.ID }); i >= 0 && all[i].State != core.StateDestroyed {
			return fmt.Errorf("it is still %s", all[i].State)
		}
		if left := s.containers(t, st.ID); len(left) > 0 {
			return fmt.Errorf("containers are left: %v", left)
		}
		return nil
	})
}

package lab_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/lab"
	"bento/internal/registry"
)

func newLab(t *testing.T, o lab.Options) *lab.Lab {
	t.Helper()
	if testing.Short() {
		t.Skip("starts containers; skipped with -short")
	}
	if out, err := exec.CommandContext(t.Context(), "docker", "version").CombinedOutput(); err != nil {
		t.Skipf("Docker is not available: %s", out)
	}
	l, err := lab.New(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := l.Close(); err != nil {
			t.Error(err)
		}
		if out, err := exec.Command("docker", "ps", "-aq", "--filter", "label=bento.lab="+l.ID).CombinedOutput(); err != nil || len(out) > 0 {
			t.Errorf("containers left: %s %v", out, err)
		}
		if out, err := exec.Command("docker", "images", "--format", "{{.Repository}}").CombinedOutput(); err != nil || strings.Contains(string(out), l.Registry+"/") {
			t.Errorf("images left: %s %v", out, err)
		}
	})
	return l
}

// hints is a Bento that only takes the pipelines' last call.
type hints struct {
	mu  sync.Mutex
	got []string
}

func (h *hints) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/v1/tokens":
		var in core.TokenRequest
		_ = json.NewDecoder(r.Body).Decode(&in)
		_ = json.NewEncoder(w).Encode(core.TokenResponse{Token: "pipeline-of-" + in.ID})
	case "/api/v1/images":
		body, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.got = append(h.got, r.Header.Get("Authorization")+" "+string(body))
		h.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}
}

func (h *hints) contains(parts ...string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, g := range h.got {
		all := true
		for _, p := range parts {
			all = all && strings.Contains(g, p)
		}
		if all {
			return true
		}
	}
	return false
}

func TestPipelines(t *testing.T) {
	l := newLab(t, lab.Options{})
	ctx := t.Context()
	bento := &hints{}
	srv := httptest.NewUnstartedServer(bento)
	srv.Listener.Close()
	srv.Listener = listen(t, l.BentoAddr)
	srv.Start()
	defer srv.Close()
	if err := l.WaitBuilds(ctx); err != nil {
		t.Fatal(err)
	}
	if err := l.Connect(ctx, "admin"); err != nil {
		t.Fatal(err)
	}
	cfg := l.Loaded()
	reg := registry.New(cfg.Registry, func() (string, error) { return config.Secret(cfg.Registry.TokenFile, "") })
	image := func(name, tag string) bool {
		t.Helper()
		_, found, err := reg.Resolve(ctx, cfg.Registry.URL+"/"+name, tag)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}

	t.Run("main has every image", func(t *testing.T) {
		for _, name := range []string{"api", "worker", "frontend", "migrator", "jobs", "e2e", "auth"} {
			head, err := l.Host.Head(core.RepoName(name), "main")
			if err != nil || !image(name, string(head)) || !image(name, "main") {
				t.Errorf("%s at %s is not in the registry (%v)", name, head, err)
			}
		}
		if !image("nginx", "stable-alpine") {
			t.Error("nginx is not in the registry")
		}
	})

	t.Run("a pushed change becomes an image and a hint", func(t *testing.T) {
		commit, err := l.PushText("frontend", "feature/new-look", "VERSION", "2.0.0")
		if err != nil {
			t.Fatal(err)
		}
		b, err := l.WaitBuild(ctx, "frontend", commit)
		if err != nil || b.State != lab.BuildSucceeded {
			t.Fatalf("build: %+v %v", b, err)
		}
		if !image("frontend", string(commit)) {
			t.Error("the image is not in the registry")
		}
		if !bento.contains("Bearer pipeline-of-frontend", string(commit), `"branch":"feature/new-look"`, `"succeeded":true`) {
			t.Errorf("Bento was not told: %v", bento.got)
		}
		out, err := exec.CommandContext(ctx, "docker", "run", "--rm", "--name", "bento-lab-"+l.ID+"-try", "--label", "bento.lab="+l.ID, b.Image).CombinedOutput()
		if !strings.Contains(string(out), "version=2.0.0") {
			t.Errorf("the image does not hold the change: %s %v", out, err)
		}
	})

	t.Run("code that does not compile fails the build", func(t *testing.T) {
		commit, err := l.PushText("api", "feature/typo", "typo.go", "package main\nfunc {")
		if err != nil {
			t.Fatal(err)
		}
		b, err := l.WaitBuild(ctx, "api", commit)
		if err != nil || b.State != lab.BuildFailed || !strings.Contains(b.Problem, "typo.go") {
			t.Errorf("build: %+v %v", b, err)
		}
		if image("api", string(commit)) || !bento.contains(string(commit), `"succeeded":false`) {
			t.Error("a failed build must report itself and leave no image")
		}
	})

	t.Run("a held build goes on when it is released", func(t *testing.T) {
		l.SetPipeline("frontend", lab.Pipeline{Delay: time.Hour})
		commit, err := l.PushText("frontend", "feature/slow", "VERSION", "2.1.0")
		if err != nil {
			t.Fatal(err)
		}
		short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		if b, err := l.WaitBuild(short, "frontend", commit); err == nil {
			t.Fatalf("the build did not wait: %+v", b)
		}
		l.SetPipeline("frontend", lab.Pipeline{Fail: true})
		if b, err := l.WaitBuild(ctx, "frontend", commit); err != nil || b.State != lab.BuildFailed {
			t.Errorf("build: %+v %v", b, err)
		}
		l.SetPipeline("frontend", lab.Pipeline{})
	})

	t.Run("a feature, its pull requests and a merge", func(t *testing.T) {
		prs, err := l.OpenFeature("gift-wrap", "", "[env]")
		if err != nil || len(prs) != 2 {
			t.Fatalf("pull requests: %v %v", prs, err)
		}
		if p, err := l.PR(prs["api"]); err != nil || p.Title != "[env] Offer gift wrapping" || p.Source != "feature/gift-wrap" || p.Author.Name != `SHOP\ada` {
			t.Errorf("pull request: %+v %v", p, err)
		}
		commit, err := l.Merge(prs["migrator"], true)
		if err != nil {
			t.Fatal(err)
		}
		if b, err := l.WaitBuild(ctx, "migrator", commit); err != nil || b.State != lab.BuildSucceeded || b.Branch != "main" {
			t.Errorf("the merge was not built: %+v %v", b, err)
		}
		files, err := l.Files(ctx, "migrator", commit)
		if err != nil || files["db/postgres/0003_gift_wrap.sql"] == nil {
			t.Errorf("main lacks the migration: %v", err)
		}
	})

	t.Run("every patch set compiles", func(t *testing.T) {
		names, err := l.Features()
		if err != nil || len(names) < 3 {
			t.Fatalf("features: %v %v", names, err)
		}
		for _, name := range names {
			commits, err := l.PushFeature(name, "check/"+name)
			if err != nil {
				t.Fatal(err)
			}
			for repo, commit := range commits {
				if b, err := l.WaitBuild(ctx, repo, commit); err != nil || b.State != lab.BuildSucceeded {
					t.Errorf("%s in %s: %s %v", name, repo, b.Problem, err)
				}
			}
		}
	})

	t.Run("a push through the Git host's control surface is built", func(t *testing.T) {
		res, err := http.Post(strings.Split(l.GitURL, "/Shop")[0]+"/control/repos/frontend/commits", "application/json",
			strings.NewReader(`{"branch":"feature/by-hand","files":{"VERSION":"3.0.0"}}`))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out struct{ Commit core.Commit }
		if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		if b, err := l.WaitBuild(ctx, "frontend", out.Commit); err != nil || b.State != lab.BuildSucceeded {
			t.Errorf("build: %+v %v", b, err)
		}
	})

	t.Run("a working copy", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "api")
		if err := l.WriteCheckout(ctx, "api", "main", dir); err != nil {
			t.Fatal(err)
		}
		git := func(args ...string) string {
			t.Helper()
			cmd := exec.CommandContext(ctx, "git", args...)
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("git %v: %s", args, out)
			}
			return strings.TrimSpace(string(out))
		}
		if s := git("status", "--porcelain"); s != "" {
			t.Errorf("the new working copy has changes: %s", s)
		}
		if url := git("remote", "get-url", "origin"); url != l.CloneURL("api") || !strings.HasSuffix(url, "/_git/api") {
			t.Errorf("origin is %s", url)
		}
		git("switch", "-q", "-c", "feature/local")
		if err := os.WriteFile(filepath.Join(dir, "VERSION"), []byte("4.0.0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(dir, ".env.schema")); err != nil {
			t.Fatal(err)
		}
		repo, branch, commit, err := l.PushCheckout(ctx, dir)
		if err != nil || repo != "api" || branch != "feature/local" {
			t.Fatalf("push: %s %s %v", repo, branch, err)
		}
		files, err := l.Files(ctx, "api", commit)
		if err != nil || string(files["VERSION"]) != "4.0.0\n" || files[".env.schema"] != nil || files["main.go"] == nil {
			t.Errorf("the push does not match the working copy: %v", err)
		}
		if refs := git("ls-remote", "--exit-code", "origin", "refs/heads/feature/local"); !strings.HasPrefix(refs, string(commit)) {
			t.Errorf("ls-remote: %s", refs)
		}
	})
}

func listen(t *testing.T, addr string) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

func TestCallSaysWhyItCannotReadTheLab(t *testing.T) {
	dir := t.TempDir()
	if err := lab.Call(t.Context(), dir, []string{"features"}, io.Discard); err == nil || !strings.Contains(err.Error(), "lab up") {
		t.Errorf("without a lab: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "lab.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := lab.Call(t.Context(), dir, []string{"features"}, io.Discard); err == nil || strings.Contains(err.Error(), "lab up") {
		t.Errorf("with a damaged file: %v", err)
	}
}

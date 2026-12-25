package lab

import (
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/provider/azuredevops"
	"bento/internal/provider/fakehost"
)

func write(t *testing.T, file, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o700); err != nil {
		t.Fatal(err)
	}
}

func leave(t *testing.T, dir string, s state) {
	t.Helper()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, stateFile), string(raw))
}

func TestNewKeepsWhatIsNotOfALab(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no Docker
	dir := t.TempDir()
	files := []string{"data/mine", "bento.yaml", "secret.key"}
	for _, name := range files {
		write(t, filepath.Join(dir, name), "mine")
	}
	if _, err := New(t.Context(), Options{Dir: dir}); err == nil || !strings.Contains(err.Error(), "bento.yaml") {
		t.Errorf("a folder in use: %v", err)
	}
	for _, name := range files {
		if raw, err := os.ReadFile(filepath.Join(dir, name)); string(raw) != "mine" {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCleanLeavesARunningLabAlone(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no Docker
	dir, examples := t.TempDir(), t.TempDir()
	write(t, filepath.Join(examples, "features", "broken", "feature.yaml"), "title: [")
	l := &Lab{examples: examples, Host: fakehost.New("")}
	srv := httptest.NewServer(l.handler())
	defer srv.Close()
	leave(t, dir, state{Git: srv.URL})
	if err := Clean(dir); err == nil || !strings.Contains(err.Error(), "is running") {
		t.Errorf("got %v", err)
	}
	if _, err := readState(dir); err != nil {
		t.Error(err)
	}
	if err := Call(t.Context(), dir, []string{"features"}, io.Discard); err == nil || !strings.Contains(err.Error(), "yaml") {
		t.Errorf("the failure of a subcommand: %v", err)
	}
}

// With a chosen port the registry's address is one that other images may carry.
func TestCleanRemovesOnlyImagesOfTheLab(t *testing.T) {
	bin, dir := t.TempDir(), t.TempDir()
	calls := filepath.Join(bin, "calls")
	write(t, filepath.Join(bin, "docker"), `#!/bin/sh
echo "$@" >> '`+calls+`'
[ "$1" = images ] && printf '%s\n' 127.0.0.1:5000/mine:1 127.0.0.1:5000/platform/api:main
exit 0
`)
	t.Setenv("PATH", bin)
	leave(t, dir, state{ID: "x", Prefix: "labx", Registry: "127.0.0.1:5000", Git: "http://127.0.0.1:0"})
	if err := Clean(dir); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(raw); !strings.Contains(got, "\nrmi -f 127.0.0.1:5000/platform/api:main\n") {
		t.Errorf("docker was called with\n%s", got)
	}
}

func TestGuideNamesTheFolder(t *testing.T) {
	const command = "/cmd/lab "
	guide := func(dir string) string {
		return (&Lab{Dir: dir, cfg: &config.Config{ControlHost: "bento.localhost", Listen: "127.0.0.1:8480", InsecureTLS: true}}).Guide()
	}
	if g := guide("/x"); strings.Count(g, command) == 0 || strings.Count(g, command) != strings.Count(g, command+"--dir /x ") {
		t.Errorf("a command goes to another lab:\n%s", g)
	}
	if g := guide(DefaultDir()); strings.Contains(g, "--dir") {
		t.Errorf("the default folder needs no name:\n%s", g)
	}
}

// Without a branch the Git host would take the push for one to main.
func TestPushCheckoutNeedsABranch(t *testing.T) {
	l := &Lab{Host: fakehost.New(""), rewrite: strings.NewReplacer(), branches: map[core.RepoName]map[string]bool{}, repos: []core.RepoName{"api"}}
	l.ctx, l.stop = context.WithCancel(t.Context())
	l.stop() // no builds
	l.Host.CreateRepository("api")
	srv := httptest.NewServer(l.Host)
	defer srv.Close()
	l.GitURL = srv.URL + projectPath
	var err error
	if l.git, err = azuredevops.New(config.Git{URL: l.GitURL}, func() (string, error) { return "", nil }); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "api")
	if err := l.WriteCheckout(t.Context(), "api", "main", dir); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	main, err := l.Host.Head("api", "main")
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "docs", "new"), "text")
	git("checkout", "-q", "--detach")
	if _, _, _, err := l.PushCheckout(t.Context(), dir); err == nil {
		t.Error("a working copy without a branch was pushed")
	}
	if head, _ := l.Host.Head("api", "main"); head != main {
		t.Error("the push went to main")
	}
	git("switch", "-q", "-c", "feature/x")
	repo, branch, commit, err := l.PushCheckout(t.Context(), filepath.Join(dir, "docs"))
	if err != nil || repo != "api" || branch != "feature/x" {
		t.Fatalf("push: %s %s %v", repo, branch, err)
	}
	if files, err := l.Files(t.Context(), "api", commit); err != nil || string(files["docs/new"]) != "text" || files["README.md"] == nil {
		t.Errorf("the push holds %q, %v", files, err)
	}
}

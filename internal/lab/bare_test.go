package lab

import (
	"context"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/provider/azuredevops"
)

func TestBareRepositories(t *testing.T) {
	root, work := t.TempDir(), t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", work, "-c", "user.name=t", "-c", "user.email=t@t.test", "-c", "commit.gpgsign=false"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	commit := func(file, content string) core.Commit {
		t.Helper()
		if err := os.WriteFile(filepath.Join(work, file), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", "-A")
		git("commit", "-q", "-m", file)
		return core.Commit(git("rev-parse", "HEAD"))
	}
	git("init", "-q", "-b", "main")
	git("init", "-q", "--bare", "-b", "main", filepath.Join(root, "api.git"))
	git("remote", "add", "origin", filepath.Join(root, "api.git"))
	first := commit("a.sql", "one")
	second := commit("b.sql", "two")
	git("push", "-q", "origin", "main")

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	serve := func() (stop func()) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- ServeBare(ctx, root, addr, "secret", slog.New(slog.DiscardHandler)) }()
		return func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
	}
	p, err := azuredevops.New(config.Git{URL: "http://" + addr + "/Home/Platform"}, func() (string, error) { return "secret", nil })
	if err != nil {
		t.Fatal(err)
	}
	head := func(branch string, want core.Commit) {
		t.Helper()
		var got core.Commit
		var err error
		for end := time.Now().Add(4 * barePoll); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			if got, err = p.ResolveRef(t.Context(), "api", branch); got == want {
				return
			}
		}
		t.Fatalf("%s is at %s, want %s (%v)", branch, got, want, err)
	}

	stop := serve()
	head("main", second)
	files, err := p.ReadFiles(t.Context(), "api", first, "")
	if err != nil || len(files) != 1 || string(files["a.sql"]) != "one" {
		t.Errorf("files of the first commit: %q, %v", files, err)
	}

	git("switch", "-q", "-c", "feature/x")
	if err := os.Mkdir(filepath.Join(work, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	third := commit("bin/start.sh", "three")
	git("push", "-q", "origin", "feature/x")
	head("feature/x", third)
	if files, err := p.ReadFiles(t.Context(), "api", third, "bin"); err != nil || string(files["bin/start.sh"]) != "three" {
		t.Errorf("files below bin: %q, %v", files, err)
	}
	stop()

	// The commits a restarted host knows are the same.
	defer serve()()
	head("feature/x", third)
	if c, err := p.Compare(t.Context(), "api", first, third); err != nil || !c.Contains {
		t.Errorf("%+v, %v", c, err)
	}
}

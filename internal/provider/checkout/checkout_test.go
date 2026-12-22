package checkout_test

import (
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"bento/internal/core"
	"bento/internal/provider/checkout"
)

func TestRepoName(t *testing.T) {
	for remote, want := range map[string]core.RepoName{
		"https://git.example/Platform/_git/api":            "api",
		"https://user@git.example/P/_git/My%20Repo/":       "My Repo",
		"ssh://git@git.example:22/P/_git/api":              "api",
		"git@git.example:P/api.git":                        "api",
		"git@git.example:api.git":                          "api",
		filepath.Join(string(filepath.Separator), "x/api"): "api",
	} {
		if got := checkout.RepoName(remote); got != want {
			t.Errorf("%s: got %q, want %q", remote, got, want)
		}
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

const descriptor = "kind: service\nimage: registry.example/platform/api\nbuild: Dockerfile\nhealth: { http: /healthz, port: 8080 }\n"

func repository(t *testing.T) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	dir := filepath.Join(t.TempDir(), "my api") // a name that needs quotes
	write(t, dir, map[string]string{".bento/api.yaml": descriptor, "main.go": "package main\n", ".gitignore": "*.log\n", "db/1.sql": "one", "db/2.sql": "two"})
	git(t, dir, "init", "-q", "-b", "feature/x")
	git(t, dir, "config", "user.name", "Test")
	git(t, dir, "config", "user.email", "test@example.test")
	git(t, dir, "remote", "add", "origin", "https://git.example/Platform/_git/api")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "first")
	return dir
}

// inside is every file below .git with its content.
func inside(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(filepath.Join(dir, ".git"), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(p)
		out[p] = string(raw)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func state(t *testing.T, dir string) checkout.State {
	t.Helper()
	c, err := checkout.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	s, err := c.State(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestStateOfAWorkingCopy(t *testing.T) {
	dir := repository(t)
	head := core.Commit(git(t, dir, "rev-parse", "HEAD"))
	s := state(t, filepath.Join(dir, "db")) // a folder inside is enough
	if s.Commit != head || s.Changed || s.Repo != "api" || s.Branch != "feature/x" {
		t.Errorf("a clean copy: %s changed=%v repo=%s branch=%s", s.Commit, s.Changed, s.Repo, s.Branch)
	}
	before := inside(t, dir)
	seen := map[core.Commit]string{head: "clean"}
	step := func(what string, change func()) {
		t.Helper()
		change()
		s := state(t, dir)
		if other, known := seen[s.Commit]; known || !s.Changed {
			t.Errorf("%s: got the state of %q, changed=%v", what, other, s.Changed)
		}
		seen[s.Commit] = what
	}
	step("a changed file", func() { write(t, dir, map[string]string{"main.go": "package other\n"}) })
	changed := state(t, dir).Commit
	step("a new file", func() { write(t, dir, map[string]string{"new.go": "package other\n"}) })
	step("a deleted file", func() { _ = os.Remove(filepath.Join(dir, "db", "2.sql")) })
	write(t, dir, map[string]string{"noise.log": "ignored", "db/2.sql": "two"})
	if err := os.Remove(filepath.Join(dir, "new.go")); err != nil {
		t.Fatal(err)
	}
	if again := state(t, dir).Commit; again != changed {
		t.Errorf("the same content has two hashes: %s and %s", changed, again)
	}
	write(t, dir, map[string]string{"main.go": "package main\n"})
	if s := state(t, dir); s.Commit != head || s.Changed {
		t.Errorf("after undoing everything: %s, changed=%v", s.Commit, s.Changed)
	}
	if after := inside(t, dir); !maps.Equal(before, after) {
		t.Error("reading the working copy changed something below .git")
	}
}

func TestWhatIsNoCheckout(t *testing.T) {
	if _, err := checkout.Open(t.Context(), t.TempDir()); !core.IsReason(err, core.ReasonInvalidRequest) {
		t.Errorf("a plain folder: %v", err)
	}
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	if _, err := checkout.Open(t.Context(), dir); err == nil || !strings.Contains(err.Error(), "origin") {
		t.Errorf("a repository without origin: %v", err)
	}
}

func central() core.Catalog {
	return core.Catalog{Components: map[string]core.Descriptor{
		"old": {Kind: core.KindService, Repository: "api", Image: "registry.example/platform/old"},
	}}
}

func TestSnapshotOfAWorkingCopy(t *testing.T) {
	dir := repository(t)
	main := checkout.Snapshot{Repo: "api", Commit: "main1", Files: map[string][]byte{
		".bento/api.yaml":    []byte(strings.Replace(descriptor, "8080", "1", 1)),
		".bento/worker.yaml": []byte("kind: service\nimage: registry.example/platform/worker\n"),
	}}
	write(t, dir, map[string]string{
		".bento/job.yaml": "kind: job\nimage: registry.example/platform/job\nstage: migrate\nmigrations: [db]\n",
		"db/2.sql":        "changed", "db/3.sql": "three",
	})
	s := state(t, dir)
	snap, ds, err := s.Take(t.Context(), checkout.New(main), central(), "main1")
	if err != nil {
		t.Fatal(err)
	}
	if names := slices.Sorted(maps.Keys(ds)); !slices.Equal(names, []string{"api", "job", "old", "worker"}) {
		t.Fatalf("the working copy describes %v", names)
	}
	if ds["api"].Health.Port != 8080 || ds["api"].Origin != core.OriginBranch || ds["worker"].Origin != core.OriginMain || ds["old"].Origin != core.OriginCentral {
		t.Errorf("descriptors from the wrong place: %+v", ds)
	}
	if len(snap.Hashes["db"]) != 3 {
		t.Errorf("migrations: %+v", snap.Hashes)
	}
	// Whoever reads the snapshot later gets the same, without the working copy.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	_, again, err := checkout.Take(t.Context(), checkout.New(snap), central(), "api", snap.Commit, snap.Commit)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(slices.Sorted(maps.Keys(again)), slices.Sorted(maps.Keys(ds))) || again["api"].Health.Port != 8080 {
		t.Errorf("the snapshot describes %+v", again)
	}
}

func TestProviderKnowsOnlySnapshots(t *testing.T) {
	ctx := context.Background()
	p := checkout.New(
		checkout.Snapshot{Repo: "api", Commit: "main1", Files: map[string][]byte{"a/b": []byte("1"), "ab": []byte("2")}},
		checkout.Snapshot{Repo: "api", Commit: "mine", Compared: map[core.Commit]core.Comparison{"main1": {Behind: 3}}},
	)
	if head, err := p.ResolveRef(ctx, "api", "main"); err != nil || head != "main1" {
		t.Errorf("the head of main is %s, %v", head, err)
	}
	if files, err := p.ReadFiles(ctx, "api", "main1", "a"); err != nil || len(files) != 1 || string(files["a/b"]) != "1" {
		t.Errorf("folder a: %v, %v", files, err)
	}
	if _, err := p.ReadFiles(ctx, "api", "elsewhere", "a"); !core.IsReason(err, core.ReasonRefNotFound) {
		t.Errorf("an unknown commit: %v", err)
	}
	head, err := p.ResolveRef(ctx, "unknown", "main")
	if err != nil {
		t.Fatal(err)
	}
	if files, err := p.ReadFiles(ctx, "unknown", head, "a"); err != nil || len(files) != 0 {
		t.Errorf("a repository without a snapshot: %v, %v", files, err)
	}
	if c, err := p.Compare(ctx, "api", "main1", "mine"); err != nil || c.Contains || c.Behind != 3 {
		t.Errorf("a known comparison: %+v, %v", c, err)
	}
	if c, err := p.Compare(ctx, "api", "other", "mine"); err != nil || !c.Contains {
		t.Errorf("an unknown comparison: %+v, %v", c, err)
	}
}

func TestLinksInAWorkingCopy(t *testing.T) {
	const secret = "PASSWORD=of-another-repository"
	link := func(t *testing.T, dir, name, target string) {
		t.Helper()
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	take := func(t *testing.T, dir string) (checkout.Snapshot, error) {
		t.Helper()
		snap, _, err := state(t, dir).Take(t.Context(), checkout.New(), core.Catalog{})
		return snap, err
	}
	for what, c := range map[string]struct {
		name   string
		target func(dir string) string
	}{
		"to another repository":     {".env.schema", func(string) string { return "../other/.env" }},
		"by its full path":          {".env.schema", func(dir string) string { return filepath.Join(filepath.Dir(dir), "other", ".env") }},
		"through a second link":     {".env.schema", func(string) string { return "elsewhere/.env" }},
		"of a descriptor":           {".bento/web.yaml", func(string) string { return "../../other/.env" }},
		"of the descriptors folder": {".bento", func(string) string { return "../other" }},
		"to a file Git ignores":     {".env.schema", func(string) string { return "secret.log" }},
		"to the settings of Git":    {".env.schema", func(string) string { return ".git/config" }},
	} {
		t.Run(what, func(t *testing.T) {
			dir := repository(t)
			write(t, filepath.Dir(dir), map[string]string{"other/.env": secret})
			write(t, dir, map[string]string{"secret.log": secret})
			link(t, dir, "elsewhere", "../other")
			if err := os.RemoveAll(filepath.Join(dir, c.name)); err != nil {
				t.Fatal(err)
			}
			link(t, dir, c.name, c.target(dir))
			snap, err := take(t, dir)
			if !core.IsReason(err, core.ReasonInvalidRequest) || !strings.Contains(err.Error(), c.name+" in ") || !strings.Contains(err.Error(), "not part of the repository") {
				t.Errorf("got %v", err)
			}
			for name, content := range snap.Files {
				if strings.Contains(string(content), secret) {
					t.Errorf("%s delivers a file that is not of the repository", name)
				}
			}
			if err != nil && strings.Contains(err.Error(), secret) {
				t.Error("the message shows the content")
			}
		})
	}
	t.Run("inside", func(t *testing.T) {
		dir := repository(t)
		write(t, dir, map[string]string{"config/schema": "# @public\nMODE=dev\n"})
		link(t, dir, ".env.schema", "config/schema")
		snap, err := take(t, dir)
		if err != nil || string(snap.Files[".env.schema"]) != "# @public\nMODE=dev\n" {
			t.Errorf("got %q, %v", snap.Files[".env.schema"], err)
		}
	})
}

package local

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"bento/internal/catalog"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/local/bundle"
	"bento/internal/provider/checkout"
	"bento/internal/runner"
	"bento/internal/store"
)

func needs(deps []string, services ...string) core.Needs {
	n := core.Needs{Services: services, Dependencies: map[string]core.DependencyNeed{}}
	for _, d := range deps {
		n.Dependencies[d] = core.DependencyNeed{}
	}
	return n
}

func shop() map[string]core.Descriptor {
	return map[string]core.Descriptor{
		"gateway":   {Kind: core.KindService, Needs: needs(nil, "frontend", "api")},
		"frontend":  {Kind: core.KindService},
		"api":       {Kind: core.KindService, Needs: needs([]string{"postgres"}, "worker")},
		"worker":    {Kind: core.KindService, Needs: needs([]string{"mongodb"})},
		"migrator":  {Kind: core.KindJob, Stage: core.StageMigrate, Needs: needs([]string{"postgres", "clickhouse"})},
		"seed":      {Kind: core.KindJob, Stage: core.StageSeed, Needs: needs([]string{"redis"})},
		"e2e":       {Kind: core.KindJob, Stage: core.StageOnDemand, Needs: needs(nil, "gateway")},
		"smoke":     {Kind: core.KindJob, Stage: core.StageOnDemand, Needs: needs([]string{"mongodb"}, "worker")},
		"bystander": {Kind: core.KindService, Needs: needs([]string{"clickhouse"})},
	}
}

func TestSelection(t *testing.T) {
	for _, c := range []struct {
		asked []string
		want  string
	}{
		{nil, "api bystander e2e frontend gateway migrator seed smoke worker"},
		{[]string{"frontend"}, "frontend"},
		{[]string{"worker"}, "smoke worker"},
		{[]string{"api"}, "api migrator smoke worker"},
		{[]string{"gateway"}, "api e2e frontend gateway migrator smoke worker"},
		{[]string{"seed"}, "seed"},
	} {
		got, err := selection(shop(), nil, c.asked)
		if err != nil || strings.Join(got, " ") != c.want {
			t.Errorf("%v: got %v, %v, want %s", c.asked, got, err, c.want)
		}
	}
	if _, err := selection(shop(), nil, []string{"api", "apj"}); err == nil || !strings.Contains(err.Error(), "apj") || !strings.Contains(err.Error(), "bystander") {
		t.Errorf("an unknown name: %v", err)
	}
}

func TestAskedAddsUp(t *testing.T) {
	for _, c := range []struct {
		req    Request
		old    []string
		exists bool
		want   []string
	}{
		{Request{}, nil, false, nil},
		{Request{Components: []string{"b", "a"}}, nil, false, []string{"a", "b"}},
		{Request{}, []string{"a"}, true, []string{"a"}},
		{Request{Components: []string{"b", "a"}}, []string{"a"}, true, []string{"a", "b"}},
		{Request{Components: []string{"b"}}, nil, true, nil}, // everything runs already
		{Request{All: true}, []string{"a"}, true, nil},
	} {
		if got := asked(c.req, Spec{Asked: c.old}, c.exists); !slices.Equal(got, c.want) {
			t.Errorf("%+v after %v: got %v, want %v", c.req, c.old, got, c.want)
		}
	}
}

func TestSame(t *testing.T) {
	d := core.Descriptor{Kind: core.KindJob, Image: "x", Migrations: []string{"db"}, Origin: core.OriginMain}
	files := func(hash string) checkout.Snapshot {
		return checkout.Snapshot{Hashes: map[string][]core.FileHash{"db": {{Path: "b", Hash: "2"}, {Path: "a", Hash: hash}}}}
	}
	turned := checkout.Snapshot{Hashes: map[string][]core.FileHash{"db": {{Path: "a", Hash: "1"}, {Path: "b", Hash: "2"}}}}
	elsewhere := d
	elsewhere.Origin = core.OriginBranch
	if !same(d, elsewhere, files("1"), turned) {
		t.Error("the place of the description and the order of files count as a change")
	}
	if same(d, d, files("1"), files("9")) {
		t.Error("a changed migration does not count")
	}
	other := d
	other.Config = map[string]string{"A": "1"}
	if same(d, other, files("1"), files("1")) {
		t.Error("a changed setting does not count")
	}
}

func TestLayers(t *testing.T) {
	s := Spec{
		Components: []string{"api", "auth", "new"},
		Built:      map[string]Built{"new": {Commit: "c2", Ref: "feature"}},
		Bundle: bundle.Bundle{Baseline: core.Baseline{Ref: "main", Commits: map[string]core.Commit{"api": "c1", "auth": "c1", "left-out": "c1"}},
			Dedicated: []string{"auth"}},
	}
	l := s.layers(map[string]core.Descriptor{"api": {Needs: needs([]string{"postgres"})}, "auth": {Scope: core.ScopeShared}, "new": {}})
	if len(l.Baseline.Commits) != 2 || l.Baseline.Commits["left-out"] != "" {
		t.Errorf("baseline: %v", l.Baseline.Commits)
	}
	if o := l.Overrides["new"]; len(l.Overrides) != 1 || o.Commit != "c2" || o.Ref != "feature" || !o.Pinned {
		t.Errorf("overrides: %+v", l.Overrides)
	}
	if len(l.Dependencies) != 2 || l.Dependencies["postgres"] != core.ModeDedicated || l.Dependencies["auth"] != core.ModeDedicated {
		t.Errorf("dependencies: %v", l.Dependencies)
	}
}

func TestSecretsOfThisMachine(t *testing.T) {
	all := map[string]core.Descriptor{
		"api":    {Config: map[string]string{"A": "x{{ secret.stripe-key }}y", "B": "{{secret.other}}", "C": "{{ postgres.app.url }}"}},
		"worker": {Config: map[string]string{"A": "{{ secret.stripe-key }}"}},
		"unused": {Config: map[string]string{"A": "{{ secret.unused }}"}},
	}
	needed := neededSecrets(all, []string{"worker", "api"})
	if len(needed) != 2 || !slices.Equal(needed["stripe-key"], []string{"api", "worker"}) {
		t.Errorf("needed: %v", needed)
	}

	h, ctx := home(t.TempDir()), t.Context()
	own, err := h.ownSecrets()
	if err != nil {
		t.Fatal(err)
	}
	defer own.Close()
	src := secrets{own.src, own.src}
	_, err = src.Named(ctx, "stripe-key", "api")
	if !core.IsReason(err, core.ReasonSecretMissing) || !strings.Contains(err.Error(), "bento local secret set stripe-key api") {
		t.Errorf("a missing value: %v", err)
	}
	lacking := func(want string, components ...string) {
		t.Helper()
		if got, err := own.lacking(ctx, "stripe-key", components); err != nil || got != want {
			t.Errorf("%v: got %q, %v, want %q", components, got, err, want)
		}
	}
	lacking("stripe-key, for api, worker: bento local secret set stripe-key api worker", "api", "worker")
	if err := own.allow(ctx, "stripe-key", []string{"api"}); !core.IsReason(err, core.ReasonInvalidRequest) {
		t.Errorf("there is nothing to allow: %v", err)
	}
	if err := own.set(ctx, "stripe-key", "sk_first_value", []string{"api"}); err != nil {
		t.Fatal(err)
	}
	// A checkout of somebody else only has to name a secret to ask for it.
	if v, err := src.Named(ctx, "stripe-key", "stranger"); !core.IsReason(err, core.ReasonSecretMissing) || v != "" {
		t.Errorf("a component nobody allowed gets %q, %v", v, err)
	}
	lacking("stripe-key has a value, but not for stranger: bento local secret allow stripe-key stranger", "api", "stranger")
	lacking("", "api")
	if err := own.allow(ctx, "stripe-key", []string{"worker"}); err != nil {
		t.Fatal(err)
	}
	if err := own.set(ctx, "stripe-key", "sk_very_private", []string{"web"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"api", "worker", "web"} {
		if v, err := src.Named(ctx, "stripe-key", name); err != nil || v != "sk_very_private" {
			t.Errorf("%s: got %q, %v", name, v, err)
		}
	}
	err = filepath.WalkDir(string(h), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(p)
		if bytes.Contains(raw, []byte("sk_very_private")) {
			t.Errorf("%s holds the value as text", p)
		}
		if info, err := d.Info(); err == nil && info.Mode().Perm()&0o077 != 0 {
			t.Errorf("others can read %s: %v", p, info.Mode())
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSettings(t *testing.T) {
	h := home(t.TempDir())
	s, err := h.settings()
	if err != nil || s.Prefix != defaultPrefix || s.NetworkPool != config.DefaultNetworkPool {
		t.Errorf("defaults: %+v, %v", s, err)
	}
	for text, ok := range map[string]bool{
		"prefix: mine\nport: 7800\nnetwork_pool: 10.9.0.0/16\n": true,
		"prefix: Mine": false, "prefix: \"\"": false, "port: 70000": false, "network_pool: 10.9": false, "network_pool: fd00::/8": false, "network_pool: 10.9.0.0/28": false, "- no": false,
	} {
		if err := write(h.file("config.yaml"), []byte(text)); err != nil {
			t.Fatal(err)
		}
		if _, err := h.settings(); (err == nil) != ok {
			t.Errorf("%q: %v", text, err)
		}
	}
}

func TestCommandLines(t *testing.T) {
	name, rest, err := takeName([]string{"api", "--name", "shop", "--tail", "5", "--name=other"})
	if err != nil || name != "other" || !slices.Equal(rest, []string{"api", "--tail", "5"}) {
		t.Errorf("got %q and %v", name, rest)
	}
	if got := positional([]string{"shop", "--tail", "5", "-f", "api", "--since=1h", "--instances"}); !slices.Equal(got, []string{"shop", "api"}) {
		t.Errorf("got %v", got)
	}
}

func TestEnvironmentOfACheckout(t *testing.T) {
	specs := []Spec{
		{Name: "one", Checkouts: []Place{{Dir: "/w/api"}, {Dir: "/w/web"}}},
		{Name: "two", Checkouts: []Place{{Dir: "/w/web"}}},
	}
	for dir, want := range map[string]string{"/w/api": "one", "/w/web": "two", "/w/other": ""} {
		if s, _ := ofCheckout(specs, dir); s.Name != want {
			t.Errorf("%s: got %q, want %q", dir, s.Name, want)
		}
	}
}

func TestSettingsBesideACatalog(t *testing.T) {
	cat := func(images ...string) core.Catalog {
		c := core.Catalog{Components: map[string]core.Descriptor{"nginx-only": {}}}
		for i, image := range images {
			c.Components[strconv.Itoa(i)] = core.Descriptor{Image: image}
		}
		return c
	}
	file := filepath.Join(t.TempDir(), "catalog.yaml")
	for want, images := range map[string][]string{
		"reg.example/p":      {"reg.example/p/a", "reg.example/p/b"},
		"reg.example":        {"reg.example/p/a", "reg.example/q/b"},
		"reg.example/p/deep": {"reg.example/p/deep/b"},
		"127.0.0.1:5000/p":   {"127.0.0.1:5000/p/a"},
	} {
		c, err := settingsBeside(file, cat(images...))
		if err != nil || c.Registry.URL != want || c.Registry.Insecure != strings.HasPrefix(want, "127.") {
			t.Errorf("%v: got %+v, %v", images, c, err)
		}
	}
	if _, err := settingsBeside(file, cat("reg.example/a", "other.example/b")); err == nil {
		t.Error("two registries are accepted")
	}
	if err := os.WriteFile(beside(file), []byte("registry: { url: chosen.example/x }\nnginx_image: chosen.example/x/web:1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err := settingsBeside(file, cat("reg.example/a")); err != nil || c.Registry.URL != "chosen.example/x" || c.Nginx != "chosen.example/x/web:1" {
		t.Errorf("with a file: %+v, %v", c, err)
	}
}

func TestRegistryLogin(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", dir)
	if user, _, err := registryLogin(t.Context(), "reg.example/p"); err != nil || user != "" {
		t.Errorf("without settings: %q, %v", user, err)
	}
	helper := "#!/bin/sh\nread host\n[ \"$host\" = kept.example ] || exit 1\necho '{\"Username\":\"eva\",\"Secret\":\"from-helper\"}'\n"
	if err := os.WriteFile(filepath.Join(dir, "docker-credential-test"), []byte(helper), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"credsStore":"test","auths":{"reg.example":{"auth":"YWRhOnBhc3M6d29yZA=="},"https://index.docker.io/v1/":{"auth":"YWRhOnBhc3M6d29yZA=="},"kept.example":{},"gone.example":{},"token.example":{"auth":"MDAwMDo=","identitytoken":"refresh"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]string{"reg.example": "ada pass:word", "docker.io": "ada pass:word", "kept.example": "eva from-helper", "unknown.example": " ", "token.example": "<token> refresh"} {
		if user, password, err := registryLogin(t.Context(), host+"/p"); err != nil || user+" "+password != want {
			t.Errorf("%s: got %q %q, %v", host, user, password, err)
		}
	}
	if _, _, err := registryLogin(t.Context(), "gone.example"); err == nil || !strings.Contains(err.Error(), "docker login") {
		t.Errorf("a login that is gone: %v", err)
	}
}

func TestMirrors(t *testing.T) {
	for sibling, want := range map[string]string{
		"https://git.example/P/_git/web":  "https://git.example/P/_git/my%20api",
		"git@git.example:P/web.git":       "git@git.example:P/my%20api.git",
		"git@git.example:web":             "git@git.example:my%20api",
		"https://git.example/P/_git/web/": "https://git.example/P/_git/my%20api",
	} {
		if got := (&mirrors{sibling: sibling}).remote("my api"); got != want {
			t.Errorf("beside %s: got %s", sibling, got)
		}
	}

	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	root := t.TempDir()
	work := filepath.Join(root, "api")
	if err := os.MkdirAll(filepath.Join(work, "db"), 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=T", "-c", "user.email=t@example.test"}, args...)...)
		cmd.Dir = work
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "trunk") // the default branch has another name
	var commits []core.Commit
	for i := range 3 {
		if err := os.WriteFile(filepath.Join(work, "db", "x.sql"), []byte(strconv.Itoa(i)), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", "-A")
		git("commit", "-qm", strconv.Itoa(i))
		commits = append([]core.Commit{core.Commit(git("rev-parse", "HEAD"))}, commits...)
	}
	m := &mirrors{Provider: checkout.New(), dir: filepath.Join(root, "mirrors"), sibling: filepath.Join(root, "web"), fetched: map[core.RepoName]error{}}
	if got, err := m.main(t.Context(), "api"); err != nil || !slices.Equal(got, commits) {
		t.Fatalf("main: %v, %v, want %v", got, err, commits)
	}
	if files, err := m.ReadFiles(t.Context(), "api", commits[1], "db/x.sql"); err != nil || string(files["db/x.sql"]) != "1" {
		t.Errorf("a file: %q, %v", files, err)
	}
	if files, err := m.ReadFiles(t.Context(), "api", commits[0], ".bento"); err != nil || len(files) != 0 {
		t.Errorf("a missing folder: %v, %v", files, err)
	}
	if h, err := m.ListHashes(t.Context(), "api", commits[0], "db"); err != nil || len(h) != 1 || h[0].Path != "db/x.sql" {
		t.Errorf("hashes: %v, %v", h, err)
	}
	if _, err := m.main(t.Context(), "missing"); !core.IsReason(err, core.ReasonGitUnavailable) {
		t.Errorf("a missing repository: %v", err)
	}

	// A file that is named after a component of somebody else says nothing about main.
	if err := os.Mkdir(filepath.Join(work, ".bento"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"api.yaml", "web.yaml", "default.conf"} {
		if err := os.WriteFile(filepath.Join(work, ".bento", name), []byte("nginx: .bento/default.conf\nhealth: { port: 80 }\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "-A")
	git("commit", "-qm", "folder")
	st, err := store.Open(filepath.Join(root, "bento.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	m = &mirrors{Provider: m.Provider, dir: m.dir, sibling: m.sibling, fetched: map[core.RepoName]error{}}
	cat := core.Catalog{Components: map[string]core.Descriptor{"api": {Repository: "api"}, "web": {}}}
	loader := &catalog.Loader{Provider: m, Store: st, Central: func() core.Catalog { return cat }}
	want := map[string]core.Commit{"api": core.Commit(git("rev-parse", "HEAD"))}
	if base, _, err := newestImages(t.Context(), m, nil, loader, cat); err != nil || !maps.Equal(base.Commits, want) {
		t.Errorf("the newest images: %v, %v, want %v", base.Commits, err, want)
	}
}

type fakeDocker struct {
	answer func(args []string) (string, error)
	mu     sync.Mutex
	calls  [][]string
}

func (d *fakeDocker) Run(_ context.Context, c runner.Command) error {
	d.mu.Lock()
	d.calls = append(d.calls, c.Args)
	d.mu.Unlock()
	out, err := d.answer(c.Args)
	if c.Stdout != nil {
		_, _ = io.WriteString(c.Stdout, out)
	}
	return err
}

func TestBuildCommand(t *testing.T) {
	d := &fakeDocker{answer: func(args []string) (string, error) {
		return map[string]string{"context": "my-context\n", "image": "sha256:abc\n"}[args[0]], nil
	}}
	id, err := build(t.Context(), d, io.Discard, "shop-1", "/w/api", "bento-local/shop/api", core.Build{Dockerfile: "docker/api", Context: "src", Target: "run", Args: map[string]string{"B": "2", "A": "1"}})
	if err != nil || id != "sha256:abc" {
		t.Fatalf("got %s, %v", id, err)
	}
	want := "build --file /w/api/docker/api --tag bento-local/shop/api --label bento.local=shop-1 --target run --build-arg A=1 --build-arg B=2 /w/api/src"
	if got := strings.Join(d.calls[1], " "); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	for _, b := range []core.Build{{Dockerfile: "../x"}, {Dockerfile: "/x"}, {Dockerfile: "x", Context: "a/../.."}} {
		if _, err := build(t.Context(), d, io.Discard, "shop-1", "/w/api", "t", b); !core.IsReason(err, core.ReasonCatalogInvalid) {
			t.Errorf("%+v leaves the repository: %v", b, err)
		}
	}
}

func TestBuildFollowsNoLinkOutOfTheRepository(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "api")
	for _, p := range []string{"other", "api/docker"} {
		if err := os.MkdirAll(filepath.Join(parent, p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(parent, p, "Dockerfile"), []byte("FROM scratch\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range map[string]string{"away": "../other", "Dockerfile.away": "../other/Dockerfile", "full": filepath.Join(parent, "other"), "near": "docker"} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	d := &fakeDocker{answer: func(args []string) (string, error) {
		return map[string]string{"context": "my-context\n", "image": "sha256:abc\n"}[args[0]], nil
	}}
	for _, b := range []core.Build{
		{Dockerfile: "Dockerfile.away", Context: "."},
		{Dockerfile: "away/Dockerfile", Context: "."},
		{Dockerfile: "docker/Dockerfile", Context: "away"},
		{Dockerfile: "docker/Dockerfile", Context: "full"},
	} {
		if _, err := build(t.Context(), d, io.Discard, "shop-1", dir, "t", b); !core.IsReason(err, core.ReasonCatalogInvalid) || !strings.Contains(err.Error(), "link out of the repository") {
			t.Errorf("%+v leaves the repository: %v", b, err)
		}
	}
	if len(d.calls) != 0 {
		t.Errorf("Docker got %v", d.calls)
	}
	if _, err := build(t.Context(), d, io.Discard, "shop-1", dir, "t", core.Build{Dockerfile: "near/Dockerfile", Context: "near"}); err != nil {
		t.Errorf("a link that stays inside: %v", err)
	}
}

// imageStore answers like Docker for "image ls" and "image rm".
type imageStore struct {
	tags map[string][]string // by ID
	busy []string            // IDs that containers use
}

func (i *imageStore) answer(args []string) (string, error) {
	switch {
	case args[0] != "image":
		return "", nil
	case args[1] == "ls":
		var out strings.Builder
		for id, tags := range i.tags {
			if len(tags) == 0 {
				fmt.Fprintln(&out, id, "<none>:<none>")
			}
			for _, tag := range tags {
				fmt.Fprintln(&out, id, tag)
			}
		}
		return out.String(), nil
	case args[1] != "rm" || len(args) != 3:
		return "", fmt.Errorf("unexpected: %v", args)
	}
	for id, tags := range i.tags {
		if id != args[2] && !slices.Contains(tags, args[2]) {
			continue
		}
		if slices.Contains(i.busy, id) {
			return "", errors.New("in use")
		}
		if i.tags[id] = slices.DeleteFunc(tags, func(tag string) bool { return tag == args[2] }); len(i.tags[id]) == 0 || id == args[2] {
			delete(i.tags, id)
		}
		return "", nil
	}
	return "", errors.New("no such image")
}

func (i *imageStore) ids() []string { return slices.Sorted(maps.Keys(i.tags)) }

func TestImagesThatAreRemoved(t *testing.T) {
	images := func() *imageStore {
		return &imageStore{busy: []string{"sha256:busy"}, tags: map[string][]string{
			"sha256:new":     {"bento-local/shop/api:latest"},
			"sha256:old":     nil,
			"sha256:busy":    nil,
			"sha256:web":     {"bento-local/shop/web:latest"}, // built, and stopped before it was written down
			"sha256:named":   {"mine:1", "bento-local/shop/job:latest"},
			"sha256:renamed": {"mine:<none>", "mine:2"},
			"sha256:derived": {"mine:3"}, // has the label of what it was built from
			"sha256:other":   {"bento-local/shop-2/api:latest"},
			"sha256:none":    nil,
		}}
	}
	built := []core.Digest{"sha256:old", "sha256:busy", "sha256:new", "sha256:renamed", "sha256:gone"}
	theirs := []string{"sha256:derived", "sha256:named", "sha256:none", "sha256:other", "sha256:renamed"}

	i := images()
	left, err := removeImages(t.Context(), &fakeDocker{answer: i.answer}, "shop", built, map[core.Digest]bool{"sha256:new": true})
	if err == nil || !slices.Equal(left, []core.Digest{"sha256:busy"}) {
		t.Errorf("left: %v, %v", left, err)
	}
	if want := slices.Sorted(slices.Values(append([]string{"sha256:busy", "sha256:new"}, theirs...))); !slices.Equal(i.ids(), want) {
		t.Errorf("got %v, want %v", i.ids(), want)
	}
	i = images()
	i.busy = nil
	if left, err := removeImages(t.Context(), &fakeDocker{answer: i.answer}, "shop", built, nil); err != nil || len(left) != 0 {
		t.Errorf("at the end: %v, %v", left, err)
	}
	if !slices.Equal(i.ids(), theirs) || !slices.Equal(i.tags["sha256:named"], []string{"mine:1"}) {
		t.Errorf("at the end there is %v", i.tags)
	}
}

func TestDaemon(t *testing.T) {
	h := home(filepath.Join(t.TempDir(), strings.Repeat("long", 20))) // too long for a socket address
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	none := &fakeDocker{answer: func([]string) (string, error) { return "", errors.New("no docker here") }}
	ended := make(chan error, 1)
	go func() { ended <- daemon(ctx, h, none) }()

	m := &machine{home: h}
	var s status
	for tick := time.NewTicker(10 * time.Millisecond); s.Build == ""; <-tick.C {
		s, _ = m.status(ctx)
		select {
		case err := <-ended:
			t.Fatalf("it ended: %v", err)
		default:
		}
	}
	if s.Build != buildID() {
		t.Errorf("it says %+v", s)
	}
	addr, err := os.ReadFile(h.file(addrFile))
	if err != nil || len(addr) > maxSocket {
		t.Fatalf("the socket is at %s, %v", addr, err)
	}
	for p, want := range map[string]os.FileMode{string(addr): 0o600, filepath.Dir(string(addr)): 0o700, string(h): 0o700} {
		if info, err := os.Stat(p); err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: %v, %v", p, info.Mode(), err)
		}
	}
	if err := daemon(ctx, h, none); err != nil { // a second one gives way
		t.Errorf("a second one: %v", err)
	}

	// A web page in the browser reaches the port. It must not reach the API.
	for _, host := range []string{"localhost", "app-shop.localhost", "127.0.0.1", "bento"} {
		for _, path := range []string{"/api/v1/environments", "/local/status", "/local/stop"} {
			req, err := http.NewRequest(http.MethodPost, "http://"+net.JoinHostPort("127.0.0.1", strconv.Itoa(s.Port))+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Host = host
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusNotFound {
				t.Errorf("%s%s over TCP answers %d", host, path, res.StatusCode)
			}
		}
	}

	for name, want := range map[string]core.Reason{"shop": core.ReasonInvalidRequest, "OTHER": core.ReasonInvalidName} {
		if err := m.ask(ctx, http.MethodPut, "/local/environments/other", Spec{Name: name}, nil); !core.IsReason(err, want) {
			t.Errorf("a description of %s under the name other: %v", name, err)
		}
	}
	if _, err := m.client().Describe(ctx, core.Identity{}, "shop"); !core.IsReason(err, core.ReasonNotFound) || !strings.Contains(fmt.Sprint(err), "bento local ls") {
		t.Errorf("an environment that is not there: %v", err)
	}
	if err := m.ask(ctx, http.MethodPost, "/local/stop", nil, nil); err != nil {
		t.Errorf("stop: %v", err)
	}
	select {
	case err := <-ended:
		if err != nil {
			t.Errorf("it ended with %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("it does not end")
	}
	if _, err := os.Stat(filepath.Dir(string(addr))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the folder of the socket is left: %v", err)
	}
	if port, err := os.ReadFile(h.file(portFile)); err != nil || string(port) != strconv.Itoa(s.Port) {
		t.Errorf("the port is not kept: %q, %v", port, err)
	}
}

func TestSpecSurvivesTheDisk(t *testing.T) {
	h := home(t.TempDir())
	want := Spec{Name: "shop", Host: "shop-1", Built: map[string]Built{"api": {Image: "sha256:abc"}}, Snapshots: []checkout.Snapshot{{Repo: "api", Files: map[string][]byte{"a": {0, 255}}}}}
	if err := h.save(want); err != nil {
		t.Fatal(err)
	}
	specs, damaged, err := h.specs()
	if err != nil || len(specs) != 1 || len(damaged) != 0 {
		t.Fatalf("got %v, %v, %v", specs, damaged, err)
	}
	a, _ := json.Marshal(want)
	if b, _ := json.Marshal(specs[0]); !bytes.Equal(a, b) {
		t.Errorf("got %s\nwant %s", b, a)
	}
	if _, err := h.spec("other"); !core.IsReason(err, core.ReasonNotFound) {
		t.Errorf("another one: %v", err)
	}
}

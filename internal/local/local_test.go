package local

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"bento/internal/core"
	"bento/internal/local/bundle"
	"bento/internal/provider/checkout"
	"bento/internal/runner"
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
		got, err := selection(shop(), c.asked)
		if err != nil || strings.Join(got, " ") != c.want {
			t.Errorf("%v: got %v, %v, want %s", c.asked, got, err, c.want)
		}
	}
	if _, err := selection(shop(), []string{"api", "apj"}); err == nil || !strings.Contains(err.Error(), "apj") || !strings.Contains(err.Error(), "bystander") {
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
	if !core.IsReason(err, core.ReasonSecretMissing) || !strings.Contains(err.Error(), "bento local secret set stripe-key") {
		t.Errorf("a missing value: %v", err)
	}
	if err := own.set(ctx, "stripe-key", "sk_very_private"); err != nil {
		t.Fatal(err)
	}
	if v, err := src.Named(ctx, "stripe-key", "any"); err != nil || v != "sk_very_private" {
		t.Errorf("got %q, %v", v, err)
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
	if err != nil || s.Prefix != defaultPrefix || s.NetworkPool != defaultPool {
		t.Errorf("defaults: %+v, %v", s, err)
	}
	for text, ok := range map[string]bool{
		"prefix: mine\nport: 7800\nnetwork_pool: 10.9.0.0/16\n": true,
		"prefix: Mine": false, "prefix: \"\"": false, "port: 70000": false, "network_pool: 10.9": false, "- no": false,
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
	name, rest := takeName([]string{"api", "--name", "shop", "--tail", "5", "--name=other"})
	if name != "other" || !slices.Equal(rest, []string{"api", "--tail", "5"}) {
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

// ---- without a server -------------------------------------------------------------------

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
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"credsStore":"test","auths":{"reg.example":{"auth":"YWRhOnBhc3M6d29yZA=="},"kept.example":{},"gone.example":{}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]string{"reg.example": "ada pass:word", "kept.example": "eva from-helper", "unknown.example": " "} {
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
}

// ---- docker and the background process ----------------------------------------------------

type fakeDocker struct {
	answer func(args []string) (string, error)
	calls  [][]string
}

func (d *fakeDocker) Run(_ context.Context, c runner.Command) error {
	d.calls = append(d.calls, c.Args)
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

func TestImagesThatAreRemoved(t *testing.T) {
	d := &fakeDocker{answer: func(args []string) (string, error) {
		if args[1] == "ls" {
			return "sha256:new\nsha256:old\nsha256:new\n", nil
		}
		return "", errors.New("in use")
	}}
	if err := removeImages(t.Context(), d, "shop-1", map[core.Digest]bool{"sha256:new": true}); err != nil {
		t.Errorf("an image in use may stay for now: %v", err)
	}
	if len(d.calls) != 2 || !slices.Contains(d.calls[0], "label=bento.local=shop-1") || !slices.Equal(d.calls[1], []string{"image", "rm", "sha256:old"}) {
		t.Errorf("calls: %v", d.calls)
	}
	if err := removeImages(t.Context(), d, "shop-1", nil); err == nil {
		t.Error("nothing says that an image is left at the end")
	}
}

func TestDaemon(t *testing.T) {
	h := home(filepath.Join(t.TempDir(), strings.Repeat("long", 20))) // too long for a socket address
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	none := &fakeDocker{answer: func([]string) (string, error) { return "", errors.New("no docker here") }}
	ended := make(chan error, 1)
	go func() { ended <- daemon(ctx, h, none) }()

	m := &machine{home: h, progress: io.Discard}
	var s status
	for tick := time.NewTicker(10 * time.Millisecond); s.PID == 0; <-tick.C {
		s, _ = m.status(ctx)
		select {
		case err := <-ended:
			t.Fatalf("it ended: %v", err)
		default:
		}
	}
	if s.PID != os.Getpid() || s.Build != buildID() {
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

	for name, want := range map[string]core.Reason{"other": core.ReasonInvalidRequest, "UP": core.ReasonInvalidRequest} {
		if err := m.ask(ctx, http.MethodPut, "/local/environments/"+name, Spec{Name: "shop"}, nil); !core.IsReason(err, want) {
			t.Errorf("a description under the name %s: %v", name, err)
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
	specs, err := h.specs()
	if err != nil || len(specs) != 1 {
		t.Fatalf("got %v, %v", specs, err)
	}
	a, _ := json.Marshal(want)
	if b, _ := json.Marshal(specs[0]); !bytes.Equal(a, b) {
		t.Errorf("got %s\nwant %s", b, a)
	}
	if _, err := h.spec("other"); !core.IsReason(err, core.ReasonNotFound) {
		t.Errorf("another one: %v", err)
	}
}

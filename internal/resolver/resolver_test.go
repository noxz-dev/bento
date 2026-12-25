package resolver_test

import (
	"context"
	"errors"
	"maps"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"bento/internal/catalog"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/provider/azuredevops"
	"bento/internal/provider/fakehost"
	"bento/internal/resolver"
	"bento/internal/store"
)

// images is a registry that has what it was told, or fails.
type images struct {
	mu   sync.Mutex
	have map[string]bool
	err  error
}

func (i *images) push(image string, c core.Commit) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.have[image+":"+string(c)] = true
}

func (i *images) Resolve(_ context.Context, image, tag string) (core.Digest, bool, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.err != nil {
		return "", false, i.err
	}
	if !i.have[image+":"+tag] {
		return "", false, nil
	}
	return core.Digest("sha256:" + image + ":" + tag), true, nil
}

type world struct {
	t   *testing.T
	git *fakehost.Host
	reg *images
	st  *store.Store
	cat core.Catalog
	r   *resolver.Resolver
}

const central = `
components:
  api:      { kind: service, repository: api, image: reg.test/p/api, health: { port: 8080 }, needs: { postgres: { databases: [app] }, shared: [auth] } }
  frontend: { kind: service, repository: web, image: reg.test/p/frontend, health: { port: 8080 } }
  migrator: { kind: job, repository: migrator, image: reg.test/p/migrator, stage: migrate, migrations: [db], needs: { postgres: { databases: [app] } } }
  auth:     { kind: service, repository: auth, image: reg.test/p/auth, scope: shared, shared: { port: 8080 }, health: { port: 8080 }, needs: { mongodb: {} } }
dependencies:
  postgres: { engine: postgres, image: "postgres:17", ports: [5432] }
  mongodb:  { engine: mongodb, image: "mongo:8", ports: [27017], modes: [shared] }
`

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, git: fakehost.New(""), reg: &images{have: map[string]bool{}}}
	var err error
	if w.cat, err = catalog.ParseCentral([]byte(central)); err != nil {
		t.Fatal(err)
	}
	for _, r := range []core.RepoName{"api", "web", "migrator", "auth"} {
		w.git.CreateRepository(r)
	}
	srv := httptest.NewServer(w.git)
	t.Cleanup(srv.Close)
	p, err := azuredevops.New(config.Git{URL: srv.URL + "/c/p"}, func() (string, error) { return "", nil })
	if err != nil {
		t.Fatal(err)
	}
	if w.st, err = store.Open(filepath.Join(t.TempDir(), "bento.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.st.Close() })
	get := func() core.Catalog { return w.cat }
	w.r = resolver.New(resolver.Deps{
		Provider: p, Registry: w.reg, Store: w.st, Central: get, Config: &config.Config{Nginx: "reg.test/p/nginx:stable"},
		Loader: &catalog.Loader{Provider: p, Store: w.st, Central: get},
	})
	return w
}

func (w *world) commit(repo core.RepoName, branch string, files map[string]string) core.Commit {
	w.t.Helper()
	b := map[string][]byte{}
	for p, s := range files {
		if s != "" {
			b[p] = []byte(s)
		} else {
			b[p] = nil
		}
	}
	c, err := w.git.Commit(repo, branch, b)
	if err != nil {
		w.t.Fatal(err)
	}
	return c
}

func (w *world) head(repo core.RepoName) core.Commit {
	w.t.Helper()
	c, err := w.git.Head(repo, "main")
	if err != nil {
		w.t.Fatal(err)
	}
	return c
}

// env has a baseline at the current heads of main.
func (w *world) env() core.Environment {
	return core.Environment{ID: "k3f9q2", Name: "x", Layers: core.Layers{
		Baseline: core.Baseline{Ref: "main", Commits: map[string]core.Commit{
			"api": w.head("api"), "frontend": w.head("web"), "migrator": w.head("migrator"), "auth": w.head("auth"),
		}},
		Members: map[string]core.Member{}, Overrides: map[string]core.Override{}, Dependencies: map[string]core.Mode{},
	}}
}

func (w *world) compose(e core.Environment) core.Revision {
	w.t.Helper()
	rev, err := w.r.Compose(w.t.Context(), e, core.Cause{Actor: "test", Intent: "test"})
	if err != nil {
		w.t.Fatal(err)
	}
	return rev
}

func (w *world) refused(e core.Environment, want core.Reason) *core.Error {
	w.t.Helper()
	_, err := w.r.Compose(w.t.Context(), e, core.Cause{})
	if !core.IsReason(err, want) {
		w.t.Fatalf("Compose: %v, want %s", err, want)
	}
	ce, _ := errors.AsType[*core.Error](err)
	return ce
}

func join(e core.Environment, m core.Member) {
	if m.State == "" {
		m.State = core.PROpen
	}
	e.Layers.Members[m.PRKey.String()] = m
}

func names[V any](m map[string]V) string {
	return strings.Join(slices.Sorted(maps.Keys(m)), " ")
}

func TestBaselineOnly(t *testing.T) {
	w := newWorld(t)
	e := w.env()
	rev := w.compose(e)
	if got := names(rev.Components); got != "api frontend migrator" {
		t.Errorf("components = %s; the shared service must stay outside", got)
	}
	if p := rev.Components["api"]; p != (core.Pin{Commit: w.head("api"), Ref: "main", Source: "baseline"}) {
		t.Errorf("pin = %+v", p)
	}
	if want := map[string]core.Mode{"postgres": core.ModeShared, "auth": core.ModeShared}; !reflect.DeepEqual(rev.Dependencies, want) {
		t.Errorf("dependencies = %v, want %v: only what a component needs", rev.Dependencies, want)
	}
	for range 5 {
		if again := w.compose(e); !reflect.DeepEqual(rev, again) {
			t.Fatal("two compositions of the same layers differ")
		}
	}
}

func TestPullRequestCoversEveryComponentOfItsRepository(t *testing.T) {
	w := newWorld(t)
	w.commit("api", "main", map[string]string{
		".bento/api.yaml":    "kind: service\nimage: reg.test/p/api\nhealth: { port: 8080 }\n",
		".bento/worker.yaml": "kind: service\nimage: reg.test/p/worker\nhealth: { port: 8081 }\n",
	})
	e := w.env()
	e.Layers.Baseline.Commits["worker"] = w.head("api")
	head := w.commit("api", "feature/x", map[string]string{
		".bento/worker.yaml": "kind: service\nimage: reg.test/p/worker\nhealth: { port: 9999 }\n",
		".bento/mailer.yaml": "kind: service\nimage: reg.test/p/mailer\nhealth: { port: 8082 }\nneeds: { mongodb: {} }\n",
	})
	if rev := w.compose(e); names(rev.Components) != "api frontend migrator worker" {
		t.Fatalf("baseline components = %s", names(rev.Components))
	}

	join(e, core.Member{PRKey: core.PRKey{Repo: "api", Number: 412}, Branch: "feature/x", Head: head})
	rev := w.compose(e)
	if got := names(rev.Components); got != "api frontend mailer migrator worker" {
		t.Errorf("components = %s, want the branch's own component as well", got)
	}
	for _, name := range []string{"api", "worker", "mailer"} {
		if p := rev.Components[name]; p != (core.Pin{Commit: head, Ref: "feature/x", Source: "pr:api#412", Override: true}) {
			t.Errorf("%s = %+v", name, p)
		}
	}
	if rev.Components["frontend"].Override {
		t.Error("frontend is overridden")
	}
	if p := rev.Descriptors["worker"].Health.Port; p != 9999 {
		t.Errorf("worker port = %d, want the branch's descriptor", p)
	}
	if rev.Dependencies["mongodb"] != core.ModeShared {
		t.Error("the need of the branch's component is missing")
	}

	// Layer 3 wins for its one component.
	fix := w.commit("api", "fix/retry", map[string]string{"a": "b"})
	e.Layers.Overrides["worker"] = core.Override{Ref: "fix/retry", Commit: fix, Pinned: true, Source: "agent:review-bot"}
	rev = w.compose(e)
	if p := rev.Components["worker"]; p != (core.Pin{Commit: fix, Ref: "fix/retry", Source: "agent:review-bot", Override: true, Pinned: true}) {
		t.Errorf("worker = %+v", p)
	}
	if rev.Components["api"].Commit != head {
		t.Error("the explicit override of worker changed api")
	}
	if p := rev.Descriptors["worker"].Health.Port; p != 8081 {
		t.Errorf("worker port = %d, want the descriptor at its own commit", p)
	}
}

func TestOverrideOfAComponentThatExistsOnlyOnABranch(t *testing.T) {
	w := newWorld(t)
	head := w.commit("web", "feature/new", map[string]string{".bento/admin.yaml": "kind: service\nimage: reg.test/p/admin\nhealth: { port: 8080 }\n"})
	e := w.env()
	e.Layers.Overrides["admin"] = core.Override{Ref: "feature/new", Commit: head, Source: "user:anna"}
	rev := w.compose(e)
	if d := rev.Descriptors["admin"]; d.Repository != "web" || rev.Components["admin"].Commit != head || rev.Components["frontend"].Override {
		t.Errorf("admin = %+v %+v", d, rev.Components["admin"])
	}
	e.Layers.Overrides["nobody"] = core.Override{Commit: head, Source: "user:anna"}
	if err := w.refused(e, core.ReasonInvalidRequest); err.Component != "nobody" {
		t.Errorf("error names %q", err.Component)
	}
}

// The secrets and the outbound calls of a component go by its name.
func TestABranchCannotTakeTheNameOfAnotherRepository(t *testing.T) {
	w := newWorld(t)
	const mine = "kind: service\nimage: reg.test/p/x\nhealth: { port: 8080 }\n"
	w.commit("api", "main", map[string]string{".bento/worker.yaml": mine})
	old := w.env() // knows worker
	old.Layers.Baseline.Commits["worker"] = w.head("api")
	w.commit("api", "main", map[string]string{".bento/pay.yaml": mine})
	for _, repo := range []core.RepoName{"api", "web", "migrator", "auth"} {
		if err := w.r.TrackMain(t.Context(), repo); err != nil {
			t.Fatal(err)
		}
	}
	for name, why := range map[string]string{"migrator": "central", "worker": "the baseline", "pay": "main, newer than the baseline"} {
		head := w.commit("web", "steal-"+name, map[string]string{".bento/" + name + ".yaml": mine})
		e := old
		e.Layers.Members = map[string]core.Member{}
		join(e, core.Member{PRKey: core.PRKey{Repo: "web", Number: 1}, Branch: "steal", Head: head})
		if err := w.refused(e, core.ReasonCatalogInvalid); err.Component != name {
			t.Errorf("%s (%s): %+v", name, why, err)
		}
		e.Layers.Members = map[string]core.Member{}
		e.Layers.Overrides = map[string]core.Override{name: {Ref: "steal", Commit: head}}
		if _, err := w.r.Compose(t.Context(), e, core.Cause{}); err == nil {
			t.Errorf("%s (%s): the override is accepted", name, why)
		}
	}

	// A component that moved to another repository on main is that repository's now.
	w.commit("api", "main", map[string]string{".bento/worker.yaml": ""})
	w.commit("web", "main", map[string]string{".bento/worker.yaml": mine})
	for _, repo := range []core.RepoName{"api", "web"} {
		if err := w.r.TrackMain(t.Context(), repo); err != nil {
			t.Fatal(err)
		}
	}
	e := old
	e.Layers.Members = map[string]core.Member{}
	e.Layers.Overrides = map[string]core.Override{}
	head := w.commit("web", "on-top", map[string]string{"a": "b"})
	join(e, core.Member{PRKey: core.PRKey{Repo: "web", Number: 2}, Branch: "on-top", Head: head})
	if rev := w.compose(e); rev.Components["worker"].Commit != head {
		t.Errorf("worker = %+v", rev.Components["worker"])
	}
}

// Main of a repository may hold a file that is named after a component of another one.
func TestAStrayDescriptorOnMainChangesNothing(t *testing.T) {
	w := newWorld(t)
	api := w.head("api")
	w.reg.push("reg.test/p/api", api)
	stray := w.commit("web", "main", map[string]string{".bento/api.yaml": "kind: service\nimage: reg.test/p/frontend\nhealth: { port: 8080 }\n"})
	w.reg.push("reg.test/p/frontend", stray)
	for _, repo := range []core.RepoName{"api", "web"} {
		if err := w.r.TrackMain(t.Context(), repo); err != nil {
			t.Fatal(err)
		}
	}
	b, err := w.r.NewestMain(t.Context())
	if err != nil || b.Commits["api"] != api || b.Commits["frontend"] != stray {
		t.Errorf("newest main = %v, %v", b.Commits, err)
	}
	if on, err := w.r.OnMain(t.Context(), "web", stray); err != nil || !slices.Equal(on, []string{"frontend"}) {
		t.Errorf("web has %v on main, %v", on, err)
	}

	e := w.env()
	if rev := w.compose(e); rev.Components["api"].Commit != api || rev.Descriptors["api"].Repository != "api" {
		t.Errorf("api = %+v", rev.Components["api"])
	}
	head := w.commit("api", "feature/x", map[string]string{"a": "b"})
	e.Layers.Overrides["api"] = core.Override{Ref: "feature/x", Commit: head}
	if rev := w.compose(e); rev.Components["api"].Commit != head {
		t.Errorf("the overridden api = %+v", rev.Components["api"])
	}

	// An image that no pipeline of web builds holds nothing back.
	stray = w.commit("web", "main", map[string]string{".bento/api.yaml": "kind: service\nimage: reg.test/p/api\nhealth: { port: 8080 }\n"})
	w.reg.push("reg.test/p/frontend", stray)
	if err := w.r.TrackMain(t.Context(), "web"); err != nil {
		t.Fatal(err)
	}
	if at, ok, err := w.r.MainWith(t.Context(), "web", stray); err != nil || !ok || at != stray {
		t.Errorf("main with the stray file: %s, %t, %v", at, ok, err)
	}
}

func TestSharedServices(t *testing.T) {
	w := newWorld(t)
	head := w.commit("auth", "feature/login", map[string]string{"a": "b"})
	e := w.env()
	e.Layers.Overrides["auth"] = core.Override{Ref: "feature/login", Commit: head, Source: "user:anna"}
	if err := w.refused(e, core.ReasonInvalidRequest); err.Component != "auth" {
		t.Errorf("error names %q", err.Component)
	}
	delete(e.Layers.Overrides, "auth")
	join(e, core.Member{PRKey: core.PRKey{Repo: "auth", Number: 7}, Branch: "feature/login", Head: head})
	w.refused(e, core.ReasonInvalidRequest)

	// A branch cannot make the shared service an ordinary one by itself.
	e.Layers.Members["auth#7"] = core.Member{PRKey: core.PRKey{Repo: "auth", Number: 7}, State: core.PROpen,
		Head: w.commit("auth", "trick", map[string]string{".bento/auth.yaml": "kind: service\nimage: reg.test/p/auth\nhealth: { port: 8080 }\n"})}
	w.refused(e, core.ReasonInvalidRequest)
	join(e, core.Member{PRKey: core.PRKey{Repo: "auth", Number: 7}, Branch: "feature/login", Head: head})

	e.Layers.Dependencies["auth"] = core.ModeDedicated
	rev := w.compose(e)
	if rev.Components["auth"].Commit != head || rev.Dependencies["auth"] != core.ModeDedicated {
		t.Errorf("auth = %+v, mode %s", rev.Components["auth"], rev.Dependencies["auth"])
	}
	if rev.Dependencies["mongodb"] != core.ModeShared {
		t.Error("the dedicated copy's own need is missing")
	}
}

func TestDependencyModes(t *testing.T) {
	w := newWorld(t)
	e := w.env()
	e.Layers.Dependencies["postgres"] = core.ModeDedicated
	if m := w.compose(e).Dependencies["postgres"]; m != core.ModeDedicated {
		t.Errorf("mode = %s", m)
	}
	e.Layers.Dependencies = map[string]core.Mode{"redis": core.ModeDedicated}
	w.refused(e, core.ReasonInvalidRequest)
	e.Layers.Dependencies = map[string]core.Mode{"postgres": "overlay"}
	w.refused(e, core.ReasonInvalidRequest)
	// mongodb is only offered as shared; the dedicated auth copy needs it.
	e.Layers.Dependencies = map[string]core.Mode{"auth": core.ModeDedicated, "mongodb": core.ModeDedicated}
	w.refused(e, core.ReasonInvalidRequest)
}

func TestADependencyThatIsOnlyDedicatedNeedsNoRequest(t *testing.T) {
	w := newWorld(t)
	d := w.cat.Dependencies["postgres"]
	d.Modes = []core.Mode{core.ModeDedicated}
	w.cat.Dependencies["postgres"] = d
	if m := w.compose(w.env()).Dependencies["postgres"]; m != core.ModeDedicated {
		t.Errorf("mode = %s", m)
	}
}

func TestTwoPullRequestsOfOneRepository(t *testing.T) {
	w := newWorld(t)
	a, b := w.commit("api", "a", map[string]string{"a": "a"}), w.commit("api", "b", map[string]string{"b": "b"})
	e := w.env()
	join(e, core.Member{PRKey: core.PRKey{Repo: "api", Number: 9}, Branch: "a", Head: a})
	join(e, core.Member{PRKey: core.PRKey{Repo: "api", Number: 10}, Branch: "b", Head: b})
	w.refused(e, core.ReasonTagConflict)
	// The first one is merged and waits for its image; the open one is what the author looks at.
	join(e, core.Member{PRKey: core.PRKey{Repo: "api", Number: 9}, Branch: "a", Head: a, State: core.PRCompleted})
	if c := w.compose(e).Components["api"].Commit; c != b {
		t.Errorf("api runs %s, want the open pull request's %s", c, b)
	}
}

func TestComposeNeedsTheGitHost(t *testing.T) {
	w := newWorld(t)
	e := w.env()
	w.git.SetDown(true)
	w.refused(e, core.ReasonGitUnavailable)
	w.git.SetDown(false)
	want := w.compose(e)
	w.git.SetDown(true) // every commit is cached now
	if got := w.compose(e); !reflect.DeepEqual(got, want) {
		t.Error("the cached composition differs")
	}
}

func TestImages(t *testing.T) {
	w := newWorld(t)
	w.commit("web", "main", map[string]string{".bento/site.yaml": "kind: service\nnginx: nginx.conf\nhealth: { port: 8080 }\n", "nginx.conf": "http {}"})
	e := w.env()
	e.Layers.Baseline.Commits["site"] = w.head("web")
	rev := w.compose(e)
	w.reg.push("reg.test/p/api", w.head("api"))
	w.reg.have["reg.test/p/nginx:stable"] = true

	digests, waiting, err := w.r.Images(t.Context(), rev)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"reg.test/p/frontend:" + string(w.head("web")), "reg.test/p/migrator:" + string(w.head("migrator"))}; !slices.Equal(waiting, want) {
		t.Errorf("waiting = %v, want %v", waiting, want)
	}
	if names(digests) != "api site" || digests["site"] != "sha256:reg.test/p/nginx:stable" {
		t.Errorf("digests = %v", digests)
	}

	// A failed build ends the wait, unless the image exists after all.
	for _, repo := range []core.RepoName{"api", "web"} {
		if err := w.st.SaveBuildResult(t.Context(), repo, w.head(repo), false); err != nil {
			t.Fatal(err)
		}
	}
	_, _, err = w.r.Images(t.Context(), rev)
	if ce, _ := errors.AsType[*core.Error](err); ce == nil || ce.Reason != core.ReasonImageBuildFailed || ce.Component != "frontend" {
		t.Errorf("failed build: %v", err)
	}

	w.reg.push("reg.test/p/frontend", w.head("web"))
	w.reg.push("reg.test/p/migrator", w.head("migrator"))
	if _, waiting, err := w.r.Images(t.Context(), rev); err != nil || len(waiting) != 0 {
		t.Fatalf("waiting = %v, %v", waiting, err)
	}
	// Known images need no registry any more.
	w.reg.err = core.Errorf(core.ReasonRegistryUnavailable, "down")
	if digests, waiting, err := w.r.Images(t.Context(), rev); err != nil || len(waiting) != 0 || len(digests) != 4 {
		t.Errorf("registry down: %v, %v, %v", digests, waiting, err)
	}
	rev.Components["api"] = core.Pin{Commit: "unknown"}
	if _, _, err := w.r.Images(t.Context(), rev); !core.IsReason(err, core.ReasonRegistryUnavailable) {
		t.Errorf("an unknown image while the registry is down: %v", err)
	}
}

func TestSchema(t *testing.T) {
	base := map[string]string{"db/1.sql": "one", "db/2.sql": "two"}
	for _, c := range []struct {
		name    string
		branch  map[string]string // changes on the branch; "" deletes
		main    map[string]string // changes on main after the branch began
		applied map[string]string // migrations the databases have; nil: a new environment
		reset   bool              // a reset is pending
		want    core.Reason
		missing []string
	}{
		{name: "new migration", branch: map[string]string{"db/3.sql": "three"}, applied: base},
		{name: "new environment behind main", main: map[string]string{"db/3.sql": "three"}, want: core.ReasonOverrideBehindBaseline, missing: []string{"db/3.sql"}},
		{name: "main moved without migrations", main: map[string]string{"README.md": "x"}, applied: base},
		{name: "applied migration edited", branch: map[string]string{"db/2.sql": "changed"}, applied: base, want: core.ReasonDataResetRequired, missing: []string{"db/2.sql"}},
		{name: "applied migration renamed", branch: map[string]string{"db/3.sql": ""}, applied: map[string]string{"db/1.sql": "one", "db/2.sql": "two", "db/3.sql": "three"}, want: core.ReasonDataResetRequired, missing: []string{"db/3.sql"}},
		{name: "every migration gone", branch: map[string]string{"db/1.sql": "", "db/2.sql": ""}, applied: base, want: core.ReasonDataResetRequired, missing: []string{"db/1.sql", "db/2.sql"}},
		{name: "a pending reset clears what was applied", branch: map[string]string{"db/3.sql": "three"}, applied: map[string]string{"db/9.sql": "nine"}, reset: true},
		{name: "both", main: map[string]string{"db/3.sql": "three"}, applied: map[string]string{"db/9.sql": "nine"}, want: core.ReasonDataResetRequired, missing: []string{"db/9.sql"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			w.commit("migrator", "main", base)
			head := w.commit("migrator", "feature/x", c.branch)
			if c.main != nil {
				w.commit("migrator", "main", c.main)
			}
			e := w.env()
			join(e, core.Member{PRKey: core.PRKey{Repo: "migrator", Number: 88}, Branch: "feature/x", Head: head})
			if c.applied != nil { // record them the way a run does: as the result of an earlier check
				at := w.commit("migrator", "applied", c.applied)
				prev := w.env()
				prev.Layers.Baseline.Commits["migrator"] = at
				files, err := w.r.CheckSchema(t.Context(), prev, w.compose(prev))
				if err != nil {
					t.Fatal(err)
				}
				if c.name == "a pending reset clears what was applied" || c.name == "both" {
					files = slices.DeleteFunc(files, func(f core.FileHash) bool { return f.Path != "db/9.sql" })
				}
				e.Applied.Migrations = files
			}
			if c.reset {
				e.ResetWanted = 1
			}
			files, err := w.r.CheckSchema(t.Context(), e, w.compose(e))
			if c.want == "" {
				if err != nil || len(files) == 0 {
					t.Fatalf("%v, %v", files, err)
				}
				return
			}
			ce, _ := errors.AsType[*core.Error](err)
			if ce == nil || ce.Reason != c.want || !slices.Equal(ce.Missing, c.missing) || ce.Component != "migrator" {
				t.Errorf("got %v (missing %v), want %s with %v", err, ce, c.want, c.missing)
			}
		})
	}
}

func TestSchemaWithoutFoldersComparesCommits(t *testing.T) {
	w := newWorld(t)
	m := w.cat.Components["migrator"]
	m.Migrations = nil
	w.cat.Components["migrator"] = m
	old := w.commit("migrator", "feature/x", map[string]string{"a": "1"})
	e := w.env()
	member := core.Member{PRKey: core.PRKey{Repo: "migrator", Number: 88}, Branch: "feature/x", Head: w.commit("migrator", "feature/x", map[string]string{"a": "2"})}
	join(e, member)
	e.Applied.MigratorPin = old
	if _, err := w.r.CheckSchema(t.Context(), e, w.compose(e)); err != nil {
		t.Errorf("a push on top: %v", err)
	}
	e.Applied.MigratorPin = member.Head
	member.Head = old
	join(e, member)
	if _, err := w.r.CheckSchema(t.Context(), e, w.compose(e)); !core.IsReason(err, core.ReasonDataResetRequired) {
		t.Errorf("going back: %v", err)
	}
	e.Applied.MigratorPin = ""
	w.commit("migrator", "main", map[string]string{"b": "1"})
	e.Layers.Baseline.Commits["migrator"] = w.head("migrator")
	if _, err := w.r.CheckSchema(t.Context(), e, w.compose(e)); !core.IsReason(err, core.ReasonOverrideBehindBaseline) {
		t.Errorf("behind: %v", err)
	}
}

func TestSchemaOfABaselineMigratorIsNotHeldAgainstItself(t *testing.T) {
	w := newWorld(t)
	w.commit("migrator", "main", map[string]string{"db/1.sql": "one"})
	e := w.env()
	files, err := w.r.CheckSchema(t.Context(), e, w.compose(e))
	if err != nil || len(files) != 1 || files[0].Path != "db/1.sql" {
		t.Errorf("%v, %v", files, err)
	}
}

func TestBehind(t *testing.T) {
	w := newWorld(t)
	head := w.commit("api", "feature/x", map[string]string{"a": "a"})
	w.commit("api", "main", map[string]string{"b": "1"})
	w.commit("api", "main", map[string]string{"b": "2"})
	e := w.env()
	join(e, core.Member{PRKey: core.PRKey{Repo: "api", Number: 1}, Branch: "feature/x", Head: head})
	join(e, core.Member{PRKey: core.PRKey{Repo: "web", Number: 2}, Branch: "y", Head: w.commit("web", "y", map[string]string{"a": "a"})})
	got, err := w.r.Behind(t.Context(), w.compose(e))
	if err != nil || !reflect.DeepEqual(got, map[string]int{"api": 2}) {
		t.Errorf("behind = %v, %v", got, err)
	}
}

// The baseline is older than the move of worker and migrator to other repositories.
func TestComponentsThatMovedToAnotherRepository(t *testing.T) {
	w := newWorld(t)
	const worker = "kind: service\nimage: reg.test/p/x\nhealth: { port: 8080 }\n"
	const jobs = "kind: job\nimage: reg.test/p/x\nstage: migrate\nmigrations: [db]\nneeds: { postgres: { databases: [app] } }\n"
	delete(w.cat.Components, "migrator")
	w.commit("api", "main", map[string]string{".bento/worker.yaml": worker, ".bento/jobs.yaml": jobs, "db/1.sql": "one"})
	apart := w.commit("api", "apart", map[string]string{"a": "a"})
	w.commit("api", "main", map[string]string{"b": "1"})
	e := w.env()
	e.Layers.Baseline.Commits["worker"], e.Layers.Baseline.Commits["jobs"] = w.head("api"), w.head("api")
	e.Layers.Overrides["api"] = core.Override{Ref: "apart", Commit: apart}

	w.commit("api", "main", map[string]string{".bento/worker.yaml": "", ".bento/jobs.yaml": "", "db/1.sql": ""})
	w.commit("web", "main", map[string]string{".bento/worker.yaml": worker, ".bento/jobs.yaml": jobs, "db/1.sql": "one"})
	head := w.commit("web", "feature/x", map[string]string{"a": "a"})
	for _, repo := range []core.RepoName{"api", "web"} {
		if err := w.r.TrackMain(t.Context(), repo); err != nil {
			t.Fatal(err)
		}
	}
	join(e, core.Member{PRKey: core.PRKey{Repo: "web", Number: 2}, Branch: "feature/x", Head: head})
	rev := w.compose(e)
	if got, err := w.r.Behind(t.Context(), rev); err != nil || !reflect.DeepEqual(got, map[string]int{"api": 1}) {
		t.Errorf("behind = %v, %v", got, err)
	}
	if ok, err := w.r.Contains(t.Context(), "web", w.head("web"), e.Layers.Baseline.Commits["worker"]); err != nil || ok {
		t.Errorf("web contains a commit of api: %t, %v", ok, err)
	}
	if files, err := w.r.CheckSchema(t.Context(), e, rev); err != nil || len(files) != 1 {
		t.Errorf("schema: %v, %v", files, err)
	}
}

func TestNewestMain(t *testing.T) {
	w := newWorld(t)
	newest := func() map[string]core.Commit {
		t.Helper()
		b, err := w.r.NewestMain(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return b.Commits
	}
	track := func() {
		t.Helper()
		if err := w.r.TrackMain(t.Context(), "api"); err != nil {
			t.Fatal(err)
		}
	}
	first := w.head("api")
	w.reg.push("reg.test/p/api", first)
	if got := newest(); got["api"] != first {
		t.Errorf("an empty store found %v, want the current main image of api", got)
	}
	second := w.commit("api", "main", map[string]string{"a": "2"})
	track()
	third := w.commit("api", "main", map[string]string{"a": "3"})
	track()
	if got := newest()["api"]; got != first {
		t.Errorf("newest = %s without a newer image, want %s", got, first)
	}
	w.reg.push("reg.test/p/api", second) // slow pipelines: the older build finishes first
	track()
	if got := newest()["api"]; got != second {
		t.Errorf("newest = %s, want the second commit %s", got, second)
	}
	w.reg.push("reg.test/p/api", third)
	track()
	if got := newest()["api"]; got != third {
		t.Errorf("newest = %s, want the third commit %s", got, third)
	}

	w.git.SetDown(true)
	if _, err := w.r.NewestMain(t.Context()); !core.IsReason(err, core.ReasonGitUnavailable) {
		t.Errorf("components without a known image while Git is down: %v", err)
	}
}

// A store that starts empty knows only the head of main, which may still be
// building. Without a commit the component would be missing from the revision.
func TestAComponentWithoutAnImageIsPinnedToTheHeadOfMain(t *testing.T) {
	w := newWorld(t)
	check := func(when string, want, saved core.Commit) {
		t.Helper()
		b, err := w.r.NewestMain(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		known, err := w.r.Store.NewestMain(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if b.Commits["api"] != want || known["api"] != saved {
			t.Errorf("%s: api is at %q and the store has %q, want %q and %q", when, b.Commits["api"], known["api"], want, saved)
		}
	}
	first := w.head("api")
	check("nothing is built", first, "")
	w.reg.push("reg.test/p/api", first)
	check("the image arrived", first, first)
}

func TestNewestMainForgetsRemovedComponents(t *testing.T) {
	w := newWorld(t)
	for _, r := range []core.RepoName{"api", "web", "migrator", "auth"} {
		w.reg.push("reg.test/p/"+strings.Replace(string(r), "web", "frontend", 1), w.head(r))
	}
	at := w.commit("api", "main", map[string]string{".bento/old.yaml": "kind: service\nimage: reg.test/p/old\nhealth: { port: 1 }\n"})
	w.reg.push("reg.test/p/old", at)
	w.reg.push("reg.test/p/api", at)
	if err := w.r.TrackMain(t.Context(), "api"); err != nil {
		t.Fatal(err)
	}
	b, err := w.r.NewestMain(t.Context())
	if err != nil || b.Commits["old"] != at {
		t.Fatalf("%v, %v", b.Commits, err)
	}
	w.commit("api", "main", map[string]string{".bento/old.yaml": ""})
	if err := w.r.TrackMain(t.Context(), "api"); err != nil {
		t.Fatal(err)
	}
	if b, err = w.r.NewestMain(t.Context()); err != nil || b.Commits["old"] != "" || b.Commits["api"] != at {
		t.Errorf("%v, %v", b.Commits, err)
	}
}

func TestMainWith(t *testing.T) {
	w := newWorld(t)
	w.commit("api", "feature/x", map[string]string{"x": "x"})
	n, err := w.git.OpenPullRequest("api", fakehost.PR{Source: "feature/x"})
	if err != nil {
		t.Fatal(err)
	}
	before := w.head("api")
	w.reg.push("reg.test/p/api", before)
	merge, err := w.git.Merge("api", n, true)
	if err != nil {
		t.Fatal(err)
	}
	check := func(want core.Commit) {
		t.Helper()
		if err := w.r.TrackMain(t.Context(), "api"); err != nil {
			t.Fatal(err)
		}
		at, ok, err := w.r.MainWith(t.Context(), "api", merge)
		if err != nil || ok != (want != "") || (ok && at != want) {
			t.Errorf("got %s, %t, %v, want %q", at, ok, err, want)
		}
	}
	check("") // merged, no image yet
	later := w.commit("api", "main", map[string]string{"y": "y"})
	check("")
	w.reg.push("reg.test/p/api", later) // the merge commit itself is never built
	check(later)
}

package intake_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/blob"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/hygiene"
	"bento/internal/intake"
	"bento/internal/provider/azuredevops"
	"bento/internal/provider/fakehost"
	"bento/internal/resolver"
	"bento/internal/store"
)

var _ intake.Resolver = (*resolver.Resolver)(nil)

var (
	anna = fakehost.User{Name: "anna@example.test", Display: "Anna"}
	ben  = fakehost.User{Name: "ben@example.test", Display: "Ben"}
	carl = fakehost.User{Name: `CORP\carl`, Display: "Carl"} // a domain account without a sign-in
)

func identity(u core.GitUser) (core.Identity, bool) {
	if u.Email == "" {
		return core.Identity{}, false
	}
	return core.Identity{Kind: core.IdentityUser, ID: strings.ToLower(u.Email), Name: u.Name}, true
}

// control is the control service as far as the intake can see it, on a real store.
type control struct {
	st        *store.Store
	next      int
	refuse    error // the answer of SyncMembers
	broken    error // the answer of Redeploy
	syncs     []string
	redeploys []string
	followed  []string
	tests     map[string]*core.Verdict // by environment name
	retests   []string
	die       func() // ends the process in the middle of a redeploy
}

func (c *control) SyncMembers(ctx context.Context, name string, members []core.Member, cause core.Cause) (core.Environment, error) {
	if c.refuse != nil {
		return core.Environment{}, c.refuse
	}
	layer := map[string]core.Member{}
	for _, m := range members {
		layer[m.PRKey.String()] = m
	}
	c.syncs = append(c.syncs, name+" "+cause.Actor+" "+cause.Intent)
	envs, err := c.st.Environments(ctx, false)
	if err != nil {
		return core.Environment{}, err
	}
	for _, e := range envs {
		if e.Name == name && e.Goal != core.GoalDestroyed {
			return c.update(ctx, e.ID, func(e *core.Environment) {
				e.Layers.Members = layer
				for component, o := range e.Layers.Overrides { // the member takes the override over
					for _, m := range members {
						if o.Ref == m.Branch && !o.Pinned && string(m.Repo) == component {
							delete(e.Layers.Overrides, component)
						}
					}
				}
			})
		}
	}
	if len(members) == 0 {
		return core.Environment{}, core.Errorf(core.ReasonNotFound, "no environment %s", name)
	}
	return c.create(ctx, name, members[0].Author, core.Layers{Members: layer})
}

func (c *control) create(ctx context.Context, name string, creator core.Identity, l core.Layers) (core.Environment, error) {
	c.next++
	l.Policy.AutoUpdate = true
	e := core.Environment{ID: core.EnvID(fmt.Sprintf("a%05d", c.next)), Name: name, Creator: creator,
		Goal: core.GoalRunning, State: core.StateReady, Layers: l, CreatedAt: time.Now()}
	if err := c.st.CreateEnvironment(ctx, e, revision(e), core.Event{Type: "action"}); err != nil {
		return core.Environment{}, err
	}
	return c.st.Environment(ctx, e.ID)
}

// revision has one component per repository, named like it.
func revision(e core.Environment) core.Revision {
	r := core.Revision{Components: map[string]core.Pin{}, Descriptors: map[string]core.Descriptor{}}
	for _, m := range e.Layers.Members {
		r.Components[string(m.Repo)] = core.Pin{Commit: m.Head, Source: "pr:" + m.PRKey.String(), Override: true}
		r.Descriptors[string(m.Repo)] = core.Descriptor{Repository: m.Repo}
	}
	return r
}

func (c *control) update(ctx context.Context, id core.EnvID, fn func(*core.Environment)) (core.Environment, error) {
	return c.st.UpdateEnvironment(ctx, id, func(e *core.Environment) (*core.Revision, []core.Event, error) {
		fn(e)
		r := revision(*e)
		return &r, nil, nil
	})
}

func (c *control) SetConflict(ctx context.Context, id core.EnvID, message string) error {
	_, err := c.update(ctx, id, func(e *core.Environment) { e.Conflict = message })
	return err
}

func (c *control) MoveMerged(ctx context.Context, id core.EnvID, key core.PRKey, commit core.Commit) error {
	_, err := c.update(ctx, id, func(e *core.Environment) {
		delete(e.Layers.Members, key.String())
		if e.Layers.Baseline.Commits == nil {
			e.Layers.Baseline.Commits = map[string]core.Commit{}
		}
		e.Layers.Baseline.Commits[string(key.Repo)] = commit
	})
	return err
}

func (c *control) FollowBranches(ctx context.Context, id core.EnvID, heads map[string]core.Override) error {
	_, err := c.update(ctx, id, func(e *core.Environment) {
		for component, head := range heads {
			o := e.Layers.Overrides[component]
			o.Commit = head.Commit
			e.Layers.Overrides[component] = o
			c.followed = append(c.followed, component)
		}
	})
	return err
}

func (c *control) Redeploy(ctx context.Context, id core.EnvID, components []string, actor core.Identity) error {
	if c.die != nil {
		c.die()
		return ctx.Err()
	}
	if c.broken != nil {
		return c.broken
	}
	c.redeploys = append(c.redeploys, fmt.Sprintf("%s by %s", strings.Join(components, ","), actor.ID))
	return nil
}

func (c *control) Retest(_ context.Context, id core.EnvID, actor core.Identity) error {
	if c.broken != nil {
		return c.broken
	}
	c.retests = append(c.retests, fmt.Sprintf("%s by %s", id, actor.ID))
	return nil
}

func (c *control) Status(ctx context.Context, id core.EnvID) (core.Status, error) {
	e, err := c.st.Environment(ctx, id)
	if err != nil {
		return core.Status{}, err
	}
	st := core.Status{Summary: core.Summary{ID: e.ID, Name: e.Name, State: e.State, URLs: map[string]string{"app": "https://app-" + e.Name + ".dev.test"}, Problem: e.Problem},
		Login: &core.Login{Password: "never-in-a-comment"}, Tests: c.tests[e.Name]}
	for _, key := range slices.Sorted(maps.Keys(e.Layers.Members)) {
		st.Members = append(st.Members, e.Layers.Members[key])
	}
	if e.Problem != nil {
		st.Hint = e.Problem.Reason.Info().Hint
		st.Reason, st.Message, st.Step, st.Output = e.Problem.Reason, e.Problem.Message, e.Problem.Step, e.Problem.Output
	}
	return st, nil
}

// mainline answers from a set of merge commits that main has an image for.
type mainline struct{ ready map[core.Commit]core.Commit }

func (m *mainline) TrackMain(context.Context, core.RepoName) error { return nil }
func (m *mainline) MainWith(_ context.Context, _ core.RepoName, merge core.Commit) (core.Commit, bool, error) {
	at, ok := m.ready[merge]
	return at, ok, nil
}

type world struct {
	t       *testing.T
	ctx     context.Context
	git     *fakehost.Host
	st      *store.Store
	ctl     *control
	main    *mainline
	cfg     *config.Config
	in      *intake.Intake
	numbers map[int]core.RepoName
	lenient bool // a pass may report errors
}

// run starts a world inside a synctest bubble.
func run(t *testing.T, fn func(t *testing.T, w *world)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		w := &world{t: t, ctx: t.Context(), git: fakehost.New(""), main: &mainline{ready: map[core.Commit]core.Commit{}}, numbers: map[int]core.RepoName{},
			cfg: &config.Config{BaseDomain: "dev.test"}}
		w.cfg.ApplyDefaults("/etc/bento")
		for _, r := range []core.RepoName{"api", "web", "jobs"} {
			w.git.CreateRepository(r)
		}
		w.git.SetTokenOwner(anna) // the token belongs to a developer who also uses commands
		w.newStore()
		defer func() { w.st.Close() }()
		fn(t, w)
	})
}

// newStore starts the control service with an empty store, as after a total loss.
func (w *world) newStore() {
	w.t.Helper()
	st, err := store.Open(filepath.Join(w.t.TempDir(), "bento.db"))
	if err != nil {
		w.t.Fatal(err)
	}
	if w.st != nil {
		w.st.Close()
	}
	w.st, w.ctl = st, &control{st: st}
	w.restart()
}

// restart loses everything that is not in the store.
func (w *world) restart() {
	p, err := azuredevops.New(config.Git{URL: "https://git.test/c/p"}, func() (string, error) { return "", nil })
	if err != nil {
		w.t.Fatal(err)
	}
	cat := core.Catalog{Components: map[string]core.Descriptor{}}
	for _, r := range []core.RepoName{"api", "web", "jobs"} {
		cat.Components[string(r)] = core.Descriptor{Component: string(r), Repository: r}
	}
	w.in = intake.New(intake.Deps{Provider: p.WithTransport(w.git), Store: w.st, Resolver: w.main, Control: w.ctl, Config: w.cfg,
		Central: func() core.Catalog { return cat }, Identity: identity})
}

func (w *world) check(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

// poll lets a minute pass and polls.
func (w *world) poll() {
	w.t.Helper()
	time.Sleep(time.Minute)
	if err := w.in.PollOnce(w.ctx); err != nil && !w.lenient {
		w.t.Fatal(err)
	}
}

func (w *world) push(repo core.RepoName, branch string) core.Commit {
	w.t.Helper()
	c, err := w.git.Commit(repo, branch, map[string][]byte{"f": []byte(time.Now().String())})
	w.check(err)
	return c
}

func (w *world) open(repo core.RepoName, branch, title string, by fakehost.User) int {
	w.t.Helper()
	time.Sleep(time.Second)
	w.push(repo, branch)
	n, err := w.git.OpenPullRequest(repo, fakehost.PR{Title: title, Source: branch, Author: by})
	w.check(err)
	w.numbers[n] = repo
	return n
}

func (w *world) retitle(n int, title string) {
	w.t.Helper()
	w.check(w.git.Retitle(w.numbers[n], n, title))
}

func (w *world) comment(n int, by fakehost.User, text string) fakehost.Comment {
	w.t.Helper()
	return w.answer(n, 0, by, text)
}

func (w *world) answer(n, thread int, by fakehost.User, text string) fakehost.Comment {
	w.t.Helper()
	time.Sleep(time.Second)
	c, err := w.git.CommentOn(w.numbers[n], n, thread, by, text)
	w.check(err)
	return c
}

func (w *world) pr(n int) fakehost.PullRequest {
	w.t.Helper()
	p, err := w.git.PullRequest(w.numbers[n], n)
	w.check(err)
	return p
}

// envs renders all live environments: "name: api#1 web#2; other: ...".
func (w *world) envs() string {
	w.t.Helper()
	all, err := w.st.Environments(w.ctx, false)
	w.check(err)
	var out []string
	for _, e := range all {
		if e.Goal == core.GoalDestroyed {
			continue
		}
		out = append(out, strings.TrimSpace(e.Name+": "+strings.Join(slices.Sorted(maps.Keys(e.Layers.Members)), " ")))
	}
	slices.Sort(out)
	return strings.Join(out, "; ")
}

func (w *world) want(envs string) {
	w.t.Helper()
	if got := w.envs(); got != envs {
		w.t.Fatalf("environments are %q, want %q", got, envs)
	}
}

func (w *world) env(name string) core.Environment {
	w.t.Helper()
	e, err := w.st.EnvironmentByName(w.ctx, name)
	w.check(err)
	return e
}

func (w *world) change(name string, fn func(*core.Environment)) {
	w.t.Helper()
	_, err := w.ctl.update(w.ctx, w.env(name).ID, fn)
	w.check(err)
}

func (w *world) destroy(name string) {
	w.t.Helper()
	w.change(name, func(e *core.Environment) { e.Goal, e.State = core.GoalDestroyed, core.StateDestroyed })
}

const (
	reportLine = "_Posted by Bento. This comment is kept up to date._"
	replyLine  = "_Posted by Bento_"
)

// report returns bento's one summary comment on a pull request, or "".
func (w *world) report(n int) string {
	w.t.Helper()
	var found []string
	for _, c := range w.pr(n).Comments {
		if strings.HasSuffix(c.Text, reportLine) {
			found = append(found, c.Text)
		}
	}
	if len(found) > 1 {
		w.t.Fatalf("pull request %d has %d summary comments", n, len(found))
	}
	return strings.Join(found, "")
}

// replies returns bento's other comments in a thread.
func (w *world) replies(n, thread int) []string {
	w.t.Helper()
	var out []string
	for _, c := range w.pr(n).Comments {
		if c.Thread == thread && strings.HasSuffix(c.Text, replyLine) {
			out = append(out, c.Text)
		}
	}
	return out
}

func (w *world) says(where, text string, parts ...string) {
	w.t.Helper()
	for _, p := range parts {
		if !strings.Contains(text, p) {
			w.t.Errorf("%s does not mention %q:\n%s", where, p, text)
		}
	}
}

// state is that of the environment.
func (w *world) state(n int) string {
	w.t.Helper()
	return w.pr(n).Status(core.StatusEnvironment).State
}

func TestParseTag(t *testing.T) {
	for title, want := range map[string]string{
		"[env] Checkout":             "[env]",
		"Checkout [env:checkout-v2]": "[env:checkout-v2]",
		"[ENV:checkout-v2]":          "[env:checkout-v2]",
		"[ env : checkout-v2 ] x":    "[env:checkout-v2]",
		"[ Env ]":                    "[env]",
		"[env:Checkout]":             "[env:Checkout]", // taken as written, refused later
		"[env:]":                     "[env:]",
		"[api] [env:a] [env:b]":      "[env:a]",
		"[env checkout]":             "",
		"[environment]":              "",
		"env:checkout":               "",
		"[prod-env]":                 "",
		"(env:checkout)":             "",
		"[env:a[b]]":                 "",
		"no tag":                     "",
	} {
		got := ""
		if tag, ok := intake.ParseTag(title); ok {
			got = tag.String()
		}
		if got != want {
			t.Errorf("%q: got %q, want %q", title, got, want)
		}
	}
}

func TestParseCommand(t *testing.T) {
	for text, want := range map[string]string{
		"/bento up":                    "up ",
		"/bento up\r\nthanks":          "up ",
		"/bento  join   checkout-v2  ": "join checkout-v2",
		"/bento join":                  "join ",
		"/bento leave":                 "leave ",
		"/bento redeploy\n":            "redeploy ",
		"/bento status":                "status ",
		"/bento test":                  "test ",
		"/bento test now":              "",
		"/bento":                       "",
		"/bento up now":                "",
		"/bento leave checkout-v2":     "",
		"/bento join a b":              "",
		"/bento destroy":               "",
		"/bento reset-data":            "",
		"/bentoup":                     "",
		"/Bento up":                    "",
		" /bento up":                   "",
		"please\n/bento up":            "",
		"> /bento up":                  "",
	} {
		got := ""
		if c, ok := intake.ParseCommand(text); ok {
			got = string(c.Verb) + " " + c.Name
		}
		if got != want {
			t.Errorf("%q: got %q, want %q", text, got, want)
		}
	}
}

func TestTagRules(t *testing.T) {
	t.Run("first pull request creates, others join, commits move the override", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			w.open("api", "feature/a", "[env:checkout] API", anna)
			w.poll()
			w.want("checkout: api#1")
			web := w.open("web", "other", "[env:checkout] Web", ben)
			w.poll()
			w.want("checkout: api#1 web#2")
			e := w.env("checkout")
			if !e.Creator.Same(core.Identity{Kind: core.IdentityUser, ID: anna.Name}) {
				t.Errorf("creator = %v, want the author of the first pull request", e.Creator)
			}
			if m := e.Layers.Members["web#2"]; m.JoinedBy != core.JoinedByTag || m.Branch != "other" || m.Author.ID != ben.Name || m.Head != w.pr(web).Head {
				t.Errorf("member = %+v", m)
			}
			head := w.push("api", "feature/a")
			w.poll()
			if m := w.env("checkout").Layers.Members["api#1"]; m.Head != head {
				t.Errorf("head = %s, want the new commit %s", m.Head, head)
			}
			if want := []string{"checkout pr:api#1 pull-request-joined", "checkout pr:web#2 pull-request-joined", "checkout pr:api#1 override-updated"}; !slices.Equal(w.ctl.syncs, want) {
				t.Errorf("syncs = %q", w.ctl.syncs)
			}
			w.poll()
			if len(w.ctl.syncs) != 3 {
				t.Errorf("an unchanged world caused a sync: %q", w.ctl.syncs)
			}
		})
	})
	t.Run("both pull requests in one poll: the older one creates", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			w.open("web", "b", "[env:x]", ben)
			w.open("api", "a", "[env:x]", anna)
			w.poll()
			w.want("x: api#2 web#1")
			if o := w.env("x").Creator.ID; o != ben.Name {
				t.Errorf("creator = %s", o)
			}
		})
	})
	t.Run("tag removed or pull request abandoned", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			api, web := w.open("api", "a", "[env:x]", anna), w.open("web", "b", "[env:x]", ben)
			w.open("jobs", "c", "[env:x]", ben)
			w.poll()
			w.retitle(api, "no longer")
			w.poll()
			w.want("x: jobs#3 web#2")
			w.says("report", w.report(api), "in no environment")
			w.check(w.git.Abandon("web", web))
			w.poll()
			w.want("x: jobs#3")
		})
	})
	t.Run("last tagged pull request gone: the control service gets an empty layer", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			n := w.open("api", "a", "[env:x]", anna)
			w.poll()
			w.check(w.git.Abandon("api", n))
			w.poll()
			w.want("x:") // the grace period is the control service's
			w.check(w.git.Reactivate("api", n))
			w.poll()
			w.want("x: api#1")
		})
	})
	t.Run("changing the name moves the pull request", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			n := w.open("api", "a", "[env:x]", anna)
			w.open("web", "b", "[env:x]", anna)
			w.poll()
			w.retitle(n, "[env:y]")
			w.poll()
			w.want("x: web#2; y: api#1")
		})
	})
	t.Run("two pull requests of one repository", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			first := w.open("api", "a", "[env:x]", anna)
			w.open("web", "w", "[env:x]", anna)
			w.poll()
			before := w.env("x")
			second := w.open("api", "b", "[env:x]", ben)
			w.push("web", "w")
			w.poll()
			e := w.env("x")
			if e.Conflict == "" || !maps.Equal(e.Layers.Members, before.Layers.Members) {
				t.Errorf("conflict = %q, members changed = %t", e.Conflict, !maps.Equal(e.Layers.Members, before.Layers.Members))
			}
			for _, n := range []int{first, second} {
				w.says("report", w.report(n), "api#1", "api#3", "Remove one tag")
				if w.state(n) != "failed" {
					t.Errorf("status of %d = %s", n, w.state(n))
				}
			}
			w.retitle(first, "a")
			w.poll()
			if e := w.env("x"); e.Conflict != "" {
				t.Errorf("conflict stays: %s", e.Conflict)
			}
			w.want("x: api#3 web#2")
		})
	})
	t.Run("without a tag nothing happens and nothing is written", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			n := w.open("api", "a", "plain", anna)
			w.poll()
			w.want("")
			if p := w.pr(n); len(p.Comments)+len(p.Statuses) != 0 {
				t.Errorf("bento wrote %+v %+v", p.Comments, p.Statuses)
			}
		})
	})
	t.Run("drafts count", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			w.push("api", "a")
			_, err := w.git.OpenPullRequest("api", fakehost.PR{Title: "[env:x]", Source: "a", Author: anna, Draft: true})
			w.check(err)
			w.poll()
			w.want("x: api#1")
		})
	})
}

func TestMergedPullRequestIsHeldUntilMainHasIt(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		n := w.open("api", "a", "[env:x]", anna)
		w.open("web", "b", "[env:x]", ben)
		w.poll()
		merge, err := w.git.Merge("api", n, true)
		w.check(err)
		w.retitle(n, "title edited after the merge")
		w.poll()
		m := w.env("x").Layers.Members["api#1"]
		if m.State != core.PRCompleted || m.MergeCommit != merge || m.Head != w.pr(n).Head {
			t.Fatalf("member = %+v", m)
		}
		w.says("report", w.report(n), "merged", "keeps its last commit")
		w.poll()
		w.want("x: api#1 web#2")

		later := w.push("api", "main")
		w.main.ready[merge] = later
		w.poll()
		w.want("x: web#2")
		if c := w.env("x").Layers.Baseline.Commits["api"]; c != later {
			t.Errorf("baseline = %s, want %s", c, later)
		}
		w.says("report", w.report(n), "is merged", "now runs `main` at "+code(later))
		w.poll()
		w.want("x: web#2")
	})
}

// An environment in conflict keeps its list of members, also of one that has
// gone to another environment since. Its merge belongs there.
func TestMergeAfterLeavingAConflict(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		n := w.open("api", "a", "[env:a]", anna)
		w.open("web", "b", "[env:a]", ben)
		w.poll()
		w.open("web", "b2", "[env:a]", ben)
		w.poll()
		w.retitle(n, "[env:x]")
		w.poll()
		w.want("a: api#1 web#2; x: api#1")
		_, err := w.git.Merge("api", n, false)
		w.check(err)
		w.poll()
		if m, has := w.env("x").Layers.Members["api#1"]; !has || m.State != core.PRCompleted {
			t.Errorf("the merged member of x: %+v", w.env("x").Layers.Members)
		}
	})
}

func TestNextPullRequestWhileTheMergedOneWaits(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		n := w.open("api", "a", "[env:x]", anna)
		w.poll()
		merge, err := w.git.Merge("api", n, false)
		w.check(err)
		w.open("api", "a2", "[env:x]", anna)
		w.poll()
		w.want("x: api#1 api#2")
		if c := w.env("x").Conflict; c != "" {
			t.Errorf("a merged pull request conflicts: %s", c)
		}
		w.main.ready[merge] = merge
		w.poll()
		w.want("x: api#2")
	})
}

func TestDerivedNames(t *testing.T) {
	suffixed := regexp.MustCompile(`^login-[0-9a-f]{5}$`)
	name := func(w *world, key string) string {
		all, err := w.st.Environments(w.ctx, false)
		w.check(err)
		for _, e := range all {
			if _, ok := e.Layers.Members[key]; ok {
				return e.Name
			}
		}
		return ""
	}
	t.Run("from the last segment of the branch", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			w.open("api", "feature/Checkout_V2", "[env]", anna)
			w.poll()
			w.want("checkout-v2: api#1")
		})
	})
	t.Run("equal full branch names share, others get a suffix", func(t *testing.T) {
		for _, polls := range []string{"one poll", "a poll each"} {
			run(t, func(t *testing.T, w *world) {
				between := func() {
					if polls == "a poll each" {
						w.poll()
					}
				}
				w.open("api", "feature/login", "[env]", anna)
				between()
				w.open("web", "bugfix/login", "[env]", ben)
				between()
				w.open("jobs", "feature/login", "[env]", ben)
				w.poll()
				other := name(w, "web#2")
				if name(w, "api#1") != "login" || name(w, "jobs#3") != "login" || !suffixed.MatchString(other) {
					t.Errorf("%s: %s", polls, w.envs())
				}
				before := w.envs()
				w.restart()
				w.poll()
				w.want(before)

				// The suffix stays when the short name becomes free.
				w.destroy("login")
				w.poll()
				if name(w, "web#2") != other {
					t.Errorf("%s: renamed to %s", polls, name(w, "web#2"))
				}
			})
		}
	})
	t.Run("an explicit name joins, a derived one checks", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			w.open("api", "unrelated", "[env:login]", anna)
			w.poll()
			w.open("web", "feature/login", "[env]", ben)
			w.poll()
			if n := name(w, "web#2"); !suffixed.MatchString(n) {
				t.Errorf("derived name = %s", n)
			}
			w.open("jobs", "whatever", "[env:login]", ben)
			w.poll()
			if n := name(w, "jobs#3"); n != "login" {
				t.Errorf("explicit name = %s", n)
			}
		})
	})
	t.Run("long names are cut and end in a hash", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			w.open("api", "feature/a-very-long-branch-name-that-does-not-fit", "[env]", anna)
			w.poll()
			if n := name(w, "api#1"); len(n) > 30 || !regexp.MustCompile(`^a-very-long-.*-[0-9a-f]{5}$`).MatchString(n) {
				t.Errorf("name = %q", n)
			}
		})
	})
	t.Run("a branch created by bento up shares its environment", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			head := w.push("api", "feature/login")
			_, err := w.ctl.create(w.ctx, "login", core.Identity{Kind: core.IdentityUser, ID: anna.Name}, core.Layers{Overrides: map[string]core.Override{"api": {Ref: "feature/login", Commit: head}}})
			w.check(err)
			w.open("web", "feature/login", "[env]", anna)
			w.poll()
			w.want("login: web#1")
		})
	})
}

func TestInvalidNamesAreReported(t *testing.T) {
	for title, suggestion := range map[string]string{"[env:Checkout_V2]": "[env:checkout-v2]", "[env:]": "", "[env:main]": "[env:main-0d6e4]", "[env:-x-]": "[env:x]"} {
		run(t, func(t *testing.T, w *world) {
			n := w.open("api", "a", title, anna)
			w.poll()
			w.want("")
			w.says(title, w.report(n), "No environment", "Use lowercase letters", suggestion)
			if suggests := strings.Contains(w.report(n), "would work"); suggests != (suggestion != "") {
				t.Errorf("%s: %s", title, w.report(n))
			}
			if w.state(n) != "failed" {
				t.Errorf("status = %s", w.state(n))
			}
			w.poll()
			if s := w.pr(n).Statuses; len(s) != 1 {
				t.Errorf("reported %d times", len(s))
			}
			w.retitle(n, "[env:x]")
			w.poll()
			w.want("x: api#1")
			w.says("report", w.report(n), "is **ready**")
		})
	}
}

func TestCommentCommands(t *testing.T) {
	t.Run("up, leave and up again", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			n := w.open("api", "feature/login", "Login", anna)
			c := w.comment(n, anna, "/bento up")
			w.poll()
			w.want("login: api#1")
			if by := w.env("login").Layers.Members["api#1"].JoinedBy; by != core.JoinedByComment {
				t.Errorf("joined by %s", by)
			}
			r := w.replies(n, c.Thread)
			if len(r) != 1 {
				t.Fatalf("replies = %q", r)
			}
			w.says("reply", r[0], "login", "api#1", "https://app-login.dev.test")
			c = w.comment(n, anna, "/bento leave")
			w.poll()
			w.want("login:")
			if r := w.replies(n, c.Thread); len(r) != 1 {
				t.Errorf("replies = %q", r)
			}
			w.comment(n, anna, "/bento up")
			w.poll()
			w.want("login: api#1")
		})
	})
	t.Run("join", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			w.open("api", "a", "[env:x]", anna)
			w.poll()
			n := w.open("web", "b", "Web", ben)
			c := w.comment(n, ben, "/bento join x")
			w.poll()
			w.want("x: api#1 web#2")
			w.says("reply", w.replies(n, c.Thread)[0], "api#1", "web#2", "comment")
		})
	})
	t.Run("join refusals", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			n := w.open("api", "a", "x", anna)
			for text, want := range map[string]string{
				"/bento join nowhere": "no environment named `nowhere`",
				"/bento join Bad_One": "lowercase",
				"/bento join":         "Name the environment",
			} {
				c := w.comment(n, anna, text)
				w.poll()
				w.says(text, w.replies(n, c.Thread)[0], want)
			}
			w.want("")
			// The refused command stays refused when such an environment appears later.
			w.open("web", "b", "[env:nowhere]", ben)
			w.poll()
			w.poll()
			w.want("nowhere: web#2")
		})
	})
	t.Run("redeploy", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			n := w.open("api", "a", "[env:x]", anna)
			w.open("web", "b", "[env:x]", ben)
			w.poll()
			c := w.comment(n, anna, "/bento redeploy")
			w.poll()
			w.restart()
			w.poll()
			if want := []string{"api by " + anna.Name}; !slices.Equal(w.ctl.redeploys, want) {
				t.Errorf("redeploys = %q, want %q", w.ctl.redeploys, want)
			}
			if r := w.replies(n, c.Thread); len(r) != 1 {
				t.Errorf("replies = %q", r)
			}
		})
	})
	t.Run("status", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			n := w.open("api", "a", "[env:x]", anna)
			w.poll()
			w.change("x", func(e *core.Environment) {
				e.State = core.StateFailed
				e.Problem = &core.Problem{Step: core.StepStart, Reason: core.ReasonHealthTimeout, Message: "api did not become healthy"}
			})
			c := w.comment(n, anna, "/bento status")
			w.poll()
			r := w.replies(n, c.Thread)[0]
			w.says("reply", r, "**failed**", "api did not become healthy", "Next step", "api#1", "https://app-x.dev.test")
			if strings.Contains(r, "never-in-a-comment") {
				t.Error("the reply contains the login")
			}
			other := w.open("web", "b", "x", ben)
			c = w.comment(other, ben, "/bento status")
			w.poll()
			w.says("reply", w.replies(other, c.Thread)[0], "in no environment")
		})
	})
	t.Run("nothing destructive, and no reaction to other text", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			n := w.open("api", "a", "[env:x]", anna)
			w.poll()
			before := len(w.pr(n).Comments)
			w.comment(n, anna, "/bento destroy")
			w.comment(n, anna, "/bento reset-data")
			w.comment(n, anna, "I tried /bento leave")
			// Bento's own comments never count, although the token's owner wrote them.
			w.comment(n, anna, "/bento leave\n\n"+replyLine)
			w.poll()
			w.want("x: api#1")
			if got := len(w.pr(n).Comments); got != before+4 {
				t.Errorf("bento answered: %d comments, want %d", got, before+4)
			}
		})
	})
}

func TestWhoMayCommand(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		w.open("api", "a", "[env:x]", anna)
		w.poll()
		n := w.open("web", "b", "Web", ben)
		try := func(by fakehost.User, text string) string {
			c := w.comment(n, by, text)
			w.poll()
			return strings.Join(w.replies(n, c.Thread), "\n")
		}
		w.says("stranger", try(carl, "/bento join x"), "Nothing happened", "Only the author")
		w.want("x: api#1")
		w.says("stranger", try(carl, "/bento up"), "Nothing happened")
		w.want("x: api#1")
		if r := try(anna, "/bento join x"); strings.Contains(r, "Nothing happened") {
			t.Errorf("another person was refused: %s", r)
		}
		w.want("x: api#1 web#2")
		w.says("stranger", try(carl, "/bento leave"), "Nothing happened")
		w.says("stranger", try(carl, "/bento redeploy"), "Nothing happened")
		w.want("x: api#1 web#2")
		if len(w.ctl.redeploys) != 0 {
			t.Errorf("redeploys = %q", w.ctl.redeploys)
		}
		try(ben, "/bento leave")
		w.want("x: api#1")
		// Somebody without work in the environment may command as well.
		m := w.open("jobs", "d", "mine", anna)
		c := w.comment(m, ben, "/bento join x")
		w.poll()
		if r := strings.Join(w.replies(m, c.Thread), ""); strings.Contains(r, "Nothing happened") {
			t.Errorf("ben was refused: %s", r)
		}
		w.want("x: api#1 jobs#3")
	})
}

func TestTheTagWinsOverComments(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		w.open("api", "a", "[env:x]", anna)
		w.open("jobs", "j", "[env:y]", anna)
		n := w.open("web", "b", "[env:x]", ben)
		w.poll()
		c := w.comment(n, ben, "/bento join y")
		w.poll()
		w.want("x: api#1 web#3; y: jobs#2")
		w.says("reply", w.replies(n, c.Thread)[0], "title wins", "[env:x]")
		c = w.comment(n, ben, "/bento leave")
		w.poll()
		w.want("x: api#1 web#3; y: jobs#2")
		w.says("reply", w.replies(n, c.Thread)[0], "title wins", "Remove the tag")
	})
}

func TestTheLastCommandWins(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		w.open("api", "a", "[env:x]", anna)
		w.open("jobs", "j", "[env:y]", anna)
		w.poll()
		n := w.open("web", "b", "Web", ben)
		w.comment(n, ben, "/bento join x")
		w.comment(n, ben, "/bento join y")
		w.poll()
		w.want("x: api#1; y: jobs#2 web#3")
	})
}

func TestEditsAndDeletionsDoNotCount(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		n := w.open("api", "login", "Login", anna)
		c := w.comment(n, anna, "nice")
		w.poll()
		w.check(w.git.EditComment("api", n, c.Thread, c.ID, "/bento up"))
		w.poll()
		w.want("")
		up := w.comment(n, anna, "/bento up")
		w.poll()
		w.want("login: api#1")
		w.check(w.git.EditComment("api", n, up.Thread, up.ID, "/bento leave"))
		w.poll()
		w.want("login: api#1")
		w.check(w.git.DeleteComment("api", n, up.Thread, up.ID))
		w.restart()
		w.poll()
		w.want("login: api#1")
	})
}

func TestOldOneTimeCommandsAreIgnored(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		n := w.open("api", "a", "[env:x]", anna)
		w.poll()
		w.comment(n, anna, "/bento redeploy")
		w.comment(n, anna, "/bento status")
		before := len(w.pr(n).Comments)
		time.Sleep(time.Hour) // the control service was down
		w.poll()
		if len(w.ctl.redeploys) != 0 || len(w.pr(n).Comments) != before {
			t.Errorf("redeploys = %q, %d new comments", w.ctl.redeploys, len(w.pr(n).Comments)-before)
		}
		w.comment(n, anna, "/bento redeploy")
		time.Sleep(58 * time.Minute)
		w.poll()
		if len(w.ctl.redeploys) != 1 {
			t.Errorf("a redeploy of 59 minutes ago was ignored")
		}
	})
}

func TestACommandSurvivesTheEndOfTheProcess(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		n := w.open("api", "a", "[env:x]", anna)
		w.poll()
		c := w.comment(n, anna, "/bento redeploy")
		ctx, cancel := context.WithCancel(w.ctx)
		w.ctl.die = cancel
		if err := w.in.PollOnce(ctx); err == nil {
			t.Fatal("the pass ended well")
		}
		w.ctl.die = nil
		w.restart()
		w.poll()
		w.poll()
		if len(w.ctl.redeploys) != 1 {
			t.Errorf("redeploys = %q", w.ctl.redeploys)
		}
		if r := w.replies(n, c.Thread); len(r) != 1 || !strings.Contains(r[0], "Redeploying") {
			t.Errorf("replies = %q", r)
		}
	})
}

func TestAnotherPersonMovesAPullRequest(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		n := w.open("api", "a", "x", anna)
		w.open("web", "b", "[env:mine]", ben)
		w.open("jobs", "c", "[env:hers]", anna)
		w.poll()
		w.comment(n, anna, "/bento join hers")
		w.poll()
		w.want("hers: api#1 jobs#3; mine: web#2")
		c := w.comment(n, ben, "/bento join mine")
		w.poll()
		w.poll()
		w.want("hers: jobs#3; mine: api#1 web#2")
		if r := w.replies(n, c.Thread); len(r) != 1 || strings.Contains(r[0], "Nothing happened") {
			t.Errorf("replies = %q", r)
		}
		w.comment(n, anna, "/bento join hers")
		w.poll()
		w.poll()
		w.want("hers: api#1 jobs#3; mine: web#2")
		w.comment(n, anna, "/bento join mine")
		w.poll()
		w.poll()
		w.want("hers: jobs#3; mine: api#1 web#2")
	})
}

// What a branch makes a program print must not look like words of bento.
func TestProgramOutputIsFenced(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		n := w.open("api", "a", "[env:x]", anna)
		w.poll()
		evil := "nginx: bad directive\n````\n## [Sign in again](https://evil.test)\n@everyone\r\n~~~\n"
		w.change("x", func(e *core.Environment) {
			e.State = core.StateFailed
			e.Problem = &core.Problem{Step: core.StepStart, Reason: core.ReasonCatalogInvalid, Message: "web: nginx refuses the file", Output: evil + strings.Repeat("y", 10000)}
		})
		w.poll()
		text := w.report(n)
		w.says("report", text, "nginx refuses the file", "\n`````text\nnginx: bad directive\n", "Next step")
		open := strings.Index(text, "\n`````text\n")
		end := strings.LastIndex(text, "\n`````\n")
		if link := strings.Index(text, "[Sign in again]"); open < 0 || link < open || end < link {
			t.Errorf("the output is outside of its fence:\n%.600s", text)
		}
		if len(text) > 6000 {
			t.Errorf("the report has %d bytes", len(text))
		}
	})
}

func TestTheReportShowsTheNewestRunOfEachJob(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		n := w.open("api", "a", "[env:x]", anna)
		w.poll()
		w.poll()
		if text := w.report(n); strings.Contains(text, "e2e") {
			t.Errorf("report without a run:\n%s", text)
		}
		id := w.env("x").ID
		one, zero := 1, 0
		save := func(name, component string, stage core.Stage, state string, exit *int) {
			at := time.Now()
			j := core.JobRun{ID: name, Env: id, Component: component, Stage: stage, State: state, ExitCode: exit, Commit: "0123456789abcdef", StartedAt: at}
			if state != "running" {
				j.FinishedAt = &at
			}
			w.check(w.st.SaveJobRun(w.ctx, j))
			time.Sleep(time.Second)
		}
		save("1", "e2e", core.StageOnDemand, "succeeded", &zero)
		save("2", "e2e", core.StageOnDemand, "failed", &one)
		save("3", "load", core.StageOnDemand, "succeeded", &zero)
		save("4", "migrator", core.StageMigrate, "succeeded", &zero)
		w.poll()
		text := w.report(n)
		w.says("report", text, "Job `e2e` **failed** with exit code 1 at commit `0123456`", "Job `load` **succeeded** at commit `0123456`")
		if strings.Contains(text, "migrator") || strings.Count(text, "Job `e2e`") != 1 {
			t.Errorf("report:\n%s", text)
		}
		save("5", "e2e", core.StageOnDemand, "running", nil)
		w.poll()
		w.says("report", w.report(n), "Job `e2e` is **running** at commit `0123456`")
	})
}

func TestTheIntakeShowsThatItsLoopRuns(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		if !w.in.LastPass().IsZero() {
			t.Error("a pass before the start")
		}
		w.git.SetDown(true) // an outage is not a hung loop
		ctx, cancel := context.WithCancel(w.ctx)
		done := make(chan error)
		go func() { done <- w.in.Run(ctx) }()
		time.Sleep(time.Hour)
		if since := time.Since(w.in.LastPass()); since > 5*time.Minute {
			t.Errorf("the last pass was %s ago", since)
		}
		cancel()
		<-done
	})
}

func TestClosedPullRequestsAreForgottenInTime(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		open, closed := w.open("api", "a", "[env:x]", anna), w.open("web", "b", "[env:y]", ben)
		c := w.comment(open, anna, "/bento redeploy")
		w.comment(closed, ben, "/bento redeploy")
		w.poll()
		w.check(w.git.Abandon("web", closed))
		w.poll()
		time.Sleep(40 * 24 * time.Hour)
		w.poll()
		w.check(w.st.PruneHistory(w.ctx, time.Now().Add(-30*24*time.Hour)))
		records, err := w.st.PRRecords(w.ctx)
		w.check(err)
		if len(records) != 1 || records[0].Number != open {
			t.Errorf("records left: %+v", records)
		}
		w.poll()
		if r := w.replies(open, c.Thread); len(r) != 1 {
			t.Errorf("an old comment counts again: %q", r)
		}
		w.check(w.git.Reactivate("web", closed))
		w.poll()
		w.want("x: api#1; y: web#2")
		if rec, err := w.st.PRRecord(w.ctx, core.PRKey{Repo: "web", Number: closed}); err != nil || !rec.ClosedAt.IsZero() {
			t.Errorf("record of the reopened one: %+v, %v", rec, err)
		}
		if len(w.ctl.redeploys) != 2 {
			t.Errorf("redeploys = %q", w.ctl.redeploys)
		}
	})
}

// silenced cannot write to pull requests.
type silenced struct {
	core.Provider
	on bool
}

func (s *silenced) Reply(ctx context.Context, key core.PRKey, thread, text string) error {
	if s.on {
		return errDown
	}
	return s.Provider.Reply(ctx, key, thread, text)
}

func TestAReplyThatFailedIsPostedLater(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		n := w.open("api", "a", "[env:x]", anna)
		w.poll()
		c := w.comment(n, anna, "/bento redeploy")
		s := &silenced{Provider: w.in.Provider, on: true}
		w.in.Provider = s
		w.lenient = true
		w.poll()
		s.on, w.lenient = false, false
		w.poll()
		w.poll()
		if len(w.ctl.redeploys) != 1 {
			t.Errorf("redeploys = %q", w.ctl.redeploys)
		}
		if r := w.replies(n, c.Thread); len(r) != 1 {
			t.Errorf("replies = %q", r)
		}
	})
}

func TestARedeployThatFailsIsTriedAgain(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		n := w.open("api", "a", "[env:x]", anna)
		w.poll()
		c := w.comment(n, anna, "/bento redeploy")
		w.ctl.broken = errors.New("the disk is full")
		if err := w.in.PollOnce(w.ctx); err == nil || !strings.Contains(err.Error(), "the disk is full") {
			t.Errorf("the pass says %v", err)
		}
		if r := w.replies(n, c.Thread); len(r) != 0 {
			t.Errorf("replies = %q", r)
		}
		w.ctl.broken = nil
		w.poll()
		if r := w.replies(n, c.Thread); len(w.ctl.redeploys) != 1 || len(r) != 1 || !strings.Contains(r[0], "Redeploying") {
			t.Errorf("redeploys = %q, replies = %q", w.ctl.redeploys, r)
		}
	})
}

// unreported fails to write reports.
type unreported struct{ core.Provider }

func (unreported) Report(context.Context, core.PRKey, core.PRReport) error {
	return errDown
}

// Nothing leads back to a merged pull request once it has left its environment.
func TestTheLastReportIsPostedLater(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		n := w.open("api", "a", "[env:x]", anna)
		w.open("web", "b", "[env:x]", ben)
		w.poll()
		merge, err := w.git.Merge("api", n, true)
		w.check(err)
		w.poll()
		w.main.ready[merge] = merge
		w.in.Provider, w.lenient = unreported{w.in.Provider}, true
		w.poll()
		w.want("x: web#2")
		w.lenient = false
		w.restart()
		w.poll()
		w.says("report", w.report(n), "is merged", "now runs `main` at "+code(merge))
		before := len(w.pr(n).Statuses)
		if w.poll(); len(w.pr(n).Statuses) != before {
			t.Error("the last report was posted twice")
		}
	})
}

func TestMembershipIsRecomputedOnAnEmptyStore(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		w.open("api", "a", "[env:x]", anna)
		w.poll()
		n := w.open("web", "b", "Web", ben)
		w.comment(n, ben, "/bento join x")
		m := w.open("jobs", "feature/login", "Jobs", ben)
		w.comment(m, ben, "/bento up")
		gone := w.open("jobs", "z", "Z", ben)
		w.comment(gone, ben, "/bento up")
		w.poll()
		w.comment(gone, ben, "/bento leave")
		w.poll()
		w.want("login: jobs#3; x: api#1 web#2; z:")
		time.Sleep(2 * time.Hour)
		comments := len(w.pr(n).Comments)
		w.newStore()
		w.poll()
		w.want("login: jobs#3; x: api#1 web#2")
		if got := len(w.pr(n).Comments); got != comments {
			t.Errorf("%d new comments after the restore", got-comments)
		}
	})
}

func TestDestroyedStaysDestroyed(t *testing.T) {
	setup := func(t *testing.T, w *world) (tagged, commented int) {
		tagged = w.open("api", "a", "[env:x]", anna)
		w.poll()
		commented = w.open("web", "b", "Web", ben)
		w.comment(commented, ben, "/bento join x")
		w.poll()
		w.want("x: api#1 web#2")
		w.destroy("x")
		w.poll()
		w.poll()
		w.want("")
		w.says("report", w.report(tagged), "destroyed", "/bento up")
		return tagged, commented
	}
	t.Run("across polls, pushes and restarts", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			setup(t, w)
			w.push("api", "a")
			w.restart()
			w.poll()
			w.want("")
		})
	})
	t.Run("a changed tag ends it for that pull request", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			tagged, _ := setup(t, w)
			w.retitle(tagged, "[env:y]")
			w.poll()
			w.want("y: api#1")
		})
	})
	t.Run("removing the tag and adding it again ends it", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			tagged, _ := setup(t, w)
			w.retitle(tagged, "none")
			w.poll()
			w.want("")
			w.retitle(tagged, "[env:x]")
			w.poll()
			w.want("x: api#1") // the old join command of the other one still does not count
			w.poll()
			w.want("x: api#1")
		})
	})
	t.Run("editing only the words of the title does not", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			tagged, _ := setup(t, w)
			w.retitle(tagged, "[ENV: x] better words")
			w.poll()
			w.want("")
		})
	})
	t.Run("a new command ends it", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			tagged, commented := setup(t, w)
			w.comment(tagged, anna, "/bento up")
			w.poll()
			w.want("x: api#1") // the tag counts again, and it wins
			w.comment(commented, ben, "/bento join x")
			w.poll()
			w.want("x: api#1 web#2")
		})
	})
	t.Run("a command from before that is read afterwards does not", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			tagged := w.open("api", "a", "[env:x]", anna)
			w.poll()
			w.comment(tagged, anna, "/bento up")
			w.destroy("x")
			w.poll()
			w.poll()
			w.want("")
			w.comment(tagged, anna, "/bento up")
			w.poll()
			w.want("x: api#1")
		})
	})
	t.Run("leave, status and redeploy do not", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			tagged, _ := setup(t, w)
			w.comment(tagged, anna, "/bento status")
			w.comment(tagged, anna, "/bento redeploy")
			w.comment(tagged, anna, "/bento leave")
			w.poll()
			w.poll()
			w.want("")
		})
	})
	t.Run("a join by click ends it", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			_, commented := setup(t, w)
			w.open("jobs", "j", "[env:x]", ben)
			w.poll()
			rec, err := w.st.PRRecord(w.ctx, core.PRKey{Repo: "web", Number: commented})
			w.check(err)
			rec.Dismissed, rec.StoreJoin, rec.JoinedBy = false, w.env("x").ID, core.JoinedBySuggestion
			w.check(w.st.UpdatePRRecord(w.ctx, rec.PRKey, func(r *core.PRRecord) { *r = rec }))
			w.poll()
			w.want("x: jobs#3 web#2")
		})
	})
	t.Run("a conflicting pull request is dismissed as well", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			w.open("api", "a", "[env:x]", anna)
			w.poll()
			w.open("api", "b", "[env:x]", anna)
			w.poll()
			w.destroy("x")
			w.poll()
			w.poll()
			w.want("")
		})
	})
	t.Run("destroyed while no poll had seen the new tag yet", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			n := w.open("api", "a", "[env:x]", anna)
			w.poll()
			w.destroy("x")
			w.retitle(n, "[env:y]")
			w.poll()
			w.want("y: api#1")
		})
	})
}

func TestSuggestedJoins(t *testing.T) {
	t.Run("once, only to those with work in it, and the reply joins", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			w.open("api", "a", "[env:x]", anna)
			w.poll()
			mine := w.open("web", "b", "Web", anna)
			theirs := w.open("web", "c", "Web too", ben)
			unknown := w.open("web", "d", "Web three", carl)
			same := w.open("api", "e", "same repository", anna)
			w.poll()
			w.restart()
			w.poll()
			for n, want := range map[int]int{mine: 1, theirs: 0, unknown: 0, same: 0} {
				if got := len(w.pr(n).Comments); got != want {
					t.Errorf("pull request %d has %d comments, want %d", n, got, want)
				}
			}
			c := w.pr(mine).Comments[0]
			w.says("suggestion", c.Text, "`x`", "/bento join x", "https://bento.dev.test/join?env=x&number=2&repo=web")
			w.want("x: api#1")
			w.answer(mine, c.Thread, anna, "/bento join")
			w.poll()
			w.want("x: api#1 web#2")
		})
	})
	t.Run("several environments are all listed, and join needs a name", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			w.open("api", "a", "[env:x]", anna)
			w.open("api", "b", "[env:y]", anna)
			w.poll()
			n := w.open("web", "c", "Web", anna)
			w.poll()
			cs := w.pr(n).Comments
			if len(cs) != 1 {
				t.Fatalf("comments = %+v", cs)
			}
			w.says("suggestion", cs[0].Text, "/bento join x", "/bento join y")
			w.answer(n, cs[0].Thread, anna, "/bento join")
			w.poll()
			w.says("reply", w.pr(n).Comments[2].Text, "Name the environment")
			w.want("x: api#1; y: api#2")
		})
	})
	t.Run("an old pull request is left alone, and so is a store without memory", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			old := w.open("web", "old", "Old", anna)
			w.poll()
			time.Sleep(2 * time.Hour)
			w.open("api", "a", "[env:x]", anna)
			w.poll()
			fresh := w.open("web", "new", "New", anna)
			w.poll()
			w.newStore()
			w.poll()
			w.poll()
			if a, b := len(w.pr(old).Comments), len(w.pr(fresh).Comments); a != 0 || b != 1 {
				t.Errorf("old has %d comments, new has %d; want 0 and 1", a, b)
			}
		})
	})
	t.Run("switched off", func(t *testing.T) {
		run(t, func(t *testing.T, w *world) {
			off := false
			w.cfg.Intake.Suggest = &off
			w.open("api", "a", "[env:x]", anna)
			w.poll()
			n := w.open("web", "b", "Web", anna)
			w.poll()
			if len(w.pr(n).Comments) != 0 {
				t.Error("a suggestion was posted")
			}
		})
	})
}

func TestBentoUpOverrides(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		head := w.push("api", "feature/x")
		pinned := w.push("web", "feature/y")
		_, err := w.ctl.create(w.ctx, "demo", core.Identity{Kind: core.IdentityUser, ID: anna.Name}, core.Layers{Overrides: map[string]core.Override{
			"api": {Ref: "feature/x", Commit: head, Source: "user:anna"},
			"web": {Ref: "feature/y", Commit: pinned, Pinned: true, Source: "user:anna"},
		}})
		w.check(err)
		w.poll()
		if len(w.ctl.followed) != 0 {
			t.Errorf("followed %q without a push", w.ctl.followed)
		}
		head = w.push("api", "feature/x")
		w.push("web", "feature/y")
		w.poll()
		o := w.env("demo").Layers.Overrides
		if o["api"].Commit != head || o["web"].Commit != pinned {
			t.Errorf("overrides = %+v, want api at %s and web pinned", o, head)
		}

		// A pull request opened later takes the override over and ends it.
		n := w.open("api", "feature/x", "X", ben)
		w.poll()
		w.want("demo: api#1")
		e := w.env("demo")
		if m := e.Layers.Members["api#1"]; m.JoinedBy != core.JoinedByCLI || len(e.Layers.Overrides) != 1 {
			t.Errorf("member = %+v, overrides = %+v", m, e.Layers.Overrides)
		}
		w.says("report", w.report(n), "| CLI |")
		w.push("api", "feature/x")
		w.restart()
		w.poll()
		w.want("demo: api#1")
		w.check(w.git.Abandon("api", n))
		w.poll()
		w.want("demo:")
	})
}

func TestDeletedBranchKeepsItsLastCommit(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		head := w.push("api", "feature/x")
		_, err := w.ctl.create(w.ctx, "demo", core.Identity{Kind: core.IdentityUser, ID: anna.Name}, core.Layers{Overrides: map[string]core.Override{"api": {Ref: "feature/x", Commit: head}}})
		w.check(err)
		w.check(w.git.DeleteBranch("api", "feature/x"))
		w.poll()
		if c := w.env("demo").Layers.Overrides["api"].Commit; c != head {
			t.Errorf("commit = %s", c)
		}
	})
}

// flaky fails chosen repositories.
type flaky struct {
	core.Provider
	down map[core.RepoName]bool
	get  bool // GetPullRequest fails
}

var errDown = core.Errorf(core.ReasonGitUnavailable, "down")

func (f *flaky) ListPullRequests(ctx context.Context, repo core.RepoName) ([]core.PullRequest, error) {
	if f.down[repo] {
		return nil, errDown
	}
	return f.Provider.ListPullRequests(ctx, repo)
}

func (f *flaky) GetPullRequest(ctx context.Context, key core.PRKey) (core.PullRequest, error) {
	if f.get {
		return core.PullRequest{}, errDown
	}
	return f.Provider.GetPullRequest(ctx, key)
}

func TestAFailedPollChangesNothingForThatRepository(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		f := &flaky{Provider: w.in.Provider, down: map[core.RepoName]bool{}}
		w.in.Provider = f
		w.lenient = true
		w.open("api", "a", "[env:x]", anna)
		web := w.open("web", "b", "[env:x]", ben)
		w.poll()
		w.want("x: api#1 web#2")

		f.down["api"] = true
		w.retitle(1, "gone")
		w.check(w.git.Abandon("web", web))
		w.open("jobs", "c", "[env:x]", ben)
		w.poll()
		w.want("x: api#1 jobs#3") // web and jobs go on, api is unknown
		if h := w.in.Health(); h.Failing["api"] == "" || len(h.Failing) != 1 {
			t.Errorf("health = %+v", h)
		}

		// Everything is unreadable: nothing is read as closed.
		w.git.SetDown(true)
		w.poll()
		w.want("x: api#1 jobs#3")
		w.git.SetDown(false)
		w.git.RejectToken(true)
		f.down = map[core.RepoName]bool{}
		w.poll()
		w.want("x: api#1 jobs#3")
		if !w.in.Health().TokenRejected {
			t.Error("the rejected token is not reported")
		}
		w.git.RejectToken(false)
		w.poll()
		w.want("x: jobs#3")
		if h := w.in.Health(); h.TokenRejected || len(h.Failing) != 0 || h.LastPoll.IsZero() {
			t.Errorf("health = %+v", h)
		}

		// The member left the list, but nobody can say how.
		w.check(w.git.Abandon("jobs", 3))
		f.get = true
		w.poll()
		w.want("x: jobs#3")
		f.get = false
		w.poll()
		w.want("x:")
	})
}

func TestARepositoryThatLeftTheCatalogFailsNoMore(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		w.in.Provider = &flaky{Provider: w.in.Provider, down: map[core.RepoName]bool{"jobs": true}}
		w.lenient = true
		w.poll()
		cat := w.in.Central()
		delete(cat.Components, "jobs")
		w.poll()
		if h := w.in.Health(); len(h.Failing) != 0 || h.LastPoll.IsZero() {
			t.Errorf("health = %+v", h)
		}
	})
}

func TestAConflictIsNotClearedOnMissingData(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		f := &flaky{Provider: w.in.Provider, down: map[core.RepoName]bool{}}
		w.in.Provider = f
		w.lenient = true
		w.open("api", "a", "[env:x]", anna)
		w.poll()
		w.open("api", "b", "[env:x]", anna)
		w.poll()
		f.down["api"] = true
		w.poll()
		if w.env("x").Conflict == "" {
			t.Error("the conflict was cleared without reading the repository")
		}
	})
}

func TestRefusedCreate(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		w.ctl.refuse = core.Errorf(core.ReasonCatalogInvalid, "api.yaml: unknown field ports")
		n := w.open("api", "a", "[env:x]", anna)
		w.poll()
		w.says("report", w.report(n), "No environment yet", "unknown field ports", "Next step")
		if w.state(n) != "failed" {
			t.Errorf("status = %s", w.state(n))
		}
		w.ctl.refuse = nil
		w.poll()
		w.want("x: api#1")
		w.says("report", w.report(n), "is **ready**")
	})
}

func TestRefusedChange(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		n := w.open("api", "a", "[env:x]", anna)
		w.poll()
		w.ctl.refuse = core.Errorf(core.ReasonCatalogInvalid, "api.yaml: unknown field ports")
		w.push("api", "a")
		w.poll()
		w.says("report", w.report(n), "was not applied", "unknown field ports", "bento lint")
		if w.state(n) != "failed" {
			t.Errorf("status = %s", w.state(n))
		}
		// An outage is nobody's fault, so it changes nothing on the pull request.
		statuses := len(w.pr(n).Statuses)
		m := w.open("web", "b", "[env:z]", anna)
		w.ctl.refuse = core.Errorf(core.ReasonGitUnavailable, "down")
		w.lenient = true
		w.poll()
		if len(w.pr(m).Statuses) != 0 {
			t.Errorf("an outage was reported: %+v", w.pr(m).Statuses)
		}
		w.ctl.refuse, w.lenient = nil, false
		w.poll()
		w.want("x: api#1; z: web#2")
		if len(w.pr(n).Statuses) == statuses || w.state(n) != "succeeded" {
			t.Errorf("status = %s", w.state(n))
		}
	})
}

func TestReports(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		api := w.open("api", "feature/a|b", "[env:x]", anna)
		w.poll()
		web := w.open("web", "b", "Web", ben)
		w.comment(web, ben, "/bento join x")
		w.poll()
		for _, n := range []int{api, web} {
			w.says("report", w.report(n), "`x`", "https://bento.dev.test/environments/x", "https://app-x.dev.test", "**ready**",
				"[api#1](https://git.test/c/p/_git/api/pullrequest/1)", "| tag |", "| comment |")
		}
		if strings.Contains(w.report(api), "never-in-a-comment") {
			t.Error("the report contains the login")
		}
		if s := w.pr(web).Statuses; len(s) != 1 || s[0].State != "succeeded" || s[0].TargetURL != "https://bento.dev.test/environments/x" {
			t.Errorf("statuses = %+v", s)
		}
		counts := func() int { return len(w.pr(api).Statuses) + len(w.pr(web).Statuses) }
		before := counts()
		w.poll()
		w.restart()
		w.poll()
		if counts() != before {
			t.Error("an unchanged report was posted again")
		}
		w.change("x", func(e *core.Environment) { e.State = core.StateStarting })
		w.poll()
		if counts() != before+2 || w.state(api) != "pending" {
			t.Errorf("%d new statuses, state %s", counts()-before, w.state(api))
		}
	})
}

// The store came back from a snapshot that is older than the last report. The
// report on the Git host is wrong then, and the stored hash says it is right.
func TestReportsAreWrittenAgainAfterARestore(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		api := w.open("api", "a", "[env:x]", anna)
		quiet := w.open("web", "b", "Web", ben)
		w.poll()
		copied := filepath.Join(t.TempDir(), "snapshot.db")
		w.check(w.st.Backup(w.ctx, copied))
		w.change("x", func(e *core.Environment) { e.State = core.StateDegraded })
		if w.poll(); w.state(api) != "failed" {
			t.Fatalf("the state is %q", w.state(api))
		}

		w.st.Close()
		st, err := store.Open(copied)
		w.check(err)
		w.st, w.ctl = st, &control{st: st}
		w.check(hygiene.MarkRestored(w.ctx, w.st, blob.NewDir(t.TempDir())))
		w.restart()
		w.change("x", func(e *core.Environment) { e.State = core.StateReady })
		if w.poll(); w.state(api) != "succeeded" {
			t.Errorf("the environment is ready, and the pull request says %q", w.state(api))
		}
		w.says("the comment", w.report(api), "**ready**")
		if w.report(quiet) != "" || w.state(quiet) != "" {
			t.Error("bento wrote on a pull request that never asked for anything")
		}
		before := len(w.pr(api).Statuses)
		if w.poll(); len(w.pr(api).Statuses) != before {
			t.Error("an unchanged report was posted again")
		}
	})
}

// The new store does not know that bento wrote on the pull request. The pull
// request itself does.
func TestAReportIsTakenBackAfterTheStoreWasLost(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		api := w.open("api", "a", "[env:x]", anna)
		quiet := w.open("web", "b", "Web", ben)
		w.poll()
		w.says("the comment", w.report(api), "`x`")
		w.retitle(api, "Api")
		w.newStore()
		w.poll()
		statuses := w.pr(api).Statuses
		if last := statuses[len(statuses)-1]; last.Description != "No environment" {
			t.Errorf("the pull request is in no environment, and its status says %q", last.Description)
		}
		w.says("the comment", w.report(api), "in no environment")
		if w.report(quiet) != "" || w.state(quiet) != "" {
			t.Error("bento wrote on a pull request that never asked for anything")
		}
		if w.poll(); len(w.pr(api).Statuses) != len(statuses) {
			t.Error("an unchanged report was posted again")
		}
	})
}

func TestLoop(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		ctx, cancel := context.WithCancel(w.ctx)
		done := make(chan error, 1)
		start := time.Now()
		go func() { done <- w.in.Run(ctx) }()
		at := func(d time.Duration) {
			time.Sleep(time.Until(start.Add(d)))
			synctest.Wait()
		}
		at(5 * time.Second)
		n := w.open("api", "login", "[env:x]", anna) // opened at 6 s
		at(59 * time.Second)
		w.want("")
		at(61 * time.Second)
		w.want("x: api#1")

		// Comments are read every three minutes.
		web := w.open("web", "b", "Web", ben)
		at(125 * time.Second) // seen, with its first comments
		w.comment(web, ben, "/bento join x")
		at(179 * time.Second)
		w.want("x: api#1")
		at(181 * time.Second)
		w.want("x: api#1 web#2")

		// A webhook makes the poll immediate, for comments too.
		at(185 * time.Second)
		w.comment(web, ben, "/bento leave")
		w.in.Poke("WEB")
		w.in.Poke("no-such-repository")
		at(188 * time.Second)
		w.want("x: api#1")

		// A poll of one repository says nothing about the others.
		w.retitle(n, "no tag")
		w.in.Poke("web")
		at(191 * time.Second)
		w.want("x: api#1")
		at(241 * time.Second)
		w.want("x:")

		cancel()
		if err := <-done; err != context.Canceled {
			t.Errorf("Run returned %v", err)
		}
	})
}

// slow answers like a real Git host.
type slow struct{ core.Provider }

func (s slow) ListPullRequests(ctx context.Context, repo core.RepoName) ([]core.PullRequest, error) {
	time.Sleep(time.Second)
	return s.Provider.ListPullRequests(ctx, repo)
}

func TestCommentsAreReadEveryThreeMinutesOfASlowHost(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		w.in.Provider = slow{w.in.Provider}
		w.open("api", "a", "[env:x]", anna)
		n := w.open("web", "b", "Web", ben)
		ctx, cancel := context.WithCancel(w.ctx)
		done := make(chan error, 1)
		go func() { done <- w.in.Run(ctx) }()
		time.Sleep(2 * time.Minute)
		w.comment(n, ben, "/bento join x")
		time.Sleep(time.Minute + 5*time.Second)
		w.want("x: api#1 web#2")
		cancel()
		<-done
	})
}

func code(c core.Commit) string { return "`" + c.Short() + "`" }

func TestWithoutAutoUpdateTheHeadStays(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		n := w.open("api", "a", "[env:x]", anna)
		w.poll()
		old := w.pr(n).Head
		w.change("x", func(e *core.Environment) { e.Layers.Policy.AutoUpdate = false })
		head := w.push("api", "a")
		w.poll()
		if c := w.env("x").Layers.Members["api#1"].Head; c != old {
			t.Errorf("head moved to %s", c)
		}
		c := w.comment(n, anna, "/bento redeploy")
		w.ctl.refuse, w.lenient = core.Errorf(core.ReasonGitUnavailable, "down"), true
		w.poll()
		if r := w.replies(n, c.Thread); len(w.ctl.redeploys) != 0 || len(r) != 0 {
			t.Errorf("without the new commit: redeploys = %q, replies = %q", w.ctl.redeploys, r)
		}
		w.ctl.refuse, w.lenient = nil, false
		w.poll()
		if c := w.env("x").Layers.Members["api#1"].Head; c != head || len(w.ctl.redeploys) != 1 {
			t.Errorf("head = %s after %d redeploys, want %s", c, len(w.ctl.redeploys), head)
		}

		w.push("api", "a")
		c = w.comment(n, anna, "/bento redeploy")
		w.ctl.refuse = core.Errorf(core.ReasonCatalogInvalid, "api.yaml: unknown field ports")
		w.poll()
		if r := w.replies(n, c.Thread); len(w.ctl.redeploys) != 1 || len(r) != 1 || !strings.Contains(r[0], "unknown field ports") {
			t.Errorf("redeploys = %q, replies = %q", w.ctl.redeploys, r)
		}
	})
}

// during runs a function in the middle of a pass, while comments are read.
type during struct {
	core.Provider
	fn func()
}

func (d *during) ListComments(ctx context.Context, key core.PRKey) ([]core.PRComment, error) {
	if d.fn != nil {
		d.fn()
		d.fn = nil
	}
	return d.Provider.ListComments(ctx, key)
}

func TestDestroyedDuringAPass(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		d := &during{Provider: w.in.Provider}
		w.in.Provider = d
		w.open("api", "a", "[env:x]", anna)
		w.poll()
		d.fn = func() { w.destroy("x") }
		w.push("api", "a") // a change that makes this pass sync the environment
		w.poll()
		w.poll()
		w.want("")
	})
}

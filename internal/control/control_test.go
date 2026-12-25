package control_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/config"
	"bento/internal/control"
	"bento/internal/core"
	"bento/internal/intake"
	"bento/internal/logs"
	"bento/internal/reconciler"
	"bento/internal/reconciler/reconcilertest"
)

const gib = int64(1) << 30

var (
	anna  = core.Identity{Kind: core.IdentityUser, ID: "anna@test", Name: "Anna"}
	ben   = core.Identity{Kind: core.IdentityUser, ID: "ben@test", Name: "Ben"}
	cara  = core.Identity{Kind: core.IdentityUser, ID: "cara@test"}
	root  = core.Identity{Kind: core.IdentityUser, ID: "root@test", Admin: true}
	agent = core.Identity{Kind: core.IdentityAgent, ID: "review-bot", Responsible: "anna@test"}
)

// platform is the whole control plane without its edges: a world with one host,
// the service and the intake.
type platform struct {
	*reconcilertest.World
	t   *testing.T
	ops *control.Service
	in  *intake.Intake

	manager *reconciler.Manager
}

func bubble(t *testing.T, test func(t *testing.T, p *platform)) {
	t.Helper()
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p := &platform{World: reconcilertest.New(t), t: t}
		p.Config.Quotas.People.ChangesPerMinute = 1000
		p.AddHost("h1", 32*gib)
		p.start()
		test(t, p)
	})
}

// start brings up a control process, also after Stop.
func (p *platform) start() {
	m := p.World.Start()
	p.manager = m
	identity := func(u core.GitUser) (core.Identity, bool) {
		if u.Email == "" {
			return core.Identity{}, false
		}
		return core.Identity{Kind: core.IdentityUser, ID: u.Email, Name: u.Name}, true
	}
	p.ops = control.New(control.Deps{
		Store: p.Store, Manager: m, Pool: p.World, Resolver: p.Resolver, Provider: p.Git, Secrets: p.Secrets, Blobs: p.Blobs,
		Config: func() *config.Config { return p.Config }, Central: p.Central, Identity: identity, Rand: p.Rand,
		OpenPullRequests: func() (map[core.RepoName]intake.Reading, map[core.RepoName]string) {
			return p.in.Open(), p.in.Health().Failing
		},
		Refused: &logs.Refused{}, Log: slog.New(slog.NewTextHandler(p.t.Output(), nil)),
		DataBytes:    func(context.Context, core.EnvID) (map[string]int64, error) { return nil, nil },
		SharedHealth: func() map[string]core.SharedHealth { return nil },
		LastSnapshot: func() time.Time { return time.Time{} },
		PokePlatform: func() {},
		Alerts:       func(context.Context) ([]core.Alert, error) { return nil, nil },
	})
	p.in = intake.New(intake.Deps{
		Provider: p.Git, Store: p.Store, Resolver: p.Resolver, Control: p.ops.Intake(), Config: p.Config, Central: p.Central, Identity: identity,
	})
}

func (p *platform) poll() {
	p.t.Helper()
	if err := p.in.PollOnce(p.t.Context()); err != nil {
		p.t.Fatal(err)
	}
}

func (p *platform) create(by core.Identity, req core.CreateRequest) core.ChangeResult {
	p.t.Helper()
	return ok[core.ChangeResult](p.t)(p.ops.Create(p.t.Context(), by, req))
}

// up creates an environment and waits until it runs.
func (p *platform) up(by core.Identity, req core.CreateRequest) core.EnvID {
	p.t.Helper()
	res := p.create(by, req)
	p.ready(res.ID)
	return res.ID
}

func (p *platform) ready(id core.EnvID) core.Environment {
	p.t.Helper()
	return p.Await(id, 10*time.Minute, core.StateReady)
}

func (p *platform) named(name string) core.Environment {
	p.t.Helper()
	return ok[core.Environment](p.t)(p.Store.EnvironmentByName(p.t.Context(), name))
}

func (p *platform) describe(by core.Identity, name string) core.Status {
	p.t.Helper()
	return ok[core.Status](p.t)(p.ops.Describe(p.t.Context(), by, name))
}

// pr opens or edits a pull request.
func (p *platform) pr(repo core.RepoName, number int, by core.Identity, branch, title string) core.PRKey {
	key := core.PRKey{Repo: repo, Number: number}
	p.Git.OpenPR(core.PullRequest{
		PRKey: key, Title: title, SourceBranch: branch, TargetBranch: "main", Head: p.Git.Head(repo, branch), State: core.PROpen,
		Author: core.GitUser{ID: "DOM\\" + by.Name, Email: by.ID, Name: by.Name}, CreatedAt: time.Date(2000, 1, number, 0, 0, 0, 0, time.UTC),
	})
	return key
}

func ok[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func refused(t *testing.T, err error, reason core.Reason) {
	t.Helper()
	if !core.IsReason(err, reason) {
		t.Errorf("got %v, want %s", err, reason)
	}
}

func branch(repo core.RepoName, name string) core.CreateRequest {
	return core.CreateRequest{Repositories: map[core.RepoName]string{repo: name}}
}

func TestCreateToReady(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		c := p.Push("api", "feature/checkout", nil)
		req := branch("api", "feature/checkout")
		dry := req
		dry.DryRun = true
		planned := p.create(anna, dry)
		if envs := ok[[]core.Summary](t)(p.ops.List(t.Context(), anna)); len(envs) != 0 || !planned.DryRun || planned.Name != "checkout" {
			t.Fatalf("the dry run made %v and answered %+v", envs, planned)
		}
		id := p.up(anna, req)
		st := p.describe(anna, "checkout")
		if st.Role != core.RoleEditor || st.Revision != 1 || st.Applied != 1 || st.Creator.ID != anna.ID || st.Host != "h1" {
			t.Errorf("status %+v", st.Summary)
		}
		if got := st.Components["api"]; got.State != "healthy" || got.Commit != c || !got.Override || got.Ref != "feature/checkout" || got.Instance == "" {
			t.Errorf("api %+v", got)
		}
		if st.Components["web"].State != "healthy" || st.Components["web"].Override || st.Components["migrator"].State != "succeeded" || st.Components["e2e"].State != "pending" {
			t.Errorf("components %+v", st.Components)
		}
		if st.URLs["app"] != "https://app-checkout.envs.test" || st.Login == nil || st.Login.Password == "" || st.Login.Username != "admin" {
			t.Errorf("urls %v, login %v", st.URLs, st.Login != nil)
		}
		if st.ExpiresAt == nil || time.Until(*st.ExpiresAt).Round(time.Hour) != 72*time.Hour {
			t.Errorf("expires at %v", st.ExpiresAt)
		}
		if p.describe(agent, "checkout").Login != nil {
			t.Error("a reader sees the login")
		}

		// The same request again changes nothing, neither by its branch nor by name.
		if again := p.create(anna, req); again.Changed || again.ID != id {
			t.Errorf("repeated: %+v", again)
		}
		req.Name = "checkout"
		if again := p.create(anna, req); again.Changed || again.ID != id {
			t.Errorf("repeated with the name: %+v", again)
		}
		req.Repositories = map[core.RepoName]string{"api": "main"}
		_, err := p.ops.Create(t.Context(), anna, req)
		refused(t, err, core.ReasonConflict)
		_, err = p.ops.Create(t.Context(), ben, req)
		refused(t, err, core.ReasonConflict)

		// Another branch with the same last segment is something else.
		p.Push("web", "bugfix/checkout", nil)
		if other := p.create(ben, branch("web", "bugfix/checkout")); other.ID == id || !strings.HasPrefix(other.Name, "checkout-") {
			t.Errorf("other branch: %+v", other)
		}
	})
}

func TestUpAddsBranchesToAnEnvironment(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "shop", nil)
		w := p.Push("web", "shop", nil)
		id := p.up(anna, branch("api", "shop"))
		if res := p.create(ben, branch("web", "shop")); res.ID != id || res.Revision != 2 {
			t.Fatalf("joined %+v", res)
		}
		p.ready(id)
		if p.Hosts["h1"].Running(id)["web"] != w || p.describe(ben, "shop").Role != core.RoleEditor {
			t.Error("ben's branch does not run, or he may not change it")
		}
		// The jobs repository describes three components.
		c := p.Push("jobs", "tests", nil)
		req := branch("jobs", "tests")
		req.Name, req.Join = "shop", true
		p.create(ben, req)
		rev := ok[core.Revision](t)(p.Store.Revision(t.Context(), id, 3))
		for _, name := range []string{"bootstrap", "seed", "e2e"} {
			if rev.Components[name].Commit != c {
				t.Errorf("%s is at %s", name, rev.Components[name].Commit)
			}
		}
		// The branch moves, and repeating the command brings the new commit.
		c = p.Push("web", "shop", nil)
		p.create(ben, branch("web", "shop"))
		p.ready(id)
		if p.Hosts["h1"].Running(id)["web"] != c {
			t.Error("the new commit does not run")
		}
		_, err := p.ops.Create(t.Context(), agent, func() core.CreateRequest { r := branch("worker", "main"); r.Name, r.Join = "nothing", true; return r }())
		if err != nil {
			t.Errorf("a join creates what does not exist: %v", err)
		}
		dedicated := branch("api", "shop")
		dedicated.Dependencies = map[string]core.Mode{"postgres": core.ModeDedicated}
		_, err = p.ops.Create(t.Context(), anna, dedicated)
		refused(t, err, core.ReasonConfirmNeeded)
		dedicated.Confirm = true
		if p.create(anna, dedicated); p.describe(anna, "shop").Dependencies["postgres"] != core.ModeDedicated {
			t.Error("the confirmed mode was not taken over")
		}
		req.Repositories = map[core.RepoName]string{"web": "tests"}
		p.Push("web", "tests", nil)
		_, err = p.ops.Create(t.Context(), core.Identity{Kind: core.IdentityAgent, ID: "stranger"}, req)
		refused(t, err, core.ReasonForbidden)
	})
}

func TestTwoPullRequestsShareAnEnvironmentThatFollowsPushes(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "a", nil)
		p.Push("web", "b", nil)
		p.pr("api", 1, anna, "a", "Pay by card [env:shop]")
		p.pr("web", 2, ben, "b", "Card form [env:shop]")
		p.poll()
		id := p.named("shop").ID
		p.ready(id)
		st := p.describe(ben, "shop")
		if len(st.Members) != 2 || st.Creator.ID != anna.ID || st.Role != core.RoleEditor || st.ExpiresAt != nil {
			t.Errorf("status %+v %+v", st.Summary, st.Members)
		}
		if st.Components["api"].Source != "pr:api#1" || st.Components["web"].Source != "pr:web#2" || st.Components["worker"].Source != "baseline" {
			t.Errorf("components %+v", st.Components)
		}

		c := p.Push("web", "b", nil)
		p.pr("web", 2, ben, "b", "Card form [env:shop]")
		p.poll()
		e := p.ready(id)
		if e.Revision != 2 || p.Hosts["h1"].Running(id)["web"] != c {
			t.Errorf("revision %d does not run the pushed commit", e.Revision)
		}
		p.poll()
		if e := p.named("shop"); e.Revision != 2 {
			t.Errorf("a poll without news made revision %d", e.Revision)
		}

		// A stopped environment wakes up for a push.
		ok[core.ChangeResult](t)(p.ops.Stop(t.Context(), ben, "shop", false))
		p.Await(id, time.Minute, core.StateStopped)
		p.pr("web", 2, ben, "b", "Card form, reworded [env:shop]")
		p.poll()
		if e := p.named("shop"); e.Goal != core.GoalStopped {
			t.Error("an edited title started the environment")
		}
		p.Push("api", "a", nil)
		p.pr("api", 1, anna, "a", "Pay by card [env:shop]")
		p.poll()
		p.ready(id)
	})
}

func TestMergedPullRequestMovesTheBaseline(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "a", nil)
		p.Push("web", "b", nil)
		key := p.pr("api", 1, anna, "a", "[env:shop]")
		p.pr("web", 2, anna, "b", "[env:shop]")
		p.poll()
		id := p.named("shop").ID
		p.ready(id)

		// The merge has no image yet, so the environment keeps the branch.
		merge := p.Git.Commit("api", "main", nil)
		p.Git.OpenPR(core.PullRequest{PRKey: key, Title: "[env:shop]", SourceBranch: "a", State: core.PRCompleted, Head: p.Git.Head("api", "a"), MergeCommit: merge, Author: core.GitUser{Email: anna.ID}})
		p.poll()
		if m := p.named("shop").Layers.Members[key.String()]; m.State != core.PRCompleted {
			t.Fatalf("member %+v", m)
		}
		p.Build("api", merge)
		p.poll()
		e := p.ready(id)
		if _, still := e.Layers.Members[key.String()]; still || e.Layers.Baseline.Commits["api"] != merge || p.Hosts["h1"].Running(id)["api"] != merge {
			t.Errorf("layers %+v", e.Layers)
		}

		// A verified baseline that is older than the merge does not take it away.
		older := p.Baseline().Commits
		older["api"] = first(p, "api")
		worker := p.Push("worker", "main", nil)
		older["worker"] = worker
		if err := p.Store.SaveVerifiedBaseline(t.Context(), core.Baseline{Ref: "main", PinnedAt: time.Now(), Commits: older}, nil); err != nil {
			t.Fatal(err)
		}
		if res := ok[core.ChangeResult](t)(p.ops.Refresh(t.Context(), core.SystemIdentity, string(id), false)); !res.Changed {
			t.Errorf("refresh %+v", res)
		}
		e = p.ready(id)
		if e.Layers.Baseline.Commits["api"] != merge || e.Layers.Baseline.Commits["worker"] != worker {
			t.Errorf("baseline %v", e.Layers.Baseline.Commits)
		}
	})
}

// first is the oldest main commit of a repository, as its revision 1 has it.
func first(p *platform, repo core.RepoName) core.Commit {
	return ok[core.Revision](p.t)(p.Store.Revision(p.t.Context(), p.named("shop").ID, 1)).Baseline.Commits[string(repo)]
}

func TestSchemaConflictAsksAndAResetResolvesIt(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("migrator", "wide", map[string]string{"db/002.sql": "alter"})
		p.Push("migrator", "other", map[string]string{"db/003.sql": "drop"})
		id := p.up(anna, branch("migrator", "wide"))
		before := p.Hosts["h1"].Running(id)

		req := core.UpdateRequest{Repositories: map[core.RepoName]string{"migrator": "other"}, DryRun: true}
		dry := ok[core.ChangeResult](t)(p.ops.Update(t.Context(), anna, "wide", req))
		if len(dry.Plan.Problems) != 1 || dry.Plan.Problems[0].Reason != core.ReasonDataResetRequired || !slices.Equal(dry.Plan.Problems[0].Missing, []string{"db/002.sql"}) {
			t.Errorf("dry run %+v", dry.Plan)
		}
		if len(dry.Plan.Actions) != 1 || dry.Plan.Actions[0].Step != core.StepResolve {
			t.Errorf("beyond the obstacle: %+v", dry.Plan.Actions)
		}
		req.DryRun = false
		ok[core.ChangeResult](t)(p.ops.Update(t.Context(), anna, "wide", req))
		res := ok[core.WaitResult](t)(p.ops.Wait(t.Context(), anna, "wide", core.WaitRequest{Timeout: core.Duration(time.Minute)}))
		if st := res.Status; !res.Done || st.State != core.StateReady || st.Reason != core.ReasonDataResetRequired || !slices.Contains(st.NextActions, core.ActionResetData) || st.Applied != 1 {
			t.Errorf("asked with %+v", st)
		}
		if !maps.Equal(p.Hosts["h1"].Running(id), before) {
			t.Error("the last good revision does not run any more")
		}

		_, err := p.ops.ResetData(t.Context(), anna, "wide", core.ResetRequest{})
		refused(t, err, core.ReasonConfirmNeeded)
		dry = ok[core.ChangeResult](t)(p.ops.ResetData(t.Context(), anna, "wide", core.ResetRequest{DryRun: true}))
		if !dry.Plan.Destructive || dry.Plan.DataEffect == "" || len(dry.Plan.Problems) != 0 {
			t.Errorf("reset plan %+v", dry.Plan)
		}
		ok[core.ChangeResult](t)(p.ops.ResetData(t.Context(), anna, "wide", core.ResetRequest{Confirm: true}))
		if e := p.ready(id); e.Applied.Revision != 2 || e.Applied.DataEpoch != 1 || e.Problem != nil {
			t.Errorf("after the reset %+v, %+v", e.Applied, e.Problem)
		}
	})
}

func TestAgentsResetByThemselves(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("migrator", "wide", map[string]string{"db/002.sql": "alter"})
		p.Push("migrator", "other", map[string]string{"db/003.sql": "drop"})
		id := p.up(agent, branch("migrator", "wide"))
		ok[core.ChangeResult](t)(p.ops.Update(t.Context(), agent, "wide", core.UpdateRequest{Repositories: map[core.RepoName]string{"migrator": "other"}}))
		if e := p.ready(id); e.Applied.Revision != 2 || e.Applied.DataEpoch != 1 {
			t.Errorf("applied %+v", e.Applied)
		}
		// People manage the environments of agents too.
		if r := p.describe(anna, "wide").Role; r != core.RoleEditor {
			t.Errorf("anna is %s", r)
		}
	})
}

// The plan of a dry run is what the reconciler does then.
func TestDryRunEqualsExecution(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		executed := func(what string, planned core.ChangeResult, real core.ChangeResult) {
			t.Helper()
			if fmt.Sprint(planned.Plan) != fmt.Sprint(real.Plan) {
				t.Errorf("%s: planned %+v, then %+v", what, planned.Plan, real.Plan)
			}
			p.ready(real.ID)
			var steps []string
			for _, a := range planned.Plan.Actions {
				if a.Component != "" && a.Step == core.StepMigrate || a.Step == core.StepBootstrap || a.Step == core.StepSeed {
					steps = append(steps, "job "+a.Component)
				}
			}
			var done, applied []string
			for _, line := range p.Log() {
				if strings.HasPrefix(line, "job ") {
					done = append(done, line)
				} else if names, is := strings.CutPrefix(line, "apply"); is {
					applied = append(applied, strings.Fields(names)...)
				}
			}
			slices.Sort(applied)
			applied = slices.Compact(applied)
			if what == "reset" { // a stopped container that did not change is started again instead
				applied = planned.Plan.Recreates
			}
			if !slices.Equal(steps, done) || !slices.Equal(applied, planned.Plan.Recreates) {
				t.Errorf("%s: planned %v and %v, done %v and %v", what, steps, planned.Plan.Recreates, done, applied)
			}
		}
		p.Push("api", "shop", nil)
		p.Push("migrator", "shop", map[string]string{"db/002.sql": "alter"})
		req := branch("api", "shop")
		dry := req
		dry.DryRun = true
		planned := p.create(anna, dry)
		executed("create", planned, p.create(anna, req))

		update := core.UpdateRequest{Set: map[string]core.Override{"migrator": {Ref: "shop"}}, DryRun: true}
		planned = ok[core.ChangeResult](t)(p.ops.Update(t.Context(), anna, "shop", update))
		update.DryRun = false
		executed("update", planned, ok[core.ChangeResult](t)(p.ops.Update(t.Context(), anna, "shop", update)))

		again := core.RedeployRequest{Component: "worker", DryRun: true}
		planned = ok[core.ChangeResult](t)(p.ops.Redeploy(t.Context(), anna, "shop", again))
		again.DryRun = false
		executed("redeploy", planned, ok[core.ChangeResult](t)(p.ops.Redeploy(t.Context(), anna, "shop", again)))

		planned = ok[core.ChangeResult](t)(p.ops.ResetData(t.Context(), anna, "shop", core.ResetRequest{DryRun: true}))
		executed("reset", planned, ok[core.ChangeResult](t)(p.ops.ResetData(t.Context(), anna, "shop", core.ResetRequest{Confirm: true})))
	})
}

func TestWaitHonoursCommits(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		c := p.Push("api", "shop", nil)
		p.create(anna, branch("api", "shop"))
		wait := func(limit time.Duration, commits map[core.RepoName]core.Commit) core.WaitResult {
			t.Helper()
			return ok[core.WaitResult](t)(p.ops.Wait(t.Context(), anna, "shop", core.WaitRequest{Commits: commits, Timeout: core.Duration(limit)}))
		}
		if r := wait(time.Second, nil); r.Done || r.Status.Name != "shop" {
			t.Errorf("done after a second: %+v", r)
		}
		if r := wait(5*time.Minute, map[core.RepoName]core.Commit{"api": c[:7]}); !r.Done || r.Status.State != core.StateReady {
			t.Errorf("not ready: %+v", r.Status.Summary)
		}

		// The next push is not there yet: ready, but at the wrong commit.
		next := p.Push("api", "shop", nil)
		began := time.Now()
		var r core.WaitResult
		done := make(chan struct{})
		go func() {
			defer close(done)
			r, _ = p.ops.Wait(t.Context(), anna, "shop", core.WaitRequest{Commits: map[core.RepoName]core.Commit{"api": next}, Timeout: core.Duration(time.Hour)})
		}()
		time.Sleep(time.Minute)
		p.poll()
		<-done
		if !r.Done || r.Status.Components["api"].Commit != next || r.Status.State != core.StateReady || time.Since(began) > 5*time.Minute {
			t.Errorf("after %s: %+v", time.Since(began), r.Status.Summary)
		}
		// An older commit of the branch is contained in the newer one.
		if r := wait(time.Second, map[core.RepoName]core.Commit{"api": c}); !r.Done {
			t.Error("the older commit is not recognised")
		}
		_, err := p.ops.Wait(t.Context(), anna, "shop", core.WaitRequest{Commits: map[core.RepoName]core.Commit{"api": "abc"}})
		refused(t, err, core.ReasonInvalidRequest)

		// Failing is an end too.
		bad := p.Push("api", "shop", nil)
		p.Break("api", bad, true)
		p.poll()
		if r := wait(time.Hour, map[core.RepoName]core.Commit{"api": bad}); !r.Done || r.Status.State != core.StateFailed || r.Status.Reason != core.ReasonHealthTimeout || !strings.Contains(r.Status.Logs, "component=api") {
			t.Errorf("failed: %+v", r.Status)
		}
	})
}

// A command that was written before the destroy and that no pass had read by
// then was there already. It does not bring the environment back.
func TestACommandFromBeforeTheDestroyIsNotNew(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "a", nil)
		key := p.pr("api", 1, anna, "a", "[env:shop]")
		author := core.GitUser{ID: "DOM\\" + anna.Name, Email: anna.ID, Name: anna.Name}
		back := func() bool {
			e, err := p.Store.EnvironmentByName(t.Context(), "shop")
			return err == nil && e.Goal != core.GoalDestroyed
		}
		p.poll()
		p.Git.Comment(key, author, "/bento up")
		time.Sleep(2 * time.Second)
		ok[core.ChangeResult](t)(p.ops.Destroy(t.Context(), anna, "shop", core.ConfirmRequest{Confirm: true}))
		if p.poll(); back() {
			t.Fatal("a comment from before the destroy brought the environment back")
		}
		time.Sleep(2 * time.Second)
		p.Git.Comment(key, author, "/bento up")
		if p.poll(); !back() {
			t.Error("a command from after the destroy does not count")
		}
	})
}

func TestDestroyedStaysDestroyed(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "a", nil)
		key := p.pr("api", 1, anna, "a", "[env:shop]")
		p.poll()
		id := p.named("shop").ID
		p.ready(id)
		_, err := p.ops.Destroy(t.Context(), anna, "shop", core.ConfirmRequest{})
		refused(t, err, core.ReasonConfirmNeeded)
		_, err = p.ops.Destroy(t.Context(), agent, "shop", core.ConfirmRequest{Confirm: true})
		refused(t, err, core.ReasonForbidden)
		if res := ok[core.ChangeResult](t)(p.ops.Destroy(t.Context(), anna, "shop", core.ConfirmRequest{DryRun: true})); !res.Plan.Destructive || p.named("shop").Goal != core.GoalRunning {
			t.Errorf("dry run %+v", res)
		}
		p.Hosts["h1"].SetConnected(false) // the teardown cannot finish
		ok[core.ChangeResult](t)(p.ops.Destroy(t.Context(), anna, "shop", core.ConfirmRequest{Confirm: true}))
		ok[core.ChangeResult](t)(p.ops.Destroy(t.Context(), anna, "shop", core.ConfirmRequest{Confirm: true}))
		p.poll()
		if e, err := p.Store.EnvironmentByName(t.Context(), "shop"); err == nil && e.Goal != core.GoalDestroyed {
			t.Fatal("the tag brought it back while the teardown runs")
		}
		p.Hosts["h1"].SetConnected(true)
		p.Await(id, 10*time.Minute, core.StateDestroyed)
		p.poll()
		_, err = p.ops.Describe(t.Context(), anna, "shop")
		refused(t, err, core.ReasonNotFound)
		if ev := ok[[]core.Event](t)(p.ops.Timeline(t.Context(), anna, core.AuditFilter{Env: "shop"})); len(ev) == 0 {
			t.Error("the history of the destroyed environment cannot be read")
		}

		// A changed tag is a new action, and so is the old one after that.
		p.pr("api", 1, anna, "a", "[env:other]")
		p.poll()
		if p.named("other").Layers.Members[key.String()].Branch != "a" {
			t.Error("the new tag does not count")
		}

		// bento up ends a dismissal too.
		ok[core.ChangeResult](t)(p.ops.Destroy(t.Context(), anna, "other", core.ConfirmRequest{Confirm: true}))
		p.poll()
		back := p.create(anna, branch("api", "a"))
		p.poll()
		if r := ok[core.PRRecord](t)(p.Store.PRRecord(t.Context(), key)); r.Dismissed {
			t.Errorf("record %+v after %+v", r, back)
		}
	})
}

// raceControl lets a test act in the middle of a poll.
type raceControl struct {
	intake.Control
	before func()
}

func (c *raceControl) SyncMembers(ctx context.Context, name string, members []core.Member, cause core.Cause) (core.Environment, error) {
	if do := c.before; do != nil {
		c.before = nil
		do()
	}
	return c.Control.SyncMembers(ctx, name, members, cause)
}

func (c *raceControl) FollowBranches(ctx context.Context, id core.EnvID, heads map[string]core.Override) error {
	if do := c.before; do != nil {
		c.before = nil
		do()
	}
	return c.Control.FollowBranches(ctx, id, heads)
}

func (p *platform) racing(c *raceControl) *intake.Intake {
	c.Control = p.ops.Intake()
	return intake.New(intake.Deps{Provider: p.Git, Store: p.Store, Resolver: p.Resolver, Control: c, Config: p.Config, Central: p.Central,
		Identity: func(core.GitUser) (core.Identity, bool) { return anna, true }})
}

// The poll read the head of one branch, then somebody chooses another one.
func TestAPollThatIsLateKeepsTheNewBranch(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "x", nil)
		y := p.Push("api", "y", nil)
		p.create(anna, core.CreateRequest{Name: "shop", Overrides: map[string]core.Override{"api": {Ref: "x"}}})
		p.Push("api", "x", nil)
		race := &raceControl{before: func() {
			ok[core.ChangeResult](t)(p.ops.Update(t.Context(), anna, "shop", core.UpdateRequest{Set: map[string]core.Override{"api": {Ref: "y"}}}))
		}}
		if err := p.racing(race).PollOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
		if o := p.named("shop").Layers.Overrides["api"]; race.before != nil || o.Ref != "y" || o.Commit != y {
			t.Errorf("override %+v, want y at %s", o, y)
		}
	})
}

// The poll read everything, then somebody destroys the environment, then the
// poll applies what it knows.
func TestAPollThatIsLateDoesNotRecreate(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "a", nil)
		p.pr("api", 1, anna, "a", "[env:shop]")
		p.poll()
		first := p.named("shop").ID
		p.ready(first)

		race := &raceControl{}
		in := p.racing(race)
		p.Push("api", "a", nil)
		p.pr("api", 1, anna, "a", "[env:shop]")
		race.before = func() {
			ok[core.ChangeResult](t)(p.ops.Destroy(t.Context(), anna, "shop", core.ConfirmRequest{Confirm: true}))
		}
		refused(t, in.PollOnce(t.Context()), core.ReasonConflict)
		for range 3 {
			p.poll()
			if all := ok[[]core.Environment](t)(p.Store.Environments(t.Context(), true)); len(all) != 1 || all[0].Goal != core.GoalDestroyed {
				t.Fatalf("%d environments, the last is %s", len(all), all[len(all)-1].State)
			}
		}
		p.Await(first, 10*time.Minute, core.StateDestroyed)
		p.poll()
		_, err := p.Store.EnvironmentByName(t.Context(), "shop")
		refused(t, err, core.ReasonNotFound)
	})
}

func TestANameIsFreeDuringTheTeardown(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "shop", nil)
		old := p.up(anna, branch("api", "shop"))
		p.Hosts["h1"].SetConnected(false) // the teardown cannot finish
		ok[core.ChangeResult](t)(p.ops.Destroy(t.Context(), anna, "shop", core.ConfirmRequest{Confirm: true}))
		if st := p.describe(anna, "shop"); st.ID != old || st.State != core.StateDestroying || st.Login != nil {
			t.Errorf("describe %+v", st.Summary)
		}
		_, err := p.ops.Update(t.Context(), anna, "shop", core.UpdateRequest{Set: map[string]core.Override{"web": {Ref: "main"}}})
		refused(t, err, core.ReasonConflict)
		res := p.create(anna, branch("api", "shop"))
		if res.ID == old || res.Name != "shop" {
			t.Fatalf("created %+v", res)
		}
		if got := p.describe(anna, "shop"); got.ID != res.ID {
			t.Errorf("the name leads to %s", got.ID)
		}
		p.Hosts["h1"].SetConnected(true)
		p.Await(old, 10*time.Minute, core.StateDestroyed)
		p.ready(res.ID)
	})
}

func TestRestartInTheMiddle(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "shop", nil)
		id := p.create(anna, branch("api", "shop")).ID
		p.Await(id, time.Minute, core.StateMigrating)
		p.Stop()
		p.start()
		if again := p.create(anna, branch("api", "shop")); again.Changed || again.ID != id {
			t.Errorf("repeated after the restart: %+v", again)
		}
		p.ready(id)
		ok[core.ChangeResult](t)(p.ops.Destroy(t.Context(), anna, "shop", core.ConfirmRequest{Confirm: true}))
		p.Stop()
		p.start()
		p.Await(id, 10*time.Minute, core.StateDestroyed)
	})
}

func TestLogsComeFromTheArchiveWhenTheHostIsGone(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "shop", nil)
		id := p.up(anna, branch("api", "shop"))
		instance := p.Hosts["h1"].Instances(id)["api"]
		archive := &logs.Archive{Store: p.Store, Blobs: p.Blobs, Refused: &logs.Refused{}}
		err := archive.LogChunk(t.Context(), "h1", core.LogInstance{ID: instance, Env: id, Component: "api", Revision: 1, StartedAt: time.Now()},
			[]core.LogLine{{At: time.Now(), Stream: "stdout", Text: "archived"}})
		if err != nil {
			t.Fatal(err)
		}
		read := func(q core.LogsRequest) string {
			t.Helper()
			page := ok[core.LogPage](t)(p.ops.Logs(t.Context(), ben, "shop", q))
			if len(page.Lines) != 1 || page.Instance.Component != q.Component {
				t.Fatalf("page %+v", page)
			}
			return page.Lines[0].Text
		}
		if got := read(core.LogsRequest{Component: "api"}); got != "line of api" {
			t.Errorf("from the host: %q", got)
		}
		p.Hosts["h1"].SetConnected(false)
		if got := read(core.LogsRequest{Component: "api"}); got != "archived" {
			t.Errorf("without the host: %q", got)
		}
		_, err = p.ops.Logs(t.Context(), ben, "shop", core.LogsRequest{Component: "web"})
		refused(t, err, core.ReasonRunnerUnavailable)
		_, err = p.ops.Logs(t.Context(), ben, "shop", core.LogsRequest{})
		refused(t, err, core.ReasonInvalidRequest)
		_, err = p.ops.Logs(t.Context(), ben, "shop", core.LogsRequest{Component: "nothing"})
		refused(t, err, core.ReasonNotFound)
		p.Hosts["h1"].SetConnected(true)
		ok[core.ChangeResult](t)(p.ops.Destroy(t.Context(), anna, "shop", core.ConfirmRequest{Confirm: true}))
		p.Await(id, 10*time.Minute, core.StateDestroyed)
		p.Hosts["h1"].SetConnected(false)
		if got := read(core.LogsRequest{Component: "api"}); got != "archived" {
			t.Errorf("after the destroy: %q", got)
		}
	})
}

type brokenArchive struct{ core.BlobStore }

func (brokenArchive) Get(context.Context, string) (io.ReadCloser, error) {
	return nil, errors.New("no answer")
}

func (brokenArchive) List(context.Context, string) ([]core.BlobInfo, error) {
	return nil, errors.New("no answer")
}

// The host may have deleted what the archive holds, so without the archive
// nobody knows whether the container was silent.
func TestAnArchiveThatFailsIsNoEmptyLog(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.up(anna, core.CreateRequest{Name: "shop"})
		p.ops.Pool = silentHosts{p.World}
		silent := core.LogsRequest{Component: "api"}
		if page := ok[core.LogPage](t)(p.ops.Logs(t.Context(), ben, "shop", silent)); len(page.Lines) != 0 {
			t.Errorf("page %+v", page)
		}
		p.ops.Blobs = brokenArchive{p.Blobs}
		_, err := p.ops.Logs(t.Context(), ben, "shop", silent)
		refused(t, err, core.ReasonInternal)
	})
}

// silentHosts answer with no lines.
type silentHosts struct{ core.RunnerPool }

func (h silentHosts) Runner(id core.HostID) (core.Runner, bool) {
	r, ok := h.RunnerPool.Runner(id)
	return silentRunner{r}, ok
}

type silentRunner struct{ core.Runner }

func (silentRunner) Logs(context.Context, core.LogQuery) (core.LogPage, error) {
	return core.LogPage{}, nil
}

func TestABrokenDescriptionOnTheBranchIsNamed(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "bad", map[string]string{".bento/extra.yaml": "kinds: service\nimage: reg.test/p/extra\n"})
		_, err := p.ops.Create(t.Context(), anna, core.CreateRequest{Name: "shop", Overrides: map[string]core.Override{"extra": {Ref: "bad"}}})
		if e, ok := errors.AsType[*core.Error](err); !ok || e.Reason != core.ReasonInvalidRequest || !strings.Contains(e.Message, "kinds") || e.Component != "extra" {
			t.Errorf("got %v", err)
		}
	})
}

func TestJobsRunOnDemand(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "shop", nil)
		p.up(anna, branch("api", "shop"))
		_, err := p.ops.RunJob(t.Context(), agent, "shop", core.RunJobRequest{Component: "e2e"})
		refused(t, err, core.ReasonForbidden)
		run := ok[core.JobRun](t)(p.ops.RunJob(t.Context(), anna, "shop", core.RunJobRequest{Component: "e2e", Params: map[string]string{"GREP": "cart"}}))
		time.Sleep(time.Minute)
		run = ok[core.JobRun](t)(p.ops.JobRun(t.Context(), ben, "shop", run.ID))
		if run.State != "succeeded" || run.Actor != "user:anna@test" {
			t.Errorf("run %+v", run)
		}
		name, content, err := p.ops.JobReport(t.Context(), ben, "shop", run.ID)
		if err != nil || name != "junit.xml" || string(content) != "param=cart" {
			t.Errorf("report %s %q %v", name, content, err)
		}
		file, err := p.ops.ReportFile(t.Context(), ben, "shop", run.ID, "junit.xml")
		if err != nil || string(file) != "param=cart" {
			t.Errorf("file %q %v", file, err)
		}
		_, err = p.ops.ReportFile(t.Context(), ben, "shop", run.ID, "../junit.xml")
		refused(t, err, core.ReasonNotFound)
		_, err = p.ops.ReportFile(t.Context(), core.Identity{}, "shop", run.ID, "junit.xml")
		refused(t, err, core.ReasonUnauthorized)
		if st := p.describe(anna, "shop"); st.Components["e2e"].State != "succeeded" {
			t.Errorf("e2e %+v", st.Components["e2e"])
		}
		p.Push("web", "x", nil)
		p.up(ben, branch("web", "x"))
		_, err = p.ops.JobRun(t.Context(), ben, "x", run.ID)
		refused(t, err, core.ReasonNotFound)
	})
}

func TestAsleepIsNotStopped(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "shop", nil)
		id := p.up(anna, branch("api", "shop"))
		end := func() {
			t.Helper()
			if err := p.ops.End(t.Context(), id, core.GoalStopped, func(core.Environment) bool { return true }); err != nil {
				t.Fatal(err)
			}
		}
		end()
		if !p.describe(anna, "shop").Asleep {
			t.Error("an idle environment is not asleep")
		}
		ok[core.ChangeResult](t)(p.ops.Stop(t.Context(), anna, "shop", false))
		if p.describe(anna, "shop").Asleep {
			t.Error("asleep although a person stopped it")
		}
		ok[core.ChangeResult](t)(p.ops.Start(t.Context(), anna, "shop", false))
		if p.describe(anna, "shop").Asleep {
			t.Error("asleep while it runs")
		}
	})
}

func TestEventsReplayAndFollow(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "shop", nil)
		id := p.up(anna, branch("api", "shop"))
		stored := ok[[]core.Event](t)(p.Store.Events(t.Context(), id, 0, 0))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		events := ok[<-chan core.Event](t)(p.ops.Events(ctx, ben, "shop", stored[1].Seq))
		for _, want := range stored[2:] {
			if got := <-events; got.Seq != want.Seq {
				t.Fatalf("replayed %d, want %d", got.Seq, want.Seq)
			}
		}
		ok[core.ChangeResult](t)(p.ops.Stop(t.Context(), anna, "shop", false))
		if got := <-events; got.Message != "Stopped" || got.Actor != "user:anna@test" {
			t.Errorf("followed %+v", got)
		}
		cancel()
		for range events {
		}
	})
}

// bento up ends the dismissal also when only the branch describes the component
// and the environment is older than the branch.
func TestUpWithANewComponentEndsTheDismissal(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "a", map[string]string{".bento/extra.yaml": "kind: service\nimage: reg.test/p/extra\nneeds: {}\n"})
		key := p.pr("api", 1, anna, "a", "[env:other]")
		p.poll()
		ok[core.ChangeResult](t)(p.ops.Destroy(t.Context(), anna, "other", core.ConfirmRequest{Confirm: true}))
		p.poll()
		p.create(anna, core.CreateRequest{Name: "shop"})
		res := p.create(anna, core.CreateRequest{Name: "shop", Join: true, Overrides: map[string]core.Override{"extra": {Ref: "a"}}})
		if r := ok[core.PRRecord](t)(p.Store.PRRecord(t.Context(), key)); r.Dismissed || res.Revision != 2 {
			t.Errorf("record %+v after %+v", r, res)
		}
	})
}

func TestARefusedRedeployDoesNotSkipJobsLater(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		id := p.up(anna, core.CreateRequest{Name: "shop"})
		_, err := p.ops.Redeploy(t.Context(), anna, "shop", core.RedeployRequest{Component: "typo", SkipJobWait: true})
		refused(t, err, core.ReasonNotFound)
		p.JobTakes("e2e", 10*time.Minute)
		ok[core.JobRun](t)(p.ops.RunJob(t.Context(), anna, "shop", core.RunJobRequest{Component: "e2e"}))
		before := p.Hosts["h1"].Instances(id)["web"]
		redeploy := func(req core.RedeployRequest) {
			t.Helper()
			req.Component = "web"
			ok[core.ChangeResult](t)(p.ops.Redeploy(t.Context(), anna, "shop", req))
			time.Sleep(3 * time.Minute)
		}
		if redeploy(core.RedeployRequest{}); p.Hosts["h1"].Instances(id)["web"] != before {
			t.Error("the container was replaced under the job")
		}
		if redeploy(core.RedeployRequest{SkipJobWait: true}); p.Hosts["h1"].Instances(id)["web"] == before {
			t.Error("skip_job_wait does not count")
		}
	})
}

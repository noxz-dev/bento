package control_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"bento/internal/core"
)

func pulls(keys ...core.PRKey) core.CreateRequest { return core.CreateRequest{PullRequests: keys} }

func (p *platform) list(by core.Identity) core.PullRequestsView {
	p.t.Helper()
	return ok[core.PullRequestsView](p.t)(p.ops.PullRequests(p.t.Context(), by))
}

// listed finds a pull request in the list.
func (p *platform) listed(by core.Identity, key core.PRKey) core.PullRequestView {
	p.t.Helper()
	all := p.list(by).PullRequests
	i := slices.IndexFunc(all, func(v core.PullRequestView) bool { return v.PRKey == key })
	if i < 0 {
		p.t.Fatalf("%s is not listed", key)
	}
	return all[i]
}

func (p *platform) holds(id core.EnvID, key core.PRKey) bool {
	_, in := p.Env(id).Layers.Members[key.String()]
	return in
}

func TestTheListShowsWhereEachPullRequestIs(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		if v := p.list(anna); len(v.PullRequests) != 0 || !v.ReadAt.IsZero() || len(v.Unread) == 0 {
			t.Fatalf("before the first poll: %+v", v)
		}
		p.Push("api", "feature/shop", nil)
		p.Push("web", "feature/card", nil)
		tagged := p.pr("api", 1, anna, "feature/shop", "[env] Shop")
		free := p.pr("web", 2, ben, "feature/card", "Card form")
		p.poll()
		p.ready(p.named("shop").ID)

		v := p.list(anna)
		if len(v.PullRequests) != 2 || v.PullRequests[0].PRKey != free || v.ReadAt.IsZero() || len(v.Unread) != 0 {
			t.Fatalf("%+v", v)
		}
		got := p.listed(anna, tagged)
		if got.Environment == nil || got.Environment.Name != "shop" || got.Environment.State != core.StateReady || got.Environment.JoinedBy != core.JoinedByTag || got.Asks != "shop" || !got.Mine {
			t.Errorf("the tagged one: %+v %+v", got, got.Environment)
		}
		if got.Build != "ready" || !slices.Contains(got.Components, "api") {
			t.Errorf("build %q, components %v", got.Build, got.Components)
		}
		if got := p.listed(anna, free); got.Environment != nil || got.Mine || got.Asks != "" || got.Build != "" {
			t.Errorf("the free one: %+v", got)
		}
	})
}

func TestAnEnvironmentFromChosenPullRequests(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		api, web := p.Push("api", "feature/shop", nil), p.Push("web", "feature/card", nil)
		one := p.pr("api", 1, anna, "feature/shop", "Shop")
		two := p.pr("web", 2, ben, "feature/card", "Card form")
		p.poll()

		dry := pulls(one, two)
		dry.DryRun = true
		plan := p.create(cara, dry)
		if len(plan.Plan.Actions) == 0 || p.listed(cara, one).Environment != nil {
			t.Fatalf("the preview: %+v", plan)
		}
		res := p.create(cara, pulls(one, two))
		if res.Name != plan.Name {
			t.Errorf("created %s, and the preview said %s", res.Name, plan.Name)
		}
		e := p.ready(res.ID)
		if e.ExpiresAt != nil || !e.Creator.Same(cara) {
			t.Errorf("expires %v, created by %v", e.ExpiresAt, e.Creator)
		}
		if running := p.Hosts["h1"].Running(res.ID); running["api"] != api || running["web"] != web {
			t.Errorf("it runs %v", running)
		}
		if again := p.create(cara, pulls(one, two)); again.ID != res.ID || again.Changed {
			t.Errorf("repeating it: %+v", again)
		}
		p.poll()
		if !p.holds(res.ID, one) || !p.holds(res.ID, two) {
			t.Error("a poll took them out")
		}
		// It follows the pull requests.
		api = p.Push("api", "feature/shop", nil)
		p.pr("api", 1, anna, "feature/shop", "Shop")
		p.poll()
		p.ready(res.ID)
		if p.Hosts["h1"].Running(res.ID)["api"] != api {
			t.Error("it does not follow a push")
		}
	})
}

func TestOnePullRequestNamesTheEnvironmentAfterItsBranch(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "feature/shop", nil)
		p.Push("web", "bugfix/shop", nil)
		p.Push("worker", "feature/pay", nil)
		if res := p.create(anna, pulls(p.pr("api", 1, anna, "feature/shop", "Shop"))); res.Name != "shop" {
			t.Errorf("named %s", res.Name)
		}
		if res := p.create(anna, pulls(p.pr("web", 2, anna, "bugfix/shop", "Fix"))); res.Name == "shop" {
			t.Error("another branch with the same last part joined it")
		}
	})
}

func TestWhatCannotBeChosen(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		for _, b := range []string{"a", "b", "c"} {
			p.Push("api", b, nil)
			p.Push("web", b, nil)
		}
		a, b := p.pr("api", 1, anna, "a", "First"), p.pr("api", 2, anna, "b", "Second")
		tagged := p.pr("web", 3, anna, "c", "[env:beta] Third")
		ctx := t.Context()

		_, err := p.ops.Create(ctx, anna, pulls(a, b))
		refused(t, err, core.ReasonTagConflict)
		_, err = p.ops.Create(ctx, anna, pulls(core.PRKey{Repo: "nothing", Number: 1}))
		refused(t, err, core.ReasonInvalidRequest)
		wrong := pulls(tagged)
		wrong.Name = "alpha"
		_, err = p.ops.Create(ctx, anna, wrong)
		refused(t, err, core.ReasonTagConflict)
		// The title names it, also for the ones chosen with it.
		if res := p.create(anna, pulls(a, tagged)); res.Name != "beta" {
			t.Errorf("named %s", res.Name)
		}
		// An agent takes nothing out of an environment of somebody else.
		_, err = p.ops.Create(ctx, agent, pulls(a))
		refused(t, err, core.ReasonForbidden)
	})
}

func TestChosenPullRequestsMoveAndJoin(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "shop", nil)
		p.Push("web", "card", nil)
		one, two := p.pr("api", 1, anna, "shop", "Shop"), p.pr("web", 2, ben, "card", "Card")
		first := p.up(anna, pulls(one))
		second := p.up(ben, pulls(two))
		both := pulls(one, two)
		both.Name, both.Join = p.Env(first).Name, true
		p.create(anna, both)
		p.poll()
		if !p.holds(first, one) || !p.holds(first, two) || p.holds(second, two) {
			t.Error("the second one did not move")
		}
	})
}

func TestTakingAPullRequestOut(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "shop", nil)
		p.Push("web", "shop", nil)
		one, two := p.pr("api", 1, anna, "shop", "[env:shop] Shop"), p.pr("web", 2, ben, "shop", "Card")
		p.poll()
		id := p.named("shop").ID
		ok[core.ChangeResult](t)(p.ops.JoinPullRequest(t.Context(), anna, "shop", two, false))
		p.ready(id)
		leave := func(by core.Identity, key core.PRKey, dry bool) error {
			_, err := p.ops.LeavePullRequest(t.Context(), by, "shop", key, dry)
			return err
		}
		refused(t, leave(agent, one, false), core.ReasonForbidden)
		if err := leave(ben, one, true); err != nil || !p.holds(id, one) {
			t.Fatalf("a dry run: %v", err)
		}
		for _, key := range []core.PRKey{one, two} {
			if err := leave(ben, key, false); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Minute)
			p.poll()
			if v := p.listed(ben, key); p.holds(id, key) || v.Environment != nil || !v.Dismissed {
				t.Errorf("%s came back: %+v", key, v)
			}
		}
		refused(t, leave(ben, two, false), core.ReasonNotFound)
		// Choosing it again is a new action, although its tag did not change.
		if res := p.create(anna, pulls(one)); res.ID != id {
			t.Errorf("it went to %s", res.Name)
		}
		p.poll()
		if !p.holds(id, one) || p.listed(anna, one).Dismissed {
			t.Error("it did not come back")
		}
	})
}

// Between the move and the next poll, the old environment still has the member.
func TestTakingOneOutOfWhereItWasLeavesItWhereItIs(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "a", nil)
		key := p.pr("api", 1, anna, "a", "Pay by card")
		one, two := p.up(anna, pulls(key)), p.up(ben, core.CreateRequest{Name: "two"})
		ok[core.ChangeResult](t)(p.ops.JoinPullRequest(t.Context(), anna, "two", key, false))
		ok[core.ChangeResult](t)(p.ops.LeavePullRequest(t.Context(), anna, string(one), key, false))
		p.poll()
		if p.holds(one, key) || !p.holds(two, key) || p.listed(anna, key).Dismissed {
			t.Errorf("record %+v", ok[core.PRRecord](t)(p.Store.PRRecord(t.Context(), key)))
		}
	})
}

func TestTakingOneOutSettlesAConflict(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "a", nil)
		p.Push("api", "b", nil)
		one := p.pr("api", 1, anna, "a", "[env:shop] One")
		p.poll()
		id := p.named("shop").ID
		two := p.pr("api", 2, ben, "b", "[env:shop] Two")
		p.poll()
		if p.Env(id).Conflict == "" {
			t.Fatal("no conflict")
		}
		ok[core.ChangeResult](t)(p.ops.LeavePullRequest(t.Context(), anna, "shop", two, false))
		p.poll()
		if e := p.Env(id); e.Conflict != "" || !p.holds(id, one) || p.holds(id, two) {
			t.Errorf("conflict %q, members %v", e.Conflict, e.Layers.Members)
		}
	})
}

func TestDestroyedPullRequestsCanBeChosenAgain(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "shop", nil)
		key := p.pr("api", 1, anna, "shop", "[env] Shop")
		p.poll()
		first := p.named("shop").ID
		p.ready(first)
		ok[core.ChangeResult](t)(p.ops.Destroy(t.Context(), anna, "shop", core.ConfirmRequest{Confirm: true}))
		p.Await(first, 10*time.Minute, core.StateDestroyed)
		p.poll()
		if !p.listed(anna, key).Dismissed {
			t.Fatal("it is not dismissed")
		}
		res := p.create(anna, pulls(key))
		p.poll()
		if res.Name != "shop" || res.ID == first || !p.holds(res.ID, key) {
			t.Errorf("%+v", res)
		}
	})
}

// A command that was written before the click counts as before it, also when
// no pass had read it by then.
func TestAClickWinsOverACommandFromBefore(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("web", "b", nil)
		key := p.pr("web", 1, ben, "b", "Card")
		id := p.create(anna, core.CreateRequest{Name: "shop"}).ID
		p.poll()
		author := core.GitUser{ID: "DOM\\" + ben.Name, Email: ben.ID, Name: ben.Name}
		p.Git.Comment(key, author, "/bento leave")
		time.Sleep(2 * time.Second)
		ok[core.ChangeResult](t)(p.ops.JoinPullRequest(t.Context(), anna, "shop", key, false))
		if p.poll(); !p.holds(id, key) {
			t.Fatal("a comment from before the click took it out")
		}
		if r := p.Git.Replies[key]; len(r) != 1 || !strings.Contains(r[0], "`shop`") {
			t.Errorf("the replies are %q", r)
		}
		time.Sleep(2 * time.Second)
		p.Git.Comment(key, author, "/bento leave")
		if p.poll(); p.holds(id, key) {
			t.Error("a command from after the click does not count")
		}
	})
}

func TestRedeployByCommentLeavesOutOnDemandJobs(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("jobs", "a", nil)
		key := p.pr("jobs", 1, anna, "a", "[env:shop]")
		p.poll()
		id := p.named("shop").ID
		p.ready(id)
		p.Git.Comment(key, core.GitUser{ID: "DOM\\" + anna.Name, Email: anna.ID, Name: anna.Name}, "/bento redeploy")
		p.poll()
		if e := p.Env(id); e.Redeploy["seed"] != 1 || e.Redeploy["e2e"] != 0 {
			t.Errorf("redeploys %v, and the replies are %q", e.Redeploy, p.Git.Replies[key])
		}
	})
}

// The lifetime that was set through the API ended while the pull request kept
// the environment alive.
func TestTheLastPullRequestLeavesAGracePeriod(t *testing.T) {
	for name, leave := range map[string]func(p *platform, key core.PRKey){
		"loses its tag": func(p *platform, key core.PRKey) { p.pr("api", 1, anna, "a", "Shop") },
		"is abandoned": func(p *platform, key core.PRKey) {
			p.Git.OpenPR(core.PullRequest{PRKey: key, Title: "[env:shop]", SourceBranch: "a", State: core.PRAbandoned})
		},
		"is merged": func(p *platform, key core.PRKey) {
			p.Git.OpenPR(core.PullRequest{PRKey: key, Title: "[env:shop]", SourceBranch: "a", State: core.PRCompleted, MergeCommit: p.Push("api", "main", nil)})
		},
		"is taken out": func(p *platform, key core.PRKey) {
			ok[core.ChangeResult](p.t)(p.ops.LeavePullRequest(p.t.Context(), anna, "shop", key, false))
		},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, p *platform) {
				id := p.up(anna, core.CreateRequest{Name: "shop", Lifetime: core.Duration(time.Hour)})
				p.Push("api", "a", nil)
				key := p.pr("api", 1, anna, "a", "[env:shop]")
				p.poll()
				time.Sleep(2 * time.Hour)
				h := p.hygiene()
				goal := func() core.Goal {
					if err := h.Lifetimes(t.Context()); err != nil {
						t.Fatal(err)
					}
					return p.Env(id).Goal
				}
				if goal() == core.GoalDestroyed {
					t.Fatal("destroyed with an open pull request")
				}
				leave(p, key)
				p.poll()
				if p.holds(id, key) {
					t.Fatal("the pull request is still in it")
				}
				if goal() == core.GoalDestroyed {
					t.Fatal("destroyed at once")
				}
				time.Sleep(29 * time.Minute)
				if goal() == core.GoalDestroyed {
					t.Error("destroyed within the grace period")
				}
				time.Sleep(2 * time.Minute)
				if goal() != core.GoalDestroyed {
					t.Error("it outlives the grace period")
				}
			})
		})
	}
}

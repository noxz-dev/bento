package control_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/hygiene"
)

// failing breaks writes to one environment.
type failing struct {
	core.Store
	id core.EnvID
}

func (f *failing) UpdateEnvironment(ctx context.Context, id core.EnvID, fn func(*core.Environment) (*core.Revision, []core.Event, error)) (core.Environment, error) {
	if id == f.id {
		return core.Environment{}, errors.New("the process ended here")
	}
	return f.Store.UpdateEnvironment(ctx, id, fn)
}

// meddle puts a store between the control process and its data.
func (p *platform) meddle(wrap func(core.Store) core.Store) {
	p.Stop()
	p.Store = wrap(p.Store)
	p.start()
}

func TestAnInterruptedChangeOfTheAllowedCallsIsFinished(t *testing.T) {
	for name, remove := range map[string]bool{"allow": false, "revoke": true} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, p *platform) {
				f := &failing{}
				p.meddle(func(s core.Store) core.Store { f.Store = s; return f })
				id := p.up(anna, core.CreateRequest{Name: "shop"})
				req := core.EgressRequest{Component: "api", Host: "pay.example.test", Port: 443}
				if remove {
					if err := p.ops.AllowEgress(t.Context(), root, req); err != nil {
						t.Fatal(err)
					}
					p.ready(id)
					req.Remove = true
				}
				gate := func() string { return p.Hosts["h1"].Instances(id)[core.GateService] }
				before := gate()
				f.id = id
				if err := p.ops.AllowEgress(t.Context(), root, req); err == nil {
					t.Fatal("the failure is not reported")
				}
				f.id = ""
				if err := p.ops.AllowEgress(t.Context(), root, req); err != nil {
					t.Fatalf("the repetition: %v", err)
				}
				p.ready(id)
				after := gate()
				if after == before {
					t.Error("the gate still has the old list")
				}
				err := p.ops.AllowEgress(t.Context(), root, req)
				if remove {
					refused(t, err, core.ReasonNotFound)
				} else if err != nil {
					t.Error(err)
				}
				if p.ready(id); gate() != after {
					t.Error("a repetition without a difference replaced the gate")
				}
			})
		})
	}
}

// meddling runs something when the control service next reads a revision, which
// it does between looking at an environment and writing it.
type meddling struct {
	core.Store
	before func()
}

type watched struct{} // context key of the calls to meddle with

func (m *meddling) Revision(ctx context.Context, id core.EnvID, number int) (core.Revision, error) {
	if ctx.Value(watched{}) != nil && m.before != nil { // the workers call too, and must not look at it
		do := m.before
		m.before = nil
		do()
	}
	return m.Store.Revision(ctx, id, number)
}

// The system decides to end an environment, and at that moment somebody needs it.
func TestTheSystemEndsOnlyWhatIsStillOver(t *testing.T) {
	for name, tt := range map[string]struct {
		wait time.Duration
		save func(p *platform, id core.EnvID)
		want core.Goal
	}{
		"nobody acts": {wait: 25 * time.Hour, save: func(*platform, core.EnvID) {}, want: core.GoalDestroyed},
		"extended": {wait: 25 * time.Hour, want: core.GoalRunning, save: func(p *platform, id core.EnvID) {
			ok[core.ChangeResult](p.t)(p.ops.Extend(p.t.Context(), anna, "shop", core.Duration(24*time.Hour), false))
		}},
		"joined": {wait: 25 * time.Hour, want: core.GoalRunning, save: func(p *platform, id core.EnvID) {
			key := p.pr("web", 7, anna, "main", "Card form")
			ok[core.ChangeResult](p.t)(p.ops.JoinPullRequest(p.t.Context(), anna, "shop", key, false))
		}},
		"used": {wait: 5 * time.Hour, want: core.GoalRunning, save: func(p *platform, id core.EnvID) {
			_, err := p.Store.(*meddling).Store.UpdateEnvironment(p.t.Context(), id, func(e *core.Environment) (*core.Revision, []core.Event, error) {
				e.LastUsed = time.Now()
				return nil, nil, nil
			})
			if err != nil {
				p.t.Error(err)
			}
		}},
		"idle": {wait: 5 * time.Hour, want: core.GoalStopped, save: func(*platform, core.EnvID) {}},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, p *platform) {
				m := &meddling{}
				p.meddle(func(s core.Store) core.Store { m.Store = s; return m })
				id := p.up(anna, core.CreateRequest{Name: "shop", Lifetime: core.Duration(24 * time.Hour)})
				time.Sleep(tt.wait)
				h := p.hygiene()
				m.before = func() { tt.save(p, id) }
				if err := h.Lifetimes(context.WithValue(t.Context(), watched{}, true)); err != nil {
					t.Fatal(err)
				}
				if m.before != nil {
					t.Fatal("nothing was decided")
				}
				if e := p.Env(id); e.Goal != tt.want {
					t.Errorf("the goal is %s, want %s", e.Goal, tt.want)
				}
			})
		})
	}
}

// hygiene looks after the environments whenever a test asks it to.
func (p *platform) hygiene() *hygiene.Hygiene {
	h := hygiene.New(hygiene.Deps{
		Store: p.Store, Pool: p.World, Control: p.ops, Reconciler: p.manager, Resolver: p.Resolver, Drivers: p.Drivers(), Blobs: p.Blobs,
		Notifier: silent{}, Config: func() *config.Config { return p.Config }, Central: p.Central, Rand: p.Rand, Log: p.Logger(),
	})
	p.ops.UseHygiene(h)
	return h
}

type silent struct{}

func (silent) Notify(context.Context, core.Notification) error { return nil }

// A pull request that a click once meant for one environment is in another by its tag.
func TestADestroyLeavesTheMembersOfOthersAlone(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "a", nil)
		key := p.pr("api", 1, anna, "a", "[env:beta]")
		p.poll()
		beta := p.named("beta").ID
		scratch := p.create(ben, core.CreateRequest{Name: "scratch"}).ID
		if err := p.Store.UpdatePRRecord(t.Context(), key, func(r *core.PRRecord) { r.StoreJoin = scratch }); err != nil {
			t.Fatal(err)
		}
		ok[core.ChangeResult](t)(p.ops.Destroy(t.Context(), ben, "scratch", core.ConfirmRequest{Confirm: true}))
		p.poll()
		if e := p.Env(beta); e.Layers.Members[key.String()].Number != 1 {
			t.Errorf("beta lost its member: %+v", e.Layers.Members)
		}
		if r := ok[core.PRRecord](t)(p.Store.PRRecord(t.Context(), key)); r.Env != beta || r.Dismissed {
			t.Errorf("record %+v", r)
		}
	})
}

// asked counts the pull requests that the Git host was asked for.
type asked struct {
	core.Provider
	n int
}

func (a *asked) GetPullRequest(ctx context.Context, key core.PRKey) (core.PullRequest, error) {
	a.n++
	return a.Provider.GetPullRequest(ctx, key)
}

func TestWhoMayMoveAPullRequest(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "a", nil)
		key := p.pr("api", 1, anna, "a", "Pay by card")
		join := func(by core.Identity, env string) error {
			_, err := p.ops.JoinPullRequest(t.Context(), by, env, key, false)
			return err
		}
		p.create(anna, core.CreateRequest{Name: "one"})
		p.create(ben, core.CreateRequest{Name: "two"})
		p.create(anna, core.CreateRequest{Name: "three"})
		if err := join(ben, "two"); err != nil {
			t.Fatalf("a free pull request: %v", err)
		}
		if err := join(anna, "one"); err != nil {
			t.Fatalf("the author moves it: %v", err)
		}
		p.create(agent, core.CreateRequest{Name: "bot"})
		refused(t, join(agent, "bot"), core.ReasonForbidden) // it would leave an environment of people
		if _, in := p.named("one").Layers.Members[key.String()]; !in {
			t.Error("the agent pulled it out")
		}
		if err := join(ben, "bot"); err != nil {
			t.Errorf("another person moves it: %v", err)
		}
		refused(t, join(agent, "two"), core.ReasonForbidden)

		a := &asked{Provider: p.ops.Provider}
		p.ops.Provider = a
		_, err := p.ops.JoinPullRequest(t.Context(), ben, "two", core.PRKey{Repo: "payroll", Number: 1}, false)
		if refused(t, err, core.ReasonInvalidRequest); a.n != 0 {
			t.Error("the Git host was asked about a repository that is not in the catalog")
		}
	})
}

func TestAnAgentCannotStartByJoining(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "shop", nil)
		id := p.up(anna, branch("api", "shop"))
		ends := *p.Env(id).ExpiresAt
		again := func() { // the branch that anna chose already
			t.Helper()
			for _, req := range []core.CreateRequest{{Name: "shop", Join: true}, branch("api", "shop")} {
				_, err := p.ops.Create(t.Context(), agent, req)
				refused(t, err, core.ReasonForbidden)
			}
		}
		ok[core.ChangeResult](t)(p.ops.Stop(t.Context(), anna, "shop", false))
		p.Await(id, time.Minute, core.StateStopped)
		again()
		if e := p.Env(id); e.Goal != core.GoalStopped || !e.ExpiresAt.Equal(ends) {
			t.Errorf("goal %s", e.Goal)
		}
		// A person may.
		p.create(ben, branch("api", "shop"))
		p.ready(id)
	})
}

func TestAnMCPAgentBelongsToItsPerson(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		create := func(by core.Identity, id, responsible string) error {
			_, err := p.ops.CreateToken(t.Context(), by, core.TokenRequest{Kind: core.IdentityAgent, ID: id, Responsible: responsible})
			return err
		}
		refused(t, create(ben, "mcp-anna@test", ""), core.ReasonForbidden)
		refused(t, create(root, "mcp-anna@test", ben.ID), core.ReasonForbidden)
		if err := create(anna, "mcp-anna@test", ""); err != nil {
			t.Error(err)
		}
		if err := create(root, "mcp-ben@test", ben.ID); err != nil {
			t.Error(err)
		}
		_, err := p.ops.CreateToken(t.Context(), root, core.TokenRequest{Kind: core.IdentityRunner, Platform: true})
		refused(t, err, core.ReasonInvalidRequest)
	})
}

func TestARollbackThatReplacesDataAsks(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		id := p.up(anna, core.CreateRequest{Name: "shop"})
		ok[core.ChangeResult](t)(p.ops.Update(t.Context(), anna, "shop", core.UpdateRequest{Dependencies: map[string]core.Mode{"postgres": core.ModeDedicated}, Confirm: true}))
		p.ready(id)
		_, err := p.ops.Rollback(t.Context(), anna, "shop", 1, core.ConfirmRequest{})
		refused(t, err, core.ReasonConfirmNeeded)
		if res := ok[core.ChangeResult](t)(p.ops.Rollback(t.Context(), anna, "shop", 1, core.ConfirmRequest{DryRun: true})); !res.Changed {
			t.Errorf("dry run %+v", res)
		}
		if p.Env(id).Revision != 2 {
			t.Error("rolled back without a confirmation")
		}
		ok[core.ChangeResult](t)(p.ops.Rollback(t.Context(), anna, "shop", 1, core.ConfirmRequest{Confirm: true}))
		p.ready(id)
		p.Push("api", "x", nil)
		ok[core.ChangeResult](t)(p.ops.Update(t.Context(), anna, "shop", core.UpdateRequest{Set: map[string]core.Override{"api": {Ref: "x"}}}))
		ok[core.ChangeResult](t)(p.ops.Rollback(t.Context(), anna, "shop", 3, core.ConfirmRequest{})) // the same modes
	})
}

func TestAChangedSecretReachesWhatUsesIt(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		web := p.Cat.Components["web"]
		web.Config = map[string]string{"KEY": "key={{ secret.payment-key }}"}
		p.SetComponent("web", web)
		poked := 0
		p.ops.PokePlatform = func() { poked++ }
		set := func(value string) {
			t.Helper()
			if err := p.ops.SetSecret(t.Context(), root, "payment-key", core.SecretRequest{Value: value, Grants: []string{"web"}}); err != nil {
				t.Fatal(err)
			}
		}
		set("first-value")
		id := p.up(anna, core.CreateRequest{Name: "shop"})
		asleep := p.up(anna, core.CreateRequest{Name: "asleep"})
		ok[core.ChangeResult](t)(p.ops.Stop(t.Context(), anna, "asleep", false))
		p.Await(asleep, time.Minute, core.StateStopped)
		time.Sleep(time.Hour)
		before, used := p.Hosts["h1"].Instances(id), p.Env(id).LastUsed

		set("second-value")
		e := p.ready(id)
		after := p.Hosts["h1"].Instances(id)
		if after["web"] == before["web"] || after["api"] != before["api"] {
			t.Errorf("containers before %v, after %v", before, after)
		}
		if !e.LastUsed.Equal(used) || e.Revision != 1 {
			t.Errorf("it counts as use by a person: %s, revision %d", e.LastUsed, e.Revision)
		}
		if e := p.Env(asleep); e.Goal != core.GoalStopped {
			t.Error("the stopped environment was started")
		}
		if poked != 2 {
			t.Errorf("the platform was told %d times", poked)
		}
		if err := p.ops.DeleteSecret(t.Context(), root, "payment-key"); err != nil {
			t.Fatal(err)
		}
		if e := p.Await(id, 10*time.Minute, core.StateFailed); e.Problem.Reason != core.ReasonSecretMissing || poked != 3 {
			t.Errorf("after the secret is gone: %+v, told %d times", e.Problem, poked)
		}
		set("third-value")
		p.ready(id)
	})
}

// needsReports is the api on a branch that uses one more server.
const needsReports = `
kind: service
image: reg.test/p/api
health: { http: /health, port: 8080, timeout: 60s }
expose: { name: api, port: 8080 }
needs: { postgres: { databases: [app] }, rabbitmq: {}, reports: { databases: [r] } }
config: { POSTGRES_DB_URL: "{{ postgres.app.url }}", RABBIT: "{{ rabbitmq.url }}", REPORTS: "{{ reports.r.url }}" }
`

func (p *platform) reports() {
	d := p.Cat.Dependencies["postgres"]
	d.Name, d.Ports = "reports", []int{5433}
	p.SetDependency("reports", d)
	p.Push("api", "reports", map[string]string{".bento/api.yaml": needsReports})
}

func (p *platform) dropped() bool {
	return slices.ContainsFunc(p.Log(), func(op string) bool { return op == "reset" || op == "drop" })
}

// The data of a dependency that a revision does not need stays, and so does its
// mode. Otherwise the next change that needs it would replace the data unasked.
func TestARollbackKeepsTheDataThatItDoesNotNeed(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.reports()
		id := p.up(anna, core.CreateRequest{Name: "shop"})
		with := core.UpdateRequest{Set: map[string]core.Override{"api": {Ref: "reports"}}}
		first := with
		first.Dependencies, first.Confirm = map[string]core.Mode{"reports": core.ModeDedicated}, true
		ok[core.ChangeResult](t)(p.ops.Update(t.Context(), anna, "shop", first))
		p.ready(id)
		p.Log()
		if res := ok[core.ChangeResult](t)(p.ops.Rollback(t.Context(), anna, "shop", 1, core.ConfirmRequest{})); res.Plan.Destructive {
			t.Errorf("plan %+v", res.Plan)
		}
		p.ready(id)
		if res := ok[core.ChangeResult](t)(p.ops.Update(t.Context(), anna, "shop", with)); res.Plan.Destructive {
			t.Errorf("plan %+v", res.Plan)
		}
		p.ready(id)
		if p.dropped() {
			t.Error("the data on the dedicated server was dropped")
		}
	})
}

// A mode that was asked for and never provisioned has replaced nothing yet.
func TestARollbackOfAModeThatNeverCameNeedsNoConfirmation(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		id := p.up(anna, core.CreateRequest{Name: "shop"})
		p.Git.Commit("api", "slow", nil) // without an image
		ok[core.ChangeResult](t)(p.ops.Update(t.Context(), anna, "shop", core.UpdateRequest{
			Set: map[string]core.Override{"api": {Ref: "slow"}}, Dependencies: map[string]core.Mode{"postgres": core.ModeDedicated}, Confirm: true,
		}))
		time.Sleep(time.Minute)
		p.Log()
		if res := ok[core.ChangeResult](t)(p.ops.Rollback(t.Context(), anna, "shop", 1, core.ConfirmRequest{})); res.Plan.Destructive {
			t.Errorf("plan %+v", res.Plan)
		}
		if p.ready(id); p.dropped() {
			t.Error("the data was dropped")
		}
	})
}

func TestARollbackAsksForWhatItsPlanDeletes(t *testing.T) {
	// asks expects that a rollback to the first revision deletes data, also when
	// the environment is stopped and does so with the next start.
	asks := func(t *testing.T, p *platform, id core.EnvID) {
		t.Helper()
		for _, stopped := range []bool{false, true} {
			if stopped {
				ok[core.ChangeResult](t)(p.ops.Stop(t.Context(), anna, "shop", false))
				p.Await(id, time.Minute, core.StateStopped)
			}
			before := p.Env(id).Revision
			_, err := p.ops.Rollback(t.Context(), anna, "shop", 1, core.ConfirmRequest{})
			refused(t, err, core.ReasonConfirmNeeded)
			if res := ok[core.ChangeResult](t)(p.ops.Rollback(t.Context(), anna, "shop", 1, core.ConfirmRequest{DryRun: true})); !res.Plan.Destructive || res.Plan.DataEffect == "" {
				t.Errorf("stopped %t: plan %+v", stopped, res.Plan)
			}
			if p.Env(id).Revision != before {
				t.Error("rolled back without a confirmation")
			}
		}
		ok[core.ChangeResult](t)(p.ops.Rollback(t.Context(), anna, "shop", 1, core.ConfirmRequest{Confirm: true}))
	}
	t.Run("a mode from before the last revision", func(t *testing.T) {
		bubble(t, func(t *testing.T, p *platform) {
			p.reports()
			id := p.up(anna, core.CreateRequest{Name: "shop", Overrides: map[string]core.Override{"api": {Ref: "reports"}}})
			ok[core.ChangeResult](t)(p.ops.Update(t.Context(), anna, "shop", core.UpdateRequest{Dependencies: map[string]core.Mode{"reports": core.ModeDedicated}, Confirm: true}))
			p.ready(id)
			ok[core.ChangeResult](t)(p.ops.Update(t.Context(), anna, "shop", core.UpdateRequest{Remove: []string{"api"}}))
			p.ready(id)
			asks(t, p, id)
		})
	})
	t.Run("a migration", func(t *testing.T) {
		bubble(t, func(t *testing.T, p *platform) {
			p.Push("migrator", "more", map[string]string{"db/9.sql": "create table more ()"})
			reset := "reset"
			id := p.up(anna, core.CreateRequest{Name: "shop", Policy: &core.PolicyPatch{OnSchemaConflict: &reset}})
			ok[core.ChangeResult](t)(p.ops.Update(t.Context(), anna, "shop", core.UpdateRequest{Set: map[string]core.Override{"migrator": {Ref: "more"}}}))
			p.ready(id)
			asks(t, p, id)
		})
	})
	t.Run("a migration that needs an answer", func(t *testing.T) {
		bubble(t, func(t *testing.T, p *platform) {
			p.Push("migrator", "more", map[string]string{"db/9.sql": "create table more ()"})
			id := p.up(anna, core.CreateRequest{Name: "shop"})
			ok[core.ChangeResult](t)(p.ops.Update(t.Context(), anna, "shop", core.UpdateRequest{Set: map[string]core.Override{"migrator": {Ref: "more"}}}))
			p.ready(id)
			p.Log()
			ok[core.ChangeResult](t)(p.ops.Rollback(t.Context(), anna, "shop", 1, core.ConfirmRequest{}))
			time.Sleep(10 * time.Minute)
			if e := p.Env(id); p.dropped() || e.Problem == nil || e.Problem.Reason != core.ReasonDataResetRequired {
				t.Errorf("the data was dropped, or nobody is asked: %+v", e.Problem)
			}
		})
	})
}

// An agent is a token, and a person can make any number of those.
func TestTheAgentsOfAPersonShareALimit(t *testing.T) {
	bot := func(n int, person string) core.Identity {
		return core.Identity{Kind: core.IdentityAgent, ID: "bot-" + strconv.Itoa(n), Responsible: person}
	}
	bubble(t, func(t *testing.T, p *platform) {
		p.Config.Quotas.People.ChangesPerMinute, p.Config.Quotas.Agents.ChangesPerMinute = 5, 3
		p.create(anna, core.CreateRequest{Name: "shop"})
		made := 0
		for n := range 5 {
			for range 4 {
				_, err := p.ops.Redeploy(t.Context(), bot(n, anna.ID), "shop", core.RedeployRequest{})
				if core.IsReason(err, core.ReasonForbidden) {
					made++ // it was let through to the question of rights
				} else {
					refused(t, err, core.ReasonRateLimited)
				}
			}
		}
		if made != 5 {
			t.Errorf("the agents of one person made %d changes in a minute, want the 5 of a person", made)
		}
		ok[core.ChangeResult](t)(p.ops.Redeploy(t.Context(), anna, "shop", core.RedeployRequest{}))
	})
}

func TestDryRunsHaveALimitOfTheirOwn(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Config.Quotas.People.ChangesPerMinute = 5
		p.create(anna, core.CreateRequest{Name: "shop"})
		plan := func() error {
			_, err := p.ops.Redeploy(t.Context(), anna, "shop", core.RedeployRequest{DryRun: true})
			return err
		}
		n := 0
		for ; n < 100 && plan() == nil; n++ {
		}
		if n < 10 || n == 100 {
			t.Errorf("%d dry runs in a minute", n)
		}
		refused(t, plan(), core.ReasonRateLimited)
		for range 4 { // the creation was the first of five
			ok[core.ChangeResult](t)(p.ops.Redeploy(t.Context(), anna, "shop", core.RedeployRequest{}))
		}
		time.Sleep(time.Minute)
		if err := plan(); err != nil {
			t.Error(err)
		}
	})
}

// Between the move and the next poll, the old environment still has the member.
func TestADestroyLeavesAPullRequestThatMovedAway(t *testing.T) {
	for name, move := range map[string]func(p *platform, key core.PRKey) error{
		"to one that exists": func(p *platform, key core.PRKey) error {
			p.create(ben, core.CreateRequest{Name: "two"})
			return second(p.ops.JoinPullRequest(p.t.Context(), anna, "two", key, false))
		},
		"to a new one": func(p *platform, key core.PRKey) error {
			return second(p.ops.Create(p.t.Context(), anna, core.CreateRequest{Name: "two", PullRequests: []core.PRKey{key}}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, p *platform) {
				p.Push("api", "a", nil)
				key := p.pr("api", 1, anna, "a", "Pay by card")
				one := p.up(anna, core.CreateRequest{Name: "one"})
				ok[core.ChangeResult](t)(p.ops.JoinPullRequest(t.Context(), anna, "one", key, false))
				p.poll()
				if err := move(p, key); err != nil {
					t.Fatal(err)
				}
				p.Hosts["h1"].SetConnected(false) // the teardown cannot finish
				for _, when := range []string{"destroyed", "destroyed again"} {
					ok[core.ChangeResult](t)(p.ops.Destroy(t.Context(), anna, string(one), core.ConfirmRequest{Confirm: true}))
					p.poll()
					r := ok[core.PRRecord](t)(p.Store.PRRecord(t.Context(), key))
					if e := p.named("two"); r.Dismissed || r.Env != e.ID || e.Layers.Members[key.String()].Number != 1 {
						t.Errorf("%s: record %+v, members %+v", when, r, e.Layers.Members)
					}
				}
			})
		})
	}
}

func TestAnInterruptedChangeOfGrantsIsFinished(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		f := &failing{}
		p.meddle(func(s core.Store) core.Store { f.Store = s; return f })
		web := p.Cat.Components["web"]
		web.Config = map[string]string{"KEY": "{{ secret.payment-key }}"}
		p.SetComponent("web", web)
		grant := func(value string, to ...string) error {
			return p.ops.SetSecret(t.Context(), root, "payment-key", core.SecretRequest{Value: value, Grants: to})
		}
		if err := grant("first-value", "api"); err != nil {
			t.Fatal(err)
		}
		id := p.create(anna, core.CreateRequest{Name: "shop"}).ID
		p.Await(id, 10*time.Minute, core.StateFailed)
		f.id = id
		if err := grant("", "api", "web"); err == nil {
			t.Fatal("the failure is not reported")
		}
		f.id = ""
		if err := grant("", "api", "web"); err != nil {
			t.Fatal(err)
		}
		p.ready(id)
		before := p.Hosts["h1"].Instances(id)["web"]
		if err := grant("", "api", "web"); err != nil {
			t.Fatal(err)
		}
		if p.ready(id); p.Hosts["h1"].Instances(id)["web"] != before {
			t.Error("a repetition without a difference replaced the container")
		}
	})
}

// slowTokens gives two requests the time to read the tokens before one saves.
type slowTokens struct{ core.Store }

func (s slowTokens) Tokens(ctx context.Context) ([]core.Token, error) {
	all, err := s.Store.Tokens(ctx)
	time.Sleep(time.Second)
	return all, err
}

func TestOnlyOnePersonGetsANewAgentID(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.meddle(func(s core.Store) core.Store { return slowTokens{s} })
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i, by := range []core.Identity{anna, ben} {
			wg.Go(func() {
				errs[i] = second(p.ops.CreateToken(t.Context(), by, core.TokenRequest{Kind: core.IdentityAgent, ID: "bot"}))
			})
		}
		wg.Wait()
		if (errs[0] == nil) == (errs[1] == nil) {
			t.Errorf("anna: %v, ben: %v", errs[0], errs[1])
		}
	})
}

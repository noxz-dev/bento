package control_test

import (
	"context"
	"errors"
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
	if do := m.before; do != nil && ctx.Value(watched{}) != nil {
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
				h := hygiene.New(hygiene.Deps{
					Store: p.Store, Pool: p.World, Control: p.ops, Reconciler: p.manager, Resolver: p.Resolver, Drivers: p.Drivers(), Blobs: p.Blobs,
					Notifier: silent{}, Config: func() *config.Config { return p.Config }, Central: p.Central, Rand: p.Rand,
				})
				p.ops.UseHygiene(h)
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
		if _, err := p.Store.UpdatePRRecord(t.Context(), key, func(r *core.PRRecord) { r.StoreJoin = scratch }); err != nil {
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
		refused(t, join(ben, "two"), core.ReasonForbidden)
		if _, in := p.named("one").Layers.Members[key.String()]; !in {
			t.Error("ben pulled it out")
		}
		if err := join(root, "two"); err != nil {
			t.Errorf("an admin: %v", err)
		}

		a := &asked{Provider: p.ops.Provider}
		p.ops.Provider = a
		_, err := p.ops.JoinPullRequest(t.Context(), ben, "two", core.PRKey{Repo: "payroll", Number: 1}, false)
		if refused(t, err, core.ReasonInvalidRequest); a.n != 0 {
			t.Error("the Git host was asked about a repository that is not in the catalog")
		}
	})
}

func TestTheQuotaStaysWithWhoAgreedToIt(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		quota := func(who core.Identity) int { // how many more fit
			t.Helper()
			n := 0
			for ; n < 10; n++ {
				if _, err := p.ops.Create(t.Context(), who, core.CreateRequest{Name: who.ID[:3] + "-probe-" + string(rune('a'+n))}); err != nil {
					refused(t, err, core.ReasonQuotaExceeded)
					break
				}
			}
			for i := range n {
				ok[core.ChangeResult](t)(p.ops.Destroy(t.Context(), root, who.ID[:3]+"-probe-"+string(rune('a'+i)), core.ConfirmRequest{Confirm: true}))
			}
			return n
		}
		p.Config.Quotas.People.ChangesPerMinute = 1000
		p.create(anna, core.CreateRequest{Name: "shop"})
		own := func(by core.Identity, owners ...core.Identity) {
			t.Helper()
			ok[core.ChangeResult](t)(p.ops.SetOwners(t.Context(), by, "shop", owners, false))
		}
		for _, step := range []struct {
			name      string
			by        core.Identity
			owners    []core.Identity
			anna, ben int
		}{
			{"anna puts ben first", anna, []core.Identity{ben, anna}, 2, 3},
			{"anna leaves", anna, []core.Identity{ben}, 2, 3},
			{"ben takes it", ben, []core.Identity{ben}, 3, 2},
			{"an admin decides", root, []core.Identity{anna}, 2, 3},
		} {
			own(step.by, step.owners...)
			if a, b := quota(anna), quota(ben); a != step.anna || b != step.ben {
				t.Errorf("%s: room for %d and %d, want %d and %d", step.name, a, b, step.anna, step.ben)
			}
		}
	})
}

func TestAReaderCannotStartByJoining(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "shop", nil)
		id := p.up(anna, branch("api", "shop"))
		ends := *p.Env(id).ExpiresAt
		again := func() { // the branch that anna chose already
			t.Helper()
			for _, req := range []core.CreateRequest{{Name: "shop", Join: true}, branch("api", "shop")} {
				_, err := p.ops.Create(t.Context(), ben, req)
				refused(t, err, core.ReasonForbidden)
			}
		}
		ok[core.ChangeResult](t)(p.ops.Stop(t.Context(), anna, "shop", false))
		p.Await(id, time.Minute, core.StateStopped)
		again()
		if e := p.Env(id); e.Goal != core.GoalStopped || !e.ExpiresAt.Equal(ends) {
			t.Errorf("goal %s", e.Goal)
		}
		// A branch of one's own is a reason.
		p.Push("web", "shop", nil)
		p.create(ben, branch("web", "shop"))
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
		// One from before this rule does not lock out its person.
		old := core.Token{ID: "old", Hash: "x", Purpose: "agent", Identity: core.Identity{Kind: core.IdentityAgent, ID: "mcp-anna@test", Responsible: ben.ID}}
		if err := p.Store.SaveToken(t.Context(), old); err != nil {
			t.Fatal(err)
		}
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
		p.Cat.Components["web"] = web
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

package control_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"bento/internal/blob"
	"bento/internal/core"
	"bento/internal/logs"
)

// People share every environment. An agent changes only what it created.
func TestRoles(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "a", nil)
		p.Push("web", "b", nil)
		p.Push("worker", "c", nil)
		p.pr("api", 1, anna, "a", "[env:shop]")
		p.pr("web", 2, ben, "b", "[env:shop]")
		p.poll()
		p.ready(p.named("shop").ID)

		set := func(component, ref string) func(context.Context, core.Identity) error {
			return func(ctx context.Context, by core.Identity) error {
				return second(p.ops.Update(ctx, by, "shop", core.UpdateRequest{Set: map[string]core.Override{component: {Ref: ref}}, DryRun: true}))
			}
		}
		reset := "reset"
		someone := core.Identity{Kind: core.IdentityAgent, ID: "other-bot", Responsible: "cara@test"}
		for name, read := range map[string]func(core.Identity) error{
			"describe":  func(by core.Identity) error { return second(p.ops.Describe(t.Context(), by, "shop")) },
			"revisions": func(by core.Identity) error { return second(p.ops.Revisions(t.Context(), by, "shop")) },
			"logs": func(by core.Identity) error {
				return second(p.ops.Logs(t.Context(), by, "shop", core.LogsRequest{Component: "api"}))
			},
		} {
			for _, by := range []core.Identity{cara, someone} {
				if err := read(by); err != nil {
					t.Errorf("%s may not read the %s: %v", by.ID, name, err)
				}
			}
		}
		p.create(agent, core.CreateRequest{Name: "bot"})
		for _, c := range []struct {
			name string
			do   func(context.Context, core.Identity) error
		}{
			{"override what nobody chose", set("worker", "c")},
			{"override what another's pull request brings", set("api", "main")},
			{"redeploy", func(ctx context.Context, by core.Identity) error {
				return second(p.ops.Redeploy(ctx, by, "shop", core.RedeployRequest{Component: "web", DryRun: true}))
			}},
			{"redeploy on a new baseline", func(ctx context.Context, by core.Identity) error {
				return second(p.ops.Redeploy(ctx, by, "shop", core.RedeployRequest{RefreshBaseline: true, DryRun: true}))
			}},
			{"change the policy", func(ctx context.Context, by core.Identity) error {
				return second(p.ops.Update(ctx, by, "shop", core.UpdateRequest{Policy: &core.PolicyPatch{OnSchemaConflict: &reset}, DryRun: true}))
			}},
			{"change a mode", func(ctx context.Context, by core.Identity) error {
				return second(p.ops.Update(ctx, by, "shop", core.UpdateRequest{Dependencies: map[string]core.Mode{"postgres": core.ModeDedicated}, DryRun: true}))
			}},
			{"refresh", func(ctx context.Context, by core.Identity) error { return second(p.ops.Refresh(ctx, by, "shop", true)) }},
			{"reset data", func(ctx context.Context, by core.Identity) error {
				return second(p.ops.ResetData(ctx, by, "shop", core.ResetRequest{DryRun: true}))
			}},
			{"extend", func(ctx context.Context, by core.Identity) error {
				return second(p.ops.Extend(ctx, by, "shop", core.Duration(time.Minute), false))
			}},
			{"destroy", func(ctx context.Context, by core.Identity) error {
				return second(p.ops.Destroy(ctx, by, "shop", core.ConfirmRequest{DryRun: true}))
			}},
			{"start", func(ctx context.Context, by core.Identity) error { return second(p.ops.Start(ctx, by, "shop", false)) }},
			{"stop", func(ctx context.Context, by core.Identity) error { return second(p.ops.Stop(ctx, by, "shop", false)) }},
			{"start again", func(ctx context.Context, by core.Identity) error { return second(p.ops.Start(ctx, by, "shop", false)) }},
		} {
			for _, by := range []core.Identity{cara, ben, anna, root} {
				if err := c.do(t.Context(), by); err != nil {
					t.Errorf("%s may not %s: %v", by.ID, c.name, err)
				}
			}
			// Not even the agent of the person who created it.
			for _, by := range []core.Identity{someone, agent} {
				if err := c.do(t.Context(), by); !core.IsReason(err, core.ReasonForbidden) {
					t.Errorf("%s may %s: %v", by.ID, c.name, err)
				}
			}
		}
		// What an agent created is its own, and everybody's among the people.
		for _, by := range []core.Identity{agent, anna, cara} {
			if err := second(p.ops.ResetData(t.Context(), by, "bot", core.ResetRequest{DryRun: true})); err != nil {
				t.Errorf("%s may not reset the agent's environment: %v", by.ID, err)
			}
		}
		// The environment that bento keeps for itself is for admins.
		p.Create(core.MainEnvName, func(e *core.Environment) { e.Creator = core.SystemIdentity })
		stop := func(by core.Identity) error { return second(p.ops.Stop(t.Context(), by, core.MainEnvName, true)) }
		refused(t, stop(anna), core.ReasonForbidden)
		if err := stop(root); err != nil {
			t.Errorf("an admin may not stop main: %v", err)
		}
		// Admin work is for admins, and never for an agent.
		robot := core.Identity{Kind: core.IdentityAgent, ID: "x", Admin: true}
		for name, do := range map[string]func(core.Identity) error{
			"drain": func(by core.Identity) error { return p.ops.DrainHost(t.Context(), by, "h1", false) },
			"secret": func(by core.Identity) error {
				return p.ops.SetSecret(t.Context(), by, "k", core.SecretRequest{Value: "long-enough", Grants: []string{"api"}})
			},
			"list": func(by core.Identity) error { return second(p.ops.Secrets(t.Context(), by)) },
			"egress": func(by core.Identity) error {
				return p.ops.AllowEgress(t.Context(), by, core.EgressRequest{Component: "api", Host: "example.test"})
			},
		} {
			for _, by := range []core.Identity{anna, robot, {Kind: core.IdentityPipeline, ID: "ci"}} {
				if err := do(by); !core.IsReason(err, core.ReasonForbidden) {
					t.Errorf("%s may %s: %v", by.ID, name, err)
				}
			}
			if err := do(root); err != nil {
				t.Errorf("an admin may not %s: %v", name, err)
			}
		}
		_, err := p.ops.List(t.Context(), core.Identity{})
		refused(t, err, core.ReasonUnauthorized)
	})
}

// What deletes data names everybody whose work goes with it.
func TestAConfirmationNamesTheOthers(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		for repo, ref := range map[core.RepoName]string{"api": "a", "web": "b", "worker": "c"} {
			p.Push(repo, ref, nil)
		}
		p.pr("api", 1, anna, "a", "[env:shop]")
		p.pr("web", 2, ben, "b", "[env:shop]")
		p.poll()
		p.ready(p.named("shop").ID)
		req := branch("worker", "c")
		req.Name, req.Join = "shop", true
		p.create(cara, req)

		for _, c := range []struct {
			by   core.Identity
			want []string
		}{{cara, []string{"anna@test", "ben@test"}}, {anna, []string{"ben@test", "cara@test"}}} {
			for name, do := range map[string]func(core.ConfirmRequest) (core.ChangeResult, error){
				"destroy": func(r core.ConfirmRequest) (core.ChangeResult, error) {
					return p.ops.Destroy(t.Context(), c.by, "shop", r)
				},
				"reset-data": func(r core.ConfirmRequest) (core.ChangeResult, error) {
					return p.ops.ResetData(t.Context(), c.by, "shop", core.ResetRequest{Confirm: r.Confirm, DryRun: r.DryRun})
				},
			} {
				var got []string
				for _, id := range ok[core.ChangeResult](t)(do(core.ConfirmRequest{DryRun: true})).Others {
					got = append(got, id.ID)
				}
				if !slices.Equal(got, c.want) {
					t.Errorf("%s by %s hits %v, want %v", name, c.by.ID, got, c.want)
				}
				_, err := do(core.ConfirmRequest{})
				refused(t, err, core.ReasonConfirmNeeded)
				if err == nil || !strings.Contains(err.Error(), "It also has work of ") || strings.Contains(err.Error(), c.by.ID) {
					t.Errorf("%s by %s asks: %v", name, c.by.ID, err)
				}
			}
		}
		if st := p.describe(cara, "shop"); !st.Mine || st.Creator.ID != anna.ID {
			t.Errorf("mine %v, created by %s", st.Mine, st.Creator.ID)
		}
		if p.describe(root, "shop").Mine {
			t.Error("an admin has work in every environment")
		}
	})
}

func TestTheNameOfMain(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		_, err := p.ops.Create(t.Context(), ben, core.CreateRequest{Name: core.MainEnvName})
		refused(t, err, core.ReasonInvalidName)
	})
}

func TestLifetimes(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		h := func(n int) core.Duration { return core.Duration(time.Duration(n) * time.Hour) }
		idle := h(5)
		for _, c := range []struct {
			by     core.Identity
			change func(*core.CreateRequest)
			reason core.Reason
		}{
			{anna, func(r *core.CreateRequest) { r.Lifetime = h(24 * 15) }, core.ReasonQuotaExceeded},
			{agent, func(r *core.CreateRequest) { r.Lifetime = h(25) }, core.ReasonQuotaExceeded},
			{anna, func(r *core.CreateRequest) { r.Policy = &core.PolicyPatch{IdleStopAfter: &idle} }, core.ReasonQuotaExceeded},
			{anna, func(r *core.CreateRequest) { r.Name = "Shop!" }, core.ReasonInvalidName},
			{anna, func(r *core.CreateRequest) { r.Name = "" }, core.ReasonInvalidRequest},
			{anna, func(r *core.CreateRequest) { r.Overrides = map[string]core.Override{"api": {Commit: "abc1234"}} }, core.ReasonInvalidRequest},
			{anna, func(r *core.CreateRequest) { r.Overrides = map[string]core.Override{"api": {Ref: "nothing"}} }, core.ReasonRefNotFound},
			{anna, func(r *core.CreateRequest) { r.Repositories = map[core.RepoName]string{"other": "x"} }, core.ReasonInvalidRequest},
			{anna, func(r *core.CreateRequest) { r.Dependencies = map[string]core.Mode{"rabbitmq": core.ModeDedicated} }, core.ReasonInvalidRequest},
		} {
			req := core.CreateRequest{Name: "shop"}
			c.change(&req)
			_, err := p.ops.Create(t.Context(), c.by, req)
			refused(t, err, c.reason)
		}

		id := p.create(agent, core.CreateRequest{Name: "bot"}).ID
		e := p.Env(id)
		if left := time.Until(*e.ExpiresAt).Round(time.Second); left != 8*time.Hour || e.Layers.Policy.OnSchemaConflict != "reset" || e.Layers.Policy.IdleStopAfter != h(1) {
			t.Errorf("an agent's environment lives %s with %+v", left, e.Layers.Policy)
		}
		_, err := p.ops.Extend(t.Context(), agent, "bot", 0, false)
		refused(t, err, core.ReasonInvalidRequest)
		_, err = p.ops.Extend(t.Context(), agent, "bot", h(17), false)
		refused(t, err, core.ReasonQuotaExceeded)
		ok[core.ChangeResult](t)(p.ops.Extend(t.Context(), agent, "bot", h(16), false))
		if left := time.Until(*p.Env(id).ExpiresAt).Round(time.Second); left != 24*time.Hour {
			t.Errorf("extended to %s", left)
		}
		// A person has the longer limit.
		ok[core.ChangeResult](t)(p.ops.Extend(t.Context(), anna, "bot", h(48), false))
	})
}

func TestRateLimit(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Config.Quotas.Agents.ChangesPerMinute = 3
		p.create(agent, core.CreateRequest{Name: "bot"})
		extend := func() error {
			_, err := p.ops.Extend(t.Context(), agent, "bot", core.Duration(time.Minute), false)
			return err
		}
		for range 2 {
			if err := extend(); err != nil {
				t.Fatal(err)
			}
		}
		refused(t, extend(), core.ReasonRateLimited)
		if _, err := p.ops.Redeploy(t.Context(), agent, "bot", core.RedeployRequest{DryRun: true}); err != nil {
			t.Errorf("a dry run counts: %v", err)
		}
		time.Sleep(20 * time.Second)
		if err := extend(); err != nil {
			t.Error(err)
		}
	})
}

func TestTokens(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		create := func(by core.Identity, req core.TokenRequest) (core.TokenResponse, error) {
			return p.ops.CreateToken(t.Context(), by, req)
		}
		mine := ok[core.TokenResponse](t)(create(anna, core.TokenRequest{Kind: core.IdentityAgent, ID: "bot"}))
		if mine.Token == "" || mine.Info.Identity.Responsible != anna.ID || mine.Info.ExpiresAt == nil {
			t.Errorf("token info %+v", mine.Info)
		}
		_, err := create(ben, core.TokenRequest{Kind: core.IdentityAgent, ID: "bot"})
		refused(t, err, core.ReasonConflict)
		_, err = create(ben, core.TokenRequest{Kind: core.IdentityAgent, ID: "bot2", Responsible: "anna@test"})
		refused(t, err, core.ReasonForbidden)
		_, err = create(ben, core.TokenRequest{Kind: core.IdentityRunner, ID: "h2"})
		refused(t, err, core.ReasonForbidden)
		_, err = create(agent, core.TokenRequest{Kind: core.IdentityAgent, ID: "bot3"})
		refused(t, err, core.ReasonForbidden)
		_, err = create(root, core.TokenRequest{Kind: core.IdentityUser, ID: "x"})
		refused(t, err, core.ReasonInvalidRequest)
		join := ok[core.TokenResponse](t)(create(root, core.TokenRequest{Kind: core.IdentityRunner, ID: "h2"}))
		if join.Info.Purpose != "join" || join.Info.ExpiresAt.Sub(join.Info.CreatedAt) != time.Hour {
			t.Errorf("join token %+v", join.Info)
		}
		if join.Info.Platform {
			t.Error("a runner became the platform host unasked")
		}
		_, err = create(root, core.TokenRequest{Kind: core.IdentityRunner, ID: "DB1"}) // no host can join with this name
		refused(t, err, core.ReasonInvalidRequest)
		_, err = create(anna, core.TokenRequest{Kind: core.IdentityRunner, ID: "h3", Platform: true})
		refused(t, err, core.ReasonForbidden)
		_, err = create(root, core.TokenRequest{Kind: core.IdentityPipeline, ID: "api", Platform: true})
		refused(t, err, core.ReasonInvalidRequest)
		main := ok[core.TokenResponse](t)(create(root, core.TokenRequest{Kind: core.IdentityRunner, ID: "h3", Platform: true}))
		if !main.Info.Platform {
			t.Error("the platform role is lost")
		}
		if err := p.ops.DeleteToken(t.Context(), root, main.Info.ID); err != nil {
			t.Error(err)
		}
		if n := len(ok[[]core.Token](t)(p.ops.Tokens(t.Context(), ben))); n != 0 {
			t.Errorf("ben sees %d tokens", n)
		}
		if n := len(ok[[]core.Token](t)(p.ops.Tokens(t.Context(), anna))); n != 1 {
			t.Errorf("anna sees %d tokens", n)
		}
		if n := len(ok[[]core.Token](t)(p.ops.Tokens(t.Context(), root))); n != 2 {
			t.Errorf("the admin sees %d tokens", n)
		}
		refused(t, p.ops.DeleteToken(t.Context(), ben, mine.Info.ID), core.ReasonNotFound)
		if err := p.ops.DeleteToken(t.Context(), anna, mine.Info.ID); err != nil {
			t.Error(err)
		}
	})
}

func TestRollback(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		one := p.Push("api", "shop", nil)
		id := p.up(anna, branch("api", "shop"))
		p.Push("api", "shop", nil)
		p.poll()
		p.ready(id)
		ok[core.ChangeResult](t)(p.ops.Update(t.Context(), anna, "shop", core.UpdateRequest{Dependencies: map[string]core.Mode{"postgres": core.ModeDedicated}, Confirm: true}))
		p.ready(id)
		_, err := p.ops.Rollback(t.Context(), anna, "shop", 9, core.ConfirmRequest{})
		refused(t, err, core.ReasonNotFound)
		res := ok[core.ChangeResult](t)(p.ops.Rollback(t.Context(), anna, "shop", 1, core.ConfirmRequest{Confirm: true}))
		e := p.ready(id)
		rev := ok[core.Revision](t)(p.Store.Revision(t.Context(), id, res.Revision))
		if res.Revision != 4 || rev.RollbackOf != 1 || rev.Components["api"].Commit != one || p.Hosts["h1"].Running(id)["api"] != one || len(e.Layers.Dependencies) != 0 {
			t.Errorf("revision %d: %+v", res.Revision, rev.Components["api"])
		}
		// The branch does not pull it forward again.
		p.Push("api", "shop", nil)
		p.poll()
		if e := p.Env(id); e.Revision != 4 {
			t.Errorf("the poll made revision %d", e.Revision)
		}
		// Other changes build on what the rollback left.
		c := p.Push("web", "shop", nil)
		ok[core.ChangeResult](t)(p.ops.Update(t.Context(), anna, "shop", core.UpdateRequest{Set: map[string]core.Override{"web": {Commit: c}}}))
		p.ready(id)
		if run := p.Hosts["h1"].Running(id); run["api"] != one || run["web"] != c {
			t.Errorf("running %v", run)
		}
	})
}

func TestRefreshIsSkippedWhenTheMigratorWouldFallBehind(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("migrator", "shop", map[string]string{"db/002.sql": "alter"})
		id := p.up(anna, branch("migrator", "shop"))
		worker := p.Push("worker", "main", nil)
		p.Push("migrator", "main", map[string]string{"db/003.sql": "index"})
		p.poll() // the heads of main
		res := ok[core.ChangeResult](t)(p.ops.Refresh(t.Context(), anna, "shop", false))
		if res.Changed || len(res.Plan.Problems) != 1 || res.Plan.Problems[0].Reason != core.ReasonOverrideBehindBaseline {
			t.Errorf("refresh %+v", res)
		}
		if e := p.Env(id); e.Revision != 1 || e.State != core.StateReady || len(e.Behind) != 1 || e.Behind[0] != "baseline" {
			t.Errorf("environment is %s at %d, behind %v", e.State, e.Revision, e.Behind)
		}
		// The branch catches up.
		p.Push("migrator", "shop", map[string]string{"db/003.sql": "index"})
		p.poll()
		p.ready(id)
		ok[core.ChangeResult](t)(p.ops.Refresh(t.Context(), core.SystemIdentity, string(id), false))
		if e := p.ready(id); p.Hosts["h1"].Running(id)["worker"] != worker || len(e.Behind) > 0 && e.Behind[len(e.Behind)-1] == "baseline" {
			t.Errorf("behind %v", e.Behind)
		}
	})
}

func TestASkippedRefreshSaysWhy(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.up(anna, core.CreateRequest{Name: "shop"})
		p.Push("migrator", "main", map[string]string{"db/001.sql": "edited"})
		p.poll()
		ok[core.ChangeResult](t)(p.ops.Refresh(t.Context(), core.SystemIdentity, "shop", false))
		last := ok[[]core.Event](t)(p.ops.Timeline(t.Context(), anna, core.AuditFilter{Env: "shop", Limit: 1}))[0]
		if last.Reason != core.ReasonDataResetRequired || strings.Contains(last.Message, "branch") || !strings.Contains(last.Message, "the databases hold") {
			t.Errorf("event %+v", last)
		}
	})
}

func TestJoinByClick(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "shop", nil)
		id := p.up(anna, branch("api", "shop"))
		c := p.Push("web", "card", nil)
		key := p.pr("web", 7, ben, "card", "Card form")
		_, err := p.ops.JoinPullRequest(t.Context(), agent, "shop", key, false)
		refused(t, err, core.ReasonForbidden)
		ok[core.ChangeResult](t)(p.ops.JoinPullRequest(t.Context(), ben, "shop", key, false))
		p.ready(id)
		if p.Hosts["h1"].Running(id)["web"] != c {
			t.Error("the pull request does not run")
		}
		p.poll()
		if _, in := p.Env(id).Layers.Members["web#7"]; !in {
			t.Error("the poll removed it")
		}
		p.Push("web", "shop2", nil)
		other := p.pr("web", 8, anna, "shop2", "Other")
		_, err = p.ops.JoinPullRequest(t.Context(), anna, "shop", other, false)
		refused(t, err, core.ReasonTagConflict)
	})
}

func TestTheQueueShowsInStatusAndCapacity(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Config.Capacity.Max = "1"
		p.up(anna, core.CreateRequest{Name: "first"})
		res := p.create(ben, core.CreateRequest{Name: "second"})
		if len(res.Plan.Problems) != 1 || res.Plan.Problems[0].Reason != core.ReasonNoCapacity {
			t.Errorf("plan %+v", res.Plan.Problems)
		}
		time.Sleep(10 * time.Second)
		if st := p.describe(ben, "second"); st.QueuePosition != 1 || st.Reason != core.ReasonNoCapacity {
			t.Errorf("status %+v", st)
		}
		view := ok[core.CapacityView](t)(p.ops.Capacity(t.Context(), ben))
		if len(view.Queue) != 1 || view.Queue[0].Name != "second" || view.MaxEnvs != 1 || len(view.Hosts) != 1 || view.Components["api"].Containers != 1 {
			t.Errorf("capacity %+v", view)
		}
		ok[core.ChangeResult](t)(p.ops.Stop(t.Context(), anna, "first", false))
		p.ready(res.ID)
	})
}

func TestAServiceThatSleepsIsNoProblem(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		api := p.Cat.Components["api"]
		api.Sleep = &core.Sleep{After: core.Duration(10 * time.Minute)}
		p.SetComponent("api", api)
		id := p.up(anna, core.CreateRequest{Name: "shop"})
		if !p.Hosts["h1"].Sleep(id, "api", true) {
			t.Fatal("api does not sleep")
		}
		time.Sleep(time.Minute)
		st := p.describe(anna, "shop")
		if c := st.Components["api"]; c.State != "asleep" || c.Memory != 0 || st.State != core.StateReady || st.Problem != nil {
			t.Errorf("%s with %+v and %+v", st.State, st.Problem, c)
		}
	})
}

func TestAWaitingImageIsNamed(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		c := p.Git.Commit("api", "shop", nil)
		id := p.create(anna, branch("api", "shop")).ID
		time.Sleep(10 * time.Second)
		st := p.describe(anna, "shop")
		if len(st.WaitingFor) != 1 || st.Components["api"].State != "waiting_image" || st.Components["web"].State != "pending" {
			t.Errorf("waiting for %v: %+v", st.WaitingFor, st.Components)
		}
		p.Build("api", c)
		p.ready(id)
	})
}

func TestAllowedCallsReachTheGate(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		id := p.up(anna, core.CreateRequest{Name: "shop"})
		before := p.Hosts["h1"].Instances(id)
		if err := p.ops.AllowEgress(t.Context(), root, core.EgressRequest{Component: "api", Host: "Pay.Example.test", Port: 443}); err != nil {
			t.Fatal(err)
		}
		p.ready(id)
		after := p.Hosts["h1"].Instances(id)
		if before[core.GateService] == after[core.GateService] || before["web"] != after["web"] {
			t.Errorf("instances %v, then %v", before, after)
		}
		refused(t, p.ops.AllowEgress(t.Context(), root, core.EgressRequest{Component: "api", Host: "nowhere.test", Remove: true}), core.ReasonNotFound)
		refused(t, p.ops.AllowEgress(t.Context(), root, core.EgressRequest{Component: "api", Host: "not a host"}), core.ReasonInvalidRequest)
		refused(t, p.ops.AllowEgress(t.Context(), root, core.EgressRequest{Component: "api"}), core.ReasonInvalidRequest)
		refused(t, p.ops.AllowEgress(t.Context(), root, core.EgressRequest{Host: "h"}), core.ReasonInvalidRequest)
	})
}

func TestTheStatusSaysWhichJobsRunOnDemand(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "smoke", map[string]string{".bento/smoke.yaml": "kind: job\nstage: on-demand\nimage: reg.test/p/api\ncompose: { command: [smoke] }\n"})
		p.up(anna, core.CreateRequest{Name: "shop", Repositories: map[core.RepoName]string{"api": "smoke"}})
		c := p.describe(anna, "shop").Components
		if c["smoke"].Stage != core.StageOnDemand || c["migrator"].Stage != core.StageMigrate || c["api"].Stage != "" {
			t.Errorf("components %+v", c)
		}
	})
}

func TestAnAllowedCallLeavesTheRefusedOnes(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		id := p.up(anna, core.CreateRequest{Name: "shop"})
		archive := &logs.Archive{Store: p.Store, Blobs: blob.NewDir(t.TempDir()), Refused: p.ops.Refused}
		var lines []core.LogLine
		for _, to := range []string{`"pay.test","port":443`, `"pay.test","port":8443`, `"eu.api.test","port":80`, `"other.test","port":443`} {
			lines = append(lines, core.LogLine{At: time.Now(), Text: `{"bento":"refused","host":` + to + `}`})
		}
		gate := core.LogInstance{ID: "g1", Env: id, Component: core.GateService}
		refuse := func(want ...string) {
			t.Helper()
			var got []string
			for _, c := range ok[[]core.RefusedCall](t)(p.ops.RefusedEgress(t.Context(), root)) {
				got = append(got, fmt.Sprint(c.Host, ":", c.Port))
			}
			if slices.Sort(got); !slices.Equal(got, want) {
				t.Errorf("refused %v, want %v", got, want)
			}
		}
		if err := archive.LogChunk(t.Context(), "h1", gate, lines); err != nil {
			t.Fatal(err)
		}
		refuse("eu.api.test:80", "other.test:443", "pay.test:443", "pay.test:8443")
		for _, req := range []core.EgressRequest{{Component: "*", Host: "Pay.test", Port: 8443}, {Component: "*", Host: "*.api.test"}} {
			if err := p.ops.AllowEgress(t.Context(), root, req); err != nil {
				t.Fatal(err)
			}
		}
		refuse("other.test:443", "pay.test:443")
	})
}

func TestTheTestTokenOfASharedService(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.NeedAccounts(core.SharedSpec{URL: "https://accounts.test", TestToken: "/test-token"})
		asked, down, end := 0, false, time.Now().Add(8*time.Hour)
		p.ops.TestLogin = func(_ context.Context, d core.Descriptor, env string) (*core.Login, error) {
			asked++
			if down {
				return nil, core.Errorf(core.ReasonSharedServerDown, "no answer")
			}
			return &core.Login{Token: d.Component + "/" + env, ExpiresAt: &end}, nil
		}
		p.up(anna, core.CreateRequest{Name: "shop"})
		for range 3 {
			if l := p.describe(anna, "shop").Login; l == nil || l.Token != "accounts/shop" || !l.ExpiresAt.Equal(end) || l.Password == "" {
				t.Fatalf("login %+v", l)
			}
		}
		if p.describe(agent, "shop").Login != nil || asked != 1 {
			t.Errorf("a reader sees the token, or the service was asked %d times", asked)
		}
		if st := ok[core.Status](t)(p.ops.Intake().Status(t.Context(), p.named("shop").ID)); st.Login != nil {
			t.Error("a comment would show the token")
		}
		p.up(anna, core.CreateRequest{Name: "own", Dependencies: map[string]core.Mode{"accounts": core.ModeDedicated}})
		if l := p.describe(anna, "own").Login; l == nil || l.Token != "" {
			t.Errorf("an environment with its own copy of the service has the login %+v", l)
		}
		down = true
		time.Sleep(2 * time.Minute)
		if st := p.describe(anna, "shop"); st.Login == nil || st.Login.Token != "" || st.State != core.StateReady {
			t.Errorf("without the service: %s with login %v", st.State, st.Login != nil)
		}
	})
}

func TestStoppedEnvironments(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "shop", nil)
		id := p.up(anna, branch("api", "shop"))
		ok[core.ChangeResult](t)(p.ops.Stop(t.Context(), core.SystemIdentity, "shop", false))
		if st := p.describe(anna, "shop"); st.State != core.StateReady || st.Goal != core.GoalStopped {
			t.Errorf("stopping: %s with goal %q", st.State, st.Goal)
		}
		res := ok[core.WaitResult](t)(p.ops.Wait(t.Context(), anna, "shop", core.WaitRequest{Timeout: core.Duration(time.Minute)}))
		if st := res.Status; !res.Done || st.State != core.StateStopped || st.Components["api"].State != "stopped" || st.Reserved != 0 {
			t.Errorf("stopped: %+v", res.Status)
		}
		if again := ok[core.ChangeResult](t)(p.ops.Stop(t.Context(), anna, "shop", false)); again.Changed {
			t.Error("stopping twice is a change")
		}
		// The nightly refresh moves the baseline, but wakes nobody.
		worker := p.Push("worker", "main", nil)
		p.poll()
		ok[core.ChangeResult](t)(p.ops.Refresh(t.Context(), core.SystemIdentity, "shop", false))
		if e := p.Env(id); e.Goal != core.GoalStopped || e.State != core.StateStopped || e.Revision != 2 {
			t.Errorf("after the refresh: %s, %s, revision %d", e.Goal, e.State, e.Revision)
		}
		// A push to a branch that bento up follows does.
		p.Push("api", "shop", nil)
		p.poll()
		p.ready(id)
		if p.Hosts["h1"].Running(id)["worker"] != worker {
			t.Error("the refreshed baseline does not run")
		}
	})
}

func TestDryRunsChangeNothing(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "shop", nil)
		id := p.up(anna, branch("api", "shop"))
		p.Push("web", "b", nil)
		p.pr("web", 2, ben, "b", "Second")
		p.poll()
		before := p.Env(id)
		ctx := t.Context()
		for name, try := range map[string]func() (core.ChangeResult, error){
			"stop": func() (core.ChangeResult, error) { return p.ops.Stop(ctx, anna, "shop", true) },
			"extend": func() (core.ChangeResult, error) {
				return p.ops.Extend(ctx, anna, "shop", core.Duration(time.Hour), true)
			},
			"join": func() (core.ChangeResult, error) {
				return p.ops.JoinPullRequest(ctx, anna, "shop", core.PRKey{Repo: "web", Number: 2}, true)
			},
		} {
			ok[core.ChangeResult](t)(try())
			if after := p.Env(id); after.Version != before.Version {
				t.Errorf("a dry run of %s changed the environment", name)
			}
		}
		ok[core.ChangeResult](t)(p.ops.Stop(ctx, anna, "shop", false))
		ok[core.ChangeResult](t)(p.ops.Start(ctx, anna, "shop", true))
		if e := p.Env(id); e.Goal != core.GoalStopped {
			t.Error("a dry run started the environment")
		}
		_, err := p.ops.Stop(ctx, core.Identity{Kind: core.IdentityAgent, ID: "stranger"}, "shop", true)
		refused(t, err, core.ReasonForbidden)
	})
}

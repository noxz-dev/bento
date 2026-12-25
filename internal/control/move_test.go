package control_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"bento/internal/core"
)

func TestSomebodyMovesAnEnvironment(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		result := func(_ core.ChangeResult, err error) error { return err }
		move := func(by core.Identity, host core.HostID) error {
			return result(p.ops.Move(t.Context(), by, "shop", core.MoveRequest{Host: host}))
		}
		shop := p.create(anna, core.CreateRequest{Name: "shop"}).ID
		p.ready(shop)
		home := p.Env(shop).Host
		refused(t, move(anna, ""), core.ReasonNoHost)
		p.AddHost("h2", 64<<30)
		p.AddHost("h3", 1<<20)
		refused(t, move(anna, home), core.ReasonConflict)
		refused(t, move(anna, "h3"), core.ReasonNoCapacity)
		refused(t, move(anna, "none"), core.ReasonNotFound)

		// Agents get no say over the hosts, not even for what is theirs.
		bot := p.create(agent, core.CreateRequest{Name: "bot"}).ID
		p.ready(bot)
		refused(t, result(p.ops.Move(t.Context(), agent, "bot", core.MoveRequest{DryRun: true})), core.ReasonForbidden)

		plan := ok[core.ChangeResult](t)(p.ops.Move(t.Context(), ben, "shop", core.MoveRequest{DryRun: true}))
		if len(plan.Plan.Problems) != 0 || plan.Plan.Destructive || !slices.ContainsFunc(plan.Plan.Actions, func(a core.PlanAction) bool {
			return strings.HasPrefix(a.Description, "Move from host h1 to h2")
		}) {
			t.Errorf("plan %+v", plan.Plan)
		}
		if e := p.Env(shop); e.MoveTo != "" || e.Host != home {
			t.Fatalf("a dry run changed %+v", e)
		}

		if err := move(ben, ""); err != nil {
			t.Fatal(err)
		}
		done := ok[core.WaitResult](t)(p.ops.Wait(t.Context(), ben, "shop", core.WaitRequest{Timeout: core.Duration(10 * time.Minute)}))
		if !done.Done || done.Status.Host != "h2" || done.Status.State != core.StateReady || done.Status.MoveTo != "" {
			t.Errorf("after the wait: %+v", done.Status.Summary)
		}
		view := ok[core.CapacityView](t)(p.ops.Capacity(t.Context(), ben))
		if len(view.Moves) != 1 || view.Moves[0].Message != "Moved from host h1 to h2" || view.Moves[0].EnvName != "shop" || !view.Balances {
			t.Errorf("moves %+v", view.Moves)
		}

		ok[core.ChangeResult](t)(p.ops.Stop(t.Context(), anna, "shop", false))
		p.Await(shop, 5*time.Minute, core.StateStopped)
		refused(t, move(anna, "h1"), core.ReasonConflict)
	})
}

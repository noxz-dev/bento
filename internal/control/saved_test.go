package control_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"bento/internal/core"
	"bento/internal/driver/fake"
)

// save saves the data of an environment and waits until it runs again.
func (p *platform) save(by core.Identity, env, name string) core.SavedDataView {
	p.t.Helper()
	ok[core.ChangeResult](p.t)(p.ops.SaveData(p.t.Context(), by, env, core.SaveDataRequest{Name: name}))
	p.ready(p.named(env).ID)
	return p.saved(by, name)
}

func (p *platform) saved(by core.Identity, name string) core.SavedDataView {
	p.t.Helper()
	all := ok[[]core.SavedDataView](p.t)(p.ops.SavedData(p.t.Context(), by))
	i := slices.IndexFunc(all, func(d core.SavedDataView) bool { return d.Name == name })
	if i < 0 {
		p.t.Fatalf("%s is not listed", name)
	}
	return all[i]
}

func (p *platform) tenants() int { return len(p.Servers.Server("postgres").Tenants()) }

func (p *platform) reset(by core.Identity, env string, req core.ResetRequest) {
	p.t.Helper()
	req.Confirm = true
	ok[core.ChangeResult](p.t)(p.ops.ResetData(p.t.Context(), by, env, req))
	p.ready(p.named(env).ID)
}

func TestSaveLoadAndDelete(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		shop := p.up(anna, core.CreateRequest{Name: "shop"})
		plan := ok[core.ChangeResult](t)(p.ops.SaveData(t.Context(), ben, "shop", core.SaveDataRequest{Name: "orders", DryRun: true}))
		var words []string
		for _, a := range plan.Plan.Actions {
			words = append(words, a.Description)
		}
		if text := strings.Join(words, "\n"); !strings.Contains(text, "Copy ") || plan.Plan.Destructive {
			t.Errorf("the plan: %s", text)
		}
		if all := ok[[]core.SavedDataView](t)(p.ops.SavedData(t.Context(), ben)); len(all) != 0 {
			t.Fatalf("a preview saved %+v", all)
		}

		ok[core.ChangeResult](t)(p.ops.SaveData(t.Context(), ben, "shop", core.SaveDataRequest{Name: "orders"}))
		if d := p.saved(ben, "orders"); d.State != core.SavedSaving {
			t.Errorf("while saving: %+v", d)
		}
		_, err := p.ops.SaveData(t.Context(), anna, "shop", core.SaveDataRequest{Name: "more"})
		refused(t, err, core.ReasonConflict)
		_, err = p.ops.Create(t.Context(), anna, core.CreateRequest{Name: "early", Data: "orders"})
		refused(t, err, core.ReasonConflict)
		p.ready(shop)
		d := p.saved(ben, "orders")
		if d.State != core.SavedReady || d.From != "shop" || !d.CreatedBy.Same(ben) || !slices.Contains(d.Dependencies, "postgres") {
			t.Fatalf("%+v", d)
		}
		_, err = p.ops.SaveData(t.Context(), anna, "shop", core.SaveDataRequest{Name: "orders"})
		refused(t, err, core.ReasonConflict)

		req := core.CreateRequest{Name: "copy", Data: "orders"}
		p.up(anna, req)
		if st := p.describe(anna, "copy"); st.Data != "orders" {
			t.Errorf("it runs with %q", st.Data)
		}
		if again := p.create(anna, req); again.Changed {
			t.Error("the same request changed something")
		}
		_, err = p.ops.Create(t.Context(), anna, core.CreateRequest{Name: "shop", Data: "orders"})
		refused(t, err, core.ReasonConflict)
		if d := p.saved(ben, "orders"); !slices.Equal(d.Environments, []string{"copy"}) {
			t.Errorf("used by %v", d.Environments)
		}

		p.reset(anna, "copy", core.ResetRequest{})
		if p.describe(anna, "copy").Data != "orders" {
			t.Error("a reset forgot where the data came from")
		}
		p.reset(anna, "copy", core.ResetRequest{Empty: true})
		if p.describe(anna, "copy").Data != "" {
			t.Error("a reset to empty kept the saved data")
		}
		p.reset(anna, "copy", core.ResetRequest{Data: "orders"})
		_, err = p.ops.ResetData(t.Context(), anna, "copy", core.ResetRequest{Data: "orders", Empty: true, Confirm: true})
		refused(t, err, core.ReasonInvalidRequest)
		_, err = p.ops.ResetData(t.Context(), anna, "copy", core.ResetRequest{Data: "nothing", Confirm: true})
		refused(t, err, core.ReasonNotFound)

		before := p.tenants()
		if err := p.ops.DeleteSavedData(t.Context(), anna, "orders"); err != nil {
			t.Fatal(err)
		}
		if p.tenants() != before-1 || p.named("copy").Data != "" || p.named("copy").State != core.StateReady {
			t.Errorf("%d databases of %d are left; the environment: %+v", p.tenants(), before, p.named("copy"))
		}
		refused(t, p.ops.DeleteSavedData(t.Context(), anna, "orders"), core.ReasonNotFound)
		p.reset(anna, "copy", core.ResetRequest{})
	})
}

func TestSavingNeedsAReadyEnvironment(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		id := p.up(anna, core.CreateRequest{Name: "shop"})
		for _, name := range []string{"", "Orders", "a/b"} {
			_, err := p.ops.SaveData(t.Context(), anna, "shop", core.SaveDataRequest{Name: name})
			refused(t, err, core.ReasonInvalidName)
		}
		ok[core.ChangeResult](t)(p.ops.Stop(t.Context(), anna, "shop", false))
		p.Await(id, time.Minute, core.StateStopped)
		_, err := p.ops.SaveData(t.Context(), anna, "shop", core.SaveDataRequest{Name: "orders"})
		refused(t, err, core.ReasonConflict)
		if all := ok[[]core.SavedDataView](t)(p.ops.SavedData(t.Context(), anna)); len(all) != 0 {
			t.Errorf("a refused request left %+v", all)
		}
		// Databases on a server of its own are saved like the others.
		p.up(anna, core.CreateRequest{Name: "own", Dependencies: map[string]core.Mode{"postgres": core.ModeDedicated}})
		ok[core.ChangeResult](t)(p.ops.SaveData(t.Context(), anna, "own", core.SaveDataRequest{Name: "orders"}))
		time.Sleep(5 * time.Minute)
		all := ok[[]core.SavedDataView](t)(p.ops.SavedData(t.Context(), anna))
		if len(all) != 1 || all[0].State != core.SavedReady || !slices.Contains(all[0].Dependencies, "postgres") {
			t.Errorf("saved %+v", all)
		}
	})
}

func TestAFailedCopyGivesItsNameBack(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.up(anna, core.CreateRequest{Name: "shop"})
		p.Servers.Server("postgres").FailNext(fake.OpCopy, 1)
		if d := p.save(anna, "shop", "orders"); d.State != core.SavedFailed || d.Problem == "" {
			t.Fatalf("%+v", d)
		}
		_, err := p.ops.Create(t.Context(), anna, core.CreateRequest{Name: "copy", Data: "orders"})
		refused(t, err, core.ReasonConflict)
		if d := p.save(anna, "shop", "orders"); d.State != core.SavedReady {
			t.Errorf("the second try: %+v", d)
		}
	})
}

// A server that is down while data is deleted must not leave half of it usable.
func TestADeletionThatFailsCanBeRepeated(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.up(anna, core.CreateRequest{Name: "shop"})
		p.save(anna, "shop", "orders")
		p.Servers.Server("postgres").FailNext(fake.OpRemove, 1)
		if err := p.ops.DeleteSavedData(t.Context(), anna, "orders"); err == nil {
			t.Fatal("the failure was hidden")
		}
		if d := p.saved(anna, "orders"); d.State != core.SavedFailed {
			t.Errorf("%+v", d)
		}
		if err := p.ops.DeleteSavedData(t.Context(), anna, "orders"); err != nil {
			t.Fatal(err)
		}
	})
}

func TestWhoMaySaveAndDelete(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.up(anna, core.CreateRequest{Name: "shop"})
		p.up(agent, core.CreateRequest{Name: "bot"})
		_, err := p.ops.SaveData(t.Context(), agent, "shop", core.SaveDataRequest{Name: "orders"})
		refused(t, err, core.ReasonForbidden)
		p.save(anna, "shop", "orders")
		p.save(agent, "bot", "own")
		refused(t, p.ops.DeleteSavedData(t.Context(), agent, "orders"), core.ReasonForbidden)
		if p.saved(agent, "orders").Role != core.RoleReader || p.saved(ben, "orders").Role != core.RoleEditor {
			t.Error("the list says something else about the rights")
		}
		// Everybody may start from it.
		p.up(core.Identity{Kind: core.IdentityAgent, ID: "other-bot"}, core.CreateRequest{Name: "copy", Data: "orders"})
		if err := p.ops.DeleteSavedData(t.Context(), agent, "own"); err != nil {
			t.Error(err)
		}
	})
}

func TestSavedCopiesAreLimited(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.up(anna, core.CreateRequest{Name: "shop"})
		for n := range 20 {
			if err := p.Store.SaveSavedData(t.Context(), core.SavedData{ID: core.EnvID(fmt.Sprintf("x%d", n)), Name: fmt.Sprintf("old-%d", n), CreatedBy: anna, Ready: true}); err != nil {
				t.Fatal(err)
			}
		}
		_, err := p.ops.SaveData(t.Context(), anna, "shop", core.SaveDataRequest{Name: "orders"})
		refused(t, err, core.ReasonQuotaExceeded)
		p.save(ben, "shop", "orders")
	})
}

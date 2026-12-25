package control_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"bento/internal/config"
	"bento/internal/core"
)

func TestGrantsChangeWithoutTheValue(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		for _, name := range []string{"web", "api"} {
			d := p.Cat.Components[name]
			d.Config = map[string]string{"KEY": "{{ secret.payment-key }}"}
			p.SetComponent(name, d)
		}
		set := func(value string, grants ...string) error {
			return p.ops.SetSecret(t.Context(), root, "payment-key", core.SecretRequest{Value: value, Grants: grants})
		}
		list := func() core.SecretInfo {
			t.Helper()
			all := ok[[]core.SecretInfo](t)(p.ops.Secrets(t.Context(), root))
			i := slices.IndexFunc(all, func(x core.SecretInfo) bool { return x.Name == "payment-key" })
			if i < 0 {
				t.Fatalf("not listed: %+v", all)
			}
			return all[i]
		}
		if s := list(); !s.Missing || !slices.Equal(s.UsedBy, []string{"api", "web"}) {
			t.Errorf("before it is set: %+v", s)
		}
		if err := set("", "web"); !core.IsReason(err, core.ReasonInvalidRequest) {
			t.Errorf("a new secret without a value: %v", err)
		}
		if err := set("first-value", "web"); err != nil {
			t.Fatal(err)
		}
		id := p.create(anna, core.CreateRequest{Name: "shop"}).ID
		if e := p.Await(id, 10*time.Minute, core.StateFailed); e.Problem.Reason != core.ReasonSecretMissing {
			t.Fatalf("api has no grant: %+v", e.Problem)
		}
		if err := set("", "api", "web"); err != nil {
			t.Fatal(err)
		}
		p.ready(id)
		if s := list(); s.Missing || !slices.Equal(s.Grants, []string{"api", "web"}) || !slices.Equal(s.Environments, []string{"shop"}) {
			t.Errorf("after the grant: %+v", s)
		}
	})
}

func TestRefreshTakesThePresentCatalog(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		id := p.up(anna, core.CreateRequest{Name: "shop"})
		p.ready(id)
		if res := ok[core.ChangeResult](t)(p.ops.Refresh(t.Context(), anna, "shop", false)); res.Changed {
			t.Errorf("a refresh without anything new: %+v", res)
		}
		if st := p.describe(anna, "shop"); len(st.OldCatalog) > 0 {
			t.Errorf("the catalog is the same: %v", st.OldCatalog)
		}
		web := p.Cat.Components["web"]
		web.Config = map[string]string{"NEW": "yes"}
		p.SetComponent("web", web)
		if st := p.describe(anna, "shop"); !slices.Equal(st.OldCatalog, []string{"web"}) {
			t.Errorf("old descriptions: %v", st.OldCatalog)
		}
		before := p.Hosts["h1"].Instances(id)
		res := ok[core.ChangeResult](t)(p.ops.Refresh(t.Context(), anna, "shop", false))
		if !res.Changed || res.Revision != 2 {
			t.Errorf("%+v", res)
		}
		p.ready(id)
		after := p.Hosts["h1"].Instances(id)
		if after["web"] == before["web"] || after["api"] != before["api"] {
			t.Errorf("containers before %v, after %v", before, after)
		}
		if st := p.describe(anna, "shop"); len(st.OldCatalog) > 0 {
			t.Errorf("still old: %v", st.OldCatalog)
		}
	})
}

func TestTheNightlyRefreshLeavesAloneWhatDoesNotWantUpdates(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		no := false
		id := p.up(anna, core.CreateRequest{Name: "shop", Policy: &core.PolicyPatch{AutoUpdate: &no}})
		web := p.Cat.Components["web"]
		web.Config = map[string]string{"NEW": "yes"}
		p.SetComponent("web", web)
		res := ok[core.ChangeResult](t)(p.ops.Refresh(t.Context(), core.SystemIdentity, "shop", false))
		if res.Changed || res.ID != id || res.Revision != 1 || p.Env(id).Revision != 1 {
			t.Errorf("refresh %+v", res)
		}
	})
}

func TestARollbackRestoresTheDescriptions(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		id := p.up(anna, core.CreateRequest{Name: "shop"})
		web := p.Cat.Components["web"]
		web.Config = map[string]string{"NEW": "yes"}
		p.SetComponent("web", web)
		ok[core.ChangeResult](t)(p.ops.Refresh(t.Context(), anna, "shop", false))
		p.ready(id)
		res := ok[core.ChangeResult](t)(p.ops.Rollback(t.Context(), anna, "shop", 1, core.ConfirmRequest{}))
		p.ready(id)
		rev := ok[core.Revision](t)(p.Store.Revision(t.Context(), id, p.Env(id).Revision))
		if !res.Changed || rev.Number != 3 || rev.RollbackOf != 1 || rev.Descriptors["web"].Config["NEW"] != "" {
			t.Errorf("rollback %+v to %+v", res, rev.Descriptors["web"].Config)
		}
	})
}

func TestTheNamesOfSecrets(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		for name, good := range map[string]bool{"_TOKEN": true, strings.Repeat("a", 128): true, strings.Repeat("a", 129): false, "9lives": false, "a b": false, "": false} {
			err := p.ops.SetSecret(t.Context(), root, name, core.SecretRequest{Value: "long-enough"})
			if good && err != nil {
				t.Errorf("%q: %v", name, err)
			} else if !good {
				refused(t, err, core.ReasonInvalidRequest)
			}
		}
	})
}

func TestCapacityShowsWhatWasLearned(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Config.Limits.Components = map[string]config.LimitEntry{"web": {Reserve: 512 << 20}, "worker": {Reserve: 128 << 20}}
		p.up(anna, core.CreateRequest{Name: "shop"})
		components := func() map[string]core.ComponentUse {
			return ok[core.CapacityView](t)(p.ops.Capacity(t.Context(), ben)).Components
		}
		if u := components()["api"]; u.Containers != 1 || u.Learned != 0 || u.CountsLearned {
			t.Errorf("before it was measured: %+v", u)
		}
		time.Sleep(65 * time.Minute)
		// Every container uses 100 MiB.
		for name, want := range map[string]core.ComponentUse{
			"api":    {Learned: 112 << 20, CountsLearned: true},
			"web":    {Learned: 112 << 20, Suggested: 112 << 20},
			"worker": {Learned: 112 << 20}, // close enough
			"gate":   {Learned: 64 << 20, Suggested: 64 << 20},
		} {
			u := components()[name]
			if got := (core.ComponentUse{Learned: u.Learned, CountsLearned: u.CountsLearned, Suggested: u.Suggested}); got != want {
				t.Errorf("%s: %+v, want %+v", name, got, want)
			}
		}
		off := false
		p.Config.Limits.Learn = &off
		if u := components()["api"]; u.Learned != 112<<20 || u.CountsLearned {
			t.Errorf("switched off: %+v", u)
		}
	})
}

func TestTheCatalogSaysWhenMainIsMissing(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		for _, down := range []bool{true, false} {
			p.Git.SetDown(down)
			c := ok[core.CatalogView](t)(p.ops.Catalog(t.Context(), anna))
			if (c.Incomplete != "") != down || len(c.Components) == 0 {
				t.Errorf("Git host down %v: %d components, incomplete %q", down, len(c.Components), c.Incomplete)
			}
		}
	})
}

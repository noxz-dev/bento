package control_test

import (
	"slices"
	"testing"
	"time"

	"bento/internal/core"
)

func TestGrantsChangeWithoutTheValue(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		for _, name := range []string{"web", "api"} {
			d := p.Cat.Components[name]
			d.Config = map[string]string{"KEY": "{{ secret.payment-key }}"}
			p.Cat.Components[name] = d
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
		p.Cat.Components["web"] = web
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

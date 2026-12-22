package control_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"bento/internal/core"
)

func TestTheSameRequestAtTheSameTimeMakesOneEnvironment(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "shop", nil)
		var wg sync.WaitGroup
		ids := make([]core.EnvID, 8)
		for i := range ids {
			wg.Go(func() { ids[i] = p.create(anna, branch("api", "shop")).ID })
		}
		wg.Wait()
		for _, id := range ids {
			if id != ids[0] {
				t.Fatalf("made %v", ids)
			}
		}
		p.ready(ids[0])
	})
}

func TestChangesAtTheSameTimeAllCount(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		id := p.up(anna, core.CreateRequest{Name: "shop"})
		commits := map[string]core.Commit{}
		for _, repo := range []core.RepoName{"api", "web", "worker"} {
			commits[string(repo)] = p.Push(repo, "x", nil)
		}
		var wg sync.WaitGroup
		for name := range commits {
			wg.Go(func() {
				_, err := p.ops.Update(t.Context(), anna, "shop", core.UpdateRequest{Set: map[string]core.Override{name: {Ref: "x"}}})
				if err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		p.ready(id)
		running := p.Hosts["h1"].Running(id)
		for name, c := range commits {
			if running[name] != c {
				t.Errorf("%s runs %s", name, running[name])
			}
		}
	})
}

// The quota holds when several creates race for the last place.
func TestQuotaUnderConcurrency(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		var wg sync.WaitGroup
		for i := range 10 {
			wg.Go(func() {
				_, err := p.ops.Create(t.Context(), anna, core.CreateRequest{Name: fmt.Sprint("env-", i)})
				if err != nil && !core.IsReason(err, core.ReasonQuotaExceeded) {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if envs := ok[[]core.Summary](t)(p.ops.List(t.Context(), anna)); len(envs) != 3 {
			t.Errorf("%d environments", len(envs))
		}
	})
}

// A branch added by hand to an environment that a pull request made has a
// lifetime of its own, so it does not end with the pull request.
func TestABranchBesideAPullRequestGetsALifetime(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "a", nil)
		p.Push("web", "b", nil)
		p.pr("api", 1, anna, "a", "[env:shop]")
		p.poll()
		req := branch("web", "b")
		req.Name, req.Join = "shop", true
		p.create(ben, req)
		if e := p.named("shop"); e.ExpiresAt == nil || time.Until(*e.ExpiresAt).Round(time.Second) != 72*time.Hour {
			t.Errorf("expires at %v", e.ExpiresAt)
		}
		// His pull request takes the override over.
		p.pr("web", 2, ben, "b", "Card form")
		p.poll()
		e := p.named("shop")
		if _, in := e.Layers.Members["web#2"]; !in || len(e.Layers.Overrides) != 0 {
			t.Errorf("layers %+v", e.Layers)
		}
	})
}

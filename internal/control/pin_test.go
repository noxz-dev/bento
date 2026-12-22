package control_test

import (
	"strings"
	"testing"
	"time"

	"bento/internal/core"
)

// A rollback holds a pull request's components back. That ends with the pull
// request: a merged feature stays, so its components follow the baseline again.
func TestAPinOfARollbackEndsWithThePullRequest(t *testing.T) {
	// setup leaves an environment of api#1 and migrator#2, rolled back past a push to api.
	setup := func(t *testing.T, p *platform) (id core.EnvID, one core.Commit, key core.PRKey) {
		one = p.Push("api", "gift", nil)
		p.Push("migrator", "gift", map[string]string{"db/002.sql": "alter"})
		key = p.pr("api", 1, anna, "gift", "[env:shop]")
		p.pr("migrator", 2, anna, "gift", "[env:shop]")
		p.poll()
		id = p.named("shop").ID
		p.ready(id)
		p.Push("api", "gift", nil)
		p.pr("api", 1, anna, "gift", "[env:shop]")
		p.poll()
		p.ready(id)
		ok[core.ChangeResult](t)(p.ops.Rollback(t.Context(), anna, "shop", 1, core.ConfirmRequest{Confirm: true}))
		if e := p.ready(id); p.Hosts["h1"].Running(id)["api"] != one || !e.Layers.Overrides["api"].Pinned {
			t.Fatalf("not rolled back: %+v", e.Layers)
		}
		return id, one, key
	}
	merge := func(p *platform, repo core.RepoName, number int, files map[string]string) core.Commit {
		at := p.Git.Commit(repo, "main", files)
		p.Git.OpenPR(core.PullRequest{
			PRKey: core.PRKey{Repo: repo, Number: number}, Title: "[env:shop]", SourceBranch: "gift", State: core.PRCompleted,
			Head: p.Git.Head(repo, "gift"), MergeCommit: at, Author: core.GitUser{Email: anna.ID},
		})
		return at
	}

	t.Run("merged", func(t *testing.T) {
		bubble(t, func(t *testing.T, p *platform) {
			id, one, _ := setup(t, p)
			api := merge(p, "api", 1, nil)
			migrator := merge(p, "migrator", 2, map[string]string{"db/002.sql": "alter"})
			// Until main has an image, the environment keeps what the rollback chose.
			p.poll()
			p.ready(id)
			if got := p.Hosts["h1"].Running(id)["api"]; got != one {
				t.Errorf("api runs %s before main has the merge", got)
			}
			p.Build("api", api)
			p.Build("migrator", migrator)
			p.poll()
			e := p.ready(id)
			rev := ok[core.Revision](t)(p.Store.Revision(t.Context(), id, e.Revision))
			if pin := rev.Components["api"]; len(e.Layers.Overrides) != 0 || pin.Commit != api || pin.Override || p.Hosts["h1"].Running(id)["api"] != api {
				t.Errorf("overrides %+v, api %+v", e.Layers.Overrides, pin)
			}
		})
	})
	t.Run("tag removed", func(t *testing.T) {
		bubble(t, func(t *testing.T, p *platform) {
			id, _, _ := setup(t, p)
			p.pr("api", 1, anna, "gift", "Gift wrap")
			p.poll()
			e := p.ready(id)
			if got := p.Hosts["h1"].Running(id)["api"]; len(e.Layers.Overrides) != 0 || got != first(p, "api") {
				t.Errorf("overrides %+v, api runs %s", e.Layers.Overrides, got)
			}
		})
	})
	t.Run("a pin somebody asked for stays", func(t *testing.T) {
		bubble(t, func(t *testing.T, p *platform) {
			id, one, _ := setup(t, p)
			ok[core.ChangeResult](t)(p.ops.Update(t.Context(), anna, "shop", core.UpdateRequest{Set: map[string]core.Override{"api": {Commit: one}}}))
			p.ready(id)
			p.Build("api", merge(p, "api", 1, nil))
			p.poll()
			e := p.ready(id)
			if o := e.Layers.Overrides["api"]; o.Commit != one || o.Source != anna.String() {
				t.Errorf("override %+v", o)
			}
		})
	})
}

func TestTheEndOfAnEnvironmentSaysWhy(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("api", "a", nil)
		p.pr("api", 1, anna, "a", "[env:orphan]")
		p.poll()
		p.create(anna, core.CreateRequest{Name: "expired", Lifetime: core.Duration(time.Hour)})
		p.create(anna, core.CreateRequest{Name: "manual"})
		now := time.Now()
		orphan := p.named("orphan").ID
		p.Change(orphan, func(e *core.Environment) { e.OrphanedAt = &now })
		time.Sleep(2 * time.Hour)
		for name, want := range map[string]string{"orphan": "pull request", "expired": "lifetime", "manual": "Destroyed"} {
			by := core.SystemIdentity
			if name == "manual" {
				by = anna
			}
			id := p.named(name).ID
			ok[core.ChangeResult](t)(p.ops.Destroy(t.Context(), by, name, core.ConfirmRequest{Confirm: true}))
			found := false
			for _, ev := range ok[[]core.Event](t)(p.Store.Events(t.Context(), id, 0, 0)) {
				found = found || strings.HasPrefix(ev.Message, "Destroyed") && strings.Contains(ev.Message, want)
			}
			if !found {
				t.Errorf("%s: no event says %q", name, want)
			}
		}
	})
}

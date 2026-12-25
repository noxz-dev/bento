package intake

import (
	"fmt"
	"maps"
	"slices"

	"bento/internal/core"
	"bento/internal/resolver"
)

// apply makes one environment follow its group. An environment that cannot be
// judged completely, or that is in conflict, is left exactly as it is.
func (p *pass) apply(g *group) {
	if g.env != nil {
		// Somebody may have destroyed it since the pass began. Syncing now would
		// create it again under the same name.
		e, err := p.Store.Environment(p.ctx, g.env.ID)
		if err != nil {
			p.fail(err)
			return
		}
		if !e.Alive() {
			g.gone = true
			return
		}
		g.env = &e
	}
	if err := g.conflict(); err != nil {
		g.err = err
		if g.env != nil && g.env.Conflict != err.Message {
			p.fail(p.Control.SetConflict(p.ctx, g.env.ID, err.Message))
		}
		return
	}
	if g.env != nil && g.env.Conflict != "" {
		if !p.complete {
			return // the other pull request may be in a repository this pass did not read
		}
		if err := p.Control.SetConflict(p.ctx, g.env.ID, ""); err != nil {
			p.fail(err)
			return
		}
	}
	for _, m := range g.kept {
		if slices.ContainsFunc(g.pulls, func(pl *pull) bool { return pl.Repo == m.Repo }) {
			return // both may be open; the next pass knows
		}
	}
	p.moveMerged(g)

	members := slices.Clone(g.kept)
	for _, pl := range g.pulls {
		if pl.moved == "" {
			members = append(members, p.member(g, pl))
		}
	}
	intent := difference(g.env, members)
	if intent == nil {
		return
	}
	e, err := p.Control.SyncMembers(p.ctx, g.name, members, *intent)
	if err != nil {
		g.err = err
		if transient(err) {
			p.fail(fmt.Errorf("sync %s: %w", g.name, err))
		}
		return
	}
	g.env = &e
}

// conflict finds two open pull requests of one repository.
func (g *group) conflict() *core.Error {
	seen := map[core.RepoName]*pull{}
	for _, pl := range g.pulls {
		if pl.State != core.PROpen {
			continue
		}
		if other := seen[pl.Repo]; other != nil {
			return core.Errorf(core.ReasonTagConflict, "Pull requests %s and %s of one repository both ask for the environment %s.", other.PRKey, pl.PRKey, g.name)
		}
		seen[pl.Repo] = pl
	}
	return nil
}

// moveMerged hands a merged member over to the baseline once main has an image
// that contains the merge. Until then the override keeps its last commit.
func (p *pass) moveMerged(g *group) {
	for _, pl := range g.pulls {
		if pl.State != core.PRCompleted || pl.MergeCommit == "" {
			continue
		}
		at, ok, err := p.Resolver.MainWith(p.ctx, pl.Repo, pl.MergeCommit)
		if err == nil && ok {
			err = p.Control.MoveMerged(p.ctx, g.env.ID, pl.PRKey, at)
		}
		if err != nil {
			p.fail(err)
			continue
		}
		if !ok {
			continue
		}
		pl.moved = at
		pl.change(func(r *core.PRRecord) { r.Final = finalReport(pl, g.name) })
		p.fail(p.saveRecord(p.ctx, pl))
		e, err := p.Store.Environment(p.ctx, g.env.ID)
		if err != nil {
			p.fail(err)
			continue
		}
		g.env = &e
	}
}

func (p *pass) member(g *group, pl *pull) core.Member {
	m := core.Member{
		PRKey: pl.PRKey, Title: pl.Title, Branch: pl.SourceBranch, Head: pl.Head, Author: pl.author,
		URL: pl.URL, JoinedBy: pl.by, State: pl.State, MergeCommit: pl.MergeCommit,
	}
	if g.env != nil && !g.env.Layers.Policy.AutoUpdate {
		old, joined := g.env.Layers.Members[pl.PRKey.String()]
		if joined && !slices.ContainsFunc(pl.mem.Open, func(o open) bool {
			return o.Verb == VerbRedeploy && o.Refusal == "" && o.Answer == "" && p.now.Sub(o.At) <= oneTimeLimit
		}) {
			m.Head = old.Head
		}
	}
	return m
}

// difference names what changed, or returns nil when members equal those of
// the environment.
func difference(e *core.Environment, members []core.Member) *core.Cause {
	var old map[string]core.Member
	if e != nil {
		old = e.Layers.Members
	}
	next := map[string]core.Member{}
	for _, m := range members {
		next[m.PRKey.String()] = m
	}
	for _, m := range members {
		was, joined := old[m.PRKey.String()]
		intent := ""
		switch {
		case !joined:
			intent = "pull-request-joined"
		case was.State != m.State:
			intent = "pull-request-" + string(m.State)
		case was.Head != m.Head:
			intent = "override-updated"
		case was != m:
			intent = "pull-request-edited"
		default:
			continue
		}
		return &core.Cause{Actor: resolver.MemberSource(m.PRKey), Intent: intent}
	}
	for _, key := range slices.Sorted(maps.Keys(old)) {
		if _, ok := next[key]; !ok {
			return &core.Cause{Actor: resolver.MemberSource(old[key].PRKey), Intent: "pull-request-left"}
		}
	}
	return nil
}

// transient failures are retried by the next pass and are nothing the pull
// request's author could act on.
func transient(err error) bool {
	switch core.ReasonOf(err) {
	case core.ReasonGitUnavailable, core.ReasonRegistryUnavailable, core.ReasonRunnerUnavailable, core.ReasonInternal,
		core.ReasonRateLimited, core.ReasonConflict:
		return true
	}
	return false
}

// remember stores what this pass learned. The record comes first: if the
// process stops between the two, the comments are simply read again.
func (p *pass) remember() {
	for _, pl := range p.pulls {
		var id core.EnvID
		if pl.group != nil && pl.group.env != nil {
			id = pl.group.env.ID
		}
		switch {
		case pl.group != nil && pl.group.gone:
			// The next pass finds the environment destroyed and dismisses the pull request.
		case pl.State == core.PRAbandoned, pl.moved != "":
			pl.change(func(r *core.PRRecord) { r.Env, r.StoreJoin, r.JoinedBy = "", "", "" })
		case pl.rec.Env != id || (id != "" && pl.rec.JoinedBy != pl.by):
			by := pl.by
			if id == "" {
				by = ""
			}
			pl.change(func(r *core.PRRecord) { r.Env, r.JoinedBy = id, by })
		}
		if id != "" && pl.mem.LastEnv != id {
			pl.mem.LastEnv, pl.memDirty = id, true
		}
		p.fail(p.saveRecord(p.ctx, pl))
		p.fail(p.saveDirty(pl))
	}
}

// followBranches moves overrides from bento up to the newest commit of their branch.
func (p *pass) followBranches() {
	type ref struct {
		repo   core.RepoName
		branch string
	}
	heads := map[ref]core.Commit{}
	for _, name := range slices.Sorted(maps.Keys(p.groups)) {
		g := p.groups[name]
		if g.env == nil || g.gone || g.err != nil || g.env.Conflict != "" || !g.env.Layers.Policy.AutoUpdate {
			continue
		}
		moved := map[string]core.Override{}
		for component, o := range g.env.Layers.Overrides {
			if o.Ref == "" || o.Pinned {
				continue
			}
			at := ref{p.repoOf(g.env, component), o.Ref}
			if !p.read[at.repo] {
				continue
			}
			head, ok := heads[at]
			if !ok {
				var err error
				head, err = p.Provider.ResolveRef(p.ctx, at.repo, at.branch)
				if err != nil && !core.IsReason(err, core.ReasonRefNotFound) { // a deleted branch keeps its last commit
					p.fail(err)
				}
				heads[at] = head
			}
			if head != "" && head != o.Commit {
				o.Commit = head
				moved[component] = o
			}
		}
		if len(moved) > 0 {
			p.fail(p.Control.FollowBranches(p.ctx, g.env.ID, moved))
		}
	}
}

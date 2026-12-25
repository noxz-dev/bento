package control

import (
	"cmp"
	"context"
	"slices"
	"time"

	"bento/internal/core"
	"bento/internal/intake"
)

// A destroyed environment stays destroyed: its open pull requests no longer
// count, until somebody asks again. Three steps make that safe against the
// intake and against a crash in between:
//
//  1. Each record names the environment. That is normally so already.
//  2. The environment's goal becomes destroyed.
//  3. The records say dismissed.
//
// A record that names a destroyed environment means the same as a dismissed
// one, for SyncMembers here and for the intake's next pass, which completes
// step 3 when it is missing. All of it happens with naming held, and so does the
// check of the records before an environment is created.

// claim is step 1. It returns the pull requests that step 3 is about.
func (s *Service) claim(ctx context.Context, e core.Environment) (map[core.PRKey]core.Member, error) {
	keys := map[core.PRKey]core.Member{}
	for _, m := range e.Layers.Members {
		if m.State == core.PROpen {
			keys[m.PRKey] = m
		}
	}
	records, err := s.Store.PRRecords(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range records {
		_, member := keys[r.PRKey]
		if r.Dismissed || !member && r.StoreJoin != e.ID {
			continue
		}
		moved, err := s.elsewhere(ctx, r, e.ID)
		if err != nil {
			return nil, err
		}
		if moved {
			delete(keys, r.PRKey)
		} else if !member {
			keys[r.PRKey] = core.Member{PRKey: r.PRKey} // it never got in, for example over a conflict
		}
	}
	for key := range keys {
		if err := s.Store.UpdatePRRecord(ctx, key, func(r *core.PRRecord) { r.Env = e.ID }); err != nil {
			return nil, err
		}
	}
	return keys, nil
}

// elsewhere reports whether a tag or somebody has put a pull request into another
// environment since. Until the next poll, the old one may still have the member.
func (s *Service) elsewhere(ctx context.Context, r core.PRRecord, old core.EnvID) (bool, error) {
	at := cmp.Or(r.Env, r.StoreJoin)
	if at == "" || at == old {
		return false, nil
	}
	e, err := s.Store.Environment(ctx, at)
	if core.IsReason(err, core.ReasonNotFound) {
		return false, nil
	}
	return err == nil && e.Alive(), err
}

// dismiss is step 3. The tag that counted is the one the environment was built
// from. A title changed since then is already the new action that ends the
// dismissal. Where no title is known, the intake does this with the present one.
func (s *Service) dismiss(ctx context.Context, e core.Environment, keys map[core.PRKey]core.Member) {
	now := intake.Until(time.Now())
	for key, m := range keys {
		if m.Title == "" {
			continue
		}
		tag := intake.TagKey(m.Title)
		err := s.Store.UpdatePRRecord(ctx, key, func(r *core.PRRecord) {
			if r.Env != e.ID {
				return // it belongs somewhere else by now
			}
			r.Dismissed, r.DismissedTag, r.DismissedCmd = true, tag, max(r.LastCommentAt, now)
			r.Env, r.StoreJoin, r.JoinedBy = "", "", ""
		})
		if err != nil {
			s.Log.Warn("dismiss a pull request; the next poll does it", "env", e.Name, "pull_request", key.String(), "error", err)
		}
	}
}

// dismissed reports whether a pull request belonged to an environment that was
// destroyed and nobody asked again since.
func (s *Service) dismissed(ctx context.Context, key core.PRKey) (bool, error) {
	r, err := s.Store.PRRecord(ctx, key)
	if err != nil || r.Dismissed || r.Env == "" {
		return r.Dismissed, err
	}
	e, err := s.Store.Environment(ctx, r.Env)
	if core.IsReason(err, core.ReasonNotFound) {
		return true, nil
	}
	return err == nil && !e.Alive(), err
}

// newcomers refuses pull requests that were dismissed since the intake looked.
func (s *Service) newcomers(ctx context.Context, joined, members map[string]core.Member) error {
	for key, m := range members {
		if _, in := joined[key]; in || m.State != core.PROpen {
			continue
		}
		out, err := s.dismissed(ctx, m.PRKey)
		if err != nil {
			return err
		}
		if out {
			return core.Errorf(core.ReasonConflict, "pull request %s was dismissed together with its environment", m.PRKey)
		}
	}
	return nil
}

// undismiss: bento up is a new action for the open pull requests of its
// branches, so their tags and comments count again.
func (s *Service) undismiss(ctx context.Context, id core.EnvID, number int, w wishes) error {
	branches := map[core.RepoName]map[string]bool{}
	add := func(repo core.RepoName, branch string) {
		if branches[repo] == nil {
			branches[repo] = map[string]bool{}
		}
		branches[repo][branch] = true
	}
	for repo, branch := range w.repositories {
		add(repo, branch)
	}
	var rev core.Revision
	for name, o := range w.set {
		if o.Ref == "" || o.Pinned {
			continue
		}
		if rev.Number == 0 {
			var err error
			if rev, err = s.Store.Revision(ctx, id, number); err != nil {
				return err
			}
		}
		if repo := s.repositoryOf(rev, name); repo != "" {
			add(repo, o.Ref)
		}
	}
	records, err := s.Store.PRRecords(ctx)
	if err != nil {
		return err
	}
	open := map[core.RepoName][]core.PullRequest{}
	for _, r := range records {
		if branches[r.Repo] == nil {
			continue
		}
		out, err := s.dismissed(ctx, r.PRKey)
		if err != nil {
			return err
		}
		if !out {
			continue
		}
		prs, read := open[r.Repo]
		if !read {
			if prs, err = s.Provider.ListPullRequests(ctx, r.Repo); err != nil {
				return err
			}
			open[r.Repo] = prs
		}
		i := slices.IndexFunc(prs, func(pr core.PullRequest) bool { return pr.PRKey == r.PRKey })
		if i < 0 || !branches[r.Repo][prs[i].SourceBranch] {
			continue
		}
		if err := s.Store.UpdatePRRecord(ctx, r.PRKey, func(r *core.PRRecord) { r.Dismissed, r.Env = false, "" }); err != nil {
			return err
		}
	}
	return nil
}

// Destroy ends an environment. Repeating it is not an error.
func (s *Service) Destroy(ctx context.Context, actor core.Identity, env string, req core.ConfirmRequest) (core.ChangeResult, error) {
	return s.destroy(ctx, actor, env, req, func(core.Environment) bool { return true })
}

// destroy ends an environment if it still is due when that is written.
func (s *Service) destroy(ctx context.Context, actor core.Identity, env string, req core.ConfirmRequest, due func(core.Environment) bool) (core.ChangeResult, error) {
	if err := s.changing(actor, req.DryRun); err != nil {
		return core.ChangeResult{}, err
	}
	e, err := s.find(ctx, actor, env)
	if err != nil {
		return core.ChangeResult{}, err
	}
	if err := need(e, actor); err != nil {
		return core.ChangeResult{}, err
	}
	again := !e.Alive()
	res := core.ChangeResult{Name: e.Name, ID: e.ID, Revision: e.Revision, Changed: !again, DryRun: req.DryRun, Others: others(e, actor)}
	next := clone(e)
	next.Goal, next.State = core.GoalDestroyed, core.StateDestroying
	rev, err := s.Store.Revision(ctx, e.ID, e.Revision)
	if err != nil {
		return core.ChangeResult{}, err
	}
	if res.Plan, err = s.plan(ctx, next, rev); err != nil {
		return core.ChangeResult{}, err
	}
	if req.DryRun {
		return res, nil
	}
	if !req.Confirm && !again {
		return core.ChangeResult{}, core.Errorf(core.ReasonConfirmNeeded, "destroying %s deletes its containers and all of its data%s", e.Name, hits(e, actor))
	}
	release, err := core.Hold(ctx, s.naming)
	if err != nil {
		return core.ChangeResult{}, err
	}
	defer release()
	if e, err = s.Store.Environment(ctx, e.ID); err != nil {
		return core.ChangeResult{}, err
	}
	if e.Alive() && !due(e) {
		return core.ChangeResult{Name: e.Name, ID: e.ID, Revision: e.Revision}, nil
	}
	keys, err := s.claim(ctx, e)
	if err != nil {
		return core.ChangeResult{}, err
	}
	e, err = s.Store.UpdateEnvironment(ctx, e.ID, func(e *core.Environment) (*core.Revision, []core.Event, error) {
		if !e.Alive() || !due(*e) {
			return nil, nil, core.ErrNoChange
		}
		if err := need(*e, actor); err != nil {
			return nil, nil, err
		}
		say := "Destroyed"
		if actor.Kind == core.IdentitySystem {
			say += s.ending(*e, time.Now())
		}
		e.Goal, e.State, e.Problem, e.QueuedAt = core.GoalDestroyed, core.StateDestroying, nil, nil
		return nil, []core.Event{{Type: "action", Actor: actor.String(), State: e.State, Message: say}}, nil
	})
	if err != nil {
		return core.ChangeResult{}, err
	}
	if e.Alive() {
		res.Changed = false
		return res, nil
	}
	s.Manager.Notify(e.ID)
	s.dismiss(ctx, e, keys)
	return res, nil
}

// ending names what let the system destroy an environment. The lifetime and the
// grace period of the pull requests both have to be over, so the later one counts.
func (s *Service) ending(e core.Environment, now time.Time) string {
	var last time.Time
	why := ""
	if e.ExpiresAt != nil && !now.Before(*e.ExpiresAt) {
		last, why = *e.ExpiresAt, ". Its lifetime is over"
	}
	if e.OrphanedAt != nil {
		if at := e.OrphanedAt.Add(s.Config().Lifetime.Grace.D()); !now.Before(at) && at.After(last) {
			why = ". Its last pull request is closed or lost its tag"
		}
	}
	if why == "" && e.StoppedAt != nil {
		why = ". It was stopped since " + e.StoppedAt.Format(time.DateOnly)
	}
	return why
}

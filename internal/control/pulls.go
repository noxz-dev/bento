package control

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"bento/internal/core"
	"bento/internal/intake"
)

// ---- the list ----------------------------------------------------------------

// PullRequests shows what the intake read last, so looking at the list costs the
// Git host nothing. Where each one belongs comes from the store and is current.
func (s *Service) PullRequests(ctx context.Context, actor core.Identity) (core.PullRequestsView, error) {
	if err := caller(actor); err != nil {
		return core.PullRequestsView{}, err
	}
	var read map[core.RepoName]intake.Reading
	var failing map[core.RepoName]string
	if s.OpenPullRequests != nil {
		read, failing = s.OpenPullRequests()
	}
	envs, err := s.Store.Environments(ctx, false)
	if err != nil {
		return core.PullRequestsView{}, err
	}
	stored, err := s.Store.PRRecords(ctx)
	if err != nil {
		return core.PullRequestsView{}, err
	}
	records := map[core.PRKey]core.PRRecord{}
	for _, r := range stored {
		records[r.PRKey] = r
	}
	out := core.PullRequestsView{PullRequests: []core.PullRequestView{}}
	repos := s.Central().Repositories()
	for _, repo := range slices.Sorted(maps.Keys(repos)) {
		found, known := read[repo]
		if !known || failing[repo] != "" {
			out.Unread = append(out.Unread, repo)
		} else if out.ReadAt.IsZero() || found.At.Before(out.ReadAt) {
			out.ReadAt = found.At
		}
		components := slices.Sorted(slices.Values(repos[repo]))
		for _, pr := range found.PullRequests {
			v := core.PullRequestView{
				PRKey: pr.PRKey, Title: pr.Title, Branch: pr.SourceBranch, Target: pr.TargetBranch, Head: pr.Head, Draft: pr.Draft,
				Author: s.author(pr), URL: pr.URL, CreatedAt: pr.CreatedAt, Components: components,
			}
			v.Mine = v.Author.Same(actor)
			if v.Asks, err = asks(pr); err != nil {
				v.Asks = "" // the title names no possible environment
			}
			r := records[pr.PRKey]
			if e := home(envs, r, pr.PRKey); e != nil {
				v.Environment = &core.PullRequestPlace{Name: e.Name, State: e.State, Role: e.RoleOf(actor), JoinedBy: r.JoinedBy}
				if m, in := e.Layers.Members[pr.PRKey.String()]; in {
					v.Environment.JoinedBy = m.JoinedBy
				}
			}
			v.Dismissed = r.Dismissed && v.Environment == nil
			if v.Build, err = s.build(ctx, pr, components); err != nil {
				return core.PullRequestsView{}, err
			}
			out.PullRequests = append(out.PullRequests, v)
		}
	}
	slices.SortStableFunc(out.PullRequests, func(a, b core.PullRequestView) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return out, nil
}

// asks is the environment a title asks for, or "".
func asks(pr core.PullRequest) (string, error) {
	tag, tagged := intake.ParseTag(pr.Title)
	switch {
	case !tagged:
		return "", nil
	case tag.Bare:
		return core.NameFromBranch(pr.SourceBranch, false), nil
	}
	return tag.Name, core.ValidateEnvName(tag.Name)
}

// build tells what is known about the images of a head without asking the
// registry. The index holds only what exists, so a gap means nothing.
func (s *Service) build(ctx context.Context, pr core.PullRequest, components []string) (string, error) {
	images, known := 0, 0
	for _, name := range components {
		image := s.Central().Components[name].Image
		if image == "" {
			continue
		}
		images++
		_, ok, err := s.Store.Image(ctx, image, pr.Head)
		if err != nil {
			return "", err
		}
		if ok {
			known++
		}
	}
	if images > 0 && known == images {
		return "ready", nil
	}
	failed, err := s.Store.BuildFailed(ctx, pr.Repo, pr.Head)
	if err != nil || !failed {
		return "", err
	}
	return "failed", nil
}

// home is the environment a pull request is in now, or nil.
func home(envs []core.Environment, r core.PRRecord, key core.PRKey) *core.Environment {
	for i, e := range envs {
		if _, member := e.Layers.Members[key.String()]; alive(e) && (member || r.Env == e.ID && !r.Dismissed) {
			return &envs[i]
		}
	}
	return nil
}

func (s *Service) residence(ctx context.Context, key core.PRKey) (*core.Environment, error) {
	envs, err := s.Store.Environments(ctx, false)
	if err != nil {
		return nil, err
	}
	r, err := s.Store.PRRecord(ctx, key)
	if err != nil {
		return nil, err
	}
	return home(envs, r, key), nil
}

// author matches the account on the Git host to a sign-in, as the intake does.
func (s *Service) author(pr core.PullRequest) core.Identity {
	author := core.Identity{Kind: core.IdentityUser, ID: strings.ToLower(pr.Author.ID), Name: pr.Author.Name}
	if s.Identity != nil {
		if id, ok := s.Identity(pr.Author); ok {
			author = id
		}
	}
	author.Admin = false
	return author
}

// ---- choosing pull requests --------------------------------------------------

// candidate is an open pull request that somebody chose.
type candidate struct {
	core.Member
	tag    intake.Tag
	tagged bool
}

// candidates reads the chosen pull requests and checks that the caller may move them.
func (s *Service) candidates(ctx context.Context, actor core.Identity, keys []core.PRKey) ([]candidate, error) {
	known := s.Central().Repositories()
	chosen := map[core.RepoName]core.PRKey{}
	for _, key := range keys {
		if _, ok := known[key.Repo]; !ok {
			return nil, invalid("the catalog has no repository %s", key.Repo)
		}
		if key.Number < 1 {
			return nil, invalid("a pull request of %s has no number", key.Repo)
		}
		if other, twice := chosen[key.Repo]; twice && other != key {
			return nil, core.Errorf(core.ReasonTagConflict, "%s and %s are of the same repository; an environment runs one of them", other, key)
		}
		chosen[key.Repo] = key
	}
	var out []candidate
	for _, repo := range slices.Sorted(maps.Keys(chosen)) {
		key := chosen[repo]
		pr, err := s.Provider.GetPullRequest(ctx, key)
		if err != nil {
			return nil, err
		}
		if pr.State != core.PROpen {
			return nil, invalid("pull request %s is not open", key)
		}
		// It leaves the environment it is in, so the caller needs a say there as well.
		from, err := s.residence(ctx, key)
		if err != nil {
			return nil, err
		}
		if from != nil {
			if err := need(*from, actor); err != nil {
				return nil, err
			}
		}
		c := candidate{Member: core.Member{
			PRKey: key, Title: pr.Title, Branch: pr.SourceBranch, Head: pr.Head, Author: s.author(pr), URL: pr.URL,
			JoinedBy: core.JoinedBySuggestion, State: core.PROpen,
		}}
		c.tag, c.tagged = intake.ParseTag(pr.Title)
		out = append(out, c)
	}
	return out, nil
}

// fits refuses an environment other than the one the title asks for, because the
// title wins and the next poll would move the pull request there.
func (c candidate) fits(env string) error {
	if !c.tagged || c.tag.Name == env || c.tag.Bare && (core.NameFromBranch(c.Branch, false) == env || core.NameFromBranch(c.Branch, true) == env) {
		return nil
	}
	wanted := c.tag.Name
	if c.tag.Bare {
		wanted = core.NameFromBranch(c.Branch, false)
	}
	return core.Errorf(core.ReasonTagConflict, "the title of %s asks for the environment %s; change the title instead", c.PRKey, wanted)
}

// called names pull requests in a sentence.
func called(pulls []candidate) string {
	var names []string
	for _, c := range pulls {
		names = append(names, c.PRKey.String())
	}
	if len(names) == 1 {
		return "pull request " + names[0]
	}
	return "pull requests " + strings.Join(names, ", ")
}

// taking adds pull requests to an environment that exists.
func (s *Service) taking(ctx context.Context, e core.Environment, rev core.Revision, pulls []candidate) (edit, error) {
	layer := maps.Clone(layers(e).Members)
	for _, c := range pulls {
		if err := c.fits(e.Name); err != nil {
			return nil, err
		}
		for _, other := range e.Layers.Members {
			if other.Repo == c.Repo && other.Number != c.Number && other.State == core.PROpen {
				return nil, core.Errorf(core.ReasonTagConflict, "%s holds pull request %s of the same repository already", e.Name, other.PRKey)
			}
		}
		m := c.Member
		if old, in := e.Layers.Members[c.PRKey.String()]; in {
			m.JoinedBy = old.JoinedBy
		}
		layer[c.PRKey.String()] = m
	}
	with := e
	with.Layers.Members = layer // the choice is the new action that ends a dismissal
	take, err := s.synced(ctx, with, rev, slices.Collect(maps.Values(layer)), layer)
	if err != nil {
		return nil, err
	}
	return func(e *core.Environment) { take(e); e.Goal = core.GoalRunning }, nil
}

// keep makes the intake hold the pull requests in an environment. Call it with
// naming held. in is empty while the environment does not exist yet: a record
// that is in a missing environment counts as dismissed.
func (s *Service) keep(ctx context.Context, id, in core.EnvID, pulls []candidate) error {
	for _, c := range pulls {
		_, err := s.Store.UpdatePRRecord(ctx, c.PRKey, func(r *core.PRRecord) {
			r.StoreJoin, r.JoinedBy, r.Dismissed, r.Left = id, core.JoinedBySuggestion, false, false
			r.Env = in
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// enter carries out a change that brings pull requests along. Their records make
// the intake keep them, so those are written first, but only when the change is
// possible at all.
func (s *Service) enter(ctx context.Context, id core.EnvID, c change, pulls []candidate) (core.ChangeResult, error) {
	if len(pulls) == 0 || c.dryRun {
		_, res, err := s.change(ctx, id, c)
		return res, err
	}
	try := c
	try.dryRun, try.noPlan = true, true
	if _, _, err := s.change(ctx, id, try); err != nil {
		return core.ChangeResult{}, err
	}
	release, err := hold(ctx, s.naming)
	if err != nil {
		return core.ChangeResult{}, err
	}
	defer release()
	if err := s.keep(ctx, id, id, pulls); err != nil {
		return core.ChangeResult{}, err
	}
	_, res, err := s.change(ctx, id, c)
	return res, err
}

// poke lets the intake report on the pull requests now, and take them out of
// where they were.
func (s *Service) poke(keys ...core.PRKey) {
	if s.PokeIntake == nil {
		return
	}
	for _, key := range keys {
		s.PokeIntake(key.Repo)
	}
}

// ---- into and out of an environment ------------------------------------------

// JoinPullRequest adds an open pull request by click or CLI.
func (s *Service) JoinPullRequest(ctx context.Context, actor core.Identity, env string, key core.PRKey, dryRun bool) (core.ChangeResult, error) {
	if err := s.changing(actor, dryRun); err != nil {
		return core.ChangeResult{}, err
	}
	e, err := s.find(ctx, actor, env)
	if err != nil {
		return core.ChangeResult{}, err
	}
	if e.Name == core.MainEnvName {
		return core.ChangeResult{}, invalid("the environment %s runs main only", e.Name)
	}
	if err := need(e, actor); err != nil {
		return core.ChangeResult{}, err
	}
	pulls, err := s.candidates(ctx, actor, []core.PRKey{key})
	if err != nil {
		return core.ChangeResult{}, err
	}
	res, err := s.enter(ctx, e.ID, change{
		actor: actor, cause: core.Cause{Actor: actor.String(), Intent: "pull-request-joined"}, say: "Pull request " + key.String() + " joined", dryRun: dryRun,
		prepare: func(ctx context.Context, e core.Environment, rev core.Revision) (edit, error) {
			return s.taking(ctx, e, rev, pulls)
		},
	}, pulls)
	if err == nil && !dryRun {
		s.poke(key)
	}
	return res, err
}

// LeavePullRequest takes a pull request out of its environment by click or CLI.
// It is dismissed as after a destroy, so its tag does not bring it back.
func (s *Service) LeavePullRequest(ctx context.Context, actor core.Identity, env string, key core.PRKey, dryRun bool) (core.ChangeResult, error) {
	if err := s.changing(actor, dryRun); err != nil {
		return core.ChangeResult{}, err
	}
	e, err := s.find(ctx, actor, env)
	if err != nil {
		return core.ChangeResult{}, err
	}
	if err := need(e, actor); err != nil {
		return core.ChangeResult{}, err
	}
	title, err := s.titleIn(ctx, e, key)
	if err != nil {
		return core.ChangeResult{}, err
	}
	c := change{
		actor: actor, cause: core.Cause{Actor: actor.String(), Intent: "pull-request-left"}, say: "Pull request " + key.String() + " was taken out", dryRun: true,
		prepare: func(_ context.Context, e core.Environment, _ core.Revision) (edit, error) {
			if e.Layers.Members[key.String()].State == core.PRCompleted {
				return nil, invalid("pull request %s is merged; it leaves by itself when main has an image that contains it", key)
			}
			return func(e *core.Environment) {
				delete(e.Layers.Members, key.String())
				unpin(&e.Layers)
			}, nil
		},
	}
	if _, res, err := s.change(ctx, e.ID, c); err != nil || dryRun {
		return res, err
	}
	release, err := hold(ctx, s.naming)
	if err != nil {
		return core.ChangeResult{}, err
	}
	defer release()
	// The record comes first: a poll that comes in between must not bring it back.
	tag := ""
	if t, ok := intake.ParseTag(title); ok {
		tag = t.String()
	}
	now := intake.Until(time.Now())
	_, err = s.Store.UpdatePRRecord(ctx, key, func(r *core.PRRecord) {
		r.Dismissed, r.DismissedTag, r.DismissedCmd = true, tag, max(r.LastCommentAt, now)
		r.Env, r.StoreJoin, r.JoinedBy = "", "", ""
	})
	if err != nil {
		return core.ChangeResult{}, err
	}
	c.dryRun = false
	_, res, err := s.change(ctx, e.ID, c)
	if err == nil {
		s.poke(key)
	}
	return res, err
}

// titleIn is the title with which a pull request is in an environment. One that
// asks for the environment and waits, because another one of its repository does
// the same, counts too: taking it out settles that conflict.
func (s *Service) titleIn(ctx context.Context, e core.Environment, key core.PRKey) (string, error) {
	if m, member := e.Layers.Members[key.String()]; member {
		return m.Title, nil
	}
	r, err := s.Store.PRRecord(ctx, key)
	if err != nil {
		return "", err
	}
	if r.Dismissed || r.Env != e.ID && r.StoreJoin != e.ID {
		return "", core.Errorf(core.ReasonNotFound, "pull request %s is not in %s", key, e.Name)
	}
	pr, err := s.Provider.GetPullRequest(ctx, key)
	return pr.Title, err
}

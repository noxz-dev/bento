package control

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"bento/internal/core"
	"bento/internal/intake"
	"bento/internal/resolver"
)

// Intake is what the pull request intake uses instead of the operations. It has
// checked who asked already.
func (s *Service) Intake() intake.Control { return intakeControl{s} }

type intakeControl struct{ s *Service }

var _ intake.Control = intakeControl{}

func (c intakeControl) SyncMembers(ctx context.Context, name string, members []core.Member, cause core.Cause) (core.Environment, error) {
	s := c.s
	layer := map[string]core.Member{}
	for _, m := range members {
		m.Author.Admin = false
		layer[m.PRKey.String()] = m
	}
	for range attempts {
		e, err := s.holder(ctx, name)
		if err != nil {
			return core.Environment{}, err
		}
		if e != nil {
			_, _, err := s.change(ctx, e.ID, change{
				actor: core.SystemIdentity, cause: cause, say: told(cause, layer), noPlan: true,
				prepare: func(ctx context.Context, e core.Environment, rev core.Revision) (edit, error) {
					return s.synced(ctx, e, rev, members, layer)
				},
			})
			if core.IsReason(err, core.ReasonConflict) {
				if now, err := s.Store.Environment(ctx, e.ID); err == nil && !alive(now) {
					continue // destroyed in between; the records decide whether it may come back
				}
			}
			if err != nil {
				return core.Environment{}, err
			}
			return s.Store.Environment(ctx, e.ID)
		}
		first := slices.IndexFunc(members, func(m core.Member) bool { return m.State == core.PROpen })
		if first < 0 {
			return core.Environment{}, core.Errorf(core.ReasonNotFound, "there is no environment %s", name)
		}
		if err := core.ValidateEnvName(name); err != nil {
			return core.Environment{}, err
		}
		res, err := s.create(ctx, newborn{
			name: name, owner: members[first].Author, cause: cause, say: "Created for pull request " + members[first].PRKey.String(), noPlan: true,
			layers: func(_ context.Context, empty core.Environment) (core.Layers, error) {
				l := empty.Layers
				l.Members = maps.Clone(layer)
				return l, nil
			},
			expires: func(time.Time) (*time.Time, error) { return nil, nil }, // the pull requests keep it alive
			allowed: func(ctx context.Context) error { return s.newcomers(ctx, nil, members) },
		})
		if errors.Is(err, errTaken) {
			continue
		}
		if err != nil {
			return core.Environment{}, err
		}
		return s.Store.Environment(ctx, res.ID)
	}
	return core.Environment{}, core.Errorf(core.ReasonConflict, "the environment %s changes too often", name)
}

func (s *Service) synced(ctx context.Context, e core.Environment, rev core.Revision, members []core.Member, layer map[string]core.Member) (edit, error) {
	if err := s.newcomers(ctx, e.Layers.Members, members); err != nil {
		return nil, err
	}
	pushed := false
	taken := map[string]bool{} // overrides that a pull request takes over
	for _, m := range members {
		if m.State != core.PROpen {
			continue
		}
		pushed = pushed || e.Layers.Members[m.PRKey.String()].Head != m.Head
		for name, o := range e.Layers.Overrides {
			if o.Ref == m.Branch && !o.Pinned && s.repositoryOf(rev, name) == m.Repo {
				taken[name] = true
			}
		}
	}
	return func(e *core.Environment) {
		e.Layers.Members = maps.Clone(layer)
		for name := range taken {
			delete(e.Layers.Overrides, name)
		}
		unpin(&e.Layers)
		if pushed {
			e.Goal = core.GoalRunning
		}
	}, nil
}

// told writes a cause of the intake for the timeline.
func told(cause core.Cause, members map[string]core.Member) string {
	key := strings.TrimPrefix(cause.Actor, "pr:")
	what := map[string]string{
		"pull-request-joined":    "joined",
		"pull-request-left":      "left",
		"pull-request-completed": "was merged",
		"pull-request-open":      "was opened again",
		"pull-request-edited":    "was edited",
	}[cause.Intent]
	switch {
	case cause.Intent == "override-updated":
		what = "is at commit " + members[key].Head.Short()
	case what == "" || key == cause.Actor:
		return "The pull requests changed"
	}
	return "Pull request " + key + " " + what
}

func (c intakeControl) SetConflict(ctx context.Context, id core.EnvID, message string) error {
	_, err := c.s.Store.UpdateEnvironment(ctx, id, func(e *core.Environment) (*core.Revision, []core.Event, error) {
		if e.Conflict == message || !alive(*e) {
			return nil, nil, core.ErrNoChange
		}
		e.Conflict = message
		ev := core.Event{Type: "action", Actor: core.SystemIdentity.String(), State: e.State, Reason: core.ReasonTagConflict, Message: message}
		if message == "" {
			ev.Reason, ev.Message = "", "The tags do not contradict each other any more"
		}
		return nil, []core.Event{ev}, nil
	})
	return err
}

func (c intakeControl) MoveMerged(ctx context.Context, id core.EnvID, key core.PRKey, commit core.Commit) error {
	s := c.s
	_, _, err := s.change(ctx, id, change{
		actor: core.SystemIdentity, cause: core.Cause{Actor: resolver.MemberSource(key), Intent: "merged"}, noPlan: true,
		say: fmt.Sprintf("Pull request %s is on main; its components follow the baseline at commit %s", key, commit.Short()),
		prepare: func(ctx context.Context, e core.Environment, rev core.Revision) (edit, error) {
			names, err := s.Resolver.OnMain(ctx, key.Repo, commit)
			if err != nil {
				return nil, err
			}
			next := maps.Clone(layers(e).Baseline.Commits)
			for _, name := range names {
				// A refresh may have brought something newer already.
				if now := next[name]; now != "" {
					newer, err := s.Resolver.Contains(ctx, key.Repo, commit, now)
					if err != nil {
						return nil, err
					}
					if newer {
						continue
					}
				}
				next[name] = commit
			}
			for name, now := range next {
				if slices.Contains(names, name) || s.repositoryOf(rev, name) != key.Repo || now == commit {
					continue
				}
				gone, err := s.Resolver.Contains(ctx, key.Repo, now, commit)
				if err != nil {
					return nil, err
				}
				if gone { // the pull request removed the component
					delete(next, name)
				}
			}
			return func(e *core.Environment) {
				delete(e.Layers.Members, key.String())
				unpin(&e.Layers)
				e.Layers.Baseline.Commits = maps.Clone(next)
			}, nil
		},
	})
	return err
}

func (c intakeControl) FollowBranches(ctx context.Context, id core.EnvID, heads map[string]core.Commit) error {
	_, _, err := c.s.change(ctx, id, change{
		actor: core.SystemIdentity, cause: core.Cause{Actor: core.SystemIdentity.String(), Intent: "override-updated"}, noPlan: true,
		say: "New commits on the branch of " + strings.Join(slices.Sorted(maps.Keys(heads)), ", "),
		prepare: always(func(e *core.Environment) {
			for name, head := range heads {
				o, ok := e.Layers.Overrides[name]
				if !ok || o.Pinned || o.Ref == "" || o.Commit == head {
					continue
				}
				o.Commit = head
				e.Layers.Overrides[name] = o
				e.Goal = core.GoalRunning
			}
		}),
	})
	return err
}

func (c intakeControl) Redeploy(ctx context.Context, id core.EnvID, components []string, actor core.Identity) error {
	say := "Redeployed everything"
	if len(components) > 0 {
		say = "Redeployed " + strings.Join(components, ", ")
	}
	_, _, err := c.s.change(ctx, id, change{
		actor: actor, cause: core.Cause{Actor: actor.String(), Intent: "redeploy"}, say: say, again: true, noPlan: true,
		prepare: func(_ context.Context, _ core.Environment, rev core.Revision) (edit, error) {
			return redeploy(rev, components)
		},
	})
	return err
}

// Status is for a comment that everybody in the repository can read, so it
// never holds a login.
func (c intakeControl) Status(ctx context.Context, id core.EnvID) (core.Status, error) {
	e, err := c.s.Store.Environment(ctx, id)
	if err != nil {
		return core.Status{}, err
	}
	return c.s.status(ctx, e, core.Identity{})
}

// residence is the environment a pull request is in now, or nil.
func (s *Service) residence(ctx context.Context, key core.PRKey) (*core.Environment, error) {
	envs, err := s.Store.Environments(ctx, false)
	if err != nil {
		return nil, err
	}
	r, err := s.Store.PRRecord(ctx, key)
	if err != nil {
		return nil, err
	}
	for i, e := range envs {
		if _, member := e.Layers.Members[key.String()]; alive(e) && (member || r.Env == e.ID && !r.Dismissed) {
			return &envs[i], nil
		}
	}
	return nil, nil
}

// JoinPullRequest adds an open pull request by click or CLI.
func (s *Service) JoinPullRequest(ctx context.Context, actor core.Identity, env string, key core.PRKey, dryRun bool) (core.ChangeResult, error) {
	if err := s.changing(actor, dryRun); err != nil {
		return core.ChangeResult{}, err
	}
	if _, known := s.Central().Repositories()[key.Repo]; !known {
		return core.ChangeResult{}, invalid("the catalog has no repository %s", key.Repo)
	}
	e, err := s.find(ctx, actor, env)
	if err != nil {
		return core.ChangeResult{}, err
	}
	if e.Name == core.MainEnvName {
		return core.ChangeResult{}, invalid("the environment %s runs main only", e.Name)
	}
	pr, err := s.Provider.GetPullRequest(ctx, key)
	if err != nil {
		return core.ChangeResult{}, err
	}
	if pr.State != core.PROpen {
		return core.ChangeResult{}, invalid("pull request %s is not open", key)
	}
	author, matched := core.Identity{Kind: core.IdentityUser, ID: strings.ToLower(pr.Author.ID), Name: pr.Author.Name}, false
	if s.Identity != nil {
		if id, ok := s.Identity(pr.Author); ok {
			author, matched = id, true
		}
	}
	author.Admin = false
	if !(matched && author.Same(actor)) {
		if e.RoleOf(actor) != core.RoleOwner {
			return core.ChangeResult{}, core.Errorf(core.ReasonForbidden, "only the author of the pull request and the owners of %s can add it", e.Name)
		}
		from, err := s.residence(ctx, key)
		if err != nil {
			return core.ChangeResult{}, err
		}
		if from != nil && from.ID != e.ID && from.RoleOf(actor) != core.RoleOwner {
			return core.ChangeResult{}, core.Errorf(core.ReasonForbidden, "the pull request is in the environment %s; only its author and the owners of %s can take it out", from.Name, from.Name)
		}
	}
	if tag, ok := intake.ParseTag(pr.Title); ok {
		wanted := tag.Name
		if tag.Bare {
			wanted = core.NameFromBranch(pr.SourceBranch, false)
		}
		if wanted != e.Name && !(tag.Bare && core.NameFromBranch(pr.SourceBranch, true) == e.Name) {
			return core.ChangeResult{}, core.Errorf(core.ReasonTagConflict, "the title of %s asks for the environment %s; change the title instead", key, wanted)
		}
	}
	m := core.Member{
		PRKey: key, Title: pr.Title, Branch: pr.SourceBranch, Head: pr.Head, Author: author, URL: pr.URL,
		JoinedBy: core.JoinedBySuggestion, State: core.PROpen,
	}
	c := change{
		actor: actor, cause: core.Cause{Actor: actor.String(), Intent: "pull-request-joined"}, say: "Pull request " + key.String() + " joined", dryRun: true,
		prepare: func(ctx context.Context, e core.Environment, rev core.Revision) (edit, error) {
			for _, other := range e.Layers.Members {
				if other.Repo == key.Repo && other.Number != key.Number && other.State == core.PROpen {
					return nil, core.Errorf(core.ReasonTagConflict, "%s holds pull request %s of the same repository already", e.Name, other.PRKey)
				}
			}
			if old, in := e.Layers.Members[key.String()]; in {
				m.JoinedBy = old.JoinedBy
			}
			members := slices.Collect(maps.Values(e.Layers.Members))
			members = append(slices.DeleteFunc(members, func(o core.Member) bool { return o.PRKey == key }), m)
			layer := maps.Clone(e.Layers.Members)
			filled(&layer)
			layer[key.String()] = m
			known := maps.Clone(layer) // the click is the new action that ends a dismissal
			with := e
			with.Layers.Members = known
			take, err := s.synced(ctx, with, rev, members, layer)
			return func(e *core.Environment) { take(e); e.Goal = core.GoalRunning }, err
		},
	}
	// The record makes the intake keep the pull request, so it is written first,
	// but only when the join is possible at all.
	if _, res, err := s.change(ctx, e.ID, c); err != nil || dryRun {
		return res, err
	}
	release, err := hold(ctx, s.naming)
	if err != nil {
		return core.ChangeResult{}, err
	}
	defer release()
	_, err = s.Store.UpdatePRRecord(ctx, key, func(r *core.PRRecord) {
		r.StoreJoin, r.JoinedBy, r.Dismissed, r.Left = e.ID, core.JoinedBySuggestion, false, false
		r.Env = e.ID
	})
	if err != nil {
		return core.ChangeResult{}, err
	}
	c.dryRun = false
	_, res, err := s.change(ctx, e.ID, c)
	return res, err
}

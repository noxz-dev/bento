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
			_, err := s.change(ctx, e.ID, change{
				actor: core.SystemIdentity, cause: cause, say: told(cause, layer), noPlan: true,
				prepare: func(ctx context.Context, e core.Environment, rev core.Revision) (edit, error) {
					return s.synced(ctx, e, rev, layer)
				},
			})
			if core.IsReason(err, core.ReasonConflict) {
				if now, err := s.Store.Environment(ctx, e.ID); err == nil && !now.Alive() {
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
		res, err := s.create(ctx, newborn{
			name: name, creator: members[first].Author, cause: cause, say: "Created for pull request " + members[first].PRKey.String(), noPlan: true,
			layers: func(_ context.Context, empty core.Environment) (core.Layers, error) {
				l := empty.Layers
				l.Members = maps.Clone(layer)
				return l, nil
			},
			expires: func(time.Time) (*time.Time, error) { return nil, nil }, // the pull requests keep it alive
			allowed: func(ctx context.Context) error { return s.newcomers(ctx, nil, layer) },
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

func (s *Service) synced(ctx context.Context, e core.Environment, rev core.Revision, members map[string]core.Member) (edit, error) {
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
		e.Layers.Members = maps.Clone(members)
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
	case what == "":
		return "The pull requests changed"
	}
	return "Pull request " + key + " " + what
}

func (c intakeControl) SetConflict(ctx context.Context, id core.EnvID, message string) error {
	_, err := c.s.Store.UpdateEnvironment(ctx, id, func(e *core.Environment) (*core.Revision, []core.Event, error) {
		if e.Conflict == message || !e.Alive() {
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
	_, err := s.change(ctx, id, change{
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

func (c intakeControl) FollowBranches(ctx context.Context, id core.EnvID, heads map[string]core.Override) error {
	_, err := c.s.change(ctx, id, change{
		actor: core.SystemIdentity, cause: core.Cause{Actor: core.SystemIdentity.String(), Intent: "override-updated"}, noPlan: true,
		say: "New commits on the branch of " + strings.Join(slices.Sorted(maps.Keys(heads)), ", "),
		prepare: always(func(e *core.Environment) {
			for name, head := range heads {
				o := e.Layers.Overrides[name]
				if o.Pinned || o.Ref != head.Ref || o.Commit == head.Commit {
					continue
				}
				o.Commit = head.Commit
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
	_, err := c.s.change(ctx, id, change{
		actor: actor, cause: core.Cause{Actor: actor.String(), Intent: "redeploy"}, say: say, again: true, noPlan: true,
		prepare: func(_ context.Context, _ core.Environment, rev core.Revision) (edit, error) {
			return redeploy(rev, components)
		},
	})
	return err
}

func (c intakeControl) Retest(ctx context.Context, id core.EnvID, actor core.Identity) error {
	if c.s.tests == nil {
		return errNoTests
	}
	_, err := c.s.tests.Retest(ctx, id, actor.String())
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

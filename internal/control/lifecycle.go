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
	"bento/internal/reconciler/plan"
	"bento/internal/resolver"
)

// on finds an environment and changes it.
func (s *Service) on(ctx context.Context, env string, c change) (core.ChangeResult, error) {
	if err := s.changing(c.actor, c.dryRun); err != nil {
		return core.ChangeResult{}, err
	}
	e, err := s.find(ctx, c.actor, env)
	if err != nil {
		return core.ChangeResult{}, err
	}
	if c.cause.Actor == "" {
		c.cause.Actor = c.actor.String()
	}
	_, res, err := s.change(ctx, e.ID, c)
	return res, err
}

// always is for edits that need no look at the environment.
func always(do edit) func(context.Context, core.Environment, core.Revision) (edit, error) {
	return func(context.Context, core.Environment, core.Revision) (edit, error) { return do, nil }
}

func (s *Service) Stop(ctx context.Context, actor core.Identity, env string, dryRun bool) (core.ChangeResult, error) {
	return s.on(ctx, env, change{
		actor: actor, need: core.RoleMember, cause: core.Cause{Intent: "stop"}, say: "Stopped", dryRun: dryRun,
		prepare: always(func(e *core.Environment) { e.Goal, e.Asleep = core.GoalStopped, false }),
	})
}

// End puts an environment to sleep or destroys it because its time is over. due is asked
// again in the transaction that ends it: somebody may have joined, extended or
// used the environment since the caller looked. Then nothing happens.
func (s *Service) End(ctx context.Context, id core.EnvID, goal core.Goal, due func(core.Environment) bool) error {
	if goal == core.GoalDestroyed {
		_, err := s.destroy(ctx, core.SystemIdentity, string(id), core.ConfirmRequest{Confirm: true}, due)
		return err
	}
	_, _, err := s.change(ctx, id, change{
		actor: core.SystemIdentity, cause: core.Cause{Actor: core.SystemIdentity.String(), Intent: "stop"}, say: "Stopped because nobody used it", noPlan: true, due: due,
		prepare: always(func(e *core.Environment) { e.Goal, e.Asleep = goal, true }),
	})
	return err
}

func (s *Service) Start(ctx context.Context, actor core.Identity, env string, dryRun bool) (core.ChangeResult, error) {
	return s.on(ctx, env, change{
		actor: actor, need: core.RoleMember, cause: core.Cause{Intent: "start"}, say: "Started", dryRun: dryRun,
		prepare: always(func(e *core.Environment) { e.Goal, e.Asleep = core.GoalRunning, false }),
	})
}

func (s *Service) ResetData(ctx context.Context, actor core.Identity, env string, req core.ConfirmRequest) (core.ChangeResult, error) {
	return s.on(ctx, env, change{
		actor: actor, need: core.RoleOwner, cause: core.Cause{Intent: "reset-data"}, say: "Asked for a data reset", dryRun: req.DryRun, again: true,
		prepare: func(_ context.Context, e core.Environment, _ core.Revision) (edit, error) {
			if !req.Confirm && !req.DryRun {
				return nil, core.Errorf(core.ReasonConfirmNeeded, "a reset deletes all data of %s", e.Name)
			}
			return func(e *core.Environment) {
				e.ResetWanted, e.Goal = e.Applied.DataEpoch+1, core.GoalRunning
			}, nil
		},
	})
}

func (s *Service) Extend(ctx context.Context, actor core.Identity, env string, by core.Duration, dryRun bool) (core.ChangeResult, error) {
	if by <= 0 {
		return core.ChangeResult{}, invalid("the extension must be positive")
	}
	return s.on(ctx, env, change{
		actor: actor, need: core.RoleOwner, cause: core.Cause{Intent: "extend"}, say: "Extended the lifetime by " + short(by.D()), noPlan: true, dryRun: dryRun,
		prepare: func(_ context.Context, e core.Environment, _ core.Revision) (edit, error) {
			now := time.Now()
			end := now
			if e.ExpiresAt != nil && e.ExpiresAt.After(now) {
				end = *e.ExpiresAt
			}
			end = end.Add(by.D())
			if limit := s.Config().Quota(actor.Kind).MaxLifetime.D(); end.Sub(now) > limit && actor.Kind != core.IdentitySystem {
				return nil, core.Errorf(core.ReasonQuotaExceeded, "the environment would live until %s; at most %s from now is possible", end.UTC().Format("2006-01-02 15:04 MST"), short(limit))
			}
			return func(e *core.Environment) { e.ExpiresAt, e.WarnedAt = &end, nil }, nil
		},
	})
}

// SetOwners names the owners. Whose quota carries the environment changes only
// to somebody who agrees to that: the caller, an agent the caller answers for, or
// the first owner when an admin decides.
func (s *Service) SetOwners(ctx context.Context, actor core.Identity, env string, owners []core.Identity, dryRun bool) (core.ChangeResult, error) {
	if actor.Kind == core.IdentityAgent {
		return core.ChangeResult{}, core.Errorf(core.ReasonForbidden, "an agent cannot name owners")
	}
	var next []core.Identity
	var names []string
	for _, o := range owners {
		o.ID, o.Admin = strings.TrimSpace(o.ID), false
		switch {
		case o.ID == "":
			return core.ChangeResult{}, invalid("an owner has no ID")
		case o.Kind == "" || o.Kind == core.IdentityUser:
			o.Kind, o.ID, o.Responsible = core.IdentityUser, strings.ToLower(o.ID), ""
		case o.Kind != core.IdentityAgent:
			return core.ChangeResult{}, invalid("a %s cannot own an environment", o.Kind)
		}
		if !slices.ContainsFunc(next, o.Same) {
			next, names = append(next, o), append(names, o.ID)
		}
	}
	if len(next) == 0 {
		return core.ChangeResult{}, invalid("name at least one owner")
	}
	return s.on(ctx, env, change{
		actor: actor, need: core.RoleOwner, cause: core.Cause{Intent: "owners"}, say: "The owners are " + strings.Join(names, ", "), noPlan: true, dryRun: dryRun,
		prepare: func(ctx context.Context, e core.Environment, _ core.Revision) (edit, error) {
			if e.Name == core.MainEnvName {
				return nil, invalid("bento owns the environment %s", e.Name)
			}
			wanted := slices.Clone(next)
			for i, o := range wanted {
				if j := slices.IndexFunc(e.Owners, o.Same); j >= 0 {
					wanted[i] = e.Owners[j] // keeps the name, and the person behind an agent
				} else if o.Kind == core.IdentityAgent {
					responsible, err := s.responsible(ctx, o.ID)
					if err != nil {
						return nil, err
					}
					wanted[i].Responsible = responsible
				}
			}
			carrier := e.CarriedBy()
			if !slices.ContainsFunc(wanted, carrier.Same) {
				agrees := func(o core.Identity) bool {
					return o.Same(actor) || actor.Admin || o.Kind == core.IdentityAgent && o.Responsible == actor.ID
				}
				if i := slices.IndexFunc(wanted, agrees); i >= 0 {
					carrier = wanted[i]
					if err := s.room(ctx, carrier); err != nil {
						return nil, err
					}
				}
			}
			return func(e *core.Environment) { e.Owners, e.Carrier = slices.Clone(wanted), carrier }, nil
		},
	})
}

// ---- redeploy -----------------------------------------------------------------

func (s *Service) Redeploy(ctx context.Context, actor core.Identity, env string, req core.RedeployRequest) (core.ChangeResult, error) {
	role := core.RoleMember
	if req.RefreshBaseline {
		role = core.RoleOwner
	}
	var components []string
	say := "Redeployed everything"
	if req.Component != "" {
		components, say = []string{req.Component}, "Redeployed "+req.Component
	}
	c := change{
		actor: actor, need: role, cause: core.Cause{Intent: "redeploy"}, say: say, dryRun: req.DryRun, again: true,
		prepare: func(_ context.Context, _ core.Environment, rev core.Revision) (edit, error) {
			return redeploy(rev, components)
		},
	}
	if !req.DryRun && req.SkipJobWait {
		// Said before the change, so that the run it starts knows.
		e, err := s.find(ctx, actor, env)
		if err != nil {
			return core.ChangeResult{}, err
		}
		if err := need(e, actor, role); err != nil {
			return core.ChangeResult{}, err
		}
		s.Manager.SkipJobWait(e.ID)
	}
	if !req.RefreshBaseline {
		return s.on(ctx, env, c)
	}
	plain := c.prepare
	c.say += " with a newer baseline"
	c.guard, c.recompose = s.passesSchema, true
	c.prepare = func(ctx context.Context, e core.Environment, rev core.Revision) (edit, error) {
		again, err := plain(ctx, e, rev)
		if err != nil {
			return nil, err
		}
		move, err := s.refreshed(ctx, e, rev)
		return func(e *core.Environment) { move(e); again(e) }, err
	}
	res, err := s.on(ctx, env, c)
	skipped, ok := asSkipped(err)
	if !ok {
		return res, err
	}
	if !req.DryRun {
		if err := s.markBehind(ctx, skipped.env); err != nil {
			return core.ChangeResult{}, err
		}
	}
	c.prepare, c.guard, c.say, c.recompose = plain, nil, say, false
	if res, err = s.on(ctx, env, c); err == nil {
		res.Plan.Problems = append(res.Plan.Problems, plan.Problems(skipped.why)...)
	}
	return res, err
}

// redeploy asks for new containers without a new revision. A job runs again.
func redeploy(rev core.Revision, components []string) (edit, error) {
	names := slices.Clone(components)
	for _, name := range names {
		d, ok := rev.Descriptors[name]
		switch {
		case name == core.GateService:
		case !ok:
			return nil, core.Errorf(core.ReasonNotFound, "the environment has no component %s", name)
		case d.Kind == core.KindJob && d.Stage == core.StageOnDemand:
			return nil, invalid("%s is an on-demand job; run it instead of redeploying it", name)
		}
	}
	if len(names) == 0 {
		names = []string{"*"}
	}
	return func(e *core.Environment) {
		for _, name := range names {
			bump(e, name)
		}
		e.Goal = core.GoalRunning
	}, nil
}

// ---- refresh ------------------------------------------------------------------

// skipped is the answer of guard to a refresh that must not happen.
type skipped struct {
	env core.EnvID
	why *core.Error
}

func (s skipped) Error() string { return s.why.Error() }

func asSkipped(err error) (skipped, bool) {
	s, ok := err.(skipped)
	return s, ok
}

// Refresh moves the baseline to the verified one and takes over what the central
// catalog says now. When the migrator's branch
// would lack migrations of it, nothing changes and the environment is marked as
// behind. The nightly refresh, which acts as the system, also leaves alone what
// would cost data, what runs a job, and what does not want updates.
func (s *Service) Refresh(ctx context.Context, actor core.Identity, env string, dryRun bool) (core.ChangeResult, error) {
	system := actor.Kind == core.IdentitySystem
	c := change{
		actor: actor, need: core.RoleOwner, cause: core.Cause{Intent: "refresh"}, say: "Moved to a newer baseline", dryRun: dryRun, guard: s.passesSchema, recompose: true,
		prepare: func(ctx context.Context, e core.Environment, rev core.Revision) (edit, error) {
			if system && e.Name != core.MainEnvName && (!e.Layers.Policy.AutoUpdate || s.Manager.JobRunning(e.ID)) {
				return func(*core.Environment) {}, nil
			}
			return s.refreshed(ctx, e, rev)
		},
	}
	res, err := s.on(ctx, env, c)
	skip, ok := asSkipped(err)
	if !ok {
		return res, err
	}
	if !dryRun {
		if err := s.markBehind(ctx, skip.env); err != nil {
			return core.ChangeResult{}, err
		}
	}
	e, err := s.Store.Environment(ctx, skip.env)
	if err != nil {
		return core.ChangeResult{}, err
	}
	return core.ChangeResult{Name: e.Name, ID: e.ID, Revision: e.Revision, DryRun: dryRun, Plan: core.Plan{
		Actions: []core.PlanAction{}, Recreates: []string{}, MemoryBytes: e.Reserved, Problems: plan.Problems(skip.why),
	}}, nil
}

// passesSchema refuses a baseline that the environment's branches cannot follow.
func (s *Service) passesSchema(ctx context.Context, next core.Environment, rev core.Revision) error {
	_, err := s.Resolver.CheckSchema(ctx, next, rev)
	reason := core.ReasonOf(err)
	system := rev.Cause.Actor == core.SystemIdentity.String()
	if reason == core.ReasonOverrideBehindBaseline || (reason == core.ReasonDataResetRequired && system && next.Layers.Policy.OnSchemaConflict != "reset") {
		why := core.Errorf(reason, "the baseline stays, because %s", plan.Message(err))
		if e, ok := errors.AsType[*core.Error](err); ok {
			why.Component, why.Missing = e.Component, e.Missing
		}
		return skipped{next.ID, why}
	}
	if reason == core.ReasonDataResetRequired {
		return nil // the owner is asked, as after any other change
	}
	return err
}

func (s *Service) markBehind(ctx context.Context, id core.EnvID) error {
	_, err := s.Store.UpdateEnvironment(ctx, id, func(e *core.Environment) (*core.Revision, []core.Event, error) {
		if slices.Contains(e.Behind, refreshSkipped) {
			return nil, nil, core.ErrNoChange
		}
		e.Behind = append(e.Behind, refreshSkipped)
		return nil, []core.Event{{Type: "action", Actor: core.SystemIdentity.String(), State: e.State, Message: "The baseline could not move: the migrator's branch lacks migrations of main"}}, nil
	})
	return err
}

// refreshed works out the new baseline. A component whose commit is already
// newer than the target keeps it: that is a merged pull request, which must not
// disappear from the environment until the verified baseline contains it.
func (s *Service) refreshed(ctx context.Context, e core.Environment, rev core.Revision) (edit, error) {
	target, err := s.newest(ctx, e.Name)
	if err != nil {
		return nil, err
	}
	now := layers(e).Baseline.Commits
	repos := map[string]core.RepoName{}
	at := map[core.RepoName]core.Commit{} // what the target has of a repository
	for name := range target.Commits {
		if repo := s.repositoryOf(rev, name); repo != "" {
			repos[name], at[repo] = repo, target.Commits[name]
		}
	}
	next := maps.Clone(target.Commits)
	ahead := map[core.RepoName]bool{}
	for _, name := range slices.Sorted(maps.Keys(now)) {
		repo := s.repositoryOf(rev, name)
		wanted, has := next[name]
		if !has {
			wanted = at[repo]
		}
		if repo == "" || wanted == now[name] {
			continue
		}
		newer := wanted == ""
		if !newer {
			if newer, err = s.Resolver.Contains(ctx, repo, wanted, now[name]); err != nil {
				return nil, err
			}
		}
		if newer {
			next[name], ahead[repo] = now[name], true
		}
	}
	for name := range target.Commits { // gone from main in the newer commit that the environment has
		if _, had := now[name]; !had && ahead[repos[name]] {
			delete(next, name)
		}
	}
	return func(e *core.Environment) {
		e.Behind = slices.DeleteFunc(e.Behind, func(name string) bool { return name == refreshSkipped })
		if !maps.Equal(next, e.Layers.Baseline.Commits) {
			e.Layers.Baseline = core.Baseline{Ref: target.Ref, PinnedAt: target.PinnedAt, Commits: maps.Clone(next)}
		}
	}, nil
}

// ---- rollback -----------------------------------------------------------------

// Rollback makes a new revision with the content of an older one.
func (s *Service) Rollback(ctx context.Context, actor core.Identity, env string, number int, req core.ConfirmRequest) (core.ChangeResult, error) {
	var old core.Revision
	return s.on(ctx, env, change{
		actor: actor, need: core.RoleOwner, dryRun: req.DryRun,
		cause: core.Cause{Intent: "rollback"}, say: fmt.Sprintf("Rolled back to revision %d", number),
		asks: fmt.Sprintf("a rollback to revision %d", number), confirmed: req.Confirm,
		prepare: func(ctx context.Context, e core.Environment, now core.Revision) (edit, error) {
			var err error
			if old, err = s.Store.Revision(ctx, e.ID, number); core.IsReason(err, core.ReasonNotFound) {
				return nil, core.Errorf(core.ReasonNotFound, "%s has no revision %d", e.Name, number)
			} else if err != nil {
				return nil, err
			}
			if number == e.Revision {
				return nil, invalid("%s is at revision %d already", e.Name, number)
			}
			if !req.Confirm && !req.DryRun {
				for _, name := range slices.Sorted(maps.Keys(now.Dependencies)) {
					if mode, has := old.Dependencies[name]; has && mode != now.Dependencies[name] {
						return nil, core.Errorf(core.ReasonConfirmNeeded, "revision %d has %s in mode %s; changing the mode deletes its data in this environment", number, name, mode)
					}
				}
			}
			l := s.layersOf(e, old, actor)
			return func(e *core.Environment) { e.Layers = l }, nil
		},
		revision: func(next core.Environment) core.Revision {
			r := old
			r.RollbackOf, r.Policy, r.CreatedAt = old.Number, next.Layers.Policy, time.Time{}
			return r
		},
	})
}

// layersOf finds the layers that lead to an old revision, so that later changes
// build on it. Members stay, because titles and comments decide about them. What
// would move away from the old commits by following is pinned. A pin that holds
// back a pull request has that pull request as its source and ends with it, see
// unpin: otherwise the merged feature would never arrive.
func (s *Service) layersOf(e core.Environment, old core.Revision, by core.Identity) core.Layers {
	l := clone(e).Layers
	l.Baseline = old.Baseline
	// The data of a server that the old revision does not need stays, so its mode
	// does too. Without it, whatever needs the server next would replace the data.
	servers := s.Central().Dependencies
	maps.DeleteFunc(l.Dependencies, func(name string, _ core.Mode) bool {
		_, server := servers[name]
		_, needed := old.Dependencies[name]
		return !server || needed
	})
	if l.Dependencies == nil {
		l.Dependencies = map[string]core.Mode{}
	}
	for name, m := range old.Dependencies {
		if m == core.ModeDedicated {
			l.Dependencies[name] = m
		}
	}
	covered := map[core.RepoName]core.Member{}
	for _, m := range l.Members {
		// As in the composition: a merged one that waits for its image gives way to the next.
		if other, two := covered[m.Repo]; !two || other.State != core.PROpen && (m.State == core.PROpen || m.Number > other.Number) {
			covered[m.Repo] = m
		}
	}
	l.Overrides = map[string]core.Override{}
	for name, pin := range old.Components {
		member, has := covered[s.repositoryOf(old, name)]
		switch now, overridden := e.Layers.Overrides[name]; {
		case has && member.Head == pin.Commit:
		case !has && !pin.Override:
		case overridden && now.Commit == pin.Commit:
			l.Overrides[name] = now
		default:
			source := by.String()
			if has && (!pin.Override || strings.HasPrefix(pin.Source, "pr:")) {
				source = resolver.MemberSource(member.PRKey)
			}
			l.Overrides[name] = core.Override{Ref: pin.Ref, Commit: pin.Commit, Pinned: true, Source: source}
		}
	}
	return l
}

// unpin removes the pins that a rollback set against pull requests which are no
// longer members.
func unpin(l *core.Layers) {
	maps.DeleteFunc(l.Overrides, func(_ string, o core.Override) bool {
		key, held := strings.CutPrefix(o.Source, "pr:")
		_, member := l.Members[key]
		return held && !member
	})
}

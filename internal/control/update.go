package control

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"

	"bento/internal/core"
)

// update is what Update and joining have in common.
type update struct {
	actor core.Identity
	wishes
	remove       []string
	dependencies map[string]core.Mode
	policy       *core.PolicyPatch
	confirm      bool
	joining      bool // anybody may add a branch, except over what others chose
	start        bool // wake a stopped environment
	dryRun       bool
}

// Update changes overrides, dependency modes and the policy.
func (s *Service) Update(ctx context.Context, actor core.Identity, env string, req core.UpdateRequest) (core.ChangeResult, error) {
	if err := s.changing(actor, req.DryRun); err != nil {
		return core.ChangeResult{}, err
	}
	e, err := s.find(ctx, actor, env)
	if err != nil {
		return core.ChangeResult{}, err
	}
	w, err := wishes{req.Set, req.Repositories}.checked()
	if err != nil {
		return core.ChangeResult{}, err
	}
	u := update{actor: actor, wishes: w, remove: req.Remove, dependencies: req.Dependencies, policy: req.Policy, confirm: req.Confirm, dryRun: req.DryRun}
	if u.empty() && len(u.remove) == 0 && len(u.dependencies) == 0 && u.policy == nil {
		return core.ChangeResult{}, invalid("the request changes nothing")
	}
	_, res, err := s.change(ctx, e.ID, change{
		actor: actor, cause: core.Cause{Actor: actor.String(), Intent: "update"}, say: u.describe(), need: core.RoleMember, dryRun: req.DryRun,
		prepare: func(ctx context.Context, e core.Environment, rev core.Revision) (edit, error) {
			return s.prepareUpdate(ctx, e, rev, u)
		},
	})
	return res, err
}

func (u update) describe() string {
	var parts []string
	if text := u.wishes.describe(); text != "" {
		parts = append(parts, "set "+text)
	}
	if len(u.remove) > 0 {
		parts = append(parts, "removed the override of "+strings.Join(u.remove, ", "))
	}
	for _, name := range slices.Sorted(maps.Keys(u.dependencies)) {
		parts = append(parts, name+" is "+string(u.dependencies[name]))
	}
	if u.policy != nil {
		parts = append(parts, "changed the policy")
	}
	return "Updated: " + cmp.Or(strings.Join(parts, "; "), "nothing")
}

func (s *Service) prepareUpdate(ctx context.Context, e core.Environment, rev core.Revision, u update) (edit, error) {
	if e.Name == core.MainEnvName && !u.empty() {
		return nil, invalid("the environment %s runs main only", core.MainEnvName)
	}
	if len(u.dependencies) > 0 || u.policy != nil {
		if err := need(e, u.actor, core.RoleOwner); err != nil {
			return nil, err
		}
	}
	next := clone(e)
	var err error
	if next.Layers.Dependencies, err = modes(e.Layers.Dependencies, u.dependencies); err != nil {
		return nil, err
	}
	if !maps.Equal(next.Layers.Dependencies, layers(e).Dependencies) && !u.confirm && !u.dryRun {
		return nil, core.Errorf(core.ReasonConfirmNeeded, "changing the mode of a dependency deletes its data in this environment")
	}
	owner := u.actor
	if len(e.Owners) > 0 {
		owner = e.CarriedBy()
	}
	if next.Layers.Policy, err = s.patched(e.Layers.Policy, u.policy, owner, u.actor); err != nil {
		return nil, err
	}
	for _, name := range u.remove {
		if _, ok := next.Layers.Overrides[name]; !ok {
			pin, known := rev.Components[name]
			if key, fromPR := strings.CutPrefix(pin.Source, "pr:"); fromPR {
				return nil, invalid("%s comes from pull request %s; it leaves with the pull request's tag", name, key)
			}
			if !known {
				return nil, core.Errorf(core.ReasonNotFound, "the environment has no component %s", name)
			}
			continue // it follows the baseline already
		}
		if err := mayOverride(e, rev, u.actor, name); err != nil {
			return nil, err
		}
		delete(next.Layers.Overrides, name)
	}
	set, err := s.overrides(ctx, next, rev, u.wishes, u.actor)
	if err != nil {
		return nil, err
	}
	for name, o := range set {
		old, had := e.Layers.Overrides[name]
		if had && old.Ref == o.Ref && !old.Pinned && !o.Pinned {
			next.Layers.Overrides[name] = o // the branch everybody agreed on, at its new head
			continue
		}
		if err := mayOverride(e, rev, u.actor, name); err != nil {
			return nil, err
		}
		next.Layers.Overrides[name] = o
	}
	l := next.Layers
	return func(e *core.Environment) {
		e.Layers.Overrides, e.Layers.Dependencies, e.Layers.Policy = maps.Clone(l.Overrides), maps.Clone(l.Dependencies), l.Policy
		if u.start {
			e.Goal = core.GoalRunning
		}
	}, nil
}

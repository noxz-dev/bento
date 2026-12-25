package control

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"bento/internal/core"
)

// Create makes an environment. Repeating the same request changes nothing.
//
// A name given without Join belongs to the caller's new environment. A name
// that comes from the branches, and a name with Join, may lead to an environment
// that exists; then the request adds its branches to it.
func (s *Service) Create(ctx context.Context, actor core.Identity, req core.CreateRequest) (core.ChangeResult, error) {
	if err := s.changing(actor, req.DryRun); err != nil {
		return core.ChangeResult{}, err
	}
	system := actor.Kind == core.IdentitySystem
	if req.Name != "" && !(system && req.Name == core.MainEnvName) {
		if err := core.ValidateEnvName(req.Name); err != nil {
			return core.ChangeResult{}, err
		}
	}
	w, err := wishes{req.Overrides, req.Repositories}.checked()
	if err != nil {
		return core.ChangeResult{}, err
	}
	if req.Name == "" && w.empty() && len(req.PullRequests) == 0 {
		return core.ChangeResult{}, invalid("name the environment, or a pull request, branch or commit to run in it")
	}
	if req.Name == core.MainEnvName && (!w.empty() || len(req.PullRequests) > 0) {
		return core.ChangeResult{}, invalid("the environment %s runs main only", core.MainEnvName)
	}
	data, err := s.usable(ctx, req.Data)
	if err != nil {
		return core.ChangeResult{}, err
	}
	pulls, err := s.candidates(ctx, actor, req.PullRequests)
	if err != nil {
		return core.ChangeResult{}, err
	}
	for range attempts {
		name, existing, err := s.place(ctx, req, w, pulls)
		if err != nil {
			return core.ChangeResult{}, err
		}
		var res core.ChangeResult
		if existing != nil {
			if data != nil && existing.Data != data.ID {
				return core.ChangeResult{}, core.Errorf(core.ReasonConflict, "the environment %s exists and has data of its own; load %s with a data reset, or choose another name", name, req.Data)
			}
			res, err = s.join(ctx, actor, *existing, req, w, pulls)
		} else {
			res, err = s.create(ctx, newborn{
				name: name, creator: actor, data: data, dryRun: req.DryRun, cause: core.Cause{Actor: actor.String(), Intent: "create"}, say: "Created",
				layers: func(ctx context.Context, empty core.Environment) (core.Layers, error) {
					return s.wanted(ctx, actor, empty, req, w, pulls)
				},
				allowed: func(ctx context.Context) error { _, err := s.usable(ctx, req.Data); return err },
				keep:    func(ctx context.Context, id core.EnvID) error { return s.keep(ctx, id, "", pulls) },
				expires: func(now time.Time) (*time.Time, error) {
					if system || len(pulls) > 0 && w.empty() && req.Lifetime == 0 {
						return nil, nil // pull requests keep it alive by themselves
					}
					d, err := lifetime(s.Config().Quota(actor.Kind), req.Lifetime.D())
					end := now.Add(d)
					return &end, err
				},
			})
		}
		if errors.Is(err, errTaken) {
			continue // somebody was faster; look at what they made
		}
		if err != nil {
			return core.ChangeResult{}, err
		}
		if !req.DryRun {
			if err := s.undismiss(ctx, res.ID, w); err != nil {
				return res, err
			}
			s.poke(req.PullRequests...)
		}
		return res, nil
	}
	return core.ChangeResult{}, core.Errorf(core.ReasonConflict, "the environment changes too often; repeat the request")
}

// place chooses the name and finds the environment that holds it.
func (s *Service) place(ctx context.Context, req core.CreateRequest, w wishes, pulls []candidate) (string, *core.Environment, error) {
	name, branches := req.Name, w.branches()
	tagged := false
	for _, c := range pulls {
		branches = append(branches, c.Branch)
		if name == "" && c.tagged && !c.tag.Bare {
			name, tagged = c.tag.Name, true // the title wins, so nothing else can work
		}
	}
	slices.Sort(branches)
	branches = slices.Compact(branches)
	commits := w.commits()
	if i := slices.IndexFunc(pulls, func(c candidate) bool { return c.tagged && c.tag.Bare }); i >= 0 {
		branches, commits = []string{pulls[i].Branch}, nil
	}
	if tagged {
		if err := core.ValidateEnvName(name); err != nil {
			return "", nil, err
		}
	}
	switch {
	case name != "":
	case len(branches) == 1 && len(commits) == 0:
		name = core.NameFromBranch(branches[0], false)
	case len(branches) > 0:
		name = core.NameFromBranchSet(slices.Concat(branches, commits))
	default:
		name = core.NameFromBranchSet(commits)
	}
	e, err := s.holder(ctx, name)
	if err != nil || e == nil {
		return name, nil, err
	}
	if req.Name == "" && !tagged && len(branches) == 1 && !hasBranch(*e, branches[0]) {
		// The same last segment, but another branch.
		name = core.NameFromBranch(branches[0], true)
		if e, err = s.holder(ctx, name); err != nil {
			return "", nil, err
		}
	}
	return name, e, nil
}

// holder returns the environment that holds a name, or nil. One whose teardown
// runs does not hold it any more.
func (s *Service) holder(ctx context.Context, name string) (*core.Environment, error) {
	e, err := s.Store.EnvironmentByName(ctx, name)
	if core.IsReason(err, core.ReasonNotFound) || (err == nil && !alive(e)) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

func hasBranch(e core.Environment, branch string) bool {
	for _, m := range e.Layers.Members {
		if m.Branch == branch {
			return true
		}
	}
	for _, o := range e.Layers.Overrides {
		if o.Ref == branch {
			return true
		}
	}
	return false
}

// wanted is the content a request describes, for an environment that is empty so far.
func (s *Service) wanted(ctx context.Context, actor core.Identity, empty core.Environment, req core.CreateRequest, w wishes, pulls []candidate) (core.Layers, error) {
	l := empty.Layers
	var err error
	if l.Dependencies, err = modes(l.Dependencies, req.Dependencies); err != nil {
		return l, err
	}
	if l.Policy, err = s.patched(l.Policy, req.Policy, actor, actor); err != nil {
		return l, err
	}
	for _, c := range pulls {
		if err := c.fits(empty.Name); err != nil {
			return l, err
		}
		l.Members[c.PRKey.String()] = c.Member
	}
	empty.Layers = l
	l.Overrides, err = s.overrides(ctx, empty, core.Revision{}, w, actor)
	return l, err
}

// join answers a create for a name that exists already.
func (s *Service) join(ctx context.Context, actor core.Identity, e core.Environment, req core.CreateRequest, w wishes, pulls []candidate) (core.ChangeResult, error) {
	strict := req.Name != "" && !req.Join
	if strict && !actor.Admin && !e.Creator.Same(actor) {
		return core.ChangeResult{}, core.Errorf(core.ReasonConflict, "the name %s is taken by an environment of %s", e.Name, creatorName(e))
	}
	wanted, err := lifetime(s.Config().Quota(actor.Kind), req.Lifetime.D())
	if err != nil {
		return core.ChangeResult{}, err
	}
	u := update{actor: actor, wishes: w, dependencies: req.Dependencies, policy: req.Policy, start: true, dryRun: req.DryRun}
	var with []string
	if len(pulls) > 0 {
		with = append(with, called(pulls))
	}
	if text := w.describe(); text != "" {
		with = append(with, text)
	}
	return s.enter(ctx, e.ID, change{
		actor: actor, cause: core.Cause{Actor: actor.String(), Intent: "join"}, say: "Joined with " + cmp.Or(strings.Join(with, ", "), "no further branch"), dryRun: req.DryRun,
		prepare: func(ctx context.Context, e core.Environment, rev core.Revision) (edit, error) {
			take := func(*core.Environment) {}
			held := clone(e)
			if len(pulls) > 0 {
				var err error
				if take, err = s.taking(ctx, e, rev, pulls); err != nil {
					return nil, err
				}
				take(&held)
			}
			update, err := s.prepareUpdate(ctx, held, rev, u)
			if err != nil {
				return nil, err
			}
			change := func(e *core.Environment) { take(e); update(e) }
			next := clone(e)
			change(&next)
			if strict && !sameWish(e.Layers, next.Layers) {
				return nil, core.Errorf(core.ReasonConflict, "an environment named %s exists with other content; change it with update, or choose another name", e.Name)
			}
			if len(next.Layers.Overrides) == 0 || e.Name == core.MainEnvName || (e.ExpiresAt != nil && e.ExpiresAt.After(time.Now())) {
				return change, nil
			}
			// A branch without a pull request needs a lifetime, or the environment
			// would end together with the pull requests of the others.
			end := time.Now().Add(wanted)
			return func(e *core.Environment) {
				change(e)
				e.ExpiresAt, e.WarnedAt = &end, nil
			}, nil
		},
	}, pulls)
}

func (w wishes) describe() string {
	var out []string
	for _, repo := range slices.Sorted(maps.Keys(w.repositories)) {
		out = append(out, string(repo)+" at "+w.repositories[repo])
	}
	for _, name := range slices.Sorted(maps.Keys(w.set)) {
		out = append(out, name+" at "+cmp.Or(w.set[name].Ref, w.set[name].Commit.Short()))
	}
	return strings.Join(out, ", ")
}

// sameWish compares what was asked for. The commits of followed branches move
// by themselves and do not count.
func sameWish(a, b core.Layers) bool {
	strip := func(in map[string]core.Override) map[string]core.Override {
		out := map[string]core.Override{}
		for name, o := range in {
			if !o.Pinned {
				o.Commit = ""
			}
			out[name] = core.Override{Ref: o.Ref, Commit: o.Commit, Pinned: o.Pinned}
		}
		return out
	}
	in := func(l core.Layers) []string { return slices.Sorted(maps.Keys(l.Members)) }
	return slices.Equal(in(a), in(b)) && maps.Equal(strip(a.Overrides), strip(b.Overrides)) && maps.Equal(a.Dependencies, b.Dependencies) && a.Policy == b.Policy
}

// ---- a new environment -------------------------------------------------------

// newborn describes an environment that does not exist yet.
type newborn struct {
	name    string
	creator core.Identity
	cause   core.Cause
	say     string
	dryRun  bool
	noPlan  bool
	data    *core.SavedData // saved data to start with
	layers  func(ctx context.Context, empty core.Environment) (core.Layers, error)
	expires func(now time.Time) (*time.Time, error)
	// allowed is asked again with naming held, before anything is stored.
	allowed func(ctx context.Context) error
	// keep is called with naming held, when only storing is left to do.
	keep func(ctx context.Context, id core.EnvID) error
}

var errTaken = core.Errorf(core.ReasonConflict, "the name was taken meanwhile")

func (s *Service) create(ctx context.Context, n newborn) (core.ChangeResult, error) {
	id, err := core.NewEnvID(s.Rand)
	if err != nil {
		return core.ChangeResult{}, core.Wrap(core.ReasonInternal, err, "the environment has no ID")
	}
	now := time.Now()
	baseline, err := s.newest(ctx, n.name)
	if err != nil {
		return core.ChangeResult{}, err
	}
	n.creator.Admin = false // a role of the person today, not of the environment
	e := clone(core.Environment{
		ID: id, Name: n.name, Creator: n.creator, Goal: core.GoalRunning, State: core.StateRequested,
		CreatedAt: now, LastUsed: now, Layers: core.Layers{Baseline: baseline, Policy: defaults(s.Config(), n.creator)},
	})
	if e.ExpiresAt, err = n.expires(now); err != nil {
		return core.ChangeResult{}, err
	}
	if e.Layers, err = n.layers(ctx, e); err != nil {
		return core.ChangeResult{}, err
	}
	rev, err := s.Resolver.Compose(ctx, e, n.cause)
	if err != nil {
		return core.ChangeResult{}, err
	}
	if n.data != nil {
		if err := s.load(ctx, &e, rev, n.data); err != nil {
			return core.ChangeResult{}, err
		}
	}
	rev.Number, e.Revision = 1, 1
	res := core.ChangeResult{Name: n.name, ID: id, Revision: 1, Changed: true, DryRun: n.dryRun, Plan: core.Plan{Actions: []core.PlanAction{}, Recreates: []string{}}}
	if !n.noPlan {
		if res.Plan, err = s.plan(ctx, e, rev); err != nil {
			return core.ChangeResult{}, err
		}
	}
	if n.dryRun {
		res.ID = "" // the real one is drawn when it is created
		return res, nil
	}
	e.Behind = s.behind(ctx, e, rev)

	release, err := hold(ctx, s.naming)
	if err != nil {
		return core.ChangeResult{}, err
	}
	defer release()
	if n.allowed != nil {
		if err := n.allowed(ctx); err != nil {
			return core.ChangeResult{}, err
		}
	}
	if other, err := s.holder(ctx, n.name); err != nil {
		return core.ChangeResult{}, err
	} else if other != nil {
		return core.ChangeResult{}, errTaken
	}
	if n.keep != nil {
		if err := n.keep(ctx, id); err != nil {
			return core.ChangeResult{}, err
		}
	}
	ev := core.Event{Type: "revision", Actor: n.cause.Actor, State: e.State, Message: n.say}
	if err := s.Store.CreateEnvironment(ctx, e, rev, ev); err != nil {
		return core.ChangeResult{}, err
	}
	s.Manager.Notify(id)
	return res, nil
}

// newest is the baseline for something new: the verified one, or the newest
// main images while nothing was verified. Bento's own environment is what gets
// verified, so it always takes the newest.
func (s *Service) newest(ctx context.Context, env string) (core.Baseline, error) {
	if env != core.MainEnvName {
		b, ok, err := s.Store.VerifiedBaseline(ctx)
		if err != nil {
			return b, err
		}
		if ok && len(b.Commits) > 0 {
			return b, nil
		}
	}
	return s.Resolver.NewestMain(ctx)
}

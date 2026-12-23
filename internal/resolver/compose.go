package resolver

import (
	"context"
	"slices"

	"bento/internal/core"
)

const sourceBaseline = "baseline"

// MemberSource is the source of a pin that comes from a pull request.
func MemberSource(k core.PRKey) string { return "pr:" + k.String() }

// Compose builds the revision an environment's layers describe. The result
// depends only on the layers, the central catalog and the descriptors at the
// pinned commits. Number and CreatedAt are left to the store.
func (r *Resolver) Compose(ctx context.Context, e core.Environment, cause core.Cause) (core.Revision, error) {
	c := composer{
		r: r, ctx: ctx, central: r.Central(), layers: e.Layers,
		pins: map[string]core.Pin{}, described: map[string]core.Descriptor{}, repoOf: map[string]core.RepoName{},
	}
	for _, step := range []func() error{c.baseline, c.members, c.overrides, c.dropShared, c.dependencies} {
		if err := step(); err != nil {
			return core.Revision{}, err
		}
	}
	return core.Revision{
		Env: e.ID, Cause: cause, Baseline: e.Layers.Baseline, Policy: e.Layers.Policy,
		Components: c.pins, Descriptors: c.described, Dependencies: c.modes,
	}, nil
}

type composer struct {
	r       *Resolver
	ctx     context.Context
	central core.Catalog
	layers  core.Layers

	pins      map[string]core.Pin
	described map[string]core.Descriptor
	repoOf    map[string]core.RepoName // every component seen on main, pinned or not
	now       map[string]core.RepoName // what the newest main commits describe, once claim needed it
	modes     map[string]core.Mode
}

func (c *composer) set(name string, pin core.Pin, d core.Descriptor) {
	c.pins[name], c.described[name], c.repoOf[name] = pin, d, d.Repository
}

// baselineOf returns the distinct baseline commits of a repository's components.
func (c *composer) baselineOf(repo core.RepoName) []core.Commit {
	var out []core.Commit
	for _, name := range sortedKeys(c.repoOf) {
		if at := c.layers.Baseline.Commits[name]; c.repoOf[name] == repo && at != "" && !slices.Contains(out, at) {
			out = append(out, at)
		}
	}
	return out
}

// baseline pins every component the baseline has a commit for. The baseline map
// has no repositories, so components that only a .bento folder describes are
// found by loading their repository at the commits of the ones already known.
func (c *composer) baseline() error {
	for name, d := range c.central.Components {
		if d.Repository != "" {
			c.repoOf[name] = d.Repository
		}
	}
	for _, repo := range c.r.repositories() {
		loaded := map[core.Commit]bool{}
		for {
			i := slices.IndexFunc(c.baselineOf(repo), func(at core.Commit) bool { return !loaded[at] })
			if i < 0 {
				break
			}
			at := c.baselineOf(repo)[i]
			loaded[at] = true
			ds, err := c.r.Loader.Load(c.ctx, repo, at, at)
			if err != nil {
				return err
			}
			for name, d := range ds {
				c.repoOf[name] = repo
				if c.layers.Baseline.Commits[name] == at {
					c.set(name, core.Pin{Commit: at, Ref: c.layers.Baseline.Ref, Source: sourceBaseline}, d)
				}
			}
		}
	}
	return nil
}

// load reads what a repository describes at an override's commit. A component
// falls back to the main folder at its own baseline commit.
func (c *composer) load(repo core.RepoName, at core.Commit) (map[string]core.Descriptor, error) {
	mains := c.baselineOf(repo)
	if len(mains) == 0 {
		return c.r.Loader.Load(c.ctx, repo, at, at)
	}
	out := map[string]core.Descriptor{}
	for i, main := range mains {
		ds, err := c.r.Loader.Load(c.ctx, repo, at, main)
		if err != nil {
			return nil, err
		}
		for name, d := range ds {
			if own := c.layers.Baseline.Commits[name]; own == main || (i == 0 && !slices.Contains(mains, own)) {
				out[name] = d
			}
		}
	}
	return out, nil
}

// members applies layer 2. A pull request covers every component its repository
// describes at that commit, including ones that exist only on the branch.
func (c *composer) members() error {
	byRepo := map[core.RepoName]core.Member{}
	for _, key := range sortedKeys(c.layers.Members) {
		m := c.layers.Members[key]
		other, taken := byRepo[m.Repo]
		switch {
		case !taken:
			byRepo[m.Repo] = m
		case m.State == core.PROpen && other.State == core.PROpen:
			return core.Errorf(core.ReasonTagConflict, "pull requests %s and %s of one repository are in the same environment", other.PRKey, m.PRKey)
		// A merged pull request waits for its image on main while the next one is already open.
		case m.State == core.PROpen, other.State != core.PROpen && m.Number > other.Number:
			byRepo[m.Repo] = m
		}
	}
	for _, repo := range sortedKeys(byRepo) {
		m := byRepo[repo]
		ds, err := c.load(repo, m.Head)
		if err != nil {
			return err
		}
		covered, shared := 0, ""
		for _, name := range sortedKeys(ds) {
			if c.shared(name, ds[name]) {
				shared = name
				continue
			}
			if err := c.claim(name, repo); err != nil {
				return err
			}
			covered++
			c.set(name, core.Pin{Commit: m.Head, Ref: m.Branch, Source: MemberSource(m.PRKey), Override: true}, ds[name])
		}
		// Next to other components, a shared service is only left out. Alone, the
		// pull request would do nothing, and its author has to know why.
		if covered == 0 && shared != "" {
			return sharedError(shared)
		}
		if covered == 0 {
			return core.Errorf(core.ReasonCatalogInvalid, "repository %s describes no component at commit %s", repo, m.Head.Short())
		}
	}
	return nil
}

// overrides applies layer 3, which wins over pull requests.
func (c *composer) overrides() error {
	for _, name := range sortedKeys(c.layers.Overrides) {
		o := c.layers.Overrides[name]
		if o.Commit == "" {
			return core.Errorf(core.ReasonInvalidRequest, "the override of %s has no commit", name)
		}
		d, err := c.find(name, o.Commit)
		if err != nil {
			return err
		}
		if c.shared(name, d) {
			return sharedError(name)
		}
		c.set(name, core.Pin{Commit: o.Commit, Ref: o.Ref, Source: o.Source, Override: true, Pinned: o.Pinned}, d)
	}
	return nil
}

// claim refuses a branch that describes a component of another repository. The
// name decides which secrets and outbound calls a component gets, so whoever can
// push to one repository must not get those of another.
func (c *composer) claim(name string, repo core.RepoName) error {
	owner := c.repoOf[name]
	if d, listed := c.central.Components[name]; listed {
		if owner = d.Repository; owner == "" {
			err := core.Errorf(core.ReasonCatalogInvalid, "repository %s describes %s, which the central catalog lists without a repository; use another name, or set its repository there", repo, name)
			err.Component = name
			return err
		}
	} else if owner != repo {
		// The baseline may be older than the component, or than its move to this repository.
		if err := c.look(); err != nil {
			return err
		}
		if now := c.now[name]; now != "" {
			owner = now
		}
	}
	if owner == "" || owner == repo {
		return nil
	}
	err := core.Errorf(core.ReasonCatalogInvalid, "repository %s describes %s, which belongs to repository %s; use another name", repo, name, owner)
	err.Component = name
	return err
}

func (c *composer) look() error {
	if c.now != nil {
		return nil
	}
	now := map[string]core.RepoName{}
	for _, repo := range c.r.repositories() {
		heads, err := c.r.heads(c.ctx, repo)
		if err != nil {
			return err
		}
		if len(heads) == 0 {
			continue // not polled yet
		}
		head := heads[len(heads)-1]
		ds, err := c.r.Loader.Load(c.ctx, repo, head, head)
		if core.IsReason(err, core.ReasonCatalogInvalid) {
			continue // a broken main must not stop the environments of the others
		}
		if err != nil {
			return err
		}
		for name := range ds {
			now[name] = repo
		}
	}
	c.now = now
	return nil
}

// find returns the descriptor of a component at a commit. A component that is
// unknown on main may exist only on the branch, in any repository.
func (c *composer) find(name string, at core.Commit) (core.Descriptor, error) {
	repos := c.r.repositories()
	repo, known := c.repoOf[name]
	if known {
		repos = []core.RepoName{repo}
	}
	for _, repo := range repos {
		ds, err := c.load(repo, at)
		if !known && (core.IsReason(err, core.ReasonRefNotFound) || core.IsReason(err, core.ReasonNotFound)) {
			continue // the commit belongs to another repository
		}
		if err != nil {
			return core.Descriptor{}, err
		}
		if d, ok := ds[name]; ok {
			return d, c.claim(name, repo)
		}
	}
	err := core.Errorf(core.ReasonInvalidRequest, "no repository describes component %s at commit %s", name, at.Short())
	err.Component = name
	return core.Descriptor{}, err
}

// shared reports whether a component runs outside this environment. The central
// catalog decides when it knows the component, because a branch must not be
// able to turn a shared service into an ordinary one.
func (c *composer) shared(name string, d core.Descriptor) bool {
	if e, ok := c.central.Components[name]; ok {
		d = e
	}
	return d.Scope == core.ScopeShared && c.layers.Dependencies[name] != core.ModeDedicated
}

func sharedError(name string) error {
	err := core.Errorf(core.ReasonInvalidRequest, "%s is a shared service that every environment uses; set its mode to dedicated to run your own version", name)
	err.Component = name
	return err
}

func (c *composer) dropShared() error {
	for _, name := range sortedKeys(c.pins) {
		if c.shared(name, c.described[name]) {
			delete(c.pins, name)
			delete(c.described, name)
		}
	}
	return nil
}

// dependencies lists the mode of every server and shared service that some
// component of the environment needs, and checks the modes that were asked for.
func (c *composer) dependencies() error {
	c.modes = map[string]core.Mode{}
	mode := func(name string) core.Mode {
		if m := c.layers.Dependencies[name]; m != "" {
			return m
		}
		if d := c.central.Dependencies[name]; len(d.Modes) > 0 && !slices.Contains(d.Modes, core.ModeShared) {
			return d.Modes[0] // the platform team allows nothing else, so nobody has to ask for it
		}
		return core.ModeShared
	}
	for _, name := range sortedKeys(c.described) {
		needs := c.described[name].Needs
		for _, dep := range sortedKeys(needs.Dependencies) {
			d, ok := c.central.Dependencies[dep]
			if !ok {
				err := core.Errorf(core.ReasonCatalogInvalid, "%s needs %s, which is not in the central catalog", name, dep)
				err.Component = name
				return err
			}
			if m := mode(dep); len(d.Modes) > 0 && !slices.Contains(d.Modes, m) {
				return core.Errorf(core.ReasonInvalidRequest, "%s does not support the mode %s", dep, m)
			}
			c.modes[dep] = mode(dep)
		}
		for _, s := range needs.Shared {
			c.modes[s] = mode(s)
		}
	}
	for _, name := range sortedKeys(c.layers.Dependencies) {
		m := c.layers.Dependencies[name]
		if m != core.ModeShared && m != core.ModeDedicated {
			return core.Errorf(core.ReasonInvalidRequest, "the mode of %s is %q; use shared or dedicated", name, m)
		}
		_, server := c.central.Dependencies[name]
		service := c.central.Components[name].Scope == core.ScopeShared
		if !server && !service {
			return core.Errorf(core.ReasonInvalidRequest, "%s is neither a dependency nor a shared service", name)
		}
		if service && m == core.ModeDedicated {
			if _, pinned := c.pins[name]; !pinned {
				return core.Errorf(core.ReasonInvalidRequest, "%s cannot be dedicated, because it has no image in the baseline", name)
			}
			c.modes[name] = m
		}
	}
	return nil
}

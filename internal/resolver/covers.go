package resolver

import (
	"context"

	"bento/internal/core"
)

// Covers names the components a branch of a repository brings to an
// environment at a commit, sorted: everything the repository describes there
// except shared services that are not dedicated in these layers.
func (r *Resolver) Covers(ctx context.Context, layers core.Layers, repo core.RepoName, at core.Commit) ([]string, error) {
	c := composer{
		r: r, ctx: ctx, central: r.Central(), layers: layers,
		pins: map[string]core.Pin{}, described: map[string]core.Descriptor{}, repoOf: map[string]core.RepoName{},
	}
	if err := c.baseline(); err != nil {
		return nil, err
	}
	ds, err := c.load(repo, at)
	if err != nil {
		return nil, err
	}
	var out []string
	shared := ""
	for _, name := range sortedKeys(ds) {
		if c.shared(name, ds[name]) {
			shared = name
			continue
		}
		out = append(out, name)
	}
	switch {
	case len(out) > 0:
		return out, nil
	case shared != "":
		return nil, sharedError(shared)
	}
	return nil, core.Errorf(core.ReasonCatalogInvalid, "repository %s describes no component at commit %s", repo, at.Short())
}

// OnMain names the components a repository describes at a commit of its default
// branch and that have something to run, sorted.
func (r *Resolver) OnMain(ctx context.Context, repo core.RepoName, at core.Commit) ([]string, error) {
	ds, err := r.Loader.Load(ctx, repo, at, at)
	if err != nil {
		return nil, err
	}
	central := r.Central()
	var out []string
	for _, name := range sortedKeys(ds) {
		if buildable(ds[name]) && !central.Foreign(name, repo) {
			out = append(out, name)
		}
	}
	return out, nil
}

// Contains reports whether head is base or a descendant of it. A commit of
// another repository is neither: a component may have moved between them.
func (r *Resolver) Contains(ctx context.Context, repo core.RepoName, base, head core.Commit) (bool, error) {
	if base == head {
		return true, nil
	}
	c, err := r.compare(ctx, repo, base, head)
	if core.IsReason(err, core.ReasonRefNotFound) {
		return false, nil
	}
	return c.Contains, err
}

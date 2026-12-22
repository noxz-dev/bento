// Package resolver turns an environment's layers into a revision, finds the
// images of a revision, and compares schemas.
package resolver

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"golang.org/x/sync/errgroup"

	"bento/internal/config"
	"bento/internal/core"
)

// Loader is the part of catalog.Loader the resolver uses.
type Loader interface {
	Load(ctx context.Context, repo core.RepoName, at, main core.Commit) (map[string]core.Descriptor, error)
}

type Deps struct {
	Provider core.Provider
	Registry core.Registry
	Store    core.Store
	Loader   Loader
	Central  func() core.Catalog
	Config   *config.Config
}

type Resolver struct {
	Deps
	// tracking serialises the read-modify-write of the remembered heads. It is a
	// channel because it is held across I/O: waiting for it ends with the context,
	// and does not stop the clock of a synctest bubble.
	tracking chan struct{}
}

func New(d Deps) *Resolver { return &Resolver{Deps: d, tracking: make(chan struct{}, 1)} }

const lookups = 8 // registry requests at a time for one revision

// repositories are those the central catalog names, sorted.
func (r *Resolver) repositories() []core.RepoName {
	return slices.Sorted(maps.Keys(r.Central().Repositories()))
}

func sortedKeys[K cmp.Ordered, V any](m map[K]V) []K { return slices.Sorted(maps.Keys(m)) }

// ---- images ------------------------------------------------------------------

// Images returns the digest of every component whose image exists, and the
// image references that are not in the registry yet, sorted.
func (r *Resolver) Images(ctx context.Context, rev core.Revision) (map[string]core.Digest, []string, error) {
	names := sortedKeys(rev.Components)
	digests := make([]core.Digest, len(names))
	missing := make([]string, len(names))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(lookups)
	for i, name := range names {
		g.Go(func() error {
			d, pin := rev.Descriptors[name], rev.Components[name]
			if d.Image == "" {
				if d.Nginx == "" {
					return nil // nothing to run here, for example a service outside bento
				}
				digest, err := r.nginx(gctx, name)
				digests[i] = digest
				return err
			}
			digest, found, err := r.image(gctx, d.Image, pin.Commit)
			if err != nil {
				return withComponent(err, name)
			}
			if found {
				digests[i] = digest
				return nil
			}
			failed, err := r.Store.BuildFailed(gctx, d.Repository, pin.Commit)
			if err != nil {
				return err
			}
			if failed {
				e := core.Errorf(core.ReasonImageBuildFailed, "the pipeline of %s reported a failed build of commit %s", d.Repository, pin.Commit.Short())
				e.Component = name
				return e
			}
			missing[i] = d.Image + ":" + string(pin.Commit)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, nil, err
	}
	out := map[string]core.Digest{}
	var waiting []string
	for i, name := range names {
		if digests[i] != "" {
			out[name] = digests[i]
		}
		if missing[i] != "" {
			waiting = append(waiting, missing[i])
		}
	}
	slices.Sort(waiting)
	return out, slices.Compact(waiting), nil
}

// image looks in the index first; the index only ever holds positive answers.
func (r *Resolver) image(ctx context.Context, image string, commit core.Commit) (core.Digest, bool, error) {
	if d, ok, err := r.Store.Image(ctx, image, commit); err != nil || ok {
		return d, ok, err
	}
	d, found, err := r.Registry.Resolve(ctx, image, string(commit))
	if err != nil || !found {
		return "", false, err
	}
	return d, true, r.Store.SaveImage(ctx, image, commit, d)
}

// nginxIndex is the image index key of the platform's nginx image. Its tag may
// move, so the index is only used while the registry does not answer.
const nginxIndex core.Commit = "nginx-image"

func (r *Resolver) nginx(ctx context.Context, component string) (core.Digest, error) {
	image, tag, digest := splitRef(r.Config.Nginx)
	if digest != "" {
		return digest, nil
	}
	d, found, err := r.Registry.Resolve(ctx, image, tag)
	if err != nil {
		if d, ok, cerr := r.Store.Image(ctx, r.Config.Nginx, nginxIndex); cerr == nil && ok {
			return d, nil
		}
		return "", withComponent(err, component)
	}
	if !found {
		e := core.Errorf(core.ReasonCatalogInvalid, "the image %s that runs nginx components is not in the registry; push it or set nginx_image", r.Config.Nginx)
		e.Component = component
		return "", e
	}
	return d, r.Store.SaveImage(ctx, r.Config.Nginx, nginxIndex, d)
}

func withComponent(err error, component string) error {
	if e, ok := err.(*core.Error); ok && e.Component == "" {
		c := *e
		c.Component = component
		return &c
	}
	return err
}

// ---- commits behind -------------------------------------------------------------

// Behind counts, for each overridden component, the commits of its baseline
// that the override does not contain. Components at zero are left out.
func (r *Resolver) Behind(ctx context.Context, rev core.Revision) (map[string]int, error) {
	out := map[string]int{}
	for _, name := range sortedKeys(rev.Components) {
		pin, base := rev.Components[name], rev.Baseline.Commits[name]
		if !pin.Override || base == "" || base == pin.Commit {
			continue
		}
		c, err := r.compare(ctx, rev.Descriptors[name].Repository, base, pin.Commit)
		if err != nil {
			return nil, err
		}
		if c.Behind > 0 {
			out[name] = c.Behind
		}
	}
	return out, nil
}

// compare caches answers, which never change for two fixed commits.
func (r *Resolver) compare(ctx context.Context, repo core.RepoName, base, head core.Commit) (core.Comparison, error) {
	return cached(ctx, r.Store, repo, head, "compare:"+string(base), func() (core.Comparison, error) {
		return r.Provider.Compare(ctx, repo, base, head)
	})
}

func cached[T any](ctx context.Context, st core.Store, repo core.RepoName, commit core.Commit, key string, read func() (T, error)) (T, error) {
	var v T
	raw, ok, err := st.GitCache(ctx, repo, commit, key)
	if err != nil {
		return v, err
	}
	if ok && json.Unmarshal(raw, &v) == nil {
		return v, nil
	}
	if v, err = read(); err != nil {
		return v, err
	}
	if raw, err = json.Marshal(v); err != nil {
		return v, fmt.Errorf("encode cache entry %s: %w", key, err)
	}
	return v, st.SaveGitCache(ctx, repo, commit, key, raw)
}

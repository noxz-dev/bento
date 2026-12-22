package resolver

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"bento/internal/core"
)

const (
	baselineRef = "main"
	// maxHeads bounds the registry requests for a repository whose pipeline
	// stopped producing images.
	maxHeads = 20
)

func headsKey(repo core.RepoName) string { return "main-heads:" + string(repo) }

// heads are the commits seen at the tip of the default branch, oldest first.
// Everything older than the newest commit with an image is forgotten.
func (r *Resolver) heads(ctx context.Context, repo core.RepoName) ([]core.Commit, error) {
	raw, ok, err := r.Store.KV(ctx, headsKey(repo))
	if err != nil || !ok {
		return nil, err
	}
	var out []core.Commit
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("read %s: %w", headsKey(repo), err)
	}
	return out, nil
}

func (r *Resolver) saveHeads(ctx context.Context, repo core.RepoName, heads []core.Commit) error {
	raw, err := json.Marshal(heads)
	if err != nil {
		return err
	}
	return r.Store.SetKV(ctx, headsKey(repo), raw)
}

// TrackMain records the current head of a repository's default branch and
// moves each of its components to the newest recorded commit that has an image.
func (r *Resolver) TrackMain(ctx context.Context, repo core.RepoName) error {
	select {
	case r.tracking <- struct{}{}:
		defer func() { <-r.tracking }()
	case <-ctx.Done():
		return ctx.Err()
	}
	branch, err := r.Provider.DefaultBranch(ctx, repo)
	if err != nil {
		return err
	}
	head, err := r.Provider.ResolveRef(ctx, repo, branch)
	if err != nil {
		return err
	}
	heads, err := r.heads(ctx, repo)
	if err != nil {
		return err
	}
	if len(heads) == 0 || heads[len(heads)-1] != head {
		heads = append(heads, head)
		heads = heads[max(0, len(heads)-maxHeads):]
		if err := r.saveHeads(ctx, repo, heads); err != nil {
			return err
		}
	}
	ds, err := r.Loader.Load(ctx, repo, head, head)
	if err != nil {
		return err
	}
	newest, err := r.Store.NewestMain(ctx)
	if err != nil {
		return err
	}
	oldest := len(heads) - 1 // of the commits still needed
	for _, name := range sortedKeys(ds) {
		if !buildable(ds[name]) {
			continue
		}
		at := slices.Index(heads, newest[name])
		for i := len(heads) - 1; i > at; i-- {
			ok, err := r.hasImage(ctx, ds[name], heads[i])
			if err != nil {
				return err
			}
			if ok {
				if err := r.Store.SaveNewestMain(ctx, name, heads[i]); err != nil {
					return err
				}
				at = i
				break
			}
		}
		oldest = min(oldest, max(at, 0))
	}
	if oldest > 0 {
		return r.saveHeads(ctx, repo, heads[oldest:])
	}
	return nil
}

func buildable(d core.Descriptor) bool { return d.Image != "" || d.Nginx != "" }

// hasImage is true for nginx components: their config is read from Git.
func (r *Resolver) hasImage(ctx context.Context, d core.Descriptor, at core.Commit) (bool, error) {
	if d.Image == "" {
		return true, nil
	}
	_, found, err := r.image(ctx, d.Image, at)
	return found, err
}

// MainWith returns the newest commit of the default branch that contains merge
// and has an image for every component of the repository. ok is false while
// there is none yet.
func (r *Resolver) MainWith(ctx context.Context, repo core.RepoName, merge core.Commit) (at core.Commit, ok bool, err error) {
	heads, err := r.heads(ctx, repo)
	if err != nil {
		return "", false, err
	}
	for _, head := range slices.Backward(heads) {
		built, err := r.built(ctx, repo, head)
		if err != nil {
			return "", false, err
		}
		if !built {
			continue
		}
		c, err := r.compare(ctx, repo, merge, head)
		return head, err == nil && c.Contains, err
	}
	return "", false, nil
}

func (r *Resolver) built(ctx context.Context, repo core.RepoName, at core.Commit) (bool, error) {
	ds, err := r.Loader.Load(ctx, repo, at, at)
	if err != nil {
		return false, err
	}
	for _, name := range sortedKeys(ds) {
		if !buildable(ds[name]) {
			continue
		}
		if ok, err := r.hasImage(ctx, ds[name], at); err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

// NewestMain returns the newest main commit with an image of every component.
// Components the store knows nothing about are looked up now, so a new or
// restored installation works before the first poll. A component without any
// image yet gets the head of main: every component is pinned, and the resolver
// waits for the image.
func (r *Resolver) NewestMain(ctx context.Context) (core.Baseline, error) {
	commits, err := r.Store.NewestMain(ctx)
	if err != nil {
		return core.Baseline{}, err
	}
	central := r.Central()
	looked := false
	for _, repo := range r.repositories() {
		if slices.ContainsFunc(central.Repositories()[repo], func(name string) bool {
			return commits[name] == "" && buildable(central.Components[name])
		}) {
			if err := r.TrackMain(ctx, repo); err != nil {
				return core.Baseline{}, err
			}
			looked = true
		}
	}
	if looked {
		if commits, err = r.Store.NewestMain(ctx); err != nil {
			return core.Baseline{}, err
		}
	}
	on, known := r.onMain(ctx)
	for name := range commits {
		if _, ok := on[name]; known && !ok {
			delete(commits, name)
		}
	}
	for name, head := range on {
		if commits[name] == "" && head != "" {
			commits[name] = head
		}
	}
	return core.Baseline{Ref: baselineRef, PinnedAt: time.Now().UTC(), Commits: commits}, nil
}

// onMain maps the components that the newest main commits describe to the
// commit that describes them, which is empty for those that are never built.
// known is false when any repository cannot be read; then nothing may be
// concluded from absence.
func (r *Resolver) onMain(ctx context.Context) (on map[string]core.Commit, known bool) {
	on, known = map[string]core.Commit{}, true
	central := r.Central()
	for _, repo := range r.repositories() {
		heads, err := r.heads(ctx, repo)
		if err != nil || len(heads) == 0 {
			known = false
			continue
		}
		head := heads[len(heads)-1]
		ds, err := r.Loader.Load(ctx, repo, head, head)
		if err != nil {
			known = false
			continue
		}
		for name, d := range ds {
			owner, listed := central.Components[name]
			switch {
			case on[name] != "" || listed && owner.Repository != repo:
			case buildable(d):
				on[name] = head
			default:
				on[name] = ""
			}
		}
	}
	return on, known
}

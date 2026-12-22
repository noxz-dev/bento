package control

import (
	"context"
	"maps"
	"regexp"
	"slices"
	"strings"

	"bento/internal/core"
)

// commitRE: images are tagged with the full hash, so nothing shorter can run.
var commitRE = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

func branchName(ref string) string { return strings.TrimPrefix(strings.TrimSpace(ref), "refs/heads/") }

// wishes is what a request says about components.
type wishes struct {
	set          map[string]core.Override
	repositories map[core.RepoName]string
}

func (w wishes) empty() bool { return len(w.set) == 0 && len(w.repositories) == 0 }

// checked puts the request into its normal form.
func (w wishes) checked() (wishes, error) {
	out := wishes{map[string]core.Override{}, map[core.RepoName]string{}}
	for name, o := range w.set {
		if !core.ValidComponentName(name) {
			return out, invalid("%q is not the name of a component", name)
		}
		o.Ref, o.Commit = branchName(o.Ref), core.Commit(strings.ToLower(strings.TrimSpace(string(o.Commit))))
		switch {
		case o.Ref == "" && o.Commit == "":
			return out, invalid("the override of %s names neither a branch nor a commit", name)
		case o.Commit != "" && !commitRE.MatchString(string(o.Commit)):
			return out, invalid("the commit of %s must be the full hash", name)
		case o.Commit != "":
			o.Pinned = true
		}
		o.Source = ""
		out.set[name] = o
	}
	for repo, branch := range w.repositories {
		if branch = branchName(branch); branch == "" {
			return out, invalid("repository %s has no branch", repo)
		}
		out.repositories[repo] = branch
	}
	return out, nil
}

// branches lists what the wishes follow, each once.
func (w wishes) branches() []string {
	seen := map[string]bool{}
	for _, b := range w.repositories {
		seen[b] = true
	}
	for _, o := range w.set {
		if o.Commit == "" {
			seen[o.Ref] = true
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// commits names what is pinned, for a name when nothing follows a branch.
func (w wishes) commits() []string {
	var out []string
	for name, o := range w.set {
		if o.Commit != "" {
			out = append(out, name+"-"+o.Commit.Short())
		}
	}
	slices.Sort(out)
	return out
}

// overrides turns the wishes into overrides at the commits the branches have now.
// A branch whose open pull request is a member already needs none: the pull
// request brings the same commits, and its end is then the branch's end.
func (s *Service) overrides(ctx context.Context, e core.Environment, rev core.Revision, w wishes, by core.Identity) (map[string]core.Override, error) {
	out := map[string]core.Override{}
	known := s.Central().Repositories()
	for _, repo := range slices.Sorted(maps.Keys(w.repositories)) {
		branch := w.repositories[repo]
		if _, ok := known[repo]; !ok {
			return nil, invalid("repository %s is not in the central catalog", repo)
		}
		head, err := s.Provider.ResolveRef(ctx, repo, branch)
		if err != nil {
			return nil, err
		}
		names, err := s.Resolver.Covers(ctx, e.Layers, repo, head)
		if err != nil {
			return nil, err
		}
		if follows(e, repo, branch) {
			continue
		}
		for _, name := range names {
			out[name] = core.Override{Ref: branch, Commit: head}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(w.set)) {
		o := w.set[name]
		if o.Commit == "" {
			repo, head, err := s.head(ctx, e, rev, name, o.Ref)
			if err != nil {
				return nil, err
			}
			if follows(e, repo, o.Ref) && !o.Pinned {
				continue
			}
			o.Commit = head
		}
		out[name] = o
	}
	for name, o := range out {
		o.Source = by.String()
		if old, ok := e.Layers.Overrides[name]; ok && old.Ref == o.Ref && old.Pinned == o.Pinned && (!o.Pinned || old.Commit == o.Commit) {
			o.Source = old.Source // the same wish again, for example a second bento up after a push
		}
		out[name] = o
	}
	return out, nil
}

// follows reports whether an open pull request of the environment brings the branch.
func follows(e core.Environment, repo core.RepoName, branch string) bool {
	for _, m := range e.Layers.Members {
		if m.State == core.PROpen && m.Repo == repo && m.Branch == branch {
			return true
		}
	}
	return false
}

// head finds the branch of a component. One that no repository describes on
// main may exist on the branch alone, in any repository.
func (s *Service) head(ctx context.Context, e core.Environment, rev core.Revision, component, branch string) (core.RepoName, core.Commit, error) {
	if repo := s.repositoryOf(rev, component); repo != "" {
		head, err := s.Provider.ResolveRef(ctx, repo, branch)
		return repo, head, err
	}
	for _, repo := range slices.Sorted(maps.Keys(s.Central().Repositories())) {
		head, err := s.Provider.ResolveRef(ctx, repo, branch)
		if core.IsReason(err, core.ReasonRefNotFound) {
			continue
		}
		if err != nil {
			return "", "", err
		}
		names, err := s.Resolver.Covers(ctx, e.Layers, repo, head)
		if err != nil && !core.IsReason(err, core.ReasonCatalogInvalid) && !core.IsReason(err, core.ReasonInvalidRequest) {
			return "", "", err
		}
		if slices.Contains(names, component) {
			return repo, head, nil
		}
	}
	err := core.Errorf(core.ReasonInvalidRequest, "no repository describes component %s on branch %s", component, branch)
	err.Component = component
	return "", "", err
}

// modes applies wanted dependency modes. Only what differs from shared is kept.
func modes(now, wanted map[string]core.Mode) (map[string]core.Mode, error) {
	out := maps.Clone(now)
	filled(&out)
	for name, m := range wanted {
		switch m {
		case core.ModeShared:
			delete(out, name)
		case core.ModeDedicated:
			out[name] = m
		default:
			return nil, invalid("the mode of %s is %q; use shared or dedicated", name, m)
		}
	}
	return out, nil
}

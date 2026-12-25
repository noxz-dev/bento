package local

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"slices"

	"bento/internal/catalog"
	"bento/internal/control"
	"bento/internal/core"
	"bento/internal/local/bundle"
	"bento/internal/provider/checkout"
)

// Spec describes one local environment completely. The command writes it, and
// the background process makes it true.
type Spec struct {
	Name string      `json:"name"`
	Host core.HostID `json:"host"` // of its own runner, fixed when it is created
	// Docker is where the containers are.
	Docker endpoint `json:"docker"`
	// Where the bundle came from, for a refresh and for test tokens.
	Server  string        `json:"server,omitempty"`
	Catalog string        `json:"catalog,omitempty"` // a file, without a server
	Bundle  bundle.Bundle `json:"bundle"`
	// Checkouts are the working copies in use. The first one is where the
	// environment was created.
	Checkouts []Place `json:"checkouts"`
	// Asked are the components the person named. Empty: everything.
	Asked []string `json:"asked,omitempty"`
	// Components run. The rest of the platform is left out.
	Components []string `json:"components"`
	// Built are those that come from a checkout.
	Built map[string]Built `json:"built"`
	// Snapshots are the checkouts, once for every commit in Built.
	Snapshots []checkout.Snapshot `json:"snapshots"`
	// CA are the certificates of the shared services, as PEM.
	CA string `json:"ca,omitempty"`
	// Unchecked are the shared services whose certificates are not in CA yet.
	Unchecked []string `json:"unchecked,omitempty"`
}

type Place struct {
	Dir  string        `json:"dir"`
	Repo core.RepoName `json:"repo"`
}

// Built is one component as a checkout has it.
type Built struct {
	Repo   core.RepoName `json:"repo"`
	Commit core.Commit   `json:"commit"` // of the content, not always one that Git knows
	Ref    string        `json:"ref"`
	Image  core.Digest   `json:"image,omitempty"` // ID in the local Docker; none for an nginx config
}

func (s Spec) provider() *checkout.Provider {
	return checkout.New(slices.Concat(s.Bundle.Snapshots, s.Snapshots)...)
}

// platform is every component that could run, as this environment would run it.
func (s Spec) platform(ctx context.Context) (map[string]core.Descriptor, error) {
	return platform(ctx, s.Bundle, s.provider(), s.Built)
}

func platform(ctx context.Context, b bundle.Bundle, p core.Provider, built map[string]Built) (map[string]core.Descriptor, error) {
	l := &catalog.Loader{Provider: p, Store: unremembering{}, Central: func() core.Catalog { return b.Catalog }}
	out := map[string]core.Descriptor{}
	for name, d := range b.Catalog.Components {
		if d.Scope == core.ScopeShared && !slices.Contains(b.Dedicated, name) {
			continue
		}
		out[name] = d
	}
	for _, snap := range b.Snapshots {
		ds, err := l.Load(ctx, snap.Repo, snap.Commit, snap.Commit)
		if err != nil {
			return nil, err
		}
		for name, d := range ds {
			if b.Baseline.Commits[name] == snap.Commit {
				out[name] = d
			}
		}
	}
	for name, w := range built {
		ds, err := l.Load(ctx, w.Repo, w.Commit, w.Commit)
		if err != nil {
			return nil, err
		}
		if d, ok := ds[name]; ok {
			out[name] = d
		}
	}
	return out, nil
}

// layers is what the control service composes the revision from.
func (s Spec) layers(platform map[string]core.Descriptor) core.Layers {
	l := core.Layers{
		Baseline:  core.Baseline{Ref: s.Bundle.Baseline.Ref, PinnedAt: s.Bundle.Baseline.PinnedAt, Commits: map[string]core.Commit{}},
		Overrides: map[string]core.Override{}, Dependencies: map[string]core.Mode{},
	}
	for _, name := range s.Components {
		if at := s.Bundle.Baseline.Commits[name]; at != "" {
			l.Baseline.Commits[name] = at
		}
		if b, ok := s.Built[name]; ok {
			l.Overrides[name] = core.Override{Ref: b.Ref, Commit: b.Commit, Pinned: true, Source: "checkout"}
		}
		for dep := range platform[name].Needs.Dependencies {
			l.Dependencies[dep] = core.ModeDedicated
		}
		if platform[name].Scope == core.ScopeShared {
			l.Dependencies[name] = core.ModeDedicated
		}
	}
	return l
}

// selection is what has to run so that the asked components work: the services
// they need, the jobs that prepare the databases of all these, and the
// on-demand jobs that then have everything they need.
// unready are the components that all leaves out because main has no image of them.
func selection(all map[string]core.Descriptor, unready, asked []string) ([]string, error) {
	if len(asked) == 0 {
		return slices.Sorted(maps.Keys(all)), nil
	}
	chosen, deps := map[string]bool{}, map[string]bool{}
	var missing []string
	var waits error
	var add func(name, user string)
	add = func(name, user string) {
		if chosen[name] {
			return
		}
		d, ok := all[name]
		if !ok && slices.Contains(unready, name) {
			waits = core.Errorf(core.ReasonInvalidRequest, "%s needs %s, which has no image of main yet; add the checkout of %s with --with", user, name, name)
			return
		}
		if !ok {
			if !slices.Contains(missing, name) {
				missing = append(missing, name)
			}
			return
		}
		chosen[name] = true
		for dep := range d.Needs.Dependencies {
			deps[dep] = true
		}
		for _, n := range d.Needs.Services {
			add(n, name)
		}
		for _, n := range d.Needs.Shared {
			if _, own := all[n]; own {
				add(n, name)
			}
		}
	}
	for _, name := range asked {
		add(name, "")
	}
	for before := -1; before != len(chosen); {
		before = len(chosen)
		for name, d := range all {
			if d.Kind != core.KindJob || d.Stage == core.StageOnDemand || chosen[name] {
				continue
			}
			for dep := range d.Needs.Dependencies {
				if deps[dep] {
					add(name, "")
				}
			}
		}
	}
	for name, d := range all {
		if d.Kind != core.KindJob || d.Stage != core.StageOnDemand {
			continue
		}
		covered := !slices.ContainsFunc(d.Needs.Services, func(n string) bool { return !chosen[n] })
		for dep := range d.Needs.Dependencies {
			covered = covered && deps[dep]
		}
		if covered {
			chosen[name] = true
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return nil, unknown(missing, all)
	}
	if waits != nil {
		return nil, waits
	}
	return slices.Sorted(maps.Keys(chosen)), nil
}

func unknown(names []string, all map[string]core.Descriptor) error {
	return core.Errorf(core.ReasonInvalidRequest, "the platform has no component %s; it has: %s", list(names), list(slices.Sorted(maps.Keys(all))))
}

// same says whether a component would run in the same way as before.
func same(a, b core.Descriptor, filesA, filesB checkout.Snapshot) bool {
	a.Origin, b.Origin = "", ""
	x, errX := json.Marshal(a)
	y, errY := json.Marshal(b)
	if errX != nil || errY != nil || string(x) != string(y) {
		return false
	}
	for _, dir := range a.Migrations {
		sorted := func(s checkout.Snapshot) []core.FileHash {
			return slices.SortedFunc(slices.Values(s.Hashes[dir]), func(a, b core.FileHash) int { return cmp.Compare(a.Path, b.Path) })
		}
		if !slices.Equal(sorted(filesA), sorted(filesB)) {
			return false
		}
	}
	return true
}

// neededSecrets returns the named secrets of the components with who needs them.
func neededSecrets(all map[string]core.Descriptor, components []string) map[string][]string {
	out := map[string][]string{}
	for _, name := range components {
		for _, secret := range control.NamedSecrets(all[name]) {
			out[secret] = append(out[secret], name)
		}
	}
	for _, users := range out {
		slices.Sort(users)
	}
	return out
}

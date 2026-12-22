package local

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"bento/internal/core"
	"bento/internal/local/bundle"
	"bento/internal/provider/checkout"
)

// Request is what a person or an agent asks for with "up".
type Request struct {
	Dir        string   // inside the checkout
	Name       string   // of the environment; default the one of the checkout
	Components []string // default everything, or what an environment has already
	All        bool     // everything again, after a selection
	With       []string // directories of further checkouts
	From       string   // take the versions of this environment on the server; "main" for main
	Refresh    bool     // get the versions again
	Catalog    string   // a catalog file, in place of a server
	Server     string
}

// Outcome is an environment that was handed over. It is not ready yet.
type Outcome struct {
	Spec     Spec
	Result   core.ChangeResult
	Warnings []string
}

func (o *Outcome) warn(format string, a ...any) {
	o.Warnings = append(o.Warnings, fmt.Sprintf(format, a...))
}

// builds bounds how often a build starts again because files changed meanwhile.
const builds = 3

func (m *machine) up(ctx context.Context, req Request) (Outcome, error) {
	var out Outcome
	if err := checkDocker(ctx, m.app.Docker); err != nil {
		return out, err
	}
	here, err := checkout.Open(ctx, req.Dir)
	if err != nil {
		return out, err
	}
	name, err := m.nameFor(req.Name, here)
	if err != nil {
		return out, err
	}
	release, err := m.alone(ctx, name)
	if err != nil {
		return out, err
	}
	defer release()
	at, err := m.sameDocker(ctx)
	if err != nil {
		return out, err
	}

	old, err := m.home.spec(name)
	exists := err == nil
	if err != nil && !core.IsReason(err, core.ReasonNotFound) {
		return out, err
	}
	s := old
	if !exists {
		s = Spec{Name: name, Host: newHost(name)}
	}
	s.Docker = at
	defer func() {
		if exists {
			return
		}
		if _, err := m.home.spec(name); core.IsReason(err, core.ReasonNotFound) {
			// It never came to be, so nobody will remember its images.
			clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			built, _ := m.home.images(name)
			if _, err := removeImages(clean, m.app.Docker, name, built, nil); err == nil {
				_ = os.RemoveAll(m.home.env(name))
			}
		}
	}()
	if err := m.versions(ctx, req, &s, exists); err != nil {
		return out, err
	}
	copies, added, err := m.checkouts(ctx, req, here, &s, &out)
	if err != nil {
		return out, err
	}
	for try := 1; ; try++ {
		moved, err := m.assemble(ctx, req, old, exists, &s, copies, added, &out)
		if err != nil {
			return out, err
		}
		if !moved {
			break
		}
		if try == builds {
			return out, core.Errorf(core.ReasonConflict, "the files of the checkout kept changing during the build; repeat the command")
		}
		fmt.Fprintln(m.progress, "Files changed during the build. Building again.")
	}
	out.Spec = s
	if out.Result, err = m.put(ctx, s); err != nil {
		return out, err
	}
	if has := dockerMemory(ctx, m.app.Docker); has > 0 && out.Result.Plan.MemoryBytes > has {
		out.warn("These components may need %.1f GB of memory and Docker has %.1f GB. Name the ones you need, for example: bento local up api",
			float64(out.Result.Plan.MemoryBytes)/(1<<30), float64(has)/(1<<30))
	}
	return out, nil
}

// alone takes the lock of an environment, and says so when it has to wait for it.
func (m *machine) alone(ctx context.Context, name string) (release func(), err error) {
	release, err = m.home.lock(ctx, lockOf(name), false)
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		return release, err
	}
	fmt.Fprintf(m.progress, "Another command works on %s. Waiting until it is done.\n", name)
	if m.patience > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, m.patience)
		defer cancel()
	}
	release, err = m.home.lock(ctx, lockOf(name), true)
	if errors.Is(err, context.DeadlineExceeded) {
		err = core.Errorf(core.ReasonConflict, "another command still works on %s; repeat this in a moment", name)
	}
	return release, err
}

// sameDocker returns the Docker of this command. All environments have one
// background process, so they have to be on the same.
func (m *machine) sameDocker(ctx context.Context) (endpoint, error) {
	at, err := endpointOf(ctx, m.app.Docker)
	if err != nil {
		return at, core.Wrap(core.ReasonInvalidRequest, err, "Docker does not say which one it is")
	}
	specs, err := m.specs()
	if err != nil {
		return at, err
	}
	for _, s := range specs {
		if s.Docker != (endpoint{}) && !s.Docker.same(at) {
			return at, core.Errorf(core.ReasonInvalidRequest, "this command uses the Docker at %s, and the local environment %s is on the one at %s; use the same DOCKER_HOST and Docker context, or remove %s there first", at.Host, s.Name, s.Docker.Host, s.Name)
		}
	}
	return at, nil
}

// specs reads the descriptions, and tells the person about damaged ones.
func (m *machine) specs() ([]Spec, error) {
	specs, damaged, err := m.home.specs()
	m.tellDamaged(damaged)
	return specs, err
}

func (m *machine) tellDamaged(damaged map[string]error) {
	for _, name := range slices.Sorted(maps.Keys(damaged)) {
		m.warn("%s", damaged[name].(*core.Error).Message)
	}
}

// warn says everything once.
func (m *machine) warn(format string, a ...any) {
	text := fmt.Sprintf(format, a...)
	if _, said := m.said.LoadOrStore(text, true); !said {
		m.app.Warn("%s", text)
	}
}

// nameFor finds the environment of a checkout, or a free name for a new one.
func (m *machine) nameFor(wanted string, here checkout.Checkout) (string, error) {
	if wanted != "" {
		return wanted, core.ValidateEnvName(wanted)
	}
	specs, err := m.specs()
	if err != nil {
		return "", err
	}
	if s, ok := ofCheckout(specs, here.Dir); ok {
		return s.Name, nil
	}
	name := core.NameFromBranch(filepath.Base(here.Dir), false)
	if slices.ContainsFunc(specs, func(s Spec) bool { return s.Name == name }) {
		name = core.NameFromBranch(here.Dir, true)
	}
	return name, nil
}

// ofCheckout prefers the environment that was created in the directory.
func ofCheckout(specs []Spec, dir string) (Spec, bool) {
	for _, s := range specs {
		if len(s.Checkouts) > 0 && s.Checkouts[0].Dir == dir {
			return s, true
		}
	}
	for _, s := range specs {
		if slices.ContainsFunc(s.Checkouts, func(p Place) bool { return p.Dir == dir }) {
			return s, true
		}
	}
	return Spec{}, false
}

// versions gets the bundle, unless the environment has one already.
func (m *machine) versions(ctx context.Context, req Request, s *Spec, exists bool) error {
	from := cmp.Or(req.From, s.Bundle.From)
	if from == core.MainEnvName {
		from = ""
	}
	if exists && !req.Refresh && req.Catalog == "" && from == s.Bundle.From {
		return nil
	}
	if req.Catalog != "" {
		file, err := filepath.Abs(filepath.Join(m.app.Dir, req.Catalog))
		if filepath.IsAbs(req.Catalog) {
			file, err = req.Catalog, nil
		}
		if err != nil {
			return err
		}
		s.Catalog, s.Server = file, ""
	} else if req.Server != "" {
		s.Catalog = ""
	}
	var err error
	if s.Catalog != "" {
		if from != "" {
			return core.Errorf(core.ReasonInvalidRequest, "--from needs a Bento server, and this environment uses the catalog file %s", s.Catalog)
		}
		here, err := checkout.Open(ctx, req.Dir)
		if err != nil {
			return err
		}
		fmt.Fprintln(m.progress, "Reading the newest main versions with the catalog "+s.Catalog)
		if s.Bundle, err = m.fromCatalog(ctx, s.Catalog, here.Remote); err != nil {
			return err
		}
	} else {
		address, server, err := m.app.Server(cmp.Or(req.Server, s.Server))
		if err != nil {
			if core.IsReason(err, core.ReasonUnauthorized) {
				err = core.Wrap(core.ReasonUnauthorized, err, "local mode gets the versions of main from a Bento server; without a server, name a catalog file with --catalog")
			}
			return err
		}
		fmt.Fprintf(m.progress, "Getting the versions of %s from %s\n", cmp.Or(from, "main"), address)
		if s.Bundle, err = server.Bundle(ctx, from); err != nil {
			return err
		}
		s.Server = address
	}
	s.CA, err = certificates(ctx, s.Bundle.Shared)
	return err
}

// copies are the working copies in use, with the ones named by this request.
func (m *machine) checkouts(ctx context.Context, req Request, here checkout.Checkout, s *Spec, out *Outcome) (all []checkout.Checkout, added []core.RepoName, err error) {
	wanted := []checkout.Checkout{here}
	for _, dir := range req.With {
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(m.app.Dir, dir)
		}
		c, err := checkout.Open(ctx, dir)
		if err != nil {
			return nil, nil, err
		}
		wanted = append(wanted, c)
	}
	byRepo := map[core.RepoName]checkout.Checkout{}
	for i := range wanted {
		c := &wanted[i]
		repo, known := knownRepository(s.Bundle, c.Repo)
		if !known {
			return nil, nil, core.Errorf(core.ReasonInvalidRequest, "the repository %q of %s is not in the catalog of the platform", c.Repo, c.Dir)
		}
		c.Repo = repo
		if other, twice := byRepo[repo]; twice && other.Dir != c.Dir {
			return nil, nil, core.Errorf(core.ReasonInvalidRequest, "%s and %s are checkouts of the same repository %s", other.Dir, c.Dir, repo)
		}
		byRepo[repo] = *c
		if i > 0 {
			added = append(added, repo)
		}
	}
	for _, p := range s.Checkouts {
		c, replaced := byRepo[p.Repo]
		if !replaced {
			if _, err := os.Stat(p.Dir); errors.Is(err, fs.ErrNotExist) {
				out.warn("The checkout %s is gone. %s runs the version of main again.", p.Dir, p.Repo)
				continue
			}
			if c, err = checkout.Open(ctx, p.Dir); err != nil {
				return nil, nil, err
			}
			c.Repo = p.Repo
		}
		if c.Dir != p.Dir {
			out.warn("%s now takes %s from %s. Before, it was from %s.", s.Name, p.Repo, c.Dir, p.Dir)
		}
		all = append(all, c)
		delete(byRepo, p.Repo)
	}
	for _, c := range wanted {
		if _, left := byRepo[c.Repo]; left {
			all = append(all, c)
			delete(byRepo, c.Repo)
		}
	}
	s.Checkouts = nil
	for _, c := range all {
		s.Checkouts = append(s.Checkouts, Place{Dir: c.Dir, Repo: c.Repo})
	}
	return all, added, nil
}

// knownRepository finds the catalog's spelling; Git hosts ignore case.
func knownRepository(b bundle.Bundle, name core.RepoName) (core.RepoName, bool) {
	for repo := range b.Catalog.Repositories() {
		if strings.EqualFold(string(repo), string(name)) {
			return repo, true
		}
	}
	return "", false
}

// taken is a working copy as it was read.
type taken struct {
	state checkout.State
	snap  checkout.Snapshot
	ds    map[string]core.Descriptor
}

// assemble works out what runs, builds it, and completes the description. moved
// says that a working copy changed on the way, so the images may not fit it.
func (m *machine) assemble(ctx context.Context, req Request, old Spec, exists bool, s *Spec, copies []checkout.Checkout, added []core.RepoName, out *Outcome) (moved bool, err error) {
	all, err := platform(ctx, s.Bundle, checkout.New(s.Bundle.Snapshots...), nil)
	if err != nil {
		return false, err
	}
	base := checkout.New(s.Bundle.Snapshots...)
	read := map[core.RepoName]taken{}
	local := map[string]core.RepoName{} // component -> the checkout it comes from
	for _, c := range copies {
		state, err := c.State(ctx)
		if err != nil {
			return false, err
		}
		snap, ds, err := state.Take(ctx, base, s.Bundle.Catalog, s.commitsOf(all, c.Repo)...)
		if err != nil {
			return false, fmt.Errorf("the checkout %s: %w", c.Dir, err)
		}
		read[c.Repo] = taken{state, snap, ds}
		for name, d := range ds {
			if d.Scope == core.ScopeShared && !slices.Contains(s.Bundle.Dedicated, name) {
				continue
			}
			all[name], local[name] = d, c.Repo
		}
	}
	var unready []string
	for name := range all {
		if _, here := local[name]; !here && s.Bundle.Baseline.Commits[name] == "" {
			unready = append(unready, name)
			delete(all, name)
		}
	}
	slices.Sort(unready)

	for _, name := range req.Components {
		if _, ok := all[name]; !ok && !slices.Contains(unready, name) {
			return false, unknown([]string{name}, all)
		}
	}
	s.Asked = asked(req, old, exists)
	if len(s.Asked) > 0 {
		for name, repo := range local {
			if slices.Contains(added, repo) && all[name].Kind == core.KindService && !slices.Contains(s.Asked, name) {
				s.Asked = append(s.Asked, name)
			}
		}
		slices.Sort(s.Asked)
	}
	for _, name := range slices.Concat(req.Components, s.Asked) {
		if slices.Contains(unready, name) {
			return false, core.Errorf(core.ReasonInvalidRequest, "%s has no image of main yet; add its checkout with --with, or leave it out", name)
		}
	}
	if s.Components, err = selection(all, s.Asked); err != nil {
		return false, err
	}
	if err := m.needSecrets(ctx, all, s.Components); err != nil {
		return false, err
	}

	images, err := m.buildAll(ctx, *s, all, local, read)
	if err != nil {
		return false, err
	}
	for _, t := range read {
		again, err := t.state.State(ctx)
		if err != nil {
			return false, err
		}
		if again.Commit != t.state.Commit {
			return true, nil
		}
	}

	before := map[string]core.Descriptor{}
	if exists {
		if before, err = old.platform(ctx); err != nil {
			before = map[string]core.Descriptor{} // then everything local counts as changed
		}
	}
	s.Built, s.Snapshots = map[string]Built{}, nil
	keep := map[string]checkout.Snapshot{}
	for _, name := range s.Components {
		repo, here := local[name]
		if !here {
			if d := all[name]; d.Image != "" && s.Bundle.Images.Of(d.Image, s.Bundle.Baseline.Commits[name]) == "" {
				e := core.Errorf(core.ReasonImageTimeout, "the registry has no image of %s at commit %s", name, s.Bundle.Baseline.Commits[name].Short())
				e.Component = name
				return false, e
			}
			continue
		}
		t := read[repo]
		b := Built{Repo: repo, Commit: t.state.Commit, Ref: cmp.Or(t.state.Branch, "detached"), Image: images[name]}
		snap := t.snap
		// What did not change keeps its commit. Otherwise one changed file would
		// give every component of the repository another version.
		if was, ok := old.Built[name]; ok && was.Repo == repo && was.Image == b.Image {
			if i := slices.IndexFunc(old.Snapshots, func(o checkout.Snapshot) bool { return o.Repo == repo && o.Commit == was.Commit }); i >= 0 &&
				same(before[name], all[name], old.Snapshots[i], snap) {
				b.Commit = was.Commit
				if was.Commit != snap.Commit {
					snap = old.Snapshots[i]
				}
			}
		}
		s.Built[name] = b
		keep[string(repo)+"@"+string(snap.Commit)] = snap
	}
	for _, key := range slices.Sorted(maps.Keys(keep)) {
		s.Snapshots = append(s.Snapshots, keep[key])
	}
	if len(s.Asked) == 0 && len(unready) > 0 {
		out.warn("Left out, because main has no image of them yet: %s", list(unready))
	}
	return false, nil
}

// asked joins what is named now with what was named before.
func asked(req Request, old Spec, exists bool) []string {
	switch {
	case req.All, exists && len(old.Asked) == 0, !exists && len(req.Components) == 0:
		return nil
	}
	names := slices.Concat(old.Asked, req.Components)
	slices.Sort(names)
	return slices.Compact(names)
}

// commitsOf are the main commits of a repository, the most common one first.
func (s Spec) commitsOf(all map[string]core.Descriptor, repo core.RepoName) []core.Commit {
	count := map[core.Commit]int{}
	for name, d := range all {
		if at := s.Bundle.Baseline.Commits[name]; d.Repository == repo && at != "" {
			count[at]++
		}
	}
	return slices.SortedFunc(maps.Keys(count), func(a, b core.Commit) int {
		return cmp.Or(cmp.Compare(count[b], count[a]), cmp.Compare(a, b))
	})
}

func (m *machine) needSecrets(ctx context.Context, all map[string]core.Descriptor, components []string) error {
	needed := neededSecrets(all, components)
	if len(needed) == 0 {
		return nil
	}
	own, err := m.home.ownSecrets()
	if err != nil {
		return err
	}
	defer own.Close()
	var missing []string
	for _, name := range slices.Sorted(maps.Keys(needed)) {
		text, err := own.lacking(ctx, name, needed[name])
		if err != nil {
			return err
		}
		if text != "" {
			missing = append(missing, text)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	e := core.Errorf(core.ReasonSecretMissing, "these secrets have no value on this machine for components that ask for them. Give one only to code you trust. Values on the server are never downloaded")
	e.Missing = missing
	return e
}

// buildAll builds the images of the chosen components that come from checkouts.
func (m *machine) buildAll(ctx context.Context, s Spec, all map[string]core.Descriptor, local map[string]core.RepoName, read map[core.RepoName]taken) (map[string]core.Digest, error) {
	out, done := map[string]core.Digest{}, map[string]core.Digest{}
	for _, name := range s.Components {
		repo, here := local[name]
		d := all[name]
		if !here || d.Image == "" {
			continue
		}
		how := d.Build
		for _, other := range slices.Sorted(maps.Keys(read[repo].ds)) {
			if o := read[repo].ds[other]; how == nil && o.Image == d.Image {
				how = o.Build
			}
		}
		dir := read[repo].state.Dir
		if how == nil {
			e := core.Errorf(core.ReasonCatalogInvalid, "nothing says how %s is built from %s; add a line such as \"build: Dockerfile\" to .bento/%s.yaml or to its catalog entry", name, dir, name)
			e.Component = name
			return nil, e
		}
		raw, err := json.Marshal(how)
		if err != nil {
			return nil, err
		}
		key := dir + "\n" + string(raw)
		id, ok := done[key]
		if !ok {
			fmt.Fprintf(m.progress, "Building %s from %s\n", name, dir)
			tag := tagPrefix(s.Name) + strings.ToLower(name)
			if id, err = build(ctx, m.app.Docker, m.progress, s.Host, dir, tag, *how); err != nil {
				if e, is := errors.AsType[*core.Error](err); is && e.Component == "" {
					e.Component = name
				}
				return nil, err
			}
			if err := m.remember(s.Name, id); err != nil {
				return nil, err
			}
			done[key] = id
		}
		out[name] = id
	}
	return out, nil
}

// remember keeps the ID of an image, because its tag goes to the next build.
func (m *machine) remember(env string, id core.Digest) error {
	built, err := m.home.images(env)
	if err != nil || slices.Contains(built, id) {
		return err
	}
	return m.home.saveImages(env, append(built, id))
}

// tidy removes the images of earlier builds, once their containers are gone.
// What Docker still needs stays for the next time. While another command works
// on the environment it does nothing: the newest images are not in use yet, and
// that command tidies in its turn.
func (m *machine) tidy(ctx context.Context, name string) error {
	release, err := m.home.lock(ctx, lockOf(name), false)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil
	}
	if err != nil {
		return err
	}
	defer release()
	s, err := m.home.spec(name) // the one of now, not of the command that is done
	if core.IsReason(err, core.ReasonNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	built, err := m.home.images(name)
	if err != nil {
		return err
	}
	keep := map[core.Digest]bool{}
	for _, b := range s.Built {
		keep[b.Image] = true
	}
	left, _ := removeImages(ctx, m.app.Docker, name, built, keep)
	left = slices.Concat(left, slices.DeleteFunc(slices.Sorted(maps.Keys(keep)), func(id core.Digest) bool { return id == "" }))
	return m.home.saveImages(name, left)
}

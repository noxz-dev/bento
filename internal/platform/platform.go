// Package platform runs what every environment shares: the database servers and
// shared services that bento manages, as one Compose project on the platform
// host. It also watches the ones that run elsewhere.
//
// It starts and updates containers and never removes a volume, so the data of
// the shared servers stays whatever happens to the catalog.
package platform

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/reconciler/plan"
	"bento/internal/render"
)

const (
	every        = time.Minute
	retry        = 30 * time.Second // after a pass that failed, for example without the runner
	applyTimeout = 20 * time.Minute // the first apply pulls every server's image
	startTimeout = 5 * time.Minute  // for servers that were just started
	startPoll    = 2 * time.Second
	checkTimeout = 10 * time.Second
)

// Key is the store's entry for the versions of the shared services that were applied last.
const Key = "platform"

// Resolver is the part of resolver.Resolver used here.
type Resolver interface {
	Images(ctx context.Context, rev core.Revision) (digests map[string]core.Digest, waiting []string, err error)
	NewestMain(ctx context.Context) (core.Baseline, error)
}

// Loader is the part of catalog.Loader used here.
type Loader interface {
	Load(ctx context.Context, repo core.RepoName, at, main core.Commit) (map[string]core.Descriptor, error)
}

// Drivers opens shared servers. reconciler.Drivers implements it.
type Drivers interface {
	Shared(ctx context.Context, dep core.Dependency) (core.Driver, error)
}

type Deps struct {
	Store    core.Store
	Pool     core.RunnerPool
	Resolver Resolver
	Loader   Loader
	Drivers  Drivers
	Secrets  core.SecretSource
	Config   func() *config.Config
	Central  func() core.Catalog
	// Probe asks a shared service whether it answers. nil: over HTTP.
	Probe func(ctx context.Context, d core.Descriptor, address string) error
	Log   *slog.Logger // nil: the default logger
}

type Platform struct {
	Deps
	pass chan struct{} // capacity 1: one pass at a time
	wake chan struct{} // capacity 1

	applied string          // fingerprint of the last apply; guarded by pass
	failing bool            // the last checks failed; guarded by pass
	runs    map[string]bool // what the last apply started; guarded by pass

	mu     sync.Mutex
	health map[string]core.SharedHealth
	last   time.Time
}

func New(d Deps) *Platform {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	if d.Probe == nil {
		d.Probe = probeHTTP
	}
	return &Platform{Deps: d, pass: make(chan struct{}, 1), wake: make(chan struct{}, 1), health: map[string]core.SharedHealth{}}
}

// Run keeps the platform project running until ctx ends.
func (p *Platform) Run(ctx context.Context) error {
	reported := ""
	for {
		next, problem := every, ""
		if err := p.Once(ctx); err != nil {
			next, problem = retry, err.Error()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if problem != reported {
			if reported = problem; problem != "" {
				p.Log.Warn("the platform project is not complete", "error", problem)
			} else {
				p.Log.Info("the platform project is complete")
			}
		}
		t := time.NewTimer(next)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		case <-p.wake:
			t.Stop()
		}
	}
}

// Poke makes Run look now, for example after a runner connected or the config changed.
func (p *Platform) Poke() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// Health is the last check of every shared server and shared service. One that
// has not been checked yet is missing.
func (p *Platform) Health() map[string]core.SharedHealth {
	p.mu.Lock()
	defer p.mu.Unlock()
	return maps.Clone(p.health)
}

// LastPass is when the last pass ended, for the liveness check.
func (p *Platform) LastPass() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.last
}

// Once brings the project up to date and checks everything shared. After an
// apply it waits until the servers answer. Whatever could not be applied, the
// checks still run.
func (p *Platform) Once(ctx context.Context) error {
	select {
	case p.pass <- struct{}{}:
		defer func() { <-p.pass }()
	case <-ctx.Done():
		return ctx.Err()
	}
	changed, applyErr := p.apply(ctx)
	checkErr := p.check(ctx, changed)
	p.failing = checkErr != nil
	if ctx.Err() != nil {
		return ctx.Err()
	}
	p.mu.Lock()
	p.last = time.Now()
	p.mu.Unlock()
	return errors.Join(applyErr, checkErr)
}

// ---- the project --------------------------------------------------------------

// service is one version of a shared service.
type service struct {
	Commit     core.Commit     `json:"commit"`
	Digest     core.Digest     `json:"digest"`
	Descriptor core.Descriptor `json:"descriptor"`
}

// apply sends the project to the platform host when something about it differs.
// An error beside changed means that a part was left as it is.
func (p *Platform) apply(ctx context.Context) (changed bool, err error) {
	before, err := p.running(ctx)
	if err != nil {
		return false, err
	}
	services, partly := p.services(ctx, before)
	project, values, services, err := p.render(ctx, services, before)
	partly = errors.Join(partly, err)
	if project.Name == "" || len(project.Services) == 0 {
		return false, partly
	}
	id, runner, err := p.host(ctx)
	if err != nil {
		return false, errors.Join(partly, err)
	}
	print := fingerprint(id, project, values)
	known, whole := print == p.applied, false
	if known {
		if whole, err = complete(ctx, runner, project); err != nil || whole && !p.failing {
			return false, errors.Join(partly, err)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, applyTimeout)
	defer cancel()
	res, err := runner.Apply(ctx, core.ApplyRequest{Project: project, Values: values})
	if err != nil {
		return false, errors.Join(partly, err)
	}
	p.applied, p.runs = print, map[string]bool{}
	for _, s := range project.Services {
		p.runs[s.Service] = true
	}
	if known && whole && len(res.Recreated) == 0 {
		return false, partly // the runner found nothing to repair, so there is nothing to wait for
	}
	p.Log.Info("applied the platform project", "host", id, "recreated", res.Recreated)
	raw, err := json.Marshal(services)
	if err == nil {
		err = p.Store.SetKV(ctx, Key, raw)
	}
	return true, errors.Join(partly, err)
}

func (p *Platform) running(ctx context.Context) (map[string]service, error) {
	raw, ok, err := p.Store.KV(ctx, Key)
	if err != nil {
		return nil, err
	}
	out := map[string]service{}
	if !ok || len(raw) == 0 {
		return out, nil
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, core.Wrap(core.ReasonInternal, err, "read the versions of the shared services")
	}
	return out, nil
}

// services finds the version of every shared service that bento runs. One that
// cannot be resolved now stays at the version that runs, because an outage of
// the registry or the Git host must not end the sign-in of every environment.
func (p *Platform) services(ctx context.Context, before map[string]service) (map[string]service, error) {
	out := map[string]service{}
	var errs []error
	shared := p.Central().Shared()
	maps.DeleteFunc(shared, func(_ string, d core.Descriptor) bool { return !managedService(d) })
	if len(shared) == 0 {
		return out, nil
	}
	commits, err := p.commits(ctx, shared)
	errs = append(errs, err)
	for _, name := range slices.Sorted(maps.Keys(shared)) {
		s, err := p.resolve(ctx, name, shared[name], commits[name])
		if err != nil {
			errs = append(errs, err)
			old, runs := before[name]
			if !runs {
				continue
			}
			s = old
		}
		out[name] = s
	}
	return out, errors.Join(errs...)
}

// commits come from the verified baseline. A service it does not have yet runs the newest main.
func (p *Platform) commits(ctx context.Context, shared map[string]core.Descriptor) (map[string]core.Commit, error) {
	verified, _, err := p.Store.VerifiedBaseline(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]core.Commit{}
	missing := false
	for name := range shared {
		out[name] = verified.Commits[name]
		missing = missing || out[name] == ""
	}
	if !missing {
		return out, nil
	}
	newest, err := p.Resolver.NewestMain(ctx)
	for name, at := range out {
		if at == "" {
			out[name] = newest.Commits[name]
		}
	}
	return out, err
}

func (p *Platform) resolve(ctx context.Context, name string, central core.Descriptor, at core.Commit) (service, error) {
	s := service{Commit: at, Descriptor: central}
	fail := func(err error) (service, error) {
		if e, ok := errors.AsType[*core.Error](err); ok && e.Component == "" {
			c := *e
			c.Component = name
			err = &c
		}
		return s, err
	}
	if at == "" {
		return fail(core.Errorf(core.ReasonImageTimeout, "%s: no commit of main has an image yet", name))
	}
	loaded, err := p.Loader.Load(ctx, central.Repository, at, at)
	if err != nil {
		return fail(err)
	}
	if d, ok := loaded[name]; ok && managedService(d) {
		s.Descriptor = d
	}
	digests, _, err := p.Resolver.Images(ctx, core.Revision{
		Components: map[string]core.Pin{name: {Commit: at}}, Descriptors: map[string]core.Descriptor{name: s.Descriptor},
	})
	if err != nil {
		return fail(err)
	}
	if s.Digest = digests[name]; s.Digest == "" {
		return fail(core.Errorf(core.ReasonImageTimeout, "%s: the registry has no image of commit %s", name, at.Short()))
	}
	return s, nil
}

// render leaves out a shared service that cannot run yet, for example for want
// of a secret, so that the servers start without it. One that already runs is
// never left out: its container would be removed. Then nothing is rendered.
func (p *Platform) render(ctx context.Context, services, before map[string]service) (core.Project, core.Values, map[string]service, error) {
	cat, cfg := p.Central(), p.Config()
	admin := map[string]string{}
	for name, dep := range cat.Dependencies {
		if !managedServer(dep) {
			continue
		}
		password, err := plan.Credentials{Secrets: p.Secrets}.PlatformAdmin(ctx, name)
		if err != nil {
			return core.Project{}, nil, nil, err
		}
		admin[name] = password
	}
	secrets := func(name, component string) (string, error) { return p.Secrets.Named(ctx, name, component) }
	cat.Components = maps.Clone(cat.Components)
	digests := map[string]core.Digest{}
	for name, s := range services {
		cat.Components[name], digests[name] = s.Descriptor, s.Digest
	}
	var errs []error
	for {
		project, values, err := render.Platform(cfg, cat, digests, admin, secrets)
		if err == nil {
			return project, values, services, errors.Join(errs...)
		}
		errs = append(errs, err)
		e, _ := errors.AsType[*core.Error](err)
		if e == nil || digests[e.Component] == "" {
			return core.Project{}, nil, nil, errors.Join(errs...)
		}
		if _, runs := before[e.Component]; runs {
			return core.Project{}, nil, nil, errors.Join(errs...)
		}
		delete(digests, e.Component)
		delete(services, e.Component)
	}
}

// host returns the runner on the server of the shared servers.
func (p *Platform) host(ctx context.Context) (core.HostID, core.Runner, error) {
	hosts, err := p.Store.Hosts(ctx)
	if err != nil {
		return "", nil, err
	}
	slices.SortFunc(hosts, func(a, b core.Host) int { return b.LastHeartbeat.Compare(a.LastHeartbeat) })
	for _, h := range hosts {
		if !h.Platform {
			continue
		}
		if r, connected := p.Pool.Runner(h.ID); connected {
			return h.ID, r, nil
		}
	}
	return "", nil, core.Errorf(core.ReasonRunnerUnavailable, "the runner of the platform host is not connected")
}

// complete reports whether every container of the project exists and was not
// stopped by hand. Docker restarts the ones that crash.
func complete(ctx context.Context, r core.Runner, project core.Project) (bool, error) {
	projects, err := r.Projects(ctx)
	if err != nil {
		return false, err
	}
	up := map[string]bool{}
	for _, found := range projects {
		if found.Name != project.Name {
			continue
		}
		for _, c := range found.Containers {
			up[c.Service] = c.State != "exited" && c.State != "dead"
		}
	}
	return !slices.ContainsFunc(project.Services, func(e core.ProjectEntry) bool { return !up[e.Service] }), nil
}

// fingerprint covers the host, too: another platform host starts from nothing.
func fingerprint(host core.HostID, project core.Project, values core.Values) string {
	h := sha256.New()
	enc := json.NewEncoder(h) // sorts map keys
	for _, v := range []any{host, project, values} {
		if err := enc.Encode(v); err != nil {
			panic(err) // plain data
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func managedServer(d core.Dependency) bool {
	return d.Server == nil && slices.Contains(d.Modes, core.ModeShared)
}

func managedService(d core.Descriptor) bool {
	return d.Scope == core.ScopeShared && d.Shared != nil && d.Shared.URL == ""
}

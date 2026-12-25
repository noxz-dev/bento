package plan

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/render"
)

// Renderer is render.Render.
type Renderer func(render.Input) (render.Output, error)

// Resolver answers from the Git host and the registry, or from their caches.
type Resolver interface {
	Images(ctx context.Context, rev core.Revision) (digests map[string]core.Digest, waiting []string, err error)
	// CheckSchema returns the migrations of the revision, or
	// override_behind_baseline or data_reset_required.
	CheckSchema(ctx context.Context, e core.Environment, rev core.Revision) ([]core.FileHash, error)
}

// Outputs computes the template values of a tenant without talking to its server.
type Outputs interface {
	Outputs(ctx context.Context, dep core.Dependency, mode core.Mode, t core.Tenant) (map[string]core.Value, error)
}

// Settings is the part of the store that holds small records.
type Settings interface {
	KV(ctx context.Context, key string) ([]byte, bool, error)
	SavedData(ctx context.Context, id core.EnvID) (core.SavedData, error)
}

// EgressKey holds the calls an admin allowed through the API, as a JSON list of
// config.AdminEgress.
const EgressKey = "egress"

// ContainersKey holds the Containers record of an environment.
func ContainersKey(id core.EnvID) string { return "containers/" + string(id) }

// Containers records what the last apply started, so that a plan can name what differs.
type Containers struct {
	Services  map[string]string `json:"services"`  // fingerprints
	Hostnames map[string]string `json:"hostnames"` // as told to the shared services
}

// Obstacle is why a plan cannot be carried out, with the step that found it.
type Obstacle struct {
	Step core.Step
	Err  error
}

func (s *Obstacle) Error() string { return s.Err.Error() }
func (s *Obstacle) Unwrap() error { return s.Err }

func blocked(step core.Step, err error) error { return &Obstacle{step, err} }

type Planner struct {
	Config    func() *config.Config
	Central   func() core.Catalog
	Resolver  Resolver
	Render    Renderer
	GateImage string // full reference on the runners
	Outputs   Outputs
	Secrets   core.SecretSource
	Settings  Settings
	Remote    func(core.HostID) bool // a host other than that of the shared servers
}

func (p *Planner) credentials() Credentials { return Credentials{p.Secrets} }

// Plan computes the work that brings e to its goal at revision rev. The result
// is usable together with a *Obstacle: it shows the work up to the obstacle.
func (p *Planner) Plan(ctx context.Context, e core.Environment, rev core.Revision, move bool) (Plan, error) {
	out := Plan{Revision: rev}
	f := &facts{Plan: &out, env: e, move: move}
	cat := p.Central()
	switch e.Goal {
	case core.GoalStopped:
		if e.State != core.StateStopped {
			build(f, core.GoalStopped)
		}
		return out, nil
	case core.GoalDestroyed:
		out.Tenants = doomed(rev, cat, e.Applied.Provisioned)
		out.Hooks = e.Applied.HookNotified && len(Hooks(rev, cat)) > 0
		build(f, core.GoalDestroyed)
		return out, nil
	}
	if Settled(e, rev.Number) && !move {
		return out, nil
	}
	err := p.gather(ctx, f, cat)
	build(f, core.GoalRunning)
	return out, err
}

// doomed is every tenant that may exist, in whichever mode it was created.
func doomed(rev core.Revision, cat core.Catalog, provisioned map[string]string) []Tenant {
	out := Tenants(rev, cat, provisioned)
	for name := range provisioned {
		name = strings.TrimSuffix(name, Abandoned)
		dep, ok := cat.Dependencies[name]
		if ok && !slices.ContainsFunc(out, func(t Tenant) bool { return t.Name == name }) {
			out = append(out, Tenant{Name: name, Dependency: dep, Mode: core.ModeShared})
		}
	}
	slices.SortFunc(out, func(a, b Tenant) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func (p *Planner) gather(ctx context.Context, f *facts, cat core.Catalog) error {
	rev := f.Revision
	f.ResetData = ResetPending(f.env)
	// First, so that the plan tells what is lost also when it meets an obstacle.
	f.Tenants = Tenants(rev, cat, f.env.Applied.Provisioned)

	if f.env.Data != "" {
		saved, err := p.Settings.SavedData(ctx, f.env.Data)
		if core.IsReason(err, core.ReasonNotFound) && !f.ResetData {
			err = nil // it was deleted, and nobody needs it now
		} else if err == nil && saved.Ready {
			f.Saved = &saved
		} else if err == nil && f.ResetData {
			err = core.Errorf(core.ReasonConflict, "the saved data %s is not complete or is being deleted; reset the data and choose something else", saved.Name)
		}
		if err != nil {
			return blocked(core.StepResolve, err)
		}
	}

	digests, waiting, err := p.Resolver.Images(ctx, rev)
	if err != nil {
		return blocked(core.StepResolve, err)
	}
	f.Waiting = waiting
	f.Digests = map[string]core.Digest{}
	for name := range rev.Components {
		f.Digests[name] = pending
	}
	maps.Copy(f.Digests, digests)

	if err := p.checkSchema(ctx, f); err != nil {
		return blocked(core.StepResolve, err)
	}

	record, err := p.containers(ctx, f.env)
	if err != nil {
		return blocked(core.StepResolve, err)
	}
	hostnames := Hostnames(rev, f.env.Name, p.Config().BaseDomain)
	f.Hooks = len(Hooks(rev, cat)) > 0 && (!f.env.Applied.HookNotified || !maps.Equal(record.Hostnames, hostnames))

	if f.ResetData {
		f.env.Applied.Names = NamesAfterReset(f.Saved, f.Tenants)
	}
	rendered, err := p.compose(ctx, f.env, rev, f.Digests, f.Tenants, sketch{p.Secrets})
	if err != nil {
		return blocked(core.StepRender, err)
	}
	f.Reserve, f.Limit, f.Notes = rendered.Reserve, rendered.Limit, rendered.Notes
	if f.ResetData {
		f.Notes = append(f.Notes, unlike(f.Saved, f.Tenants)...)
	}
	if f.Fingerprints, err = fingerprints(rendered, rev); err != nil {
		return blocked(core.StepRender, err)
	}
	if f.env.Applied.StartedRev != 0 && !f.ResetData && f.env.Saving == "" {
		f.recorded = record.Services
		if f.recorded == nil {
			f.recorded = map[string]string{}
		}
	}
	f.compare()
	return nil
}

// pending stands for the digest of an image that is not in the registry yet.
const pending core.Digest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"

func (p *Planner) checkSchema(ctx context.Context, f *facts) error {
	e := f.env
	check := func() (err error) {
		if f.ResetData {
			e.Applied.Migrations, e.Applied.MigratorPin = nil, ""
			if f.Saved != nil {
				// What is loaded has to fit the revision as well.
				e.Applied.Migrations, e.Applied.MigratorPin, e.Applied.DataEpoch = f.Saved.Migrations, f.Saved.MigratorPin, e.ResetWanted
			}
		}
		f.Migrations, err = p.Resolver.CheckSchema(ctx, e, f.Revision)
		if f.ResetData && f.Saved != nil && core.IsReason(err, core.ReasonDataResetRequired) {
			return Newer(f.Saved.Name, err)
		}
		return err
	}
	err := check()
	if core.IsReason(err, core.ReasonDataResetRequired) && f.Revision.Policy.OnSchemaConflict == "reset" && !f.ResetData {
		f.ResetData, f.AutoReset = true, true
		return check()
	}
	return err
}

// unlike warns about saved data that does not fit how the environment runs its servers.
func unlike(saved *core.SavedData, tenants []Tenant) (notes []string) {
	if saved == nil {
		return nil
	}
	for _, t := range tenants {
		if !saved.Holds(t.Name, t.Mode) {
			if slices.Contains(saved.Dependencies(), t.Name) {
				notes = append(notes, fmt.Sprintf("%s holds %s from a server in another mode than %s, so it starts empty here", saved.Name, t.Name, t.Mode))
			}
			continue
		}
		if v := saved.Volumes[t.Name]; t.Mode == core.ModeDedicated && v.Image != t.Dependency.Image {
			notes = append(notes, fmt.Sprintf("%s was saved from %s and is loaded into %s; the server refuses data of another major version", t.Name, v.Image, t.Dependency.Image))
		}
	}
	return notes
}

// Newer explains that saved data does not fit a revision. err is what the check
// of its migrations said.
func Newer(saved string, err error) error {
	out := core.Errorf(core.ReasonDataResetRequired, "the saved data %s is newer than this version: %s. Choose other data, or push a branch that contains its migrations", saved, Message(err))
	if e, ok := errors.AsType[*core.Error](err); ok {
		out.Component, out.Missing = e.Component, e.Missing
	}
	return out
}

func (p *Planner) containers(ctx context.Context, e core.Environment) (Containers, error) {
	var c Containers
	raw, ok, err := p.Settings.KV(ctx, ContainersKey(e.ID))
	if err != nil || !ok || len(raw) == 0 {
		return c, err
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, core.Wrap(core.ReasonInternal, err, "read the container record of %s", e.Name)
	}
	return c, nil
}

// compare fills Recreates and Force.
func (f *facts) compare() {
	forced := map[string]bool{}
	for _, name := range Dependents(f.Revision, itemNames(migrateWork(f))) {
		forced[name] = true
	}
	for name, n := range f.env.Redeploy {
		forced[name] = forced[name] || n > 0
	}
	all := forced["*"] || f.newData()
	for _, name := range slices.Sorted(maps.Keys(f.Fingerprints)) {
		_, dedicated := f.dedicated(name)
		force := (forced[name] || all) && !dedicated
		if force {
			f.Force = append(f.Force, name)
		}
		if force || f.starting() || f.recorded[name] != f.Fingerprints[name] {
			f.Recreates = append(f.Recreates, name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(f.recorded)) {
		if _, ok := f.Fingerprints[name]; !ok {
			f.removed = append(f.removed, name)
		}
	}
}

func (f *facts) dedicated(name string) (Tenant, bool) {
	for _, t := range f.Tenants {
		if t.Name == name && t.Mode == core.ModeDedicated {
			return t, true
		}
	}
	return Tenant{}, false
}

func itemNames(actions []core.PlanAction) []string { return Item{Actions: actions}.Components() }

// Dependents lists the services that use a database one of the jobs migrates.
// They restart after the migration.
func Dependents(rev core.Revision, jobs []string) []string {
	touched := map[string]bool{}
	for _, job := range jobs {
		for dep, need := range rev.Descriptors[job].Needs.Dependencies {
			for _, db := range need.Databases {
				touched[dep+"/"+db] = true
			}
		}
	}
	var out []string
	for _, name := range Services(rev) {
		for dep, need := range rev.Descriptors[name].Needs.Dependencies {
			if slices.ContainsFunc(need.Databases, func(db string) bool { return touched[dep+"/"+db] }) {
				out = append(out, name)
				break
			}
		}
	}
	return out
}

// Rendered produces the project with its real values.
func (p *Planner) Rendered(ctx context.Context, e core.Environment, rev core.Revision, digests map[string]core.Digest) (render.Output, error) {
	return p.compose(ctx, e, rev, digests, Tenants(rev, p.Central(), e.Applied.Provisioned), p.credentials().source())
}

// secrets is where rendering takes confidential values from.
type secrets interface {
	tenant(ctx context.Context, env core.EnvID, dependency string) (string, error)
	admin(ctx context.Context, env core.EnvID, dependency string) (string, error)
	login(ctx context.Context, e core.Environment) (*core.Login, error)
	named(ctx context.Context, name, component string) (string, error)
	value(ctx context.Context, e core.Environment, name string) (string, error)
	tunnel(ctx context.Context, env core.EnvID) (string, error)
}

type real struct{ Credentials }

func (c Credentials) source() secrets { return real{c} }

func (r real) tenant(ctx context.Context, env core.EnvID, dep string) (string, error) {
	return r.Tenant(ctx, env, dep)
}
func (r real) admin(ctx context.Context, env core.EnvID, dep string) (string, error) {
	return r.Admin(ctx, env, dep)
}
func (r real) login(ctx context.Context, e core.Environment) (*core.Login, error) {
	return r.Login(ctx, e)
}
func (r real) named(ctx context.Context, name, component string) (string, error) {
	return r.Secrets.Named(ctx, name, component)
}
func (r real) value(ctx context.Context, e core.Environment, name string) (string, error) {
	return r.Value(ctx, e, name)
}

// sketch replaces every secret by a constant, so a plan neither creates nor
// holds one. A named secret keeps its version, so a new value shows as a difference.
type sketch struct{ source core.SecretSource }

func (sketch) tenant(context.Context, core.EnvID, string) (string, error) { return "generated", nil }
func (sketch) admin(context.Context, core.EnvID, string) (string, error)  { return "generated", nil }
func (sketch) login(context.Context, core.Environment) (*core.Login, error) {
	return &core.Login{Username: LoginName, Password: "generated"}, nil
}
func (r real) tunnel(ctx context.Context, env core.EnvID) (string, error) { return r.Tunnel(ctx, env) }
func (sketch) tunnel(context.Context, core.EnvID) (string, error)         { return "generated", nil }
func (sketch) value(_ context.Context, _ core.Environment, name string) (string, error) {
	return "generated " + name, nil
}
func (s sketch) named(ctx context.Context, name, component string) (string, error) {
	if _, err := s.source.Named(ctx, name, component); err != nil {
		return "", err
	}
	return s.source.NamedVersion(ctx, name)
}

func (p *Planner) compose(ctx context.Context, e core.Environment, rev core.Revision, digests map[string]core.Digest, tenants []Tenant, from secrets) (render.Output, error) {
	cfg, cat := p.Config(), p.Central()
	rev = withSeed(rev)
	in := render.Input{
		Config: cfg, Env: e, Revision: rev, Catalog: cat, Digests: digests, GateImage: p.GateImage,
		DriverOutputs: map[string]map[string]core.Value{}, DependencyAdmin: map[string]string{},
		Secrets:   func(name, component string) (string, error) { return from.named(ctx, name, component) },
		Generated: func(name string) (string, error) { return from.value(ctx, e, name) },
	}
	if p.Remote != nil && p.Remote(e.Host) {
		in.TunnelKey = func() (string, error) { return from.tunnel(ctx, e.ID) }
	}
	var err error
	for _, t := range tenants {
		password, err := from.tenant(ctx, e.ID, t.Name)
		if err != nil {
			return render.Output{}, err
		}
		tenant := core.Tenant{Env: t.Names(e), Databases: t.Databases, Password: password}
		if in.DriverOutputs[t.Name], err = p.Outputs.Outputs(ctx, t.Dependency, t.Mode, tenant); err != nil {
			return render.Output{}, err
		}
		if t.Mode == core.ModeDedicated {
			if in.DependencyAdmin[t.Name], err = from.admin(ctx, e.ID, t.Name); err != nil {
				return render.Output{}, err
			}
		}
	}
	if !SharedLogin(cfg, cat) {
		if in.AdminLogin, err = from.login(ctx, e); err != nil {
			return render.Output{}, err
		}
	}
	if in.ExtraEgress, err = p.egress(ctx); err != nil {
		return render.Output{}, err
	}
	return p.Render(in)
}

// WithParam gives a job a parameter in the way that every job reads them.
func WithParam(d core.Descriptor, name, value string) core.Descriptor {
	name = "BENTO_PARAM_" + name
	env := maps.Clone(d.Compose.Environment)
	if env == nil {
		env = map[string]string{}
	}
	env[name] = value
	d.Compose.Environment = env
	if len(d.SchemaVars) > 0 { // a schema lets only declared variables through
		d.SchemaVars = append(slices.Clone(d.SchemaVars), core.SchemaVar{Name: name})
	}
	return d
}

// withSeed tells the seed jobs which seed set the environment wants.
func withSeed(rev core.Revision) core.Revision {
	rev.Descriptors = maps.Clone(rev.Descriptors)
	for name, d := range rev.Descriptors {
		if d.Kind == core.KindJob && d.Stage == core.StageSeed {
			rev.Descriptors[name] = WithParam(d, "SEED", cmp.Or(rev.Policy.SeedSet, "none"))
		}
	}
	return rev
}

func (p *Planner) egress(ctx context.Context) ([]config.AdminEgress, error) {
	added, err := AllowedEgress(ctx, p.Settings)
	return append(slices.Clone(p.Config().Egress), added...), err
}

// AllowedEgress reads the calls that were allowed through the API.
func AllowedEgress(ctx context.Context, s Settings) ([]config.AdminEgress, error) {
	raw, ok, err := s.KV(ctx, EgressKey)
	if err != nil || !ok || len(raw) == 0 {
		return nil, err
	}
	var out []config.AdminEgress
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, core.Wrap(core.ReasonInternal, err, "read the allowed outbound calls")
	}
	return out, nil
}

// fingerprints hashes what Compose compares: a service's definition and its values.
func fingerprints(out render.Output, rev core.Revision) (map[string]string, error) {
	var file struct {
		Services map[string]map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal(out.Project.Compose, &file); err != nil {
		return nil, core.Wrap(core.ReasonCatalogInvalid, err, "read the rendered project")
	}
	prints := map[string]string{}
	for name, service := range file.Services {
		if rev.Descriptors[name].Kind == core.KindJob {
			continue
		}
		raw, err := yaml.Marshal(service)
		if err != nil {
			return nil, core.Wrap(core.ReasonCatalogInvalid, err, "read the rendered service %s", name)
		}
		h := sha256.New()
		h.Write(raw)
		h.Write([]byte(out.ValueHash[name]))
		prints[name] = hex.EncodeToString(h.Sum(nil)[:16])
	}
	return prints, nil
}

// Problems turns the error of Plan into what a dry run shows.
func Problems(err error) []core.Problem {
	if err == nil {
		return nil
	}
	p := core.Problem{Reason: core.ReasonOf(err), Message: err.Error()}
	if s, ok := errors.AsType[*Obstacle](err); ok {
		p.Step = s.Step
	}
	if e, ok := errors.AsType[*core.Error](err); ok {
		p.Message, p.Component, p.Missing, p.Output = Message(e), e.Component, e.Missing, core.OutputOf(e)
	}
	return []core.Problem{p}
}

// Message says what went wrong, with the cause when that is written for users
// too. "bootstrap: config.ADMIN" alone helps nobody. Other causes stay in the log.
func Message(err error) string {
	e, ok := errors.AsType[*core.Error](err)
	if !ok {
		return err.Error()
	}
	if cause, ok := errors.AsType[*core.Error](e.Cause); ok && cause.Message != e.Message {
		return e.Message + ": " + Message(cause)
	}
	return e.Message
}

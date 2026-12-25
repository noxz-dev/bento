package plan

import (
	"cmp"
	"maps"
	"slices"
	"strings"

	"bento/internal/config"
	"bento/internal/core"
)

// Abandoned is the suffix of a key in Applied.Provisioned for a tenant on a
// shared server whose environment moved to a dedicated one. It is removed when
// nothing uses it any more.
const Abandoned = "/abandoned"

// stale marks a tenant that may be gone, or have another password.
const stale = "|stale"

// Tenant is what one environment needs on one stateful server.
type Tenant struct {
	Name       string
	Dependency core.Dependency
	Mode       core.Mode
	Databases  []string
	// Fresh: the server held nothing for this environment in this mode, so
	// whatever is found there is left over and has to go.
	Fresh bool
	// Had: something was provisioned for it before, in whatever form.
	Had bool
	// Ready: it was provisioned like this before.
	Ready bool
}

// Copies reports whether the data can be saved.
func (t Tenant) Copies() bool { return t.Mode == core.ModeDedicated || t.Dependency.Engine.Copies() }

// Names is the environment whose names the tenant's databases carry.
func (t Tenant) Names(e core.Environment) core.EnvID {
	if from := e.Applied.Names[t.Name]; from != "" && t.Mode == core.ModeDedicated {
		return from
	}
	return e.ID
}

// NamesAfterReset is Applied.Names once the data is replaced.
func NamesAfterReset(saved *core.SavedData, tenants []Tenant) map[string]core.EnvID {
	var out map[string]core.EnvID
	for _, t := range tenants {
		if t.Mode == core.ModeDedicated && saved.Holds(t.Name, t.Mode) {
			if out == nil {
				out = map[string]core.EnvID{}
			}
			out[t.Name] = saved.Volumes[t.Name].Names
		}
	}
	return out
}

// Loaded is the fingerprint of a server whose volume was just loaded. It is not
// ready yet, because its user still has the password of another environment.
func Loaded(v core.SavedVolume) string {
	return string(core.ModeDedicated) + "|" + strings.Join(v.Databases, ",") + "|loaded"
}

// Fingerprint is the value kept in Applied.Provisioned.
func (t Tenant) Fingerprint() string {
	fp := string(t.Mode) + "|" + strings.Join(t.Databases, ",")
	if t.Dependency.FullAccess {
		fp += "|full"
	}
	return fp
}

// ModeOf is the mode a fingerprint was written with.
func ModeOf(fingerprint string) core.Mode {
	mode, _, _ := strings.Cut(fingerprint, "|")
	return core.Mode(mode)
}

// DatabasesOf lists the databases that a fingerprint was written for.
func DatabasesOf(fingerprint string) []string {
	_, names, _ := strings.Cut(strings.TrimSuffix(fingerprint, stale), "|")
	names, _, _ = strings.Cut(names, "|")
	if names == "" {
		return nil
	}
	return strings.Split(names, ",")
}

// Stale returns provisioned with every tenant marked as unknown, so that each
// is provisioned again before anything uses it.
func Stale(provisioned map[string]string) map[string]string {
	out := map[string]string{}
	for name, fp := range provisioned {
		if strings.HasSuffix(name, Abandoned) {
			out[name] = fp
			continue
		}
		out[name] = strings.TrimSuffix(fp, stale) + stale
	}
	return out
}

// Mode of a dependency or shared service in a revision.
func Mode(rev core.Revision, name string) core.Mode {
	return cmp.Or(rev.Dependencies[name], core.ModeShared)
}

// Tenants lists what the components of a revision need, sorted by name.
func Tenants(rev core.Revision, cat core.Catalog, provisioned map[string]string) []Tenant {
	databases := map[string]map[string]bool{}
	for _, d := range rev.Descriptors {
		for dep, need := range d.Needs.Dependencies {
			if databases[dep] == nil {
				databases[dep] = map[string]bool{}
			}
			for _, db := range need.Databases {
				databases[dep][db] = true
			}
		}
	}
	var out []Tenant
	for _, name := range slices.Sorted(maps.Keys(databases)) {
		dep, ok := cat.Dependencies[name]
		if !ok {
			continue // composing and rendering report it with the component's name
		}
		t := Tenant{Name: name, Dependency: dep, Mode: Mode(rev, name), Databases: slices.Sorted(maps.Keys(databases[name]))}
		had := provisioned[name]
		t.Had = had != ""
		t.Ready = had == t.Fingerprint()
		t.Fresh = had != "" && ModeOf(had) != t.Mode
		out = append(out, t)
	}
	return out
}

// Pinned reports whether the environment keeps data on its host, so that it
// cannot move.
func Pinned(e core.Environment) bool {
	for _, fp := range e.Applied.Provisioned {
		if ModeOf(fp) == core.ModeDedicated {
			return true
		}
	}
	return false
}

// StaleOnHost reports whether the environment kept data on its host, and a
// restore made it uncertain whether the data still is there.
func StaleOnHost(e core.Environment) bool {
	for _, fp := range e.Applied.Provisioned {
		if ModeOf(fp) == core.ModeDedicated && strings.HasSuffix(fp, stale) {
			return true
		}
	}
	return false
}

// AnyStale reports whether something is marked as unknown.
func AnyStale(e core.Environment) bool {
	for _, fp := range e.Applied.Provisioned {
		if strings.HasSuffix(fp, stale) {
			return true
		}
	}
	return false
}

// ResetPending reports whether the data has to be dropped before anything else runs.
func ResetPending(e core.Environment) bool { return e.Applied.DataEpoch < e.ResetWanted }

// ResetPrefix and ResetKey name the notes about resets in the bucket. One is
// written before data is dropped and deleted when the jobs have filled it again.
// A store that is restored from before the reset believes that the data is
// complete. The note says the opposite, so the reset runs once more.
const ResetPrefix = "resets/"

func ResetKey(env core.EnvID) string { return ResetPrefix + string(env) }

// DroppedPrefix and DroppedKey name the notes about saved data that was deleted.
// A store that is restored from before still lists it as complete, and an
// environment would give up its own data for a copy that does not exist.
const DroppedPrefix = "dropped/"

func DroppedKey(saved core.EnvID) string { return DroppedPrefix + string(saved) }

// Shares reports whether environments can have a tenant on a shared server of the
// dependency. Bento runs none for an entry that allows only dedicated servers.
func Shares(dep core.Dependency) bool {
	return dep.Server != nil || len(dep.Modes) == 0 || slices.Contains(dep.Modes, core.ModeShared)
}

// Exposes maps each exposed component of a revision to its expose entry.
func Exposes(rev core.Revision) map[string]core.Expose {
	out := map[string]core.Expose{}
	for name, d := range rev.Descriptors {
		if d.Expose != nil && !SharedElsewhere(rev, name) {
			out[name] = *d.Expose
		}
	}
	return out
}

// Hostnames of a revision, by expose name.
func Hostnames(rev core.Revision, env, baseDomain string) map[string]string {
	out := map[string]string{}
	for _, x := range Exposes(rev) {
		out[x.Name] = core.Hostname(x.Name, env, baseDomain)
	}
	return out
}

// SharedElsewhere reports whether a component of the revision runs outside the
// environment, as a shared service in its default mode does.
func SharedElsewhere(rev core.Revision, name string) bool {
	return rev.Descriptors[name].Scope == core.ScopeShared && Mode(rev, name) != core.ModeDedicated
}

// Hooks lists the shared services that ask to be told about environments.
func Hooks(rev core.Revision, cat core.Catalog) []string {
	var out []string
	for name, d := range cat.Shared() {
		if d.Shared != nil && d.Shared.EnvHook != "" && Mode(rev, name) != core.ModeDedicated {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// Services lists the services that run inside the environment, sorted, without the gate.
func Services(rev core.Revision) []string { return ofKind(rev, core.KindService, "") }

// Jobs lists the jobs of one stage, sorted.
func Jobs(rev core.Revision, stage core.Stage) []string { return ofKind(rev, core.KindJob, stage) }

func ofKind(rev core.Revision, kind core.Kind, stage core.Stage) []string {
	var out []string
	for name, d := range rev.Descriptors {
		if d.Kind == kind && d.Stage == stage && !SharedElsewhere(rev, name) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// Dedicated lists the stateful servers that run inside the environment.
func Dedicated(tenants []Tenant) []string {
	var out []string
	for _, t := range tenants {
		if t.Mode == core.ModeDedicated {
			out = append(out, t.Name)
		}
	}
	return out
}

// SharedLogin reports whether people sign in with their own accounts, in which
// case no administrator is generated for the environment.
func SharedLogin(cfg *config.Config, cat core.Catalog) bool {
	if cfg.Auth.Kind == "shared" {
		return true
	}
	for _, d := range cat.Shared() {
		if d.Shared != nil && d.Shared.Authorize != "" {
			return true
		}
	}
	return false
}

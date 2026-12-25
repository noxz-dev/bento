package reconciler

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler/plan"
)

// ---- running ----------------------------------------------------------------

// resolve ends the run while images are missing, and before containers change
// while an on-demand job runs.
func (r *run) resolve(ctx context.Context, _ plan.Item) error {
	if len(r.plan.Waiting) > 0 {
		return r.waitForImages()
	}
	if r.plan.AutoReset {
		// Not record: a newer revision may have no conflict, and then the data has to stay.
		err := r.transition(ctx, func(e *core.Environment) ([]core.Event, error) {
			e.ResetWanted = e.Applied.DataEpoch + 1
			return []core.Event{{Type: "action", Actor: actor, Revision: e.Revision, Reason: core.ReasonDataResetRequired,
				Message: "The data is reset, because the databases hold a migration that this revision does not have"}}, nil
		})
		if err != nil {
			return err
		}
		r.reset = r.e.ResetWanted
	}
	return r.w.beginChange(r.e.Host != "" && r.m.lost(r.e.Host))
}

func (r *run) waitForImages() error {
	cfg, w := r.m.Config().Intake, r.w
	if w.imageWait.since.IsZero() || w.imageWait.revision != r.rev.Number {
		w.imageWait.revision, w.imageWait.since = r.rev.Number, time.Now()
	}
	missing := strings.Join(r.plan.Waiting, ", ")
	if waited := time.Since(w.imageWait.since); waited >= cfg.ImageTimeout.D() {
		w.imageWait.since = time.Time{}
		e := core.Errorf(core.ReasonImageTimeout, "no image after %s: %s", cfg.ImageTimeout.D(), missing)
		for name, d := range r.rev.Descriptors {
			if d.Image+":"+string(r.rev.Components[name].Commit) == r.plan.Waiting[0] {
				e.Component = name
			}
		}
		return e
	}
	return &waiting{message: "waiting for the images " + missing, images: r.plan.Waiting, every: cfg.ImageEvery.D()}
}

func (r *run) place(ctx context.Context, _ plan.Item) error {
	room, err := r.m.reserve(ctx, r.e, r.demand(), leaving{r.move, r.to})
	if err != nil {
		if r.to != "" && ctx.Err() == nil {
			return r.stay(ctx, r.to, err)
		}
		return err
	}
	from := r.e.Host
	if from != "" && room.host != from {
		defer r.m.capacityChanged() // after the drop, whatever came of it
	}
	defer room.drop()
	if room.host == from || from == "" {
		return room.store(ctx, r)
	}
	carries := holdsData(r.e)
	if carries || r.move && !r.m.lost(from) {
		err := r.prefetch(ctx, room.host)
		switch {
		case err == nil:
		case ctx.Err() != nil || errors.Is(err, errSuperseded):
			return err
		case carries || r.to != "":
			return r.stay(ctx, room.host, err)
		default: // it has to leave in any case, and the images are asked for again later
			r.m.log(r.e).Warn("fetch the images on the next host", "host", room.host, "error", err)
		}
	}
	if !carries {
		if err := r.leave(ctx); err != nil {
			return err
		}
		return room.store(ctx, r)
	}
	if err := r.carry(ctx, room.host); err != nil {
		if ctx.Err() != nil || errors.Is(err, errSuperseded) {
			return err
		}
		return r.stay(ctx, room.host, err)
	}
	if err := room.store(ctx, r); err != nil {
		return err
	}
	// Only now, because until the placement is stored the old copy is the one that counts.
	if source, err := r.m.runner(from); err == nil {
		if err := source.Remove(ctx, r.m.project(r.e)); err != nil && ctx.Err() == nil {
			r.m.log(r.e).Warn("remove the copy that was left", "host", from, "error", err) // removeStrays tries again
		}
	}
	return nil
}

// leave makes sure that no copy on the present host can work any more: it is
// removed, or its credentials stop being valid when the host cannot be reached.
func (r *run) leave(ctx context.Context) error {
	runner, err := r.m.runner(r.e.Host)
	reachable := err == nil && !r.m.lost(r.e.Host)
	err = r.record(ctx, func(e *core.Environment) []core.Event {
		e.Applied.StartedRev = 0
		if !reachable {
			e.Applied.Provisioned = plan.Stale(e.Applied.Provisioned)
		}
		return nil
	})
	if err != nil {
		return err
	}
	r.w.cancelJobs("the environment moved to another host")
	if err := r.m.closeRuns(ctx, r.e.ID, "its host was left"); err != nil {
		return err
	}
	if reachable {
		return runner.Remove(ctx, r.m.project(r.e))
	}
	return r.rotate(ctx)
}

func (r *run) rotate(ctx context.Context) error {
	if err := r.m.credentials.Rotate(ctx, r.e.ID); err != nil {
		return err
	}
	for _, t := range r.sharedTenants() {
		if err := r.onShared(ctx, t, core.Driver.Rotate); err != nil {
			return err
		}
	}
	return nil
}

// sharedTenants is what the environment has on shared servers now.
func (r *run) sharedTenants() []plan.Tenant {
	var out []plan.Tenant
	known := plan.Tenants(r.rev, r.m.Central(), r.e.Applied.Provisioned)
	for _, name := range slices.Sorted(maps.Keys(r.e.Applied.Provisioned)) {
		base := strings.TrimSuffix(name, plan.Abandoned)
		if base == name && plan.ModeOf(r.e.Applied.Provisioned[name]) != core.ModeShared {
			continue
		}
		dep, ok := r.m.Central().Dependencies[base]
		if !ok {
			continue // removed from the catalog, so its server is not known any more
		}
		t := plan.Tenant{Name: base, Dependency: dep, Mode: core.ModeShared}
		for _, k := range known {
			if k.Name == base {
				t.Databases = k.Databases
			}
		}
		out = append(out, t)
	}
	return out
}

func (r *run) tenant(ctx context.Context, t plan.Tenant) (core.Tenant, error) {
	password, err := r.m.credentials.Tenant(ctx, r.e.ID, t.Name)
	return core.Tenant{Env: t.Names(r.e), Databases: t.Databases, Password: password}, err
}

func (r *run) onShared(ctx context.Context, t plan.Tenant, do func(core.Driver, context.Context, core.Tenant) error) error {
	tenant, err := r.tenant(ctx, t)
	if err != nil {
		return err
	}
	d, err := r.m.Drivers.Shared(ctx, t.Dependency)
	if err != nil {
		return err
	}
	defer d.Close()
	return do(d, ctx, tenant)
}

func removeTenant(d core.Driver, ctx context.Context, t core.Tenant) error {
	return d.Remove(ctx, t.Env)
}

// quiesce stops everything that uses the databases.
func (r *run) quiesce(ctx context.Context, why string) error {
	runner, err := r.m.runner(r.e.Host)
	if err != nil {
		return err
	}
	if err := r.record(ctx, func(e *core.Environment) []core.Event { e.Applied.StartedRev = 0; return nil }); err != nil {
		return err
	}
	if err := runner.Stop(ctx, r.m.project(r.e)); err != nil {
		return err
	}
	r.w.cancelJobs(why)
	return r.m.closeRuns(ctx, r.e.ID, why)
}

func (r *run) resetData(ctx context.Context, _ plan.Item) error {
	note := strconv.Itoa(r.reset)
	if err := r.m.Blobs.Put(ctx, plan.ResetKey(r.e.ID), strings.NewReader(note), int64(len(note))); err != nil {
		if ctx.Err() != nil {
			return err
		}
		// It only matters when the store is lost within the next minutes as well.
		r.m.log(r.e).Warn("note the reset", "error", err)
	}
	if err := r.quiesce(ctx, "the data was reset"); err != nil {
		return err
	}
	saved, names := r.plan.Saved, plan.NamesAfterReset(r.plan.Saved, r.plan.Tenants)
	if err := r.m.credentials.Rotate(ctx, r.e.ID); err != nil {
		return err
	}
	provisioned := map[string]string{}
	for name, fp := range r.e.Applied.Provisioned {
		if strings.HasSuffix(name, plan.Abandoned) {
			provisioned[name] = fp
		}
	}
	needed := map[string]bool{}
	for _, t := range r.plan.Tenants {
		if t.Mode == core.ModeDedicated {
			if plan.ModeOf(r.e.Applied.Provisioned[t.Name]) == core.ModeShared {
				provisioned[t.Name+plan.Abandoned] = r.e.Applied.Provisioned[t.Name]
			}
			if saved.Holds(t.Name, t.Mode) {
				if err := r.loadVolume(ctx, saved, t); err != nil {
					return err
				}
				provisioned[t.Name] = plan.Loaded(saved.Volumes[t.Name])
				continue
			}
			if err := r.dropVolume(ctx, t); err != nil {
				return err
			}
			// Its server starts later; the mark makes it drop what the volume holds.
			provisioned[t.Name] = "reset|"
			continue
		}
		needed[t.Name] = true
		fill := core.Driver.Reset
		if saved.Holds(t.Name, t.Mode) {
			fill = copyFrom(saved.ID)
		}
		if err := r.onShared(ctx, t, fill); err != nil {
			return err
		}
		provisioned[t.Name] = t.Fingerprint()
		delete(provisioned, t.Name+plan.Abandoned)
	}
	for _, t := range r.sharedTenants() {
		if _, dedicated := provisioned[t.Name]; !needed[t.Name] && !dedicated { // left from an older revision
			if err := r.onShared(ctx, t, removeTenant); err != nil {
				return err
			}
		}
	}
	message := "The data was dropped and recreated empty"
	if saved != nil {
		if err := r.m.credentials.Adopt(ctx, saved.ID, r.e.ID, r.reset); err != nil {
			return err
		}
		message = "The data was loaded from " + saved.Name
	}
	return r.record(ctx, func(e *core.Environment) []core.Event {
		a := &e.Applied
		a.Provisioned, a.Names, a.Migrations, a.MigratorPin, a.JobDigests = provisioned, names, nil, "", nil
		if saved != nil {
			a.Migrations, a.MigratorPin = saved.Migrations, saved.MigratorPin
		}
		a.DataEpoch, a.Resetting = r.reset, true
		return []core.Event{{Type: "action", Actor: actor, Revision: r.rev.Number, Step: core.StepProvision, Message: message}}
	})
}

func copyFrom(id core.EnvID) func(core.Driver, context.Context, core.Tenant) error {
	return func(d core.Driver, ctx context.Context, to core.Tenant) error {
		c, ok := d.(core.Copier)
		if !ok {
			return core.ErrNoCopy
		}
		return c.Copy(ctx, id, to)
	}
}

// saveData copies the databases while nothing writes to them. The services start
// again with the rest of the plan. A copy that fails is given up, because the
// environment matters more than the copy.
func (r *run) saveData(ctx context.Context, _ plan.Item) error {
	id := r.e.Saving
	saved, err := r.m.Store.SavedData(ctx, id)
	if core.IsReason(err, core.ReasonNotFound) {
		return r.record(ctx, func(e *core.Environment) []core.Event { e.Saving = ""; return nil }) // deleted meanwhile
	}
	if err != nil {
		return err
	}
	if err := r.quiesce(ctx, "the data was saved"); err != nil {
		return err
	}
	message := "The data was saved as " + saved.Name
	if err := r.copyTo(ctx, &saved); err != nil {
		if ctx.Err() != nil || retries[core.ReasonOf(err)] == retryAlways {
			return err
		}
		r.m.log(r.e).Warn("save the data", "error", err)
		message = "The data could not be saved as " + saved.Name + ": " + plan.Message(err)
		saved.Ready, saved.Problem = false, plan.Message(err)
	}
	if err := r.m.Store.SaveSavedData(ctx, saved); err != nil {
		return err
	}
	return r.record(ctx, func(e *core.Environment) []core.Event {
		if e.Saving == id {
			e.Saving = ""
		}
		return []core.Event{{Type: "action", Actor: actor, Revision: r.rev.Number, Step: core.StepProvision, Message: message}}
	})
}

func (r *run) copyTo(ctx context.Context, saved *core.SavedData) error {
	saved.Databases, saved.Volumes, saved.Left, saved.SizeBytes = map[string][]string{}, nil, nil, 0
	for _, t := range r.plan.Tenants {
		if !t.Copies() || !t.Ready {
			saved.Left = append(saved.Left, t.Name)
			continue
		}
		if t.Mode == core.ModeDedicated {
			if err := r.saveVolume(ctx, saved, t); err != nil {
				return err
			}
			continue
		}
		password, err := r.m.credentials.Tenant(ctx, saved.ID, t.Name)
		if err != nil {
			return err
		}
		err = r.onShared(ctx, t, func(d core.Driver, ctx context.Context, from core.Tenant) error {
			if err := copyFrom(from.Env)(d, ctx, core.Tenant{Env: saved.ID, Databases: t.Databases, Password: password}); err != nil {
				return err
			}
			found, err := d.List(ctx)
			for _, f := range found {
				if f.Env == saved.ID {
					saved.SizeBytes += f.SizeBytes
				}
			}
			return err
		})
		if errors.Is(err, core.ErrNoCopy) {
			saved.Left = append(saved.Left, t.Name)
			continue
		}
		if err != nil {
			return err
		}
		saved.Databases[t.Name] = t.Databases
	}
	if len(saved.Databases)+len(saved.Volumes) == 0 {
		return core.Errorf(core.ReasonProvisionFailed, "none of its databases can be copied")
	}
	saved.Migrations, saved.MigratorPin, saved.Ready = r.e.Applied.Migrations, r.e.Applied.MigratorPin, true
	return r.m.credentials.Keep(ctx, r.e, saved.ID)
}

func (r *run) provision(ctx context.Context, _ plan.Item) error {
	lost := false
	for _, t := range plan.Tenants(r.rev, r.m.Central(), r.e.Applied.Provisioned) {
		if t.Mode != core.ModeShared || t.Ready {
			continue
		}
		if err := r.onShared(ctx, t, r.bring(t, &lost)); err != nil {
			return err
		}
		if err := r.provisioned(ctx, t); err != nil {
			return err
		}
	}
	if lost {
		return errSuperseded // the plan counted on data that is gone; the next one runs every job
	}
	if !r.plan.Hooks {
		return nil
	}
	if err := r.hook(ctx, HookCreated); err != nil {
		return err
	}
	hostnames := plan.Hostnames(r.rev, r.e.Name, r.m.Config().BaseDomain)
	if err := r.containers(ctx, func(c *plan.Containers) { c.Hostnames = hostnames }); err != nil {
		return err
	}
	return r.record(ctx, func(e *core.Environment) []core.Event { e.Applied.HookNotified = true; return nil })
}

// bring creates a tenant, or sets its password when it exists. lost becomes
// true when one is created that was there before, for example because the store
// was restored from before a destroy. The jobs that filled it have to run again
// then. That is stored first, so that a crash cannot leave an empty tenant that
// counts as filled.
func (r *run) bring(t plan.Tenant, lost *bool) func(core.Driver, context.Context, core.Tenant) error {
	if t.Fresh {
		return core.Driver.Reset
	}
	return func(d core.Driver, ctx context.Context, tenant core.Tenant) error {
		if had := r.e.Applied.Provisioned[t.Name]; had != "" {
			found, err := d.List(ctx)
			if err != nil {
				return err
			}
			if r.missing(t.Dependency, tenant.Env, plan.DatabasesOf(had), found) {
				err := r.record(ctx, func(e *core.Environment) []core.Event {
					e.Applied.JobDigests, e.Applied.Migrations, e.Applied.MigratorPin = nil, nil, ""
					return []core.Event{{Type: "action", Actor: actor, Revision: r.rev.Number, Step: core.StepProvision,
						Message: "The data on " + t.Name + " is gone; it is created again and every job runs"}}
				})
				if err != nil {
					return err
				}
				*lost = true
			}
		}
		return d.Create(ctx, tenant)
	}
}

// missing reports whether the server lacks the user or one of the databases
// that the environment had.
func (r *run) missing(dep core.Dependency, env core.EnvID, databases []string, found []core.Tenancy) bool {
	naming := r.m.Config().Naming()
	wanted := []string{naming.User(env)}
	if dep.Engine != core.EngineMongoDB { // it creates a database with the first write
		for _, db := range databases {
			wanted = append(wanted, naming.Database(env, db))
		}
	}
	return slices.ContainsFunc(wanted, func(name string) bool {
		return !slices.ContainsFunc(found, func(t core.Tenancy) bool { return t.Resource == name })
	})
}

// provisioned notes a tenant. A fresh one starts empty, so all jobs have to run
// and every service has to connect again.
func (r *run) provisioned(ctx context.Context, t plan.Tenant) error {
	return r.record(ctx, func(e *core.Environment) []core.Event {
		a := &e.Applied
		if a.Provisioned == nil {
			a.Provisioned = map[string]string{}
		}
		before := a.Provisioned[t.Name]
		switch {
		case t.Mode == core.ModeShared:
			delete(a.Provisioned, t.Name+plan.Abandoned)
		case plan.ModeOf(before) == core.ModeShared:
			a.Provisioned[t.Name+plan.Abandoned] = before
		}
		a.Provisioned[t.Name] = t.Fingerprint()
		if t.Fresh {
			a.JobDigests = nil
			if a.StartedRev != 0 {
				bump(e, "*")
			}
		}
		return nil
	})
}

func bump(e *core.Environment, name string) {
	if e.Redeploy == nil {
		e.Redeploy = map[string]int{}
	}
	e.Redeploy[name]++
}

func (r *run) hook(ctx context.Context, event string) error {
	cat := r.m.Central()
	n := HookNotice{Event: event, Name: r.e.Name, ID: r.e.ID, Hostnames: plan.Hostnames(r.rev, r.e.Name, r.m.Config().BaseDomain)}
	for _, name := range plan.Hooks(r.rev, cat) {
		d := cat.Components[name]
		if d.Component == "" {
			d.Component = name
		}
		if err := r.m.Hook.Call(ctx, d, n); err != nil {
			reason := core.ReasonSharedHookFailed
			// A teardown gives up on a service after some attempts, a start waits for its return.
			if event == HookCreated && r.m.serviceDown(name) {
				reason = core.ReasonSharedServerDown
			}
			e := core.Wrap(reason, err, "%s did not accept the notice about the environment", name)
			e.Component = name
			return e
		}
	}
	return nil
}

func (r *run) render(ctx context.Context, _ plan.Item) (err error) {
	r.out, err = r.m.render(ctx, r.e, r.rev, r.plan.Digests)
	return err
}

// prepare brings up what the jobs need: the gate, and the dedicated servers
// with their tenants.
func (r *run) prepare(ctx context.Context, _ plan.Item) error {
	runner, err := r.m.runner(r.e.Host)
	if err != nil {
		return err
	}
	tenants := plan.Tenants(r.rev, r.m.Central(), r.e.Applied.Provisioned)
	services := append([]string{r.m.GateService}, plan.Dedicated(tenants)...)
	if err := r.m.raise(ctx, runner, r.e, &r.out.Project); err != nil {
		return err
	}
	if _, err := runner.Apply(ctx, core.ApplyRequest{Project: r.out.Project, Services: services, Values: r.out.Values}); err != nil {
		return err
	}
	if err := r.waitHealthy(ctx, runner, services); err != nil {
		return err
	}
	lost := false
	for _, t := range tenants {
		if t.Mode != core.ModeDedicated || t.Ready {
			continue
		}
		if err := r.onDedicated(ctx, runner, t, r.bring(t, &lost)); err != nil {
			return err
		}
		if err := r.provisioned(ctx, t); err != nil {
			return err
		}
	}
	if lost {
		return errSuperseded // see provision
	}
	return nil
}

const (
	serverStart = 3 * time.Minute // for a dedicated server to accept logins
	serverRetry = 2 * time.Second
)

func (r *run) onDedicated(ctx context.Context, runner core.Runner, t plan.Tenant, do func(core.Driver, context.Context, core.Tenant) error) error {
	tenant, err := r.tenant(ctx, t)
	if err != nil {
		return err
	}
	d, err := r.m.Drivers.Dedicated(ctx, r.e.ID, t.Dependency, runner)
	if err != nil {
		return err
	}
	defer d.Close()
	deadline := time.Now().Add(serverStart)
	for {
		err := do(d, ctx, tenant)
		if !core.IsReason(err, core.ReasonSharedServerDown) {
			return err
		}
		if time.Now().After(deadline) {
			e := core.Wrap(core.ReasonProvisionFailed, err, "the dedicated server %s does not accept logins", t.Name)
			e.Component = t.Name
			return e
		}
		if err := r.wait(ctx, serverRetry); err != nil {
			return err
		}
	}
}

func (r *run) start(ctx context.Context, _ plan.Item) error {
	runner, err := r.m.runner(r.e.Host)
	if err != nil {
		return err
	}
	handled := maps.Clone(r.e.Redeploy)
	maps.DeleteFunc(handled, func(name string, _ int) bool { // a job notes by itself that it ran
		d := r.rev.Descriptors[name]
		return d.Kind == core.KindJob && d.Stage != core.StageOnDemand
	})
	recreate := slices.Clone(r.plan.Force)
	for name := range r.plan.Fingerprints {
		_, dependency := r.m.Central().Dependencies[name]
		if handled[name] > 0 || (handled["*"] > 0 && !dependency) {
			recreate = append(recreate, name)
		}
	}
	slices.Sort(recreate)
	recreate = slices.Compact(recreate)
	if r.e.Applied.StartedRev == 0 && len(handled) == 0 {
		recreate = nil // nothing runs, so there is nothing to force
	}
	if err := r.m.raise(ctx, runner, r.e, &r.out.Project); err != nil {
		return err
	}
	if _, err := runner.Apply(ctx, core.ApplyRequest{Project: r.out.Project, Values: r.out.Values, Recreate: recreate}); err != nil {
		return err
	}
	r.w.appliedAt = time.Now()
	if err := r.containers(ctx, func(c *plan.Containers) { c.Services = r.plan.Fingerprints }); err != nil {
		return err
	}
	err = r.record(ctx, func(e *core.Environment) []core.Event {
		e.Applied.StartedRev = r.rev.Number
		for name, n := range handled {
			if e.Redeploy[name] == n { // a request that came during the apply stays
				delete(e.Redeploy, name)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := r.waitHealthy(ctx, runner, slices.Sorted(maps.Keys(r.plan.Fingerprints))); err != nil {
		return err
	}
	if r.e.Reserved == r.plan.Reserve && r.e.Limits == r.plan.Limit {
		return nil
	}
	err = r.record(ctx, func(e *core.Environment) []core.Event {
		e.Reserved, e.Limits = min(e.Reserved, r.plan.Reserve), min(e.Limits, r.plan.Limit)
		return nil
	})
	r.m.capacityChanged()
	return err
}

func (r *run) expose(ctx context.Context, _ plan.Item) error {
	exposes := plan.Exposes(r.rev)
	for _, name := range slices.Sorted(maps.Keys(exposes)) {
		if err := r.m.Prober.Probe(ctx, r.e, name, exposes[name]); err != nil {
			if e, ok := errors.AsType[*core.Error](err); ok && e.Reason != core.ReasonInternal {
				return err
			}
			e := core.Wrap(core.ReasonRouteFailed, err, "%s does not answer at %s", name, core.Hostname(exposes[name].Name, r.e.Name, r.m.Config().BaseDomain))
			e.Component = name
			return e
		}
	}
	return nil
}

// cleanup removes tenants on shared servers that a dedicated server replaced.
func (r *run) cleanup(ctx context.Context, _ plan.Item) error {
	for _, t := range r.sharedTenants() {
		key := t.Name + plan.Abandoned
		if _, ok := r.e.Applied.Provisioned[key]; !ok {
			continue
		}
		if err := r.onShared(ctx, t, removeTenant); err != nil {
			return err
		}
		if err := r.record(ctx, func(e *core.Environment) []core.Event { delete(e.Applied.Provisioned, key); return nil }); err != nil {
			return err
		}
	}
	return nil
}

func (r *run) report(ctx context.Context, _ plan.Item) error {
	// Before anybody can read "ready", so that a job asked for on that word is
	// not refused because this run has yet to return.
	r.w.endChange()
	filled := false
	switch {
	case !r.e.Applied.Resetting:
	case len(r.e.Applied.Names) > 0:
		// The note stays. The volume has another administrator than the one that a
		// store from before the reset knows, so nobody could use the data any more.
		filled = true
	default:
		err := r.m.Blobs.Delete(ctx, plan.ResetKey(r.e.ID))
		if filled = err == nil || errors.Is(err, core.ErrBlobNotFound); !filled {
			r.m.log(r.e).Warn("delete the note about the reset", "error", err)
		}
	}
	return r.transition(ctx, func(e *core.Environment) ([]core.Event, error) {
		if e.Applied.Revision != r.rev.Number && r.rev.Number == e.Revision {
			e.LastUsed = time.Now() // a deployment counts as use
		}
		e.QueuedAt, e.StoppedAt, e.Applied.Revision = nil, nil, r.rev.Number
		if filled {
			e.Applied.Resetting = false
		}
		if r.rev.Number == e.Revision {
			e.Problem = nil
		}
		if len(e.Redeploy) > 0 {
			return nil, nil // a request that came meanwhile runs next, so nobody is told "ready" yet
		}
		e.State = core.StateReady
		return []core.Event{{Type: "state", Actor: actor, State: core.StateReady, Step: core.StepReport, Revision: r.rev.Number,
			Message: fmt.Sprintf("Revision %d is ready", r.rev.Number)}}, nil
	})
}

// ---- stopping ---------------------------------------------------------------

// onHost calls the runner of the environment's host. A lost host is left out:
// what still runs there is stopped or removed when the host returns.
func (r *run) onHost(ctx context.Context, do func(core.Runner, context.Context, string) error) error {
	if r.e.Host == "" || r.m.lost(r.e.Host) {
		return nil
	}
	runner, err := r.m.runner(r.e.Host)
	if err != nil {
		return err
	}
	return do(runner, ctx, r.m.project(r.e))
}

func (r *run) stop(ctx context.Context, _ plan.Item) error {
	r.w.cancelJobs("the environment was stopped")
	if err := r.record(ctx, func(e *core.Environment) []core.Event { e.Applied.StartedRev = 0; return nil }); err != nil {
		return err
	}
	if err := r.onHost(ctx, core.Runner.Stop); err != nil {
		return err
	}
	if err := r.m.closeRuns(ctx, r.e.ID, "the environment was stopped"); err != nil {
		return err
	}
	r.w.appliedAt = time.Now()
	err := r.transition(ctx, func(e *core.Environment) ([]core.Event, error) {
		now := time.Now()
		e.State, e.StoppedAt, e.QueuedAt, e.Problem = core.StateStopped, &now, nil, nil
		e.Reserved, e.Limits, e.MoveTo = 0, 0, ""
		return []core.Event{{Type: "state", Actor: actor, State: core.StateStopped, Step: core.StepTeardown, Revision: e.Revision, Message: "All containers are stopped"}}, nil
	})
	r.m.capacityChanged()
	return err
}

// ---- teardown ---------------------------------------------------------------

func (r *run) unhook(ctx context.Context, _ plan.Item) error {
	if err := r.hook(ctx, HookDestroyed); err != nil {
		if p := r.e.Problem; p == nil || p.Reason != core.ReasonSharedHookFailed || p.Attempts < maxAttempts {
			return err
		}
		// A shared service that is gone for good must not keep environments alive.
		r.m.log(r.e).Error("end the environment without the shared service", "step", core.StepTeardown, "error", err)
	}
	return r.record(ctx, func(e *core.Environment) []core.Event { e.Applied.HookNotified = false; return nil })
}

func (r *run) remove(ctx context.Context, _ plan.Item) error {
	r.w.cancelJobs("the environment was destroyed")
	if err := r.onHost(ctx, core.Runner.Remove); err != nil {
		return err
	}
	return r.record(ctx, func(e *core.Environment) []core.Event { e.Applied.StartedRev = 0; return nil })
}

func (r *run) drop(ctx context.Context, _ plan.Item) error {
	for _, t := range r.plan.Tenants {
		_, abandoned := r.e.Applied.Provisioned[t.Name+plan.Abandoned]
		if t.Mode == core.ModeDedicated && !abandoned && plan.ModeOf(r.e.Applied.Provisioned[t.Name]) != core.ModeShared {
			continue // it went with the volume
		}
		if err := r.onShared(ctx, t, removeTenant); err != nil {
			return err
		}
	}
	return nil
}

func (r *run) release(ctx context.Context, _ plan.Item) error {
	if err := r.m.credentials.Delete(ctx, r.e.ID); err != nil {
		return err
	}
	if err := r.m.closeRuns(ctx, r.e.ID, "the environment was destroyed"); err != nil {
		return err
	}
	if err := r.m.Store.SetKV(ctx, plan.ContainersKey(r.e.ID), nil); err != nil {
		return err
	}
	err := r.transition(ctx, func(e *core.Environment) ([]core.Event, error) {
		now := time.Now()
		e.State, e.DestroyedAt, e.QueuedAt, e.Problem = core.StateDestroyed, &now, nil, nil
		e.Host, e.Reserved, e.Limits = "", 0, 0
		return []core.Event{{Type: "state", Actor: actor, State: core.StateDestroyed, Step: core.StepTeardown, Revision: e.Revision, Message: "The environment is destroyed"}}, nil
	})
	r.m.capacityChanged()
	return err
}

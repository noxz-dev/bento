package hygiene

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler/plan"
)

// The sweep is the one part of bento that deletes without being asked. Its brakes:
//
//   - Only names of this installation's prefix plus an ID count, and the runner's label has to agree.
//   - An orphan is removed only an hour after the sweep saw it first.
//   - For a day after a restore, or after a start without any state, it only reports.
//     The day counts from when every shared server answers. What a host brings back
//     after that day, within a day of its own, needs an admin.
//   - More than three environments in one run, or one that is in doubt, halt it until an admin confirms.
//
// In doubt is an ID that the store has no record of at all, not even of a
// destroyed environment, and that runs or may run somewhere. Bento writes the
// record before it creates anything, so this happens when the store lost it.
const (
	orphanAge  = time.Hour
	silentWait = 24 * time.Hour // for a host that may run something without a record; then an admin decides
	reportOnly = 24 * time.Hour
	sweepLimit = 3

	sweepKey = "sweep"

	// reportUnknown stands for the hash of a report and equals none.
	reportUnknown = "unknown"
)

type sweepState struct {
	ReportUntil time.Time `json:"report_until"`
	// Lost: the store began without any state or was restored, so there may be
	// environments, and hosts that run them, which it does not know.
	Lost bool `json:"lost,omitempty"`
	// Late is, for each host since the store was lost, until when it may still
	// show something from before.
	Late map[string]time.Time `json:"late,omitempty"`
	// Seen is when each orphaned resource was seen first.
	Seen map[string]time.Time `json:"seen"`
	// Halted lists the environments an admin has to confirm.
	Halted []core.EnvID     `json:"halted,omitempty"`
	Last   core.SweepReport `json:"last"`
}

// resource is one thing outside the store that carries an environment's ID.
type resource struct {
	env     core.EnvID
	name    string
	place   string // "host h1" or "server postgres"
	running bool
	tenant  bool // on a shared server
	remove  func(context.Context) error
}

func (r resource) String() string { return r.name + " on " + r.place }

// orphan is everything found of one environment that the store does not know as alive.
type orphan struct {
	id        core.EnvID
	resources []resource
	recorded  bool // the store knows that it was destroyed
	// When the first and the last of the resources appeared.
	oldest, newest time.Time
}

// MarkRestored prepares a restored snapshot. It has to run before anything else
// uses the store, which may know less than what really runs:
//
//   - The sweep only reports for a day.
//   - Every living environment is applied once more, because its data may have
//     been reset, moved or dropped since, and its passwords replaced. Data that
//     exists is kept; see run.bring in package reconciler.
//   - A reset that had dropped the data and not yet filled it again starts over.
//   - Saved data that was deleted since is not offered any more.
//   - Every report on a pull request is written once more, because the Git host
//     may show a newer one that is wrong now.
func MarkRestored(ctx context.Context, s core.Store, blobs core.BlobStore) error {
	st, _, err := core.LoadKV[sweepState](ctx, s, sweepKey)
	if err != nil {
		return err
	}
	st.ReportUntil, st.Lost, st.Late = time.Now().Add(reportOnly), true, nil
	if err := core.SaveKV(ctx, s, sweepKey, st); err != nil {
		return err
	}
	dropped, err := markDropped(ctx, s, blobs)
	if err != nil {
		return err
	}
	envs, err := s.Environments(ctx, false)
	if err != nil {
		return err
	}
	for _, e := range envs {
		emptied, err := interruptedReset(ctx, blobs, e)
		if err != nil {
			return err
		}
		// Also what the shared services were told is not known any more.
		if err := s.SetKV(ctx, plan.ContainersKey(e.ID), nil); err != nil {
			return err
		}
		_, err = s.UpdateEnvironment(ctx, e.ID, func(e *core.Environment) (*core.Revision, []core.Event, error) {
			e.Applied.StartedRev, e.Applied.Provisioned = 0, plan.Stale(e.Applied.Provisioned)
			if e.Goal == core.GoalRunning {
				e.State, e.Problem = core.StateRequested, nil // a failed one gets a new chance as well
			}
			if dropped[e.Data] {
				e.Data = ""
			}
			if emptied {
				e.ResetWanted = max(e.ResetWanted, e.Applied.DataEpoch+1)
			}
			return nil, []core.Event{{Type: "action", Actor: actor, State: e.State, Revision: e.Revision, Message: "The control service was restored from a snapshot; the environment is checked against it"}}, nil
		})
		if err != nil {
			return err
		}
	}
	records, err := s.PRRecords(ctx)
	if err != nil {
		return err
	}
	for _, r := range records {
		if r.LastReport == "" {
			continue // bento never wrote there and stays silent
		}
		if err := s.UpdatePRRecord(ctx, r.PRKey, func(r *core.PRRecord) {
			r.LastReport, r.LastStatus = reportUnknown, ""
			if r.LastTests != "" {
				r.LastTests = reportUnknown
			}
		}); err != nil {
			return err
		}
	}
	return nil
}

// markDropped finds the saved data that was deleted after the snapshot. The
// record stays, as after a deletion that was cut off, and can be deleted again.
func markDropped(ctx context.Context, s core.Store, blobs core.BlobStore) (map[core.EnvID]bool, error) {
	notes, err := blobs.List(ctx, plan.DroppedPrefix)
	if err != nil {
		return nil, err
	}
	saved, err := s.AllSavedData(ctx)
	if err != nil {
		return nil, err
	}
	dropped := map[core.EnvID]bool{}
	for _, d := range saved {
		if !slices.ContainsFunc(notes, func(n core.BlobInfo) bool { return n.Key == plan.DroppedKey(d.ID) }) {
			continue
		}
		dropped[d.ID] = true
		d.Ready, d.Problem = false, "It was deleted after the snapshot that Bento was restored from"
		if err := s.SaveSavedData(ctx, d); err != nil {
			return nil, err
		}
	}
	return dropped, nil
}

// interruptedReset reports whether the data was dropped after the snapshot and
// has not been filled since. See plan.ResetPrefix.
func interruptedReset(ctx context.Context, blobs core.BlobStore, e core.Environment) (bool, error) {
	r, err := blobs.Get(ctx, plan.ResetKey(e.ID))
	if errors.Is(err, core.ErrBlobNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer r.Close()
	note, err := io.ReadAll(io.LimitReader(r, 32))
	if err != nil {
		return false, err
	}
	epoch, err := strconv.Atoi(string(note))
	return err == nil && epoch > e.Applied.DataEpoch, nil
}

func (h *Hygiene) lastSweep(ctx context.Context) (time.Time, error) {
	r, err := h.LastSweep(ctx)
	return r.At, err
}

// LastSweep is the report of the last sweep.
func (h *Hygiene) LastSweep(ctx context.Context) (core.SweepReport, error) {
	st, _, err := core.LoadKV[sweepState](ctx, h.Store, sweepKey)
	return st.Last, err
}

// Sweep looks for orphans once and removes those that no brake holds.
func (h *Hygiene) Sweep(ctx context.Context) (core.SweepReport, error) { return h.sweep(ctx, nil) }

// ConfirmSweep sweeps once more and removes the environments that the halted
// sweep listed. It does not shorten the time in which the sweep only reports.
func (h *Hygiene) ConfirmSweep(ctx context.Context, by core.Identity) (core.SweepReport, error) {
	return h.sweep(ctx, &by)
}

func (h *Hygiene) sweep(ctx context.Context, confirmedBy *core.Identity) (core.SweepReport, error) {
	release, err := core.Hold(ctx, h.sweeping)
	if err != nil {
		return core.SweepReport{}, err
	}
	defer release()
	st, exists, err := core.LoadKV[sweepState](ctx, h.Store, sweepKey)
	if err != nil {
		return core.SweepReport{}, err
	}
	now := time.Now()
	if !exists {
		st = sweepState{ReportUntil: now.Add(reportOnly), Lost: true}
		if err := core.SaveKV(ctx, h.Store, sweepKey, st); err != nil {
			return core.SweepReport{}, err
		}
	}

	found, silent, listErr := h.inventory(ctx)
	// Read after the inventory: an environment is stored before it gets anything,
	// so whatever was found of a new one is recognised.
	orphans, err := h.orphans(ctx, found)
	if err != nil {
		return core.SweepReport{}, err
	}
	st.remember(orphans, silent, now)
	hosts, err := h.Store.Hosts(ctx)
	if err != nil {
		return core.SweepReport{}, err
	}
	st.expect(hosts, silent, now)
	// What a silent server holds would look new once it is back, so the day of
	// reports only counts from when every server answers.
	if now.Before(st.ReportUntil) && slices.ContainsFunc(slices.Collect(maps.Keys(silent)), func(p string) bool { return strings.HasPrefix(p, "server ") }) {
		st.ReportUntil = now.Add(reportOnly)
	}

	report := core.SweepReport{At: now, Orphans: []string{}, Removed: []string{}, ReportOnly: now.Before(st.ReportUntil)}
	var due []orphan
	var held []orphan // listed by a halt, but not due now: something new belongs to it, or a host is silent
	doubts := map[core.EnvID]string{}
	away := away(hosts, silent, now)
	for _, o := range orphans {
		for _, r := range o.resources {
			report.Orphans = append(report.Orphans, r.String())
		}
		wait, doubt := st.doubt(o, silent, away)
		if wait || now.Sub(o.newest) < orphanAge {
			if slices.Contains(st.Halted, o.id) {
				held = append(held, o)
			}
			continue
		}
		due = append(due, o)
		if doubt != "" {
			doubts[o.id] = doubt
		}
	}

	// What was halted stays halted until it is confirmed or gone.
	if len(silent) == 0 && !slices.ContainsFunc(orphans, func(o orphan) bool { return slices.Contains(st.Halted, o.id) }) {
		st.Halted = nil
	}
	var errs []error
	switch {
	case report.ReportOnly:
		st.Halted = nil
	case confirmedBy != nil && len(st.Halted) > 0:
		confirmed := slices.DeleteFunc(due, func(o orphan) bool { return !slices.Contains(st.Halted, o.id) })
		errs = h.removeOrphans(ctx, confirmed, confirmedBy.String(), &st, &report)
		st.Halted, report.Halted = ids(held), len(held) > 0
	case len(st.Halted) > 0 || len(due) > sweepLimit || len(doubts) > 0:
		report.Halted = true
		if len(silent) == 0 || len(st.Halted) == 0 {
			errs = append(errs, h.halt(ctx, &st, append(due, held...), doubts))
		}
	default:
		errs = h.removeOrphans(ctx, due, actor, &st, &report)
	}
	st.Last = report
	errs = append(errs, listErr, core.SaveKV(ctx, h.Store, sweepKey, st))
	return report, errors.Join(errs...)
}

// halt records what has to be confirmed. The event is written when that changes, not every hour.
func (h *Hygiene) halt(ctx context.Context, st *sweepState, stopped []orphan, doubts map[core.EnvID]string) error {
	listed := ids(stopped)
	if slices.Equal(listed, st.Halted) {
		return nil
	}
	st.Halted = listed
	var names []string
	for _, o := range stopped {
		text := o.resources[0].String()
		if why := doubts[o.id]; why != "" {
			text += " (" + why + ")"
		}
		names = append(names, text)
	}
	message := fmt.Sprintf("The orphan sweep stopped itself. It would remove %d environments: %s", len(stopped), strings.Join(names, ", "))
	h.Log.Warn("the orphan sweep stopped itself", "environments", names)
	return h.Store.AppendEvent(ctx, core.Event{Type: "sweep", Actor: actor, Message: message})
}

func ids(orphans []orphan) []core.EnvID {
	var out []core.EnvID
	for _, o := range orphans {
		out = append(out, o.id)
	}
	slices.Sort(out)
	return out
}

func (h *Hygiene) removeOrphans(ctx context.Context, due []orphan, by string, st *sweepState, report *core.SweepReport) []error {
	var errs []error
	for _, o := range due {
		if e, err := h.Store.Environment(ctx, o.id); err == nil && e.State != core.StateDestroyed || err != nil && !core.IsReason(err, core.ReasonNotFound) {
			errs = append(errs, err)
			continue
		}
		for _, r := range o.resources { // projects first: nothing may use a database while it goes
			if err := r.remove(ctx); err != nil {
				errs = append(errs, fmt.Errorf("remove %s: %w", r, err))
				break
			}
			delete(st.Seen, r.String())
			report.Removed = append(report.Removed, r.String())
			h.Log.Info("removed an orphan", "env", o.id, "resource", r.String(), "by", by)
			errs = append(errs, h.Store.AppendEvent(ctx, core.Event{Type: "sweep", Env: o.id, Actor: by, Message: "Removed " + r.String() + ", which belongs to no environment"}))
		}
	}
	return errs
}

// inventory lists what carries this installation's prefix and an ID. silent are
// the places that could not be read; about those nothing is concluded.
func (h *Hygiene) inventory(ctx context.Context) (found []resource, silent map[string]bool, err error) {
	silent = map[string]bool{}
	var errs []error
	fail := func(place string, err error) {
		silent[place] = true
		errs = append(errs, fmt.Errorf("%s: %w", place, err))
	}
	hosts, err := h.Store.Hosts(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, host := range hosts {
		place := placeOf(host.ID)
		r, ok := h.Pool.Runner(host.ID)
		if !ok {
			silent[place] = true // the alert for silent runners tells operators
			continue
		}
		projects, err := r.Projects(ctx)
		if err != nil {
			fail(place, err)
			continue
		}
		for _, p := range projects {
			id, ok := h.Config().Naming().ParseID(p.Name)
			if !ok || p.Env != id {
				continue
			}
			found = append(found, resource{env: id, name: p.Name, place: place, running: runs(p), remove: func(ctx context.Context) error { return r.Remove(ctx, p.Name) }})
		}
	}
	for _, dep := range h.sharedServers() {
		place := "server " + dep.Name
		tenants, err := h.tenants(ctx, dep)
		if err != nil {
			fail(place, err)
			continue
		}
		for _, t := range tenants {
			if id, ok := h.Config().Naming().ParseID(t.Resource); ok && id == t.Env {
				found = append(found, resource{env: id, name: t.Resource, place: place, tenant: true, remove: func(ctx context.Context) error { return h.removeTenant(ctx, dep, id) }})
			}
		}
	}
	return found, silent, errors.Join(errs...)
}

func runs(p core.ProjectState) bool {
	return slices.ContainsFunc(p.Containers, func(c core.ContainerState) bool {
		return c.State == "running" || c.State == "restarting" || c.State == "paused"
	})
}

func (h *Hygiene) sharedServers() []core.Dependency {
	deps := h.Central().Dependencies
	var out []core.Dependency
	for _, name := range slices.Sorted(maps.Keys(deps)) {
		if dep := deps[name]; slices.Contains(dep.Modes, core.ModeShared) {
			out = append(out, dep)
		}
	}
	return out
}

func (h *Hygiene) tenants(ctx context.Context, dep core.Dependency) ([]core.Tenancy, error) {
	d, err := h.Drivers.Shared(ctx, dep)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return d.List(ctx)
}

// removeTenant drops everything of an environment on a server, so the second
// resource of the same one finds nothing left to do.
func (h *Hygiene) removeTenant(ctx context.Context, dep core.Dependency, id core.EnvID) error {
	d, err := h.Drivers.Shared(ctx, dep)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Remove(ctx, id)
}

// orphans groups what belongs to no living environment. One whose teardown runs is alive.
func (h *Hygiene) orphans(ctx context.Context, found []resource) ([]orphan, error) {
	envs, err := h.Store.Environments(ctx, true)
	if err != nil {
		return nil, err
	}
	alive, recorded := map[core.EnvID]bool{}, map[core.EnvID]bool{}
	for _, e := range envs {
		alive[e.ID], recorded[e.ID] = e.State != core.StateDestroyed, true
	}
	saved, err := h.Store.AllSavedData(ctx) // named like the databases of an environment
	if err != nil {
		return nil, err
	}
	for _, d := range saved {
		alive[d.ID] = true
	}
	byID := map[core.EnvID][]resource{}
	for _, r := range found {
		if !alive[r.env] {
			byID[r.env] = append(byID[r.env], r)
		}
	}
	var out []orphan
	for _, id := range slices.Sorted(maps.Keys(byID)) {
		rs := byID[id]
		slices.SortStableFunc(rs, func(a, b resource) int {
			if a.tenant != b.tenant {
				if a.tenant {
					return 1
				}
				return -1
			}
			return cmp.Compare(a.String(), b.String())
		})
		out = append(out, orphan{id: id, resources: rs, recorded: recorded[id]})
	}
	return out, nil
}

// remember notes when each orphan was seen first. What is gone is forgotten,
// unless its place could not be read.
func (st *sweepState) remember(orphans []orphan, silent map[string]bool, now time.Time) {
	seen := map[string]time.Time{}
	for key, at := range st.Seen {
		if _, place, ok := strings.Cut(key, " on "); ok && silent[place] {
			seen[key] = at
		}
	}
	for i := range orphans {
		for _, r := range orphans[i].resources {
			at, known := st.Seen[r.String()]
			if !known || at.After(now) { // the clock was set back
				at = now
			}
			seen[r.String()] = at
			if o := &orphans[i]; o.oldest.IsZero() || at.Before(o.oldest) {
				o.oldest = at
			}
			if o := &orphans[i]; at.After(o.newest) {
				o.newest = at
			}
		}
	}
	st.Seen = seen
}

// away names a silent host that nobody has heard of for so long that waiting for
// it has no end in sight.
func away(hosts []core.Host, silent map[string]bool, now time.Time) string {
	name := ""
	for _, host := range hosts {
		if silent[placeOf(host.ID)] {
			if now.Sub(host.LastHeartbeat) < silentWait {
				return "" // this one may still tell
			}
			name = string(host.ID)
		}
	}
	return name
}

func placeOf(id core.HostID) string { return "host " + string(id) }

// expect gives every host a day, counted from when it answers, to show what the
// lost store does not know. Only what that host holds waits for it, so one that
// is gone for good blocks nothing else.
func (st *sweepState) expect(hosts []core.Host, silent map[string]bool, now time.Time) {
	if !st.Lost {
		return
	}
	late := map[string]time.Time{}
	for _, host := range hosts {
		place := placeOf(host.ID)
		until, known := st.Late[place]
		if !known || silent[place] && now.Before(until) {
			until = now.Add(reportOnly)
		}
		late[place] = until
	}
	st.Late = late
}

// doubt looks for signs that the store is wrong about an orphan. wait means
// that a host which could tell does not answer, and still may.
func (st *sweepState) doubt(o orphan, silent map[string]bool, away string) (wait bool, why string) {
	if o.recorded {
		return false, ""
	}
	if slices.ContainsFunc(o.resources, func(r resource) bool { return r.running }) {
		return false, "it is running, and there is no record of it"
	}
	if away != "" {
		return false, "host " + away + " may run it and has not answered for a day; remove the host if it is gone"
	}
	for place := range silent {
		if strings.HasPrefix(place, "host ") {
			return true, ""
		}
	}
	late := func(r resource) bool { return st.Seen[r.String()].Before(st.Late[r.place]) }
	if st.Lost && (o.oldest.Before(st.ReportUntil) || slices.ContainsFunc(o.resources, late)) {
		return false, "it is older than the data of this installation"
	}
	return false, ""
}

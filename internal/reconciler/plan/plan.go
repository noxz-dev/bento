// Package plan decides what has to happen to bring an environment to a
// revision. The reconciler executes the items of a Plan and nothing else, and a
// dry run shows the same items, so the two cannot differ.
package plan

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"bento/internal/core"
)

// Key identifies one row of the reconciler's table. Several keys can belong to
// the same step of the design.
type Key string

const (
	Resolve   Key = "resolve"
	Place     Key = "place"
	Save      Key = "save"
	Reset     Key = "reset"
	Provision Key = "provision"
	Render    Key = "render"
	Prepare   Key = "prepare" // gate and dedicated servers, before the jobs
	Migrate   Key = "migrate"
	Bootstrap Key = "bootstrap"
	Start     Key = "start"
	Seed      Key = "seed"
	Expose    Key = "expose"
	Cleanup   Key = "cleanup" // tenants left behind by a change to dedicated mode
	Report    Key = "report"

	Stop Key = "stop"

	Unhook  Key = "unhook"
	Remove  Key = "remove"
	Drop    Key = "drop"
	Release Key = "release"
)

// Item is one unit of work.
type Item struct {
	Key     Key
	Step    core.Step
	Actions []core.PlanAction
}

// Plan is the work for one environment.
type Plan struct {
	Items    []Item
	Revision core.Revision

	Digests    map[string]core.Digest
	Waiting    []string // image references that are not in the registry yet
	Migrations []core.FileHash

	// ResetData: the databases are dropped first. AutoReset: because the policy says so.
	ResetData, AutoReset bool
	// Saved is what a reset loads; nil means that the databases start empty.
	Saved          *core.SavedData
	Tenants        []Tenant
	Hooks          bool // tell the shared services about the environment
	Recreates      []string
	Force          []string // recreate even without a difference
	Fingerprints   map[string]string
	Reserve, Limit int64
	Sleepers       map[string]int64 // see render.Output
	Notes          []string

	images map[string]string // by service of the Compose project, jobs included
}

func (p Plan) Empty() bool { return len(p.Items) == 0 }

func (p Plan) Has(k Key) bool {
	return slices.ContainsFunc(p.Items, func(i Item) bool { return i.Key == k })
}

// Images are those that the work needs, in the order in which it needs them.
func (p Plan) Images() []string {
	var out []string
	for _, i := range p.Items {
		names := i.Components()
		switch i.Key {
		case Prepare:
			names = Dedicated(p.Tenants)
		case Start: // on another host the unchanged ones are missing as well
			names = slices.Sorted(maps.Keys(p.Fingerprints))
		}
		for _, name := range names {
			if image := p.images[name]; image != "" && !strings.HasSuffix(image, string(pending)) && !slices.Contains(out, image) {
				out = append(out, image)
			}
		}
	}
	return out
}

// Components of an item, for the job stages.
func (i Item) Components() []string {
	var out []string
	for _, a := range i.Actions {
		if a.Component != "" {
			out = append(out, a.Component)
		}
	}
	return out
}

// View is the plan as the API shows it.
func (p Plan) View() core.Plan {
	out := core.Plan{Actions: []core.PlanAction{}, Recreates: append([]string{}, p.Recreates...), MemoryBytes: p.Reserve, Notes: p.Notes}
	for _, i := range p.Items {
		for _, a := range i.Actions {
			out.Actions = append(out.Actions, a)
			out.Destructive = out.Destructive || a.Destructive
		}
	}
	out.DataEffect = p.dataEffect()
	out.Destructive = out.Destructive || out.DataEffect != ""
	return out
}

func (p Plan) dataEffect() string {
	if p.Has(Drop) {
		return "All databases, message queues and credentials of the environment are deleted."
	}
	var lost []string
	for _, t := range p.Tenants {
		if p.ResetData && t.Had || t.Fresh {
			lost = append(lost, describeTenant(t))
		}
	}
	if len(lost) == 0 {
		return ""
	}
	return "The data in " + strings.Join(lost, ", ") + " is deleted."
}

func describeTenant(t Tenant) string {
	if len(t.Databases) == 0 {
		return t.Name
	}
	return t.Name + " (" + strings.Join(t.Databases, ", ") + ")"
}

// facts is everything the rules look at.
type facts struct {
	*Plan
	env core.Environment
	// move: the environment has to leave its host.
	move bool
	// recorded are the fingerprints of the running containers; nil when none run.
	recorded map[string]string
	removed  []string
}

func (f *facts) starting() bool { return f.recorded == nil }

// newData: at least one server starts empty, so every stage has to run.
func (f *facts) newData() bool {
	return f.ResetData || slices.ContainsFunc(f.Tenants, func(t Tenant) bool { return t.Fresh })
}

// Settled reports whether a running environment is already at the revision, as
// far as the store knows.
func Settled(e core.Environment, revision int) bool {
	for name := range e.Applied.Provisioned {
		if strings.HasSuffix(name, Abandoned) {
			return false
		}
	}
	return e.Applied.Revision == revision && e.Applied.StartedRev == revision && len(e.Redeploy) == 0 &&
		!ResetPending(e) && e.Saving == "" && e.Host != "" && e.Reserved > 0 && e.QueuedAt == nil
}

type rule struct {
	key  Key
	step core.Step
	work func(*facts) []core.PlanAction
}

// programs is the order of work for each goal. A rule without actions is left out.
var programs = map[core.Goal][]rule{
	core.GoalRunning: {
		{Resolve, core.StepResolve, resolveWork},
		{Place, core.StepPlace, placeWork},
		{Save, core.StepProvision, saveWork},
		{Reset, core.StepProvision, resetWork},
		{Provision, core.StepProvision, provisionWork},
		{Render, core.StepRender, always("Render the Compose project")},
		{Prepare, core.StepProvision, prepareWork},
		{Migrate, core.StepMigrate, migrateWork},
		{Bootstrap, core.StepBootstrap, onceWork(core.StageBootstrap)},
		{Start, core.StepStart, startWork},
		{Seed, core.StepSeed, onceWork(core.StageSeed)},
		{Expose, core.StepExpose, exposeWork},
		{Cleanup, core.StepProvision, cleanupWork},
		{Report, core.StepReport, always("Report the state and the URLs")},
	},
	core.GoalStopped: {
		{Stop, core.StepTeardown, always("Stop all containers and release the memory; the data stays")},
	},
	core.GoalDestroyed: {
		{Unhook, core.StepTeardown, unhookWork},
		{Remove, core.StepTeardown, destructive("Remove the routes, containers, network and volumes")},
		{Drop, core.StepTeardown, dropWork},
		{Release, core.StepTeardown, always("Release the memory and delete the generated credentials")},
	},
}

func build(f *facts, goal core.Goal) {
	for _, r := range programs[goal] {
		actions := r.work(f)
		if len(actions) == 0 {
			continue
		}
		for i := range actions {
			actions[i].Step = r.step
		}
		f.Items = append(f.Items, Item{Key: r.key, Step: r.step, Actions: actions})
	}
}

func say(format string, a ...any) core.PlanAction {
	return core.PlanAction{Description: fmt.Sprintf(format, a...)}
}

func always(text string) func(*facts) []core.PlanAction {
	return func(*facts) []core.PlanAction { return []core.PlanAction{say("%s", text)} }
}

func destructive(text string) func(*facts) []core.PlanAction {
	return func(*facts) []core.PlanAction { return []core.PlanAction{{Description: text, Destructive: true}} }
}

func resolveWork(f *facts) []core.PlanAction {
	if len(f.Waiting) > 0 {
		return []core.PlanAction{say("Wait for the images %s", strings.Join(f.Waiting, ", "))}
	}
	return []core.PlanAction{say("Resolve the images of %d components", len(f.Revision.Components))}
}

func placeWork(f *facts) []core.PlanAction {
	switch {
	case f.move:
		to := "another host"
		if f.env.MoveTo != "" {
			to = string(f.env.MoveTo)
		}
		out := []core.PlanAction{say("Fetch the images on the next host while the environment runs"), say("Move from host %s to %s; the services pause for that time", f.env.Host, to)}
		for _, t := range f.Tenants {
			if t.Mode == core.ModeDedicated && t.Had && !f.ResetData {
				out = append(out, say("Copy the data of %s", describeTenant(t)))
			}
		}
		return out
	case f.env.Host == "" || f.env.Reserved == 0:
		return []core.PlanAction{say("Reserve %s on a host", megabytes(f.Reserve))}
	case f.Reserve > f.env.Reserved:
		return []core.PlanAction{say("Raise the reservation from %s to %s", megabytes(f.env.Reserved), megabytes(f.Reserve))}
	case f.Limit > f.env.Limits:
		return []core.PlanAction{say("Raise the memory limit from %s to %s", megabytes(f.env.Limits), megabytes(f.Limit))}
	}
	return nil
}

func megabytes(n int64) string { return fmt.Sprintf("%d MiB", n>>20) }

func resetWork(f *facts) []core.PlanAction {
	if !f.ResetData {
		return nil
	}
	out := []core.PlanAction{say("Stop all services")}
	for _, t := range f.Tenants {
		switch {
		case f.Saved.Holds(t.Name, t.Mode):
			out = append(out, core.PlanAction{Description: "Load " + f.Saved.Name + " into " + describeTenant(t), Destructive: t.Had})
		case t.Had:
			out = append(out, core.PlanAction{Description: "Drop and recreate the data in " + describeTenant(t), Destructive: true})
		default:
			out = append(out, say("Create %s empty", describeTenant(t)))
		}
	}
	return out
}

func saveWork(f *facts) []core.PlanAction {
	if f.env.Saving == "" {
		return nil
	}
	out := []core.PlanAction{say("Stop all services until their data is copied")}
	for _, t := range f.Tenants {
		if t.Copies() {
			out = append(out, say("Copy %s", describeTenant(t)))
		} else {
			out = append(out, say("Leave out %s, which cannot be copied", describeTenant(t)))
		}
	}
	return out
}

func provisionWork(f *facts) []core.PlanAction {
	var out []core.PlanAction
	for _, t := range f.Tenants {
		if t.Mode != core.ModeShared || (t.Ready && !f.ResetData) {
			continue
		}
		out = append(out, provisionAction(t))
	}
	if f.Hooks {
		out = append(out, say("Tell the shared services about the environment"))
	}
	return out
}

func provisionAction(t Tenant) core.PlanAction {
	a := say("Create %s on the %s server", describeTenant(t), t.Mode)
	if t.Fresh {
		a.Description += "; the data on the previous server is not carried over"
		a.Destructive = true
	}
	return a
}

// prepareWork: jobs reach the databases through the gate, and dedicated servers
// have to run before they can be provisioned.
func prepareWork(f *facts) []core.PlanAction {
	var out []core.PlanAction
	for _, t := range f.Tenants {
		if t.Mode == core.ModeDedicated && (!t.Ready || f.ResetData) {
			out = append(out, provisionAction(t))
		}
	}
	if len(out) > 0 || len(migrateWork(f)) > 0 || len(onceWork(core.StageBootstrap)(f)) > 0 {
		out = append([]core.PlanAction{say("Start the gate%s", listed(" and the dedicated servers ", Dedicated(f.Tenants)))}, out...)
	}
	return out
}

func listed(prefix string, names []string) string {
	if len(names) == 0 {
		return ""
	}
	return prefix + strings.Join(names, ", ")
}

func migrateWork(f *facts) []core.PlanAction {
	var out []core.PlanAction
	for _, name := range Jobs(f.Revision, core.StageMigrate) {
		again := f.Revision.Descriptors[name].Rerun == core.RerunAlways && f.env.Applied.StartedRev != f.Revision.Number
		digest, done := f.env.Applied.JobDigests[name]
		if !done || digest != f.Digests[name] || again || f.newData() || f.env.Redeploy[name] > 0 {
			out = append(out, jobAction(f, name))
		}
	}
	return out
}

// onceWork is for the stages that run once per data epoch.
func onceWork(stage core.Stage) func(*facts) []core.PlanAction {
	return func(f *facts) []core.PlanAction {
		var out []core.PlanAction
		for _, name := range Jobs(f.Revision, stage) {
			if _, done := f.env.Applied.JobDigests[name]; !done || f.newData() || f.env.Redeploy[name] > 0 {
				out = append(out, jobAction(f, name))
			}
		}
		return out
	}
}

func jobAction(f *facts, name string) core.PlanAction {
	a := say("Run %s at %s", name, f.Revision.Components[name].Commit.Short())
	a.Component = name
	return a
}

func startWork(f *facts) []core.PlanAction {
	var out []core.PlanAction
	for _, name := range f.Recreates {
		verb := "Recreate"
		if f.recorded[name] == "" {
			verb = "Create"
		}
		a := say("%s %s", verb, name)
		if pin, ok := f.Revision.Components[name]; ok {
			a = say("%s %s at %s", verb, name, pin.Commit.Short())
		}
		a.Component = name
		out = append(out, a)
	}
	for _, name := range f.removed {
		a := say("Remove %s", name)
		a.Component = name
		out = append(out, a)
	}
	return append(out, say("Check the health of every service"))
}

func exposeWork(f *facts) []core.PlanAction {
	var out []core.PlanAction
	exposes := Exposes(f.Revision)
	for _, name := range slices.Sorted(maps.Keys(exposes)) {
		a := say("Check the route %s-%s", exposes[name].Name, f.env.Name)
		a.Component = name
		out = append(out, a)
	}
	return out
}

func cleanupWork(f *facts) []core.PlanAction {
	var out []core.PlanAction
	for name := range abandonedAfter(f.env.Applied.Provisioned, f.Tenants) {
		out = append(out, core.PlanAction{Description: "Remove the unused data from the shared server " + name, Destructive: true})
	}
	slices.SortFunc(out, func(a, b core.PlanAction) int { return strings.Compare(a.Description, b.Description) })
	return out
}

// abandonedAfter names the shared servers that hold a tenant nobody uses once
// tenants are provisioned.
func abandonedAfter(provisioned map[string]string, tenants []Tenant) map[string]bool {
	out := map[string]bool{}
	for name := range provisioned {
		if dep, ok := strings.CutSuffix(name, Abandoned); ok {
			out[dep] = true
		}
	}
	for _, t := range tenants {
		if t.Mode == core.ModeDedicated && ModeOf(provisioned[t.Name]) == core.ModeShared {
			out[t.Name] = true
		}
		if t.Mode == core.ModeShared {
			delete(out, t.Name)
		}
	}
	return out
}

func unhookWork(f *facts) []core.PlanAction {
	if !f.Hooks {
		return nil
	}
	return []core.PlanAction{say("Tell the shared services that the environment ends")}
}

func dropWork(f *facts) []core.PlanAction {
	var out []core.PlanAction
	for _, t := range f.Tenants {
		out = append(out, core.PlanAction{Description: "Drop " + describeTenant(t) + " and its user", Destructive: true})
	}
	return out
}

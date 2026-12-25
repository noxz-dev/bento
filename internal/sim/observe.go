package sim

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler/plan"
	"bento/internal/reconciler/reconcilertest"
)

// Violation is one broken invariant.
type Violation struct {
	Invariant string // a name of the table in invariants.go
	Detail    string
	Step      int  // index in the scenario, -1 before the first one
	Late      bool // found after the system had settled at the end, while the sweep had its time
}

func (v Violation) String() string {
	return fmt.Sprintf("%s: %s (after step %d)", v.Invariant, v.Detail, v.Step)
}

// violate records a broken invariant. The first one of a run is what counts.
func (s *Sim) violate(inv, format string, a ...any) {
	if !known(inv) {
		panic("the invariant " + inv + " is not in the table")
	}
	v := Violation{Invariant: inv, Detail: fmt.Sprintf(format, a...)}
	s.vmu.Lock()
	defer s.vmu.Unlock()
	v.Step, v.Late = s.step, s.late
	if !slices.ContainsFunc(s.violations, func(o Violation) bool { return o.Invariant == v.Invariant && o.Detail == v.Detail }) {
		s.violations = append(s.violations, v)
	}
}

func (s *Sim) broken() []Violation {
	s.vmu.Lock()
	defer s.vmu.Unlock()
	return slices.Clone(s.violations)
}

// observer watches what the control process does to the outside, on both ends
// of the connection to a runner. It never holds its lock while it calls anything.
type observer struct {
	s *Sim

	mu      sync.Mutex
	secrets map[core.EnvID]map[string]bool    // sensitive values each environment was given
	heirs   map[core.EnvID]map[string]bool    // those that came to it with saved data
	work    map[core.EnvID]map[int]string     // calls of a reconcile in flight, seen in the control process
	demand  map[core.EnvID]int                // on-demand jobs in flight
	jobs    map[string]map[string]core.HostID // "env component" -> run -> host it runs on
	next    int
	confirm bool // an admin confirms the sweep right now
	planted map[core.EnvID]string
}

func newObserver(s *Sim) *observer {
	return &observer{
		s: s, secrets: map[core.EnvID]map[string]bool{}, heirs: map[core.EnvID]map[string]bool{}, work: map[core.EnvID]map[int]string{}, demand: map[core.EnvID]int{},
		jobs: map[string]map[string]core.HostID{}, planted: map[core.EnvID]string{},
	}
}

// ---- sensitive values ----------------------------------------------------------

// minSecret keeps short values such as "none" from matching everywhere.
const minSecret = 8

func (o *observer) learn(env core.EnvID, values ...string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.secrets[env] == nil {
		o.secrets[env] = map[string]bool{}
	}
	for _, v := range values {
		if len(v) >= minSecret {
			o.secrets[env][v] = true
		}
		// The password inside a URL is a secret by itself.
		if u, err := url.Parse(v); err == nil && u.User != nil {
			if p, ok := u.User.Password(); ok && len(p) >= minSecret {
				o.secrets[env][p] = true
			}
		}
	}
}

// leak finds a sensitive value in a text. With only set it looks for the
// values of that environment alone, else for those of every other one.
func (o *observer) leak(text string, env core.EnvID, own bool) (core.EnvID, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for id, values := range o.secrets {
		if (id == env) != own {
			continue
		}
		for v := range values {
			if strings.Contains(text, v) {
				return id, true
			}
		}
	}
	return "", false
}

// anyLeak finds a sensitive value of any environment.
func (o *observer) anyLeak(text string) (core.EnvID, bool) {
	if id, ok := o.leak(text, "", false); ok {
		return id, true
	}
	return "", false
}

// inherited is the login of the data an environment loaded. It belongs to the
// data, so the environment it was saved from has the same one. The catalog of
// the simulator asks for no generated values, which would travel as well.
func (o *observer) inherited(env core.EnvID) map[string]bool {
	var found []string
	if e, err := o.s.w.Store.Environment(outside(), env); err == nil && e.Data != "" {
		if login, err := (plan.Credentials{Secrets: o.s.w.Secrets}).Login(outside(), e); err == nil {
			found = append(found, login.Password)
		}
		// So is the administrator of its server, which is written in the volume.
		if d, err := o.s.w.Store.SavedData(outside(), e.Data); err == nil && d.Volumes["postgres"].Image != "" {
			if admin, err := (plan.Credentials{Secrets: o.s.w.Secrets}).Admin(outside(), e.Data, "postgres"); err == nil {
				found = append(found, admin)
			}
		}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.heirs[env] == nil {
		o.heirs[env] = map[string]bool{}
	}
	for _, v := range found {
		o.heirs[env][v] = true
	}
	return maps.Clone(o.heirs[env])
}

// given checks what one environment is handed: nothing of another one, and
// nothing sensitive in the Compose file.
func (o *observer) given(env core.EnvID, p core.Project, values core.Values) {
	var mine, all []string
	inherited := o.inherited(env)
	for _, service := range values {
		for _, v := range service {
			if inherited[v.V] {
				continue
			}
			all = append(all, v.V)
			if v.Sensitive {
				mine = append(mine, v.V)
			}
		}
	}
	o.learn(env, mine...)
	if other, ok := o.leak(strings.Join(all, "\n")+"\n"+string(p.Compose), env, false); ok {
		o.s.violate("No crossing", "%s was handed a sensitive value of %s", o.s.nameOf(env), o.s.nameOf(other))
	}
	if _, ok := o.leak(string(p.Compose), env, true); ok {
		o.s.violate("Secrets stay hidden", "the Compose file of %s holds a sensitive value", o.s.nameOf(env))
	}
}

// ---- the runner end: what really happens on hosts and servers -----------------------

func (o *observer) before(c *reconcilertest.Call) (skip bool) {
	o.s.probe()
	bad := o.s.bad
	switch c.Op {
	case "apply":
		if bad.before != nil && bad.before(o.s, c) {
			return true
		}
		o.given(c.Env, c.Apply.Project, c.Apply.Values)
	case "job":
		if bad.before != nil && bad.before(o.s, c) {
			return true
		}
		o.given(c.Env, c.Job.Project, c.Job.Values)
		o.jobStarts(c)
	default:
		return bad.before != nil && bad.before(o.s, c)
	}
	return false
}

func (o *observer) jobStarts(c *reconcilertest.Call) {
	key := string(c.Env) + " " + c.Job.Component
	o.mu.Lock()
	var other core.HostID
	for _, host := range o.jobs[key] {
		other = host
	}
	if o.jobs[key] == nil {
		o.jobs[key] = map[string]core.HostID{}
	}
	o.jobs[key][c.Job.RunID] = c.Host
	o.mu.Unlock()
	// A run on a host that is cut off cannot be stopped by anybody. Its
	// credentials are replaced before the next one starts, which "One copy at work" checks.
	if l := o.s.link(other); other != "" && l != nil && (other == c.Host || l.reachable()) {
		o.s.violate("One job of a name", "%s runs %s twice at once, on %s and %s", o.s.nameOf(c.Env), c.Job.Component, other, c.Host)
	}
}

// changed makes the runners report what a call changed. A container needs
// some time until it is healthy, so they look again later.
func (o *observer) changed(c reconcilertest.Call) {
	for _, l := range o.s.allLinks() {
		if c.Host != "" && c.Host != l.id {
			continue
		}
		l.wake()
		if c.Op == "apply" {
			l.wakeIn(l.host.Startup() + time.Millisecond)
		}
	}
}

func (o *observer) after(c reconcilertest.Call) {
	o.changed(c)
	switch c.Op {
	case "apply":
		if c.Err == nil {
			o.started(c)
			// The moment a copy starts is the moment two can be at work.
			if e, err := o.s.w.Store.Environment(outside(), c.Env); err == nil {
				o.s.oneCopy([]core.Environment{e}, o.s.violate, false)
			}
		}
	case "job":
		key := string(c.Env) + " " + c.Job.Component
		o.mu.Lock()
		delete(o.jobs[key], c.Job.RunID)
		o.mu.Unlock()
		if c.Result.ExitCode == 0 && !c.Result.TimedOut && o.s.w.Cat.Components[c.Job.Component].Stage == core.StageMigrate {
			o.migrated(c)
		}
	}
}

// hostGone forgets the jobs of a host that is lost with its containers.
func (o *observer) hostGone(id core.HostID) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, runs := range o.jobs {
		for run, host := range runs {
			if host == id {
				delete(runs, run)
			}
		}
	}
}

func commitOf(p core.Project, service string) core.Commit {
	for _, e := range p.Services {
		if e.Service == service {
			return e.Commit
		}
	}
	return ""
}

// started checks the order of a plan when services got new containers.
func (o *observer) started(c reconcilertest.Call) {
	cat := o.s.w.Cat
	var services []string
	for _, name := range c.Recreated {
		if d, ok := cat.Components[name]; ok && d.Kind == core.KindService {
			services = append(services, name)
		}
	}
	if len(services) == 0 {
		return
	}
	marks, p := o.s.w.Marks(c.Env), c.Apply.Project
	for name, d := range cat.Components {
		switch at := commitOf(p, name); {
		case d.Stage == core.StageMigrate:
			for path, hash := range o.s.migrations(name, at) {
				if _, ok := marks[reconcilertest.MarkMigration+path+"@"+hash]; !ok {
					o.s.violate("Order", "%s started %v of revision %d before %s was applied", o.s.nameOf(c.Env), services, p.Revision, path)
				}
			}
		case d.Stage == core.StageBootstrap:
			// A new bootstrap commit alone runs nothing, so any run on the present data counts.
			if _, done := marks[reconcilertest.MarkBootstrapped]; !done {
				o.s.violate("Order", "%s started %v of revision %d before bootstrap succeeded on its data", o.s.nameOf(c.Env), services, p.Revision)
			}
		}
	}
}

// migrated checks that a migrator knows everything its database already has.
func (o *observer) migrated(c reconcilertest.Call) {
	files := o.s.migrations(c.Job.Component, commitOf(c.Job.Project, c.Job.Component))
	for mark := range o.s.w.Marks(c.Env) {
		rest, ok := strings.CutPrefix(mark, reconcilertest.MarkMigration)
		if !ok {
			continue
		}
		path, hash, _ := strings.Cut(rest, "@")
		if files[path] != hash {
			o.s.violate("Databases move forward", "%s ran a migrator without %s on a database that has it", o.s.nameOf(c.Env), path)
		}
	}
}

// ---- the control end: who works on an environment ------------------------------------

// watched is the runner pool as the control process sees it.
type watched struct {
	core.RunnerPool
	seen  *observer
	sweep bool // used by the orphan sweep
}

func (p watched) Runner(id core.HostID) (core.Runner, bool) {
	p.seen.s.probe()
	r, ok := p.RunnerPool.Runner(id)
	if r == nil {
		return r, ok
	}
	return watchedRunner{r, p, id}, ok
}

type watchedRunner struct {
	core.Runner
	p    watched
	host core.HostID
}

func (r watchedRunner) Apply(ctx context.Context, req core.ApplyRequest) (core.ApplyResult, error) {
	defer r.p.seen.begin(req.Project.Env, "apply", r.p.sweep)()
	return r.Runner.Apply(ctx, req)
}

func (r watchedRunner) RunJob(ctx context.Context, req core.JobRequest) (core.JobResult, error) {
	o := r.p.seen
	if o.s.w.Cat.Components[req.Component].Stage != core.StageOnDemand {
		defer o.begin(req.Project.Env, "job "+req.Component, r.p.sweep)()
		return r.Runner.RunJob(ctx, req)
	}
	o.mu.Lock()
	o.demand[req.Project.Env]++
	o.mu.Unlock()
	defer func() {
		o.mu.Lock()
		o.demand[req.Project.Env]--
		o.mu.Unlock()
	}()
	return r.Runner.RunJob(ctx, req)
}

func (r watchedRunner) Stop(ctx context.Context, project string) error {
	defer r.p.seen.begin(r.p.seen.s.envOf(project), "stop", r.p.sweep)()
	return r.Runner.Stop(ctx, project)
}

func (r watchedRunner) Remove(ctx context.Context, project string) error {
	env := r.p.seen.s.envOf(project)
	if r.p.sweep {
		r.p.seen.swept(env, project+" on "+string(r.host))
		return r.Runner.Remove(ctx, project)
	}
	defer r.p.seen.begin(env, "remove", false)()
	return r.Runner.Remove(ctx, project)
}

func (r watchedRunner) WriteVolume(ctx context.Context, project, volume string, archive io.Reader) error {
	defer r.p.seen.begin(r.p.seen.s.envOf(project), "write volume", r.p.sweep)()
	return r.Runner.WriteVolume(ctx, project, volume, archive)
}

func (r watchedRunner) RemoveVolume(ctx context.Context, project, volume string) error {
	defer r.p.seen.begin(r.p.seen.s.envOf(project), "remove volume", r.p.sweep)()
	return r.Runner.RemoveVolume(ctx, project, volume)
}

// begin notes a call that changes an environment. Two of them at once are two
// reconciles, because one reconcile does one thing after the other.
func (o *observer) begin(env core.EnvID, op string, sweep bool) (end func()) {
	if sweep || env == "" {
		return func() {}
	}
	o.mu.Lock()
	o.next++
	id := o.next
	var other string
	for _, op := range o.work[env] {
		other = op
	}
	if o.work[env] == nil {
		o.work[env] = map[int]string{}
	}
	o.work[env][id] = op
	busy, waits := 0, o.demand[env] > 0 && op == "apply"
	for _, calls := range o.work {
		// Stopping again what should not run, and removing a left-over copy, is
		// what watching a settled environment does. It is not a reconcile.
		for _, op := range calls {
			if op != "stop" && op != "remove" {
				busy++
				break
			}
		}
	}
	o.mu.Unlock()
	if other != "" {
		o.s.violate("One reconcile", "%s has %s and %s in flight at once", o.s.nameOf(env), other, op)
	}
	if busy > atOnce {
		o.s.violate("Global limit", "%d environments are reconciled at once", busy)
	}
	if waits {
		o.s.violate("Update waits for a job", "%s is changed while its on-demand job runs", o.s.nameOf(env))
	}
	return func() {
		o.mu.Lock()
		delete(o.work[env], id)
		o.mu.Unlock()
	}
}

const atOnce = 4

// swept checks a removal that the orphan sweep is about to make.
func (o *observer) swept(env core.EnvID, what string) {
	if env == "" {
		o.s.violate("The sweep is harmless", "the sweep removes %s, which does not carry an ID of this installation", what)
		return
	}
	o.mu.Lock()
	confirmed := o.confirm
	o.mu.Unlock()
	e, err := o.s.w.Store.Environment(reconcilertest.Outside(), env)
	switch {
	case err == nil && e.State != core.StateDestroyed:
		o.s.violate("The sweep is harmless", "the sweep removes %s of %s, which is %s", what, e.Name, e.State)
	case err != nil && core.IsReason(err, core.ReasonNotFound) && !confirmed:
		o.s.violate("The sweep is harmless", "the sweep removes %s, which the store does not know, and no admin confirmed it", what)
	}
}

// sweepDrivers is how the orphan sweep reaches the servers.
type sweepDrivers struct {
	inner interface {
		Shared(ctx context.Context, dep core.Dependency) (core.Driver, error)
		Dedicated(ctx context.Context, env core.EnvID, dep core.Dependency, r core.Runner) (core.Driver, error)
	}
	seen *observer
}

func (d sweepDrivers) Shared(ctx context.Context, dep core.Dependency) (core.Driver, error) {
	inner, err := d.inner.Shared(ctx, dep)
	if err != nil {
		return nil, err
	}
	return sweepDriver{inner, d.seen, dep.Name}, nil
}

func (d sweepDrivers) Dedicated(ctx context.Context, env core.EnvID, dep core.Dependency, r core.Runner) (core.Driver, error) {
	return d.inner.Dedicated(ctx, env, dep, r)
}

type sweepDriver struct {
	core.Driver
	seen   *observer
	server string
}

func (d sweepDriver) Remove(ctx context.Context, env core.EnvID) error {
	d.seen.swept(env, "the tenant on "+d.server)
	return d.Driver.Remove(ctx, env)
}

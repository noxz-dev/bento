package sim

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime/pprof"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/control"
	"bento/internal/core"
	"bento/internal/reconciler/reconcilertest"
)

// Result is what one run of a scenario gave.
type Result struct {
	Seed       uint64
	Steps      []Step
	Trace      []string
	Violations []Violation
	Log        string        // the last lines of the control process
	World      string        // the environments and pull requests at the end of a failed run
	Virtual    time.Duration // time that passed in the simulated world
}

func (r Result) Failed() bool { return len(r.Violations) > 0 }

// Run plays a scenario from start to end inside a bubble of its own and
// returns what it found. The seed only seeds the randomness of the world: the
// steps are given, so that a part of a scenario can be played too.
func Run(t *testing.T, seed uint64, steps []Step, bad Sabotage) Result {
	return run(t, seed, steps, bad, false)
}

// run with brief leaves out the time the sweep gets at the end. The search for
// a shorter scenario uses it when the failure came before that.
func run(t *testing.T, seed uint64, steps []Step, bad Sabotage, brief bool) Result {
	var res Result
	// Simulated time only moves while everything waits. Code that spins keeps
	// it still, and a part that never stops keeps the bubble alive. Either way
	// the run would never end. This timer is outside the bubble, so it measures
	// real time.
	var at atomic.Int64
	var ask atomic.Bool
	var logs atomic.Pointer[logBuffer]
	guard := time.AfterFunc(Limit, func() { stuck(seed, steps, int(at.Load()), &ask, logs.Load()) })
	defer guard.Stop()
	synctest.Test(t, func(t *testing.T) {
		s := newSim(t, seed, bad, func(s *Sim) { s.at, s.ask, s.brief = &at, &ask, brief })
		logs.Store(s.logs)
		s.play(steps)
		res = Result{Seed: seed, Steps: steps, Trace: s.trace, Violations: s.broken(), Virtual: time.Since(s.began)}
		if res.Failed() {
			res.Log, res.World = s.logs.tail(40), s.picture()
		}
	})
	return res
}

// Limit is the real time one run may take.
var Limit = 5 * time.Minute

// stuck ends the test process when a run does not end. It says where the run
// is and writes a file: the world as the spinning code sees it, the stacks of
// all goroutines (those of the bubble that are runnable show the code that
// spins) and the end of the control process's log.
func stuck(seed uint64, steps []Step, at int, ask *atomic.Bool, logs *logBuffer) {
	where := "the end phase"
	if at < len(steps) {
		where = fmt.Sprintf("step %d (%s)", at, steps[at])
	}
	os.Remove(worldPath(seed))
	ask.Store(true)
	for range 20 {
		if !ask.Load() {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	path := filepath.Join(os.TempDir(), fmt.Sprintf("bento-sim-stuck-%d.txt", seed))
	f, err := os.Create(path)
	if err != nil {
		f, path = os.Stderr, "above, because "+err.Error()
	}
	if world, err := os.ReadFile(worldPath(seed)); err == nil {
		fmt.Fprintf(f, "The world:\n%s\n\n", world)
	}
	pprof.Lookup("goroutine").WriteTo(f, 2)
	if logs != nil {
		fmt.Fprintf(f, "\n\nThe end of the log of the control process:\n%s\n", logs.tail(200))
	}
	repeat := "a fixed scenario, see the test that ran it"
	if keep, ok := stepsOf(seed, steps); ok {
		repeat = Command(seed, keep) + fmt.Sprintf("\nMake it shorter with: go test ./internal/sim -run 'TestShrinkStuck$' -sim.stuck=%d -v", seed)
	}
	fmt.Fprintf(os.Stderr, "seed %d (%d steps) did not end within %s of real time. It is in %s.\nEither code spins without waiting, which keeps simulated time still, or something never stops.\nThe world, the stacks of all goroutines and the log: %s\nRepeat it with: %s\n",
		seed, len(steps), Limit, where, path, repeat)
	os.Exit(stuckExit)
}

func worldPath(seed uint64) string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("bento-sim-world-%d.txt", seed))
}

// probe answers the watchdog of a run that does not end. Simulated time stands
// still then, so only code that the spinning goroutine calls can look at the
// world.
func (s *Sim) probe() {
	if s.ask == nil || !s.ask.Load() {
		return
	}
	var b strings.Builder
	b.WriteString(s.picture())
	for _, e := range s.everything() {
		events, _ := s.w.Store.RecentEvents(outside(), core.EventFilter{Env: e.ID, Limit: 16})
		fmt.Fprintf(&b, "  the newest events of %s, which is at version %d:\n", e.Name, e.Version)
		for _, ev := range events {
			fmt.Fprintf(&b, "    %s %s %s %s %s %s revision %d: %s\n", ev.At.Format("15:04:05"), ev.Type, ev.Actor, ev.State, ev.Step, ev.Reason, ev.Revision, ev.Message)
		}
	}
	os.WriteFile(worldPath(s.seed), []byte(b.String()), 0o600)
	s.ask.Store(false)
}

// stepsOf finds which steps of the seed's scenario were played. It returns no
// list for the whole scenario.
func stepsOf(seed uint64, steps []Step) (keep []int, ok bool) {
	all := Generate(seed)
	next := 0
	for _, st := range steps {
		for next < len(all) && all[next] != st {
			next++
		}
		if next == len(all) {
			return nil, false
		}
		keep = append(keep, next)
		next++
	}
	if len(keep) == len(all) {
		return nil, true
	}
	return keep, true
}

const stuckExit = 3

func joinInts(n []int) string {
	parts := make([]string, len(n))
	for i, k := range n {
		parts[i] = fmt.Sprint(k)
	}
	return strings.Join(parts, ",")
}

func (s *Sim) play(steps []Step) {
	// taking releases the turn also when a check ends the test.
	taking := func(step int, do func()) {
		s.turn <- struct{}{}
		defer func() { <-s.turn }()
		s.vmu.Lock()
		s.step = step
		s.vmu.Unlock()
		s.at.Store(int64(step))
		do()
	}
	for i, st := range steps {
		time.Sleep(st.Gap)
		taking(i, func() {
			s.note("%3d  %s", i, st)
			s.apply(st)
			synctest.Wait()
			s.safe()
		})
		if len(s.broken()) > 0 {
			return
		}
	}
	taking(len(steps), func() {
		s.note("end")
		s.finish()
	})
}

const (
	settleEvery = 2 * time.Minute
	// settleFirst lets the intake read every title and comment once more.
	settleFirst = 4 * time.Minute
	// settleLimit is the bound of the design: "the system must settle within a
	// bounded amount of virtual time". The longest things that have to end are
	// the wait for an image and five attempts of a step with their pauses.
	settleLimit = 90 * time.Minute
)

// settle ends all faults and waits until the checks of a settled system hold.
// What still does not hold at the limit is a violation.
func (s *Sim) settle() bool {
	s.healAll()
	s.unused.Store(true)
	defer s.unused.Store(false)
	var left []Violation
	for waited := settleEvery; ; waited += settleEvery {
		time.Sleep(settleEvery)
		synctest.Wait()
		s.safe()
		if len(s.broken()) > 0 {
			return false
		}
		if waited < settleFirst {
			continue
		}
		s.model.quiet()
		left = nil
		s.unsettled(func(inv, format string, a ...any) {
			left = append(left, Violation{Invariant: inv, Detail: fmt.Sprintf(format, a...)})
		})
		if len(left) == 0 {
			break
		}
		if waited >= settleLimit {
			for _, v := range left {
				s.violate(v.Invariant, "%s", v.Detail)
			}
			return false
		}
	}
	s.summary()
	return true
}

// summary adds the settled environments to the trace, by name. Only those
// with an open pull request are in it: an empty one is on its way out, and the
// minute it goes is not the same in every run.
func (s *Sim) summary() {
	var lines []string
	for _, e := range s.alive() {
		var members []string
		for _, m := range e.Layers.Members {
			if m.State == core.PROpen {
				members = append(members, m.PRKey.String())
			}
		}
		if len(members) == 0 {
			continue
		}
		slices.Sort(members)
		lines = append(lines, fmt.Sprintf("       %s: members %v", e.Name, members))
	}
	slices.Sort(lines)
	s.trace = append(s.trace, lines...)
}

// The sweep removes what is an hour old at one of its hourly runs. For a day
// after a restore or an empty start it only reports.
const (
	sweepWindow = 2*time.Hour + 10*time.Minute
	reportOnly  = 24 * time.Hour
)

// finish is the end of a run: no more faults, time for everything to end, and
// every check once more.
func (s *Sim) finish() {
	if !s.settle() || s.brief {
		return
	}
	s.vmu.Lock()
	s.late = true
	s.vmu.Unlock()
	if at := s.model.restoredAt; !at.IsZero() {
		// After a restore the sweep only reports for a day, which begins with
		// the first sweep of a store that knows of none. The server is switched
		// off for that day, which costs the simulator less than a day of polls,
		// and is one more thing to recover from.
		began := s.firstSweep(at)
		s.halt()
		time.Sleep(time.Until(began.Add(reportOnly + time.Minute)))
		s.resume()
		if !s.settle() {
			return
		}
	}
	for wait := sweepWindow; wait > 0; wait -= 10 * time.Minute {
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if s.safe(); len(s.broken()) > 0 {
			return
		}
	}
	var left []Violation
	for range 4 {
		left = nil
		s.orphans(func(inv, format string, a ...any) {
			left = append(left, Violation{Invariant: inv, Detail: fmt.Sprintf(format, a...)})
		})
		if len(left) == 0 {
			break
		}
		// The sweep stops itself before it removes much or anything the store
		// does not know. An admin looks and confirms.
		s.seen.mu.Lock()
		s.seen.confirm = true
		s.seen.mu.Unlock()
		call(s, func(ctx context.Context, ops *control.Service) (core.SweepReport, error) {
			return ops.ConfirmSweep(ctx, root)
		})
		s.seen.mu.Lock()
		s.seen.confirm = false
		s.seen.mu.Unlock()
		time.Sleep(65 * time.Minute)
		synctest.Wait()
	}
	for _, v := range left {
		s.violate(v.Invariant, "%s", v.Detail)
	}
	if s.safe(); len(s.broken()) > 0 {
		return
	}
	if s.settle() {
		s.storeFile()
	}
}

// firstSweep waits for the first sweep since the store came back, as an admin
// sees it on the dashboard, and returns its time.
func (s *Sim) firstSweep(since time.Time) time.Time {
	for range 16 {
		if p := s.up(); p != nil {
			if last, err := p.hygiene.LastSweep(p.ctx); err == nil && !last.At.Before(since) {
				return last.At
			}
		}
		time.Sleep(5 * time.Minute)
		synctest.Wait()
	}
	return time.Now()
}

// Sabotage is a world that misbehaves in one way, to prove that a check fails
// when it has to. The control process stays as it is.
type Sabotage struct {
	Name string
	// before sees every call to a runner or a server and may change it, or
	// make it do nothing.
	before func(s *Sim, c *reconcilertest.Call) (skip bool)
	// bigHost: the second host reports more memory than it has.
	bigHost bool
	// ghost: a project with an ID that no environment ever had is on a host.
	ghost bool
	// noRestart: a control process that died stays dead.
	noRestart bool
	// staleGit: the Git host always answers with the first list of pull requests it gave.
	staleGit bool
	// deafGit: the Git host accepts every report and keeps none.
	deafGit bool
	// untested: nothing runs the tests of a revision.
	untested bool
	// insists: the tests start like a job that a person asked for.
	insists bool
}

func skipOp(op string) func(*Sim, *reconcilertest.Call) bool {
	return func(_ *Sim, c *reconcilertest.Call) bool { return c.Op == op }
}

// Sabotages are the broken worlds, each with the invariant that has to catch it.
var Sabotages = map[string]Sabotage{
	"Destroy leaves nothing": {Name: "a server that does not drop tenants", before: skipOp("drop")},
	"No orphans":             {Name: "a runner that does not remove projects, and a project nobody knows", before: skipOp("remove"), ghost: true},
	"Stop keeps data":        {Name: "a runner that does not stop containers", before: skipOp("stop")},
	"Convergence":            {Name: "a server on which nothing restarts the control process", noRestart: true},
	"One copy at work": {Name: "a second host that starts the same containers with the same passwords", before: func(s *Sim, c *reconcilertest.Call) bool {
		if c.Op == "apply" && c.Apply.Values[core.Sleeper("api")] != nil {
			for _, l := range s.allLinks() {
				if l.id != c.Host {
					l.host.Plant(c.Name, c.Env, c.Apply.Values[core.Sleeper("api")])
				}
			}
		}
		return false
	}},
	"Order": {Name: "a migrator that succeeds without doing anything", before: func(s *Sim, c *reconcilertest.Call) bool {
		return c.Op == "job" && c.Job.Component == "migrator"
	}},
	"Spec equals reality": {Name: "a runner that starts another commit", before: func(s *Sim, c *reconcilertest.Call) bool {
		if c.Op == "apply" {
			p := &c.Apply.Project
			if commit := reconcilertest.CommitOf(*p, "web"); commit != "" {
				p.Compose = bytes.ReplaceAll(p.Compose, []byte(commit), []byte("another"))
			}
		}
		return false
	}},
	"No crossing": {Name: "a renderer that mixes up environments", before: func(s *Sim, c *reconcilertest.Call) bool {
		if c.Op != "apply" || c.Apply.Values["api"] == nil {
			return false
		}
		s.seen.mu.Lock()
		defer s.seen.mu.Unlock()
		for id, values := range s.seen.secrets {
			for v := range values {
				if id != c.Env {
					c.Apply.Values["api"]["OTHER"] = core.Value{V: v, Sensitive: true}
					return false
				}
			}
		}
		return false
	}},
	"Secrets stay hidden": {Name: "a renderer that writes a password into the Compose file", before: func(s *Sim, c *reconcilertest.Call) bool {
		if c.Op == "apply" {
			for _, v := range c.Apply.Values[core.Sleeper("api")] {
				if v.Sensitive {
					c.Apply.Project.Compose = append(c.Apply.Project.Compose, []byte("\n# "+v.V)...)
				}
			}
		}
		return false
	}},
	"Saved data is there":      {Name: "a server that loses what was saved on it", before: skipOp("copy")},
	"Capacity":                 {Name: "a host that reports more memory than it has", bigHost: true},
	"No lost intent":           {Name: "a Git host that never shows a change", staleGit: true},
	"Report agrees":            {Name: "a Git host that forgets what bento reports", deafGit: true},
	"Every revision is tested": {Name: "a control service that tests nothing", untested: true},
	"Tests give way":           {Name: "a control service that keeps updates away from its tests", insists: true},
}

// Report describes a failed run for a person: what broke, the steps, and how
// to see it again.
func (r Result) Report(keep []int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "seed %d breaks an invariant\n", r.Seed)
	for _, v := range r.Violations {
		fmt.Fprintf(&b, "  %s\n", v)
	}
	fmt.Fprintf(&b, "trace (%d steps):\n", len(r.Steps))
	for _, line := range r.Trace {
		fmt.Fprintf(&b, "  %s\n", line)
	}
	repeat := Command(r.Seed, keep)
	if _, ok := stepsOf(r.Seed, r.Steps); !ok {
		repeat = "this is a fixed scenario: run the test that printed this"
	}
	fmt.Fprintf(&b, "repeat it with:\n  %s\n", repeat)
	fmt.Fprintf(&b, "the world at the end:\n%s", r.World)
	fmt.Fprintf(&b, "the last lines of the control process:\n%s\n", r.Log)
	return b.String()
}

// Detail adds every revision, every event and every status to the picture of a
// failure.
var Detail bool

func (s *Sim) detail(b *strings.Builder) {
	envs := s.everything()
	for _, e := range envs {
		for n := 1; n <= e.Revision; n++ {
			rev, err := s.w.Store.Revision(outside(), e.ID, n)
			if err != nil {
				continue
			}
			var pins []string
			for name, pin := range rev.Components {
				pins = append(pins, fmt.Sprintf("%s at %s from %s", name, s.describe(s.w.Cat.Components[name].Repository, pin.Commit), pin.Source))
			}
			slices.Sort(pins)
			fmt.Fprintf(b, "  %s, revision %d by %s for %q, a copy of revision %d: %s\n", e.Name, n, rev.Cause.Actor, rev.Cause.Intent, rev.RollbackOf, strings.Join(pins, ", "))
		}
		var held []string
		for name, o := range e.Layers.Overrides {
			held = append(held, fmt.Sprintf("%s at %s from %s, pinned %v", name, s.describe(s.w.Cat.Components[name].Repository, o.Commit), o.Source, o.Pinned))
		}
		slices.Sort(held)
		fmt.Fprintf(b, "  %s, overrides now: %s\n", e.Name, strings.Join(held, ", "))
	}
	for _, e := range envs {
		events, _ := s.w.Store.Events(outside(), e.ID, 0, 500)
		for _, ev := range events {
			fmt.Fprintf(b, "  %s %s: %s, state %q, revision %d, reason %q: %s\n", ev.At.Format("15:04:05"), e.Name, ev.Type, ev.State, ev.Revision, ev.Reason, ev.Message)
		}
	}
	for _, p := range s.model.pulls {
		pr, err := s.git.PullRequest(p.Repo, p.Number)
		if err != nil {
			continue
		}
		for _, st := range pr.Statuses {
			fmt.Fprintf(b, "  a status of %s: %s %s %q\n", p.PRKey, st.Name, st.State, st.Description)
		}
	}
}

// Procs is the number of processors of the process that plays a seed. With
// one, a seed behaves the same every time as far as was measured. More find
// races that need two things to happen at once, and do not always repeat.
var Procs = 1

// Command is the command line that plays a seed, or only some of its steps, again.
func Command(seed uint64, keep []int) string {
	cmd := fmt.Sprintf("go test ./internal/sim -run 'TestSeeds$' -sim.seeds=%d", seed)
	if keep != nil {
		cmd += " -sim.keep=" + joinInts(keep)
	}
	if Procs != 1 {
		cmd += fmt.Sprintf(" -sim.procs=%d -count=5", Procs)
	}
	return cmd + " -v"
}

// picture describes the environments and pull requests for a failure report.
func (s *Sim) picture() string {
	var b strings.Builder
	fmt.Fprintf(&b, "  after %s\n", time.Since(s.began).Truncate(time.Second))
	for _, e := range s.everything() {
		if e.State == core.StateDestroyed && time.Since(e.UpdatedAt) > time.Hour {
			continue
		}
		reason := core.Reason("")
		if e.Problem != nil {
			reason = e.Problem.Reason
		}
		var members []string
		for key, m := range e.Layers.Members {
			members = append(members, key+":"+string(m.State))
		}
		slices.Sort(members)
		fmt.Fprintf(&b, "  %s: %s, goal %s, revision %d (applied %d), host %q, created by %s, reason %q, conflict %q, queued %v, expires %v, orphaned %v, members %v\n",
			e.Name, e.State, e.Goal, e.Revision, e.Applied.Revision, e.Host, e.Creator.ID, reason, e.Conflict, e.QueuedAt != nil, e.ExpiresAt != nil, e.OrphanedAt != nil, members)
	}
	if Detail {
		s.detail(&b)
	}
	if state, ok, _ := s.w.Store.KV(outside(), "sweep"); ok {
		fmt.Fprintf(&b, "  the state of the sweep: %s\n", state)
	}
	for _, p := range s.model.pulls {
		wish, name := p.wants()
		rec, _ := s.w.Store.PRRecord(outside(), p.PRKey)
		fmt.Fprintf(&b, "  %s by %s: %s, branch %s, tag %q, command %q, asks for %s %q, dismissed %s, store-only join %v; record: dismissed %v, in an environment %v, store join %v\n",
			p.PRKey, people[p.who].id.Name, p.state, p.branch, p.tag, strings.TrimSpace(string(p.command.Verb)+" "+p.command.Name),
			[]string{"nothing", "the one named", "one of its own", "unknown"}[wish], name, []string{"no", "yes", "unsure"}[p.dismissed], p.stored,
			rec.Dismissed, rec.Env != "", rec.StoreJoin != "")
	}
	return b.String()
}

package sim

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler/plan"
	"bento/internal/reconciler/reconcilertest"
)

// Invariant is one line of the table below.
type Invariant struct {
	Name   string
	Design string // where docs/DESIGN.md states it: "chapter / section", several with "; " between
	When   string // "always": after every step. "settled": once the faults are over. "end": after the sweep had its time.
	How    string // what the simulator compares, and how it reads the design where that is not obvious
}

// Invariants maps every invariant the simulator checks to its place in the design.
var Invariants = []Invariant{
	{"Convergence", "Simulation testing / Invariants", "settled",
		"Every environment is ready, stopped, failed with a reason, or queued for memory with a reason. A destroyed one finished its teardown. Degraded does not count: all faults are over, so it has to clear by itself (Health after ready). An environment that somebody or the balance of the hosts sent to another host has arrived or stays for good. One with a dedicated server on a host that is lost for good waits with a reason. Ending a drain is part of ending the faults, also a drain that a restore brought back."},
	{"Spec equals reality", "Simulation testing / Invariants; Environment spec / Rules", "settled",
		"The containers that really are on the host of a ready environment are those of its newest revision, at the commits it pins. The revision number on the host is not compared for equality: it is a counter against late arrivals (Host runners and placement, Runner contract) and may be ahead. An environment with the reason data_reset_required or override_behind_baseline is compared with the revision before, which the design tells it to keep (Failure handling and cleanup, Failures: Schema no longer matches)."},
	{"Stop keeps data", "Reconciler / Stop and start", "settled",
		"A stopped environment has no running container, holds no memory, and still has its databases."},
	{"No orphans", "Simulation testing / Invariants; Failure handling and cleanup / Orphan sweep", "end",
		"Every project, database user and database with an ID of this installation belongs to a living environment. The window is read as: one hour of age, the next hourly sweep, and an admin's confirmation where the design makes the sweep stop itself. After a restore or an empty start the day of reports only comes first: it is read as beginning with the first sweep of that store, which runs five minutes after the start."},
	{"Destroy leaves nothing", "Failure handling and cleanup / Teardown order", "settled",
		"A destroyed environment has nothing on the servers, and nothing on any host that could be reached during its teardown. This does not wait for the sweep."},
	{"No crossing", "Simulation testing / Invariants; Identity, rights and guardrails / Guardrails", "always",
		"No request to a runner for one environment holds a sensitive value or a database password of another one. The login, the generated values and the administrator of a dedicated server belong to saved data: whoever loaded it has them too."},
	{"Secrets stay hidden", "Simulation testing / Invariants; Secrets and config delivery / Rules", "always and end",
		"No sensitive value is in a Compose file, an answer of the API (but the login that those who may change an environment get on purpose), the log of the control process, an event, a mail, a comment or status on a pull request, or readable in the store file or in an object of the bucket. The store file and the bucket are read at the end, and the whole log once more."},
	{"No destruction on missing data", "Simulation testing / Invariants; Intake / Polling first, webhooks second", "always",
		"While the Git host is down or refuses the token, no environment loses a member, changes a member's commit or is destroyed, unless a person asked through the API or its lifetime ended."},
	{"Order", "Simulation testing / Invariants; Reconciler / Plan steps", "always",
		"When a service gets a new container, the database of the environment has every migration of that revision's migrator, and bootstrap has succeeded on the present data. A new bootstrap commit alone runs nothing (Updates)."},
	{"Databases move forward", "Data, messaging and migrations / Migrations; Environment spec / Comparing schemas", "always",
		"No migrator succeeds on a database that has a migration this migrator does not contain."},
	{"Data stays", "Simulation testing / Invariants; Host runners and placement / Moving and losing hosts", "always",
		"Not a check of its own: a dedicated server that arrives without its data has no migration and no bootstrap on it, so Order fails when the services start."},
	{"Schema fits", "Simulation testing / Invariants", "settled",
		"The database of a running environment has no migration that the migrator of the revision it runs lacks. That is the newest revision, or the last good one while the environment waits for a data reset or for its migrator branch to catch up."},
	{"Merged features stay", "Simulation testing / Invariants; Intake / Tag rules", "always and settled",
		"After a member is merged, no component of its repository follows a baseline commit without the merge. Once main has images with the merge, the component is on main. A rollback from before the merge may hold the component at the old commit in the name of the pull request, and that hold ends with the images too. Not checked where a person pinned the component, put a branch there or rolled back after the merge."},
	{"Capacity", "Simulation testing / Invariants; Host runners and placement / Placement; Capacity and scaling / Limits in the control plane", "always",
		"No environment is placed, and none gets more room, beyond the memory that its host has free at that moment. Free is what no other environment there has reserved, and the reservation of a service that sleeps counts as free. A service that wakes up asks for no room, so the reservations may add up to more than the host has afterwards. The hard limits, also of what sleeps, never exceed its memory times the overcommit factor. The simulator looks when a placement is recorded. It accepts a service as asleep that was asleep within the last minute, or the last fifteen when the environment moved, because the decision is that much older."},
	{"One reconcile", "Simulation testing / Invariants; Reconciler / Triggers and concurrency", "always",
		"The control process never has two calls that change one environment in flight at once."},
	{"Global limit", "Reconciler / Triggers and concurrency", "always",
		"Never more than four environments have an apply or a job of a plan in flight. Stopping again what should not run and removing a left-over copy belong to watching, not to a reconcile, and do not count."},
	{"Update waits for a job", "Reconciler / Updates", "always",
		"No container of an environment is applied while one of its on-demand jobs runs."},
	{"Tests give way", "Simulation testing / Invariants; Reconciler / Updates", "always",
		"No container of an environment is applied while the control process still follows a test that nobody asked for. An environment that says it waits for a job waits for one that somebody started, now or within the last minute."},
	{"Every revision is tested", "Simulation testing / Invariants; API and agent interface / The verdict on a revision", "settled",
		"A ready environment at its newest revision has a final verdict on that revision, and the verdict is what the commit of its api calls for whenever there are no results of main to compare with. Which commits break a test follows from their hash. An environment that is kept at its last good revision has none."},
	{"One job of a name", "Reconciler / Triggers and concurrency; Host runners and placement / Runner contract", "always",
		"A job starts on a host only when no run of the same job of that environment is under way on a host the control process can reach. On one host the runner makes a new run wait for the one before, and the simulated host does the same, so this is about two hosts."},
	{"Recovery", "Simulation testing / Invariants", "settled",
		"Not a check of its own: after a crash, a restart, a restore from a snapshot up to five minutes old and a lost store, all other checks have to hold again without anybody's help."},
	{"Destroyed stays destroyed", "Simulation testing / Invariants; Intake / What re-reading must not repeat", "always",
		"A pull request whose environment somebody destroyed, or whose environment expired, is in no environment until its tag changes, somebody comments a command or uses bento up. A comment written before the destroy is not new, also when it is read after it. A pull request that asked for that environment and never got in, as over a tag conflict, may be dismissed with it: the model then does not say where it belongs."},
	{"No lost intent", "Intake / Tag rules; Intake / Automatic names; Intake / Comment commands", "settled",
		"Every open pull request is a member of the environment its tag or last command asks for, at its newest commit, and of no other. Excused: two pull requests of one repository in one environment, a name that is not allowed, and every pull request that asks for an environment while it is conflicted, because that environment keeps its state until one tag is removed (Intake, Tag rules). For the same reason a member that took its tag away stays listed in a conflicted environment until the conflict ends, also while it is in the environment it asks for now. A join by comment is read as binding only when the environment it names lived when the comment was written and lives on: a join that names no environment is refused, and a refused command does nothing later."},
	{"Lifetime", "Failure handling and cleanup / Lifetime; Intake / Tag rules", "settled",
		"No environment lives on after its last pull request closed, the grace period passed and its lifetime ended."},
	{"One copy at work", "Simulation testing / Invariants; Host runners and placement / Moving and losing hosts", "always and settled",
		"At no time do containers on two hosts hold passwords of one environment that still work. Once settled, no second copy is left on a host that can be reached."},
	{"The sweep is harmless", "Simulation testing / Invariants; Failure handling and cleanup / Orphan sweep", "always",
		"The sweep removes nothing of a living environment, nothing without an ID of this installation, and nothing the store does not know unless an admin confirmed it. The projects of other owners on the hosts stay."},
	{"One environment per name", "Environment spec / Rules; Environment spec / Names and IDs", "always",
		"Living environments have different names, each a valid one. Only bento itself creates main."},
	{"Revisions never change", "Environment spec / Rules", "always",
		"A stored revision reads the same for ever, the numbers have no gap, every component is pinned to a commit, and each revision names an actor and an intent. History older than 30 days may be pruned, which no run reaches."},
	{"Rights", "Identity, rights and guardrails / Rights in an environment", "always",
		"An agent changes only environments it created. Only an admin changes main."},
	{"Guardrails", "Identity, rights and guardrails / Guardrails", "always",
		"Destroy and reset data do nothing without the confirm flag."},
	{"Saved data is there", "Data, messaging and migrations / Saved data", "settled",
		"What counts as saved can be read and is complete, and no environment is still saving."},
	{"Idempotent create", "API and agent interface / Properties that make it usable by agents; Intake / Automatic names", "always",
		"Repeating a create call returns the same environment and changes nothing."},
	{"Report agrees", "Intake / Comment commands; Intake / Provider adapter", "settled",
		"The status on each member pull request names the environment and its state, and exactly one kept comment says the same. The status of the tests is the verdict on the newest revision, or pending while there is none. No closed pull request that has left its environment waits for a verdict; after a restore the store may not know that one waits, so this is not checked then. An open pull request that is in no environment and asks for none does not show the state of one."},
}

func known(name string) bool {
	return slices.ContainsFunc(Invariants, func(i Invariant) bool { return i.Name == name })
}

// reporter takes what a check finds. The checks of a settled system are asked
// several times while it settles, and only what is left at the end counts.
type reporter func(inv, format string, a ...any)

func (s *Sim) everything() []core.Environment {
	envs, err := s.w.Store.Environments(outside(), true)
	if err != nil {
		s.t.Fatal(err)
	}
	return envs
}

func isAlive(e core.Environment) bool {
	return e.Goal != core.GoalDestroyed && e.State != core.StateDestroyed
}

func (s *Sim) newest(e core.Environment) (core.Revision, bool) {
	rev, err := s.w.Store.Revision(outside(), e.ID, e.Revision)
	return rev, err == nil
}

// safe checks what has to hold at every moment.
func (s *Sim) safe() {
	envs := s.everything()
	s.names(envs)
	s.capacity(envs)
	s.history(envs)
	s.mergedStay(envs, s.violate, false)
	s.oneCopy(envs, s.violate, false)
	s.missingData()
	s.ended(envs)
	s.dismissedStay(envs)
	s.giveWay(envs)
	s.foreign()
	s.readable()
}

func (s *Sim) names(envs []core.Environment) {
	seen := map[string]bool{}
	for _, e := range envs {
		if !isAlive(e) {
			continue
		}
		if seen[e.Name] {
			s.violate("One environment per name", "two living environments are named %s", e.Name)
		}
		seen[e.Name] = true
		switch {
		case e.Name == core.MainEnvName:
			if e.Creator.Kind != core.IdentitySystem {
				s.violate("One environment per name", "main was created by %v", e.Creator)
			}
		case core.ValidateEnvName(e.Name) != nil:
			s.violate("One environment per name", "%q is not a valid name", e.Name)
		}
	}
}

// How long ago a service may have slept that a placement counted as asleep: the
// decision is older than its record by a few reports, and in a move by the time
// that the images and the data take.
const (
	placedWithin = time.Minute
	movedWithin  = 15 * time.Minute
)

// placed checks a placement at the moment it is recorded. What sleeps is not
// awake later because there is room, so the sum may be too large at other times.
func (s *Sim) placed(was, now core.Environment) {
	l, within := s.link(now.Host), placedWithin
	if was.Host != "" && was.Host != now.Host {
		within = movedWithin
	}
	reserved := int64(0)
	for _, e := range s.everything() {
		if e.Host != now.Host || !isAlive(e) && e.State != core.StateDestroying {
			continue
		}
		reserved += e.Reserved
		if e.ID == now.ID {
			continue
		}
		for service, n := range e.Sleepers {
			if time.Since(l.host.Slept(e.ID, service)) <= within {
				reserved -= n
			}
		}
	}
	if reserved > l.memory {
		s.violate("Capacity", "%s was placed on %s with %d MiB, which makes %d of %d", now.Name, now.Host, now.Reserved/mib, reserved/mib, l.memory/mib)
	}
}

func (s *Sim) capacity(envs []core.Environment) {
	reserved, limits := map[core.HostID]int64{}, map[core.HostID]int64{}
	for _, e := range envs {
		if isAlive(e) || e.State == core.StateDestroying {
			reserved[e.Host] += e.Reserved
			limits[e.Host] += e.Limits
		}
	}
	for id, l := range s.links {
		if float64(limits[id]) > float64(l.memory)*s.w.Config.Capacity.Overcommit {
			s.violate("Capacity", "the limits on %s add up to %d MiB, with %d MiB of memory", id, limits[id]/mib, l.memory/mib)
		}
	}
	if reserved[""] != 0 {
		s.violate("Capacity", "%d MiB are reserved on no host", reserved[""]/mib)
	}
}

// history reads every revision and compares it with what it was before.
func (s *Sim) history(envs []core.Environment) {
	m := s.model
	for _, e := range envs {
		if e.State == core.StateDestroyed {
			continue
		}
		revs, err := s.w.Store.Revisions(outside(), e.ID)
		if err != nil {
			s.t.Fatal(err)
		}
		if m.revisions[e.ID] == nil {
			m.revisions[e.ID] = map[int]string{}
		}
		if len(revs) != e.Revision {
			s.violate("Revisions never change", "%s is at revision %d and has %d revisions", e.Name, e.Revision, len(revs))
		}
		for _, rev := range revs {
			text, _ := json.Marshal(rev)
			old, known := m.revisions[e.ID][rev.Number]
			if known && old != string(text) {
				s.violate("Revisions never change", "revision %d of %s changed", rev.Number, e.Name)
			}
			if known {
				continue
			}
			m.revisions[e.ID][rev.Number] = string(text)
			for name, d := range s.w.Cat.Components {
				if d.Repository != "" && rev.Components[name].Commit == "" {
					s.violate("Revisions never change", "revision %d of %s pins no commit for %s", rev.Number, e.Name, name)
				}
			}
			if rev.Cause.Actor == "" || rev.Cause.Intent == "" || rev.CreatedAt.IsZero() {
				s.violate("Revisions never change", "revision %d of %s does not say who made it and why", rev.Number, e.Name)
			}
		}
	}
}

// mergedStay checks the pull requests that were merged while they were members.
func (s *Sim) mergedStay(envs []core.Environment, report reporter, settled bool) {
	m, cat := s.model, s.w.Cat
	for _, e := range envs {
		if !isAlive(e) || len(m.merged[e.ID]) == 0 {
			continue
		}
		rev, ok := s.newest(e)
		if !ok {
			continue
		}
		for _, h := range m.merged[e.ID] {
			if h.excused {
				continue
			}
			s.gmu.Lock()
			onMain := m.imageSince(cat, h.pr.Repo, h.pr.merge)
			s.gmu.Unlock()
			for name, d := range cat.Components {
				pin := rev.Components[name]
				if d.Repository != h.pr.Repo || m.pinned[e.ID][name] {
					continue
				}
				has := m.onMain(h.pr.Repo, pin.Commit, h.pr.merge)
				// A rollback from before the merge holds the component in the name of
				// the pull request. The copied revision shows it as the baseline.
				hold := e.Layers.Overrides[name]
				held := hold.Pinned && hold.Source == "pr:"+h.pr.PRKey.String()
				switch {
				case !pin.Override && !has && !held:
					report("Merged features stay", "%s of %s follows the baseline at a commit without the merged %s", name, e.Name, h.pr.PRKey)
				case settled && onMain && e.Conflict == "" && !has && !s.otherMember(e, h.pr, pin.Source) && (held || strings.HasPrefix(pin.Source, "pr:")):
					report("Merged features stay", "%s of %s is still at %s from %s, although main has an image with the merged %s",
						name, e.Name, s.describe(h.pr.Repo, pin.Commit), pin.Source, h.pr.PRKey)
				}
			}
		}
	}
}

// otherMember tells whether an override comes from another pull request that is open.
func (s *Sim) otherMember(e core.Environment, merged *pull, source string) bool {
	for _, member := range e.Layers.Members {
		if member.PRKey != merged.PRKey && member.State == core.PROpen && source == "pr:"+member.PRKey.String() {
			return true
		}
	}
	return false
}

// describe names a commit without its hash, which differs from run to run only
// if the scenario does.
func (s *Sim) describe(repo core.RepoName, c core.Commit) string {
	if i := slices.Index(s.model.line[repo], c); i >= 0 {
		return fmt.Sprintf("commit %d of main", i+1)
	}
	for _, p := range s.model.pulls {
		if i := slices.Index(p.heads, c); i >= 0 && p.Repo == repo {
			return fmt.Sprintf("commit %d of %s", i+1, p.PRKey)
		}
	}
	return "an unknown commit"
}

// tenant tells whether an environment has something on a server. It does not
// ask the factory for a server that is not there, which would make one.
func (s *Sim) tenant(server string, id core.EnvID) bool {
	if !slices.Contains(s.w.Servers.Servers(), server) {
		return false
	}
	_, ok := s.w.Servers.Server(server).Tenant(id)
	return ok
}

// owner splits the name of a database server inside an environment. Everything
// on it belongs to that environment, also databases that kept the names of the
// environment they were saved from.
func owner(server string) (env core.EnvID, dep string, host core.HostID, ok bool) {
	id, rest, ok := strings.Cut(server, "/")
	dep, at, _ := strings.Cut(rest, "@")
	return core.EnvID(id), dep, core.HostID(at), ok
}

// passwords returns the database and broker passwords of an environment that work now.
func (s *Sim) passwords(id core.EnvID) []string {
	var out []string
	for _, name := range s.w.Servers.Servers() {
		env, _, _, own := owner(name)
		for _, t := range s.w.Servers.Server(name).Tenants() {
			if (own && env == id || !own && t.Env == id) && len(t.Password) >= minSecret {
				out = append(out, t.Password)
			}
		}
	}
	return out
}

// given are the passwords that bento made for this environment. A volume that was
// just loaded still has those of the environment it was saved from, until
// provisioning replaces them before any service starts.
func (s *Sim) given(id core.EnvID) []string {
	var out []string
	for _, name := range s.w.Servers.Servers() {
		if env, _, _, own := owner(name); own && env != id {
			continue
		}
		if t, ok := s.w.Servers.Server(name).Tenant(id); ok && len(t.Password) >= minSecret {
			out = append(out, t.Password)
		}
	}
	return out
}

func (s *Sim) oneCopy(envs []core.Environment, report reporter, settled bool) {
	type copyOf struct {
		host  core.HostID
		works bool
	}
	copies := map[core.EnvID][]copyOf{}
	for id, l := range s.links {
		if l.host.Lost() || settled && !l.reachable() {
			continue
		}
		for _, p := range l.host.Truth() {
			if p.Env == "" {
				continue
			}
			c := copyOf{host: id}
			s.seen.learn(p.Env, s.given(p.Env)...)
			for _, container := range p.Containers {
				for _, v := range container.Values {
					if !container.Stopped && slices.ContainsFunc(s.passwords(p.Env), func(pw string) bool { return strings.Contains(v.V, pw) }) {
						c.works = true
					}
				}
			}
			copies[p.Env] = append(copies[p.Env], c)
		}
	}
	for _, e := range envs {
		working := 0
		for _, c := range copies[e.ID] {
			if c.works {
				working++
			}
		}
		if working > 1 {
			report("One copy at work", "containers of %s on %d hosts hold passwords that work", e.Name, working)
		}
		if settled && isAlive(e) && len(copies[e.ID]) > 1 {
			report("One copy at work", "%s has copies on %d hosts", e.Name, len(copies[e.ID]))
		}
	}
}

// missingData compares the environments with what they were when the Git host
// stopped answering.
func (s *Sim) missingData() {
	if s.out == nil {
		return
	}
	now := time.Now()
	for id, before := range s.out.envs {
		after, err := s.w.Store.Environment(outside(), id)
		if err != nil || s.out.touched[before.Name] || before.Name == core.MainEnvName {
			continue
		}
		// The end of a lifetime or of a grace period needs nothing from the Git host.
		ending := before.OrphanedAt != nil || before.ExpiresAt != nil && !before.ExpiresAt.After(now)
		if isAlive(before) && !isAlive(after) && !ending {
			s.violate("No destruction on missing data", "%s was destroyed while the Git host did not answer", before.Name)
		}
		for key, was := range before.Layers.Members {
			is, ok := after.Layers.Members[key]
			if isAlive(after) && (!ok || is.Head != was.Head || is.State != was.State) {
				s.violate("No destruction on missing data", "the member %s of %s changed while the Git host did not answer", key, before.Name)
			}
		}
	}
}

// ended finds the environments that ended without a step of the scenario:
// their lifetime was over. Their open pull requests are dismissed like those
// of one that somebody destroyed.
func (s *Sim) ended(envs []core.Environment) {
	for _, e := range envs {
		before, known := s.model.living[e.ID]
		switch {
		case isAlive(e):
			s.model.living[e.ID] = e
		case known:
			delete(s.model.living, e.ID)
			s.dismiss(before, e)
		}
	}
}

func (s *Sim) dismissedStay(envs []core.Environment) {
	for _, e := range envs {
		if !isAlive(e) {
			continue
		}
		for _, member := range e.Layers.Members {
			if p := s.model.find(member.PRKey); p != nil && p.dismissed == yes && p.state == core.PROpen && member.State == core.PROpen {
				s.violate("Destroyed stays destroyed", "%s is in %s again, although its environment was destroyed and nothing was asked since", p.PRKey, e.Name)
			}
		}
	}
}

// foreign checks what the simulator put on the hosts for somebody else.
func (s *Sim) foreign() {
	for id, name := range s.planted {
		if l := s.links[id]; l.host.Lost() {
			continue
		}
		if !slices.ContainsFunc(s.links[id].host.Truth(), func(p reconcilertest.Project) bool { return p.Name == name }) {
			s.violate("The sweep is harmless", "the project %s on %s, which is not bento's, is gone", name, id)
		}
	}
}

const reportSignature = "_Posted by Bento. This comment is kept up to date._"

// readable looks for sensitive values in what people and operators can read.
func (s *Sim) readable() {
	log := s.logs.since(s.read.log)
	if id, ok := s.seen.anyLeak(log); ok {
		s.violate("Secrets stay hidden", "the log of the control process holds a sensitive value of %s", s.nameOf(id))
	}
	s.read.log += len(log)
	events, err := s.w.Store.Events(outside(), "", s.read.event, 100000)
	if err != nil {
		s.t.Fatal(err)
	}
	for _, ev := range events {
		s.read.event = max(s.read.event, ev.Seq)
		s.hidden("an event", ev)
	}
	for _, p := range s.model.pulls {
		if pr, err := s.git.PullRequest(p.Repo, p.Number); err == nil {
			s.hidden("the pull request "+p.PRKey.String(), []any{pr.Statuses, pr.Comments})
		}
	}
	if id, ok := s.seen.anyLeak(s.mail.text()); ok {
		s.violate("Secrets stay hidden", "a mail holds a sensitive value of %s", s.nameOf(id))
	}
}

// unsettled checks what has to hold once the faults are over.
func (s *Sim) unsettled(report reporter) {
	envs := s.everything()
	s.converged(envs, report)
	s.reality(envs, report)
	s.intent(envs, report)
	s.lifetimes(envs, report)
	s.mergedStay(envs, report, true)
	s.oneCopy(envs, report, true)
	s.tested(envs, report)
	s.reports(envs, report)
	s.silent(envs, report)
	s.nothingLeft(envs, report)
	s.savedComplete(envs, report)
}

func (s *Sim) converged(envs []core.Environment, report reporter) {
	for _, e := range envs {
		reason := core.Reason("")
		if e.Problem != nil {
			reason = e.Problem.Reason
		}
		l := s.links[e.Host]
		switch {
		case l != nil && l.host.Lost() && plan.Pinned(e) && reason != "":
			// Its data is on a host that is gone. It waits until somebody resets it.
		case e.MoveTo != "" && e.Goal == core.GoalRunning:
			report("Convergence", "%s is on %s and does not get to %s", e.Name, e.Host, e.MoveTo)
		case e.Goal == core.GoalDestroyed:
			if e.State != core.StateDestroyed {
				report("Convergence", "the teardown of %s does not end: %s, %s", e.Name, e.State, reason)
			}
		case e.State == core.StateReady && e.Goal == core.GoalRunning, e.State == core.StateStopped && e.Goal == core.GoalStopped:
		case e.State == core.StateFailed && reason != "":
		case e.QueuedAt != nil && reason != "":
		default:
			report("Convergence", "%s stays %s with goal %s and reason %q", e.Name, e.State, e.Goal, reason)
		}
	}
}

func (s *Sim) projectsOf(id core.EnvID) map[core.HostID]reconcilertest.Project {
	out := map[core.HostID]reconcilertest.Project{}
	for host, l := range s.links {
		if l.host.Lost() {
			continue
		}
		for _, p := range l.host.Truth() {
			if p.Env == id {
				out[host] = p
			}
		}
	}
	return out
}

// heldBack reports an environment whose newest revision lacks a migration that
// its databases or the baseline have. By the design it keeps its last good
// revision until its person resets the data or updates the branch.
func (s *Sim) heldBack(e core.Environment) bool {
	return e.Problem != nil && (e.Problem.Reason == core.ReasonDataResetRequired || e.Problem.Reason == core.ReasonOverrideBehindBaseline) &&
		e.Applied.Revision > 0 && e.Applied.Revision < e.Revision
}

func (s *Sim) reality(envs []core.Environment, report reporter) {
	cat := s.w.Cat
	for _, e := range envs {
		if !isAlive(e) {
			continue
		}
		projects := s.projectsOf(e.ID)
		rev, ok := s.newest(e)
		var err error
		switch {
		case e.State == core.StateStopped:
			for host, p := range projects {
				for _, c := range p.Containers {
					if !c.Stopped {
						report("Stop keeps data", "%s is stopped, and %s runs on %s", e.Name, c.Service, host)
					}
				}
			}
			if e.Reserved != 0 {
				report("Stop keeps data", "%s is stopped and holds %d MiB", e.Name, e.Reserved/mib)
			}
			for dep := range e.Applied.Provisioned {
				if !s.tenant(dep, e.ID) && !s.w.Servers.Has(string(e.ID)+"/"+dep+"@"+string(e.Host)) {
					report("Stop keeps data", "%s is stopped and has nothing on %s any more", e.Name, dep)
				}
			}
		case e.State == core.StateReady && ok:
			p, there := projects[e.Host]
			if !there {
				report("Spec equals reality", "%s is ready and has no project on %s", e.Name, e.Host)
				continue
			}
			if s.heldBack(e) {
				if rev, err = s.w.Store.Revision(outside(), e.ID, e.Applied.Revision); err != nil {
					report("Spec equals reality", "%s is kept at revision %d, which the store does not have", e.Name, e.Applied.Revision)
					continue
				}
			}
			// The number on the host only counts upwards, to refuse what arrives
			// late: it is above the revision that runs while an environment is
			// kept back, and after a restore. The commits below say what runs.
			if p.Revision < rev.Number || e.Applied.Revision != rev.Number {
				report("Spec equals reality", "%s is ready and should run revision %d of %d, the host has %d and the store says %d is applied", e.Name, rev.Number, e.Revision, p.Revision, e.Applied.Revision)
			}
			running := map[string]core.Commit{}
			for _, c := range p.Containers {
				if !c.Stopped {
					running[c.Service] = c.Commit
				}
			}
			for name, d := range cat.Components {
				if d.Kind != core.KindService {
					continue
				}
				if got, ok := running[name]; !ok || got != rev.Components[name].Commit {
					report("Spec equals reality", "%s is ready, and %s runs %s, not %s as revision %d says",
						e.Name, name, s.describe(d.Repository, got), s.describe(d.Repository, rev.Components[name].Commit), rev.Number)
				}
				delete(running, name)
			}
			delete(running, core.GateService)
			for name := range running {
				if _, dependency := cat.Dependencies[name]; !dependency {
					report("Spec equals reality", "%s runs %s, which no revision asks for", e.Name, name)
				}
			}
			s.gmu.Lock()
			files := s.model.db[rev.Components["migrator"].Commit]
			s.gmu.Unlock()
			for mark := range s.w.Marks(e.ID) {
				if rest, ok := strings.CutPrefix(mark, reconcilertest.MarkMigration); ok {
					if path, hash, _ := strings.Cut(rest, "@"); files[path] != hash {
						report("Schema fits", "%s is ready with %s applied, which its migrator does not contain", e.Name, path)
					}
				}
			}
		}
	}
}

// intent compares the members of the environments with what the pull requests ask for.
func (s *Sim) intent(envs []core.Environment, report reporter) {
	in := map[core.PRKey][]core.Environment{}
	byName := map[string]core.Environment{}
	for _, e := range envs {
		if !isAlive(e) {
			continue
		}
		byName[e.Name] = e
		for _, member := range e.Layers.Members {
			if member.State == core.PROpen {
				in[member.PRKey] = append(in[member.PRKey], e)
			}
		}
	}
	names := func(envs []core.Environment) []string {
		var out []string
		for _, e := range envs {
			out = append(out, e.Name)
		}
		slices.Sort(out)
		return out
	}
	for _, p := range s.model.pulls {
		here := in[p.PRKey]
		if p.state != core.PROpen {
			// A conflicted environment keeps its state, and with it its list of members.
			if here = slices.DeleteFunc(slices.Clone(here), func(e core.Environment) bool { return e.Conflict != "" }); len(here) > 0 {
				report("No lost intent", "%s is %s and still an open member of %v", p.PRKey, p.state, names(here))
			}
			continue
		}
		wish, name := p.wants()
		// A conflicted environment keeps its list of members, so one who left it is
		// still listed there, and may be in the environment it asks for as well.
		stale := func(e core.Environment) bool { return e.Conflict != "" && !(wish == wishNamed && e.Name == name) }
		if rest := slices.DeleteFunc(slices.Clone(here), stale); len(rest) > 0 || wish != wishSome {
			here = rest
		}
		// Two pull requests of one repository cannot be in one environment.
		excused := false
		for _, q := range s.model.pulls {
			if q == p || q.state != core.PROpen {
				continue
			}
			qWish, qName := q.wants()
			rival := qWish == wishUnknown || qWish == wishNamed && qName == name || slices.ContainsFunc(in[q.PRKey], func(e core.Environment) bool { return e.Name == name })
			if q.Repo == p.Repo && wish == wishNamed && rival {
				excused = true
			}
		}
		target, exists := byName[name]
		// While two of one repository ask for a name that nobody has, there is no
		// environment for anybody.
		asking := map[core.RepoName]int{}
		for _, q := range s.model.pulls {
			if qWish, qName := q.wants(); q.state == core.PROpen && qWish == wishNamed && qName == name {
				asking[q.Repo]++
			}
		}
		for _, n := range asking {
			excused = excused || wish == wishNamed && !exists && n > 1
		}
		byCommand := p.tag == ""
		if wish == wishNamed && byCommand && target.ID != p.joined {
			wish = wishUnknown // the environment the join named is gone, so it may have been refused
		}
		switch {
		case wish == wishUnknown:
		case wish == wishNone:
			if len(here) > 0 {
				report("No lost intent", "%s asks for no environment and is in %v", p.PRKey, names(here))
			}
		case len(here) > 1:
			report("No lost intent", "%s is in %v at once", p.PRKey, names(here))
		case len(here) == 1 && (wish == wishSome || here[0].Name == name):
			if member := here[0].Layers.Members[p.PRKey.String()]; member.Head != p.head() && here[0].Conflict == "" {
				report("No lost intent", "%s is in %s at %s, and its newest commit is %s", p.PRKey, here[0].Name, s.describe(p.Repo, member.Head), s.describe(p.Repo, p.head()))
			}
		case excused, exists && target.Conflict != "":
		case len(here) == 1:
			report("No lost intent", "%s asks for %s and is in %s", p.PRKey, name, here[0].Name)
		case wish == wishSome:
			report("No lost intent", "%s asks for an environment and is in none", p.PRKey)
		default:
			report("No lost intent", "%s asks for %s and is not in it", p.PRKey, name)
		}
	}
}

// lifetimes finds environments that nothing keeps alive any more.
func (s *Sim) lifetimes(envs []core.Environment, report reporter) {
	now, grace := time.Now(), s.w.Config.Lifetime.Grace.D()+5*time.Minute
	for _, e := range envs {
		if !isAlive(e) || e.Name == core.MainEnvName {
			continue
		}
		open := slices.ContainsFunc(slices.Collect(maps.Values(e.Layers.Members)), func(m core.Member) bool { return m.State == core.PROpen })
		expired := e.ExpiresAt == nil || now.Sub(*e.ExpiresAt) > 5*time.Minute
		orphaned := e.OrphanedAt != nil && now.Sub(*e.OrphanedAt) > grace
		if !open && expired && (orphaned || e.OrphanedAt == nil && e.ExpiresAt != nil && len(e.Layers.Members) == 0) {
			report("Lifetime", "%s has no open pull request and no lifetime left, and is still there", e.Name)
		}
	}
}

// reports compares what bento wrote on the pull requests with the environments.
func (s *Sim) reports(envs []core.Environment, report reporter) {
	for _, e := range envs {
		if !isAlive(e) || e.Conflict != "" {
			continue
		}
		for _, member := range e.Layers.Members {
			p := s.model.find(member.PRKey)
			if p == nil || p.state != core.PROpen || member.State != core.PROpen {
				continue
			}
			pr, err := s.git.PullRequest(p.Repo, p.Number)
			if err != nil {
				s.t.Fatal(err)
			}
			want := fmt.Sprintf("%s is %s", e.Name, e.State)
			state := map[core.State]string{core.StateReady: "succeeded", core.StateStopped: "succeeded", core.StateFailed: "failed", core.StateDegraded: "failed"}[e.State]
			if state == "" {
				state = "pending"
			}
			switch last := pr.Status(core.StatusEnvironment); {
			case last.Description == want && last.State == state:
			case strings.HasPrefix(last.Description, e.Name+": ") && last.State == "failed": // a change that was refused
			default:
				report("Report agrees", "the status of %s says %q (%s), and %s is %s", p.PRKey, last.Description, last.State, e.Name, e.State)
			}
			if got, want := pr.Status(core.StatusTests).State, s.verdictOf(e); got != want {
				report("Report agrees", "the tests of %s are %q on the pull request, and the verdict on %s is %q", p.PRKey, got, e.Name, want)
			}
			var kept []string
			for _, c := range pr.Comments {
				if !c.Deleted && strings.HasSuffix(strings.TrimSpace(c.Text), reportSignature) {
					kept = append(kept, c.Text)
				}
			}
			switch {
			case len(kept) != 1:
				report("Report agrees", "%s has %d kept comments", p.PRKey, len(kept))
			case !strings.Contains(kept[0], "`"+e.Name+"`") || !strings.Contains(kept[0], "is **"+string(e.State)+"**"):
				report("Report agrees", "the kept comment of %s does not say that %s is %s", p.PRKey, e.Name, e.State)
			}
		}
	}
}

// silent finds a pull request that is in no environment and asks for none, and
// still shows the state of one.
func (s *Sim) silent(envs []core.Environment, report reporter) {
	member := map[core.PRKey]bool{}
	for _, e := range envs {
		for _, m := range e.Layers.Members {
			member[m.PRKey] = member[m.PRKey] || isAlive(e)
		}
	}
	for _, p := range s.model.pulls {
		pr, err := s.git.PullRequest(p.Repo, p.Number)
		if err != nil {
			s.t.Fatal(err)
		}
		if p.state != core.PROpen && !member[p.PRKey] && s.model.restoredAt.IsZero() && pr.Status(core.StatusTests).State == string(core.StatusPending) {
			report("Report agrees", "%s is %s, and its tests stay pending", p.PRKey, p.state)
		}
		if wish, _ := p.wants(); wish != wishNone || member[p.PRKey] {
			continue
		}
		if last := pr.Status(core.StatusEnvironment); stateOfOne.MatchString(last.Description) {
			report("Report agrees", "the status of %s says %q (%s), and it is in no environment", p.PRKey, last.Description, last.State)
		}
	}
}

var stateOfOne = regexp.MustCompile(`^\S+ is \S+$`)

func (s *Sim) nothingLeft(envs []core.Environment, report reporter) {
	for _, e := range envs {
		if e.State != core.StateDestroyed {
			continue
		}
		for _, name := range s.w.Servers.Servers() {
			env, _, host, own := owner(name)
			if own && env == e.ID {
				if l := s.links[host]; l.host.Lost() || !l.reachable() || l.wasAway(e.CreatedAt) {
					continue // as for the projects below
				}
			}
			if own && env == e.ID || !own && s.tenant(name, e.ID) {
				report("Destroy leaves nothing", "%s is destroyed and still has something on the server %s", e.Name, strings.TrimPrefix(name, string(e.ID)+"/"))
			}
		}
		for host := range s.projectsOf(e.ID) {
			// A host that was away for long was given up, and the sweep cleans it.
			if l := s.links[host]; l.reachable() && !l.wasAway(e.CreatedAt) {
				report("Destroy leaves nothing", "%s is destroyed and still has a project on %s", e.Name, host)
			}
		}
	}
}

// savedComplete: what counts as saved is there.
func (s *Sim) savedComplete(envs []core.Environment, report reporter) {
	all, err := s.w.Store.AllSavedData(outside())
	if err != nil {
		report("Saved data is there", "it cannot be read: %v", err)
	}
	for _, d := range all {
		if !d.Ready {
			continue
		}
		if _, own := d.Volumes["postgres"]; own {
			blob, err := s.w.Blobs.Get(outside(), core.VolumeKey(d.ID, "postgres"))
			if err != nil {
				report("Saved data is there", "%s counts as saved and has no volume: %v", d.Name, err)
				continue
			}
			blob.Close()
		} else if !s.tenant("postgres", d.ID) {
			report("Saved data is there", "%s counts as saved and has no databases", d.Name)
		}
	}
	for _, e := range envs {
		if isAlive(e) && e.Goal == core.GoalRunning && e.State == core.StateReady && e.Saving != "" {
			report("Saved data is there", "%s is ready and still saves its data", e.Name)
		}
	}
}

// orphans looks for what belongs to no living environment.
func (s *Sim) orphans(report reporter) {
	alive := map[core.EnvID]core.Environment{}
	for _, e := range s.everything() {
		if isAlive(e) {
			alive[e.ID] = e
		}
	}
	saved := map[core.EnvID]bool{}
	all, err := s.w.Store.AllSavedData(outside())
	if err != nil {
		report("No orphans", "the saved data cannot be read: %v", err)
	}
	for _, d := range all {
		saved[d.ID] = true
	}
	naming := s.w.Config.Naming()
	for host, l := range s.links {
		if l.host.Lost() {
			continue
		}
		for _, p := range l.host.Truth() {
			id, ok := naming.ParseID(p.Name)
			if !ok {
				continue
			}
			e, living := alive[id]
			switch {
			case !living:
				report("No orphans", "a project of an environment that does not exist is left on %s", host)
			case e.Host != host && e.State != core.StateStopped:
				report("No orphans", "a project of %s is left on %s, and it lives on %q", e.Name, host, e.Host)
			}
		}
	}
	for _, name := range s.w.Servers.Servers() {
		if id, dep, host, own := owner(name); own {
			switch e, living := alive[id]; {
			case s.links[host].host.Lost():
			case !living:
				report("No orphans", "a dedicated %s of an environment that does not exist is left on %s", dep, host)
			case e.Host != host:
				report("No orphans", "a dedicated %s of %s is left on %s, and it lives on %q", dep, e.Name, host, e.Host)
			}
			continue
		}
		for _, t := range s.w.Servers.Server(name).Tenants() {
			if _, living := alive[t.Env]; !living && !saved[t.Env] {
				report("No orphans", "a tenant of an environment that does not exist is left on %s", name)
			}
		}
	}
}

// storeFile looks for sensitive values in the store as it is on disk. It also
// reads the whole log again, for values that were logged before the observer
// knew them.
func (s *Sim) storeFile() {
	if id, ok := s.seen.anyLeak(s.logs.String()); ok {
		s.violate("Secrets stay hidden", "the log of the control process holds a sensitive value of %s", s.nameOf(id))
	}
	path := filepath.Join(s.t.TempDir(), "final.db")
	if err := s.w.Store.Backup(outside(), path); err != nil {
		s.t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		s.t.Fatal(err)
	}
	if id, ok := s.seen.anyLeak(string(data)); ok {
		s.violate("Secrets stay hidden", "the store file holds a sensitive value of %s in plain text", s.nameOf(id))
	}
	// What went to the bucket: logs, reports and snapshots.
	kept, err := s.w.Blobs.List(outside(), "")
	if err != nil {
		s.t.Fatal(err)
	}
	for _, b := range kept {
		r, err := s.w.Blobs.Get(outside(), b.Key)
		if err != nil {
			s.t.Fatal(err)
		}
		data, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			s.t.Fatal(err)
		}
		if id, ok := s.seen.anyLeak(string(data)); ok {
			s.violate("Secrets stay hidden", "the object %s in the bucket holds a sensitive value of %s in plain text", b.Key, s.nameOf(id))
		}
	}
}

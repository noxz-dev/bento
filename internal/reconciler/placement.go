package reconciler

import (
	"cmp"
	"context"
	"math"
	"slices"
	"strconv"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler/plan"
)

// demand is the memory an environment asks for.
type demand struct {
	reserve, limit int64
	// queued: it waits for room. An environment that has other work first does
	// not hold up those behind it.
	queued bool
}

type grant struct {
	host core.HostID
	demand
}

// load is one host with what the environments on it hold.
type load struct {
	id              core.HostID
	capacity        int64
	limitCapacity   int64
	reserved, limit int64
	// awake is the part of reserved that services may have taken by waking up,
	// for which nobody asked whether there was room.
	awake int64
	hot   bool // short of memory or CPU, whatever is reserved
}

func (l load) fits(d demand) bool {
	return l.reserved+d.reserve <= l.capacity && l.limit+d.limit <= l.limitCapacity
}

func (l load) empty() load { l.reserved, l.limit = 0, 0; return l }

// held is what e keeps from others now: its reservation without the services
// that sleep. A report that is late only makes it too large. held needs m.mu.
func (m *Manager) held(e core.Environment) int64 {
	held := e.Reserved
	if h := m.hosts[e.Host]; h != nil && len(e.Sleepers) > 0 {
		for _, c := range h.projects[e.ID].Containers {
			if c.State == core.Asleep {
				held -= e.Sleepers[c.Service]
			}
		}
	}
	return held
}

// restless is what is always awake of e.
func restless(e core.Environment) int64 {
	n := e.Reserved
	for _, part := range e.Sleepers {
		n -= part
	}
	return n
}

// stays reports whether e keeps its room on its host although it finds none for
// d. The same containers are only expected to use more, or others have woken up
// since. Neither is a reason to interrupt an environment that has its room.
func stays(hosts []load, e core.Environment, d demand) bool {
	return e.Reserved > 0 && d.limit <= e.Limits && slices.ContainsFunc(hosts, func(h load) bool {
		h.reserved -= h.awake
		return h.id == e.Host && h.fits(demand{reserve: restless(e), limit: e.Limits})
	})
}

// choose returns the host with the most free capacity that fits.
func choose(hosts []load, d demand) (core.HostID, bool) {
	fitting := slices.DeleteFunc(slices.Clone(hosts), func(l load) bool { return !l.fits(d) })
	if len(fitting) == 0 {
		return "", false
	}
	best := slices.MinFunc(fitting, func(a, b load) int {
		if a.hot != b.hot { // a busy host only gets what no other one takes
			if a.hot {
				return 1
			}
			return -1
		}
		return cmp.Or(cmp.Compare(b.capacity-b.reserved, a.capacity-a.reserved), cmp.Compare(a.id, b.id))
	})
	return best.id, true
}

func (m *Manager) capacity(h core.HostInfo) int64 {
	c := m.Config().Capacity
	free := h.MemoryTotal - int64(c.SystemReserve)
	if h.Platform {
		free -= int64(c.SharedServers)
	}
	return max(free, 0)
}

// usable lists the hosts that take environments, still empty.
func (m *Manager) usable() []load {
	overcommit := m.Config().Capacity.Overcommit
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []load
	for id, h := range m.hosts {
		if _, connected := m.Pool.Runner(id); !connected || h.Draining || h.lost() {
			continue
		}
		c := m.capacity(h.HostInfo)
		out = append(out, load{id: id, capacity: c, limitCapacity: int64(float64(c) * overcommit), hot: !h.hotSince.IsZero()})
	}
	slices.SortFunc(out, func(a, b load) int { return cmp.Compare(a.id, b.id) })
	return out
}

// loads adds what every environment but self holds. running counts those.
func (m *Manager) loads(envs []core.Environment, self core.EnvID) (hosts []load, running int) {
	hosts = m.usable()
	m.mu.Lock()
	defer m.mu.Unlock()
	add := func(id core.HostID, d demand, awake int64) {
		if i := slices.IndexFunc(hosts, func(l load) bool { return l.id == id }); i >= 0 {
			hosts[i].reserved += d.reserve
			hosts[i].limit += d.limit
			hosts[i].awake += awake
		}
	}
	for _, e := range envs {
		if e.ID == self {
			continue
		}
		g, moving := m.granted[e.ID]
		if moving {
			add(g.host, g.demand, 0)
		}
		if e.Reserved > 0 && (!moving || g.host != e.Host) {
			held := m.held(e)
			add(e.Host, demand{reserve: held, limit: e.Limits}, held-restless(e))
		}
		if moving || e.Reserved > 0 {
			running++
		}
	}
	return hosts, running
}

func (m *Manager) maxRunning() int {
	if n, err := strconv.Atoi(m.Config().Capacity.Max); err == nil {
		return n
	}
	return math.MaxInt
}

// reserve finds room for e. The room is held in memory until store or drop is
// called, so that credentials can be replaced before the placement is stored.
func (m *Manager) reserve(ctx context.Context, e core.Environment, d demand, l leaving) (*reservation, error) {
	release, err := core.Hold(ctx, m.placing)
	if err != nil {
		return nil, err
	}
	defer release()
	envs, err := m.Store.Environments(ctx, false)
	if err != nil {
		return nil, err
	}
	hosts, running := m.loads(envs, e.ID)
	usable := len(hosts)
	pinned := holdsData(e) && !m.canCarry(e)

	id, ok := l.to, false
	if l.to != "" {
		// It has its room already, so it passes nobody in the queue.
		ok = slices.ContainsFunc(hosts, func(h load) bool { return h.id == id && h.fits(d) })
	} else {
		id, ok = m.find(envs, hosts, running, e, d, l.now)
		if (!ok || id != e.Host) && !l.now && stays(hosts, e, d) {
			id, ok, d = e.Host, true, demand{reserve: e.Reserved, limit: e.Limits}
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !ok && l.to != "" {
		return nil, core.Errorf(core.ReasonNoCapacity, "host %s has no room for it or takes no environments", l.to)
	}
	if !ok {
		d.queued = true
		m.queue[e.ID] = d
		switch {
		case pinned && m.hosts[e.Host] == nil:
			return nil, core.Errorf(core.ReasonNoCapacity, "the environment keeps data on host %s, which was removed; reset the data to move it", e.Host)
		case pinned:
			return nil, core.Errorf(core.ReasonNoCapacity, "the environment keeps data on host %s, which cannot be reached or did not hand the data over; reset the data to start on another host", e.Host)
		}
		return nil, m.noRoom(usable, d)
	}
	delete(m.queue, e.ID)
	m.granted[e.ID] = grant{id, d}
	return &reservation{m: m, env: e.ID, grant: grant{id, d}}, nil
}

// find looks for a host that takes e now. leaves: its present one does not count.
func (m *Manager) find(envs []core.Environment, hosts []load, running int, e core.Environment, d demand, leaves bool) (core.HostID, bool) {
	if running >= m.maxRunning() || m.ahead(envs, hosts, e) {
		return "", false
	}
	if (e.Reserved > 0 || holdsData(e)) && !leaves && slices.ContainsFunc(hosts, func(l load) bool { return l.id == e.Host && l.fits(d) }) {
		return e.Host, true
	}
	if holdsData(e) && !m.canCarry(e) {
		return "", false
	}
	if leaves {
		hosts = slices.DeleteFunc(hosts, func(l load) bool { return l.id == e.Host })
	}
	return choose(hosts, d)
}

// noRoom says why nothing was found: no host takes environments, or all are full.
func (m *Manager) noRoom(usable int, d demand) error {
	if usable > 0 {
		return core.Errorf(core.ReasonNoCapacity, "no host has %d MiB free", d.reserve>>20)
	}
	for id, h := range m.hosts {
		if _, connected := m.Pool.Runner(id); connected && h.Draining {
			return core.Errorf(core.ReasonNoHost, "every connected host is draining and takes no environments")
		}
	}
	return core.Errorf(core.ReasonNoHost, "no host is connected")
}

// ahead reports whether an environment that queued earlier waits for the same room.
func (m *Manager) ahead(envs []core.Environment, hosts []load, self core.Environment) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, o := range envs {
		if o.ID == self.ID || o.QueuedAt == nil || o.Goal != core.GoalRunning {
			continue
		}
		if self.QueuedAt != nil && !before(o, self) {
			continue
		}
		d, asked := m.queue[o.ID]
		if !asked && (m.started.IsZero() || time.Since(m.started) < checkEvery) {
			return true // after a restart, the queue forms again before anyone passes it
		}
		if d.queued && slices.ContainsFunc(hosts, func(l load) bool { return l.empty().fits(d) }) {
			return true
		}
	}
	return false
}

// before orders the queue.
func before(a, b core.Environment) bool {
	return cmp.Or(a.QueuedAt.Compare(*b.QueuedAt), cmp.Compare(a.ID, b.ID)) < 0
}

// reservation is room that is granted but not stored.
type reservation struct {
	m   *Manager
	env core.EnvID
	grant
}

func (r *reservation) drop() {
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	delete(r.m.granted, r.env)
}

// store writes the placement. Room for containers that still run stays reserved.
func (r *reservation) store(ctx context.Context, run *run) error {
	release, err := core.Hold(ctx, r.m.placing)
	if err != nil {
		return err
	}
	defer release()
	defer r.drop()
	return run.record(ctx, func(e *core.Environment) []core.Event {
		if e.Host == r.host && e.Applied.StartedRev != 0 {
			e.Reserved, e.Limits = max(e.Reserved, r.reserve), max(e.Limits, r.limit)
			e.Sleepers = least(e.Sleepers, run.plan.Sleepers)
		} else {
			e.Reserved, e.Limits, e.Sleepers = r.reserve, r.limit, run.plan.Sleepers
		}
		moved := e.Host != r.host
		from := e.Host
		e.Host, e.QueuedAt = r.host, nil
		if !moved {
			return nil
		}
		if from != "" && run.move {
			now := time.Now()
			e.MoveTo, e.MovedAt = "", &now
		}
		if from != "" {
			return []core.Event{{Type: "move", Actor: actor, State: e.State, Step: core.StepPlace, Message: "Moved from host " + string(from) + " to " + string(r.host)}}
		}
		return []core.Event{{Type: "state", Actor: actor, State: e.State, Step: core.StepPlace, Message: "Placed on host " + string(r.host)}}
	})
}

// least keeps of two versions what both give back at least.
func least(a, b map[string]int64) map[string]int64 {
	out := map[string]int64{}
	for name, n := range a {
		if m := min(n, b[name]); m > 0 {
			out[name] = m
		}
	}
	return out
}

// unqueue notes that an environment does not wait for room now.
func (m *Manager) unqueue(id core.EnvID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.queue[id] = demand{}
}

// capacityChanged lets the queue try again.
func (m *Manager) capacityChanged() {
	m.pokeAll(func(id core.EnvID) bool { return m.queue[id].queued })
}

// makeRoom stops idle environments, the longest unused first, when that gives
// the environment at the head of the queue a place. When it does not, moving one
// that is not idle may.
func (m *Manager) makeRoom(ctx context.Context, self core.Environment, d demand) error {
	release, err := core.Hold(ctx, m.placing)
	if err != nil {
		return err
	}
	defer release()
	envs, err := m.Store.Environments(ctx, false)
	if err != nil {
		return err
	}
	hosts, running := m.loads(envs, self.ID)
	if m.ahead(envs, hosts, self) {
		return nil
	}
	held := map[core.EnvID]int64{}
	m.mu.Lock()
	for _, e := range envs {
		held[e.ID] = m.held(e)
	}
	m.mu.Unlock()
	var victims []core.Environment
	for _, h := range hosts {
		chosen := []core.Environment{}
		left := running
		free := func(e core.Environment) {
			if e.Host == h.id {
				h.reserved -= held[e.ID]
				h.limit -= e.Limits
			}
			left--
		}
		var idle []core.Environment
		for _, e := range envs {
			switch {
			case e.ID == self.ID || e.Reserved == 0:
			case e.Goal != core.GoalRunning:
				free(e) // on its way out
			case m.idle(e):
				idle = append(idle, e)
			}
		}
		slices.SortFunc(idle, func(a, b core.Environment) int { return a.LastUsed.Compare(b.LastUsed) })
		fits := func() bool { return h.fits(d) && left < m.maxRunning() }
		for _, e := range idle {
			if fits() {
				break
			}
			if e.Host == h.id || left >= m.maxRunning() {
				free(e)
				chosen = append(chosen, e)
			}
		}
		if fits() && (victims == nil || len(chosen) < len(victims)) {
			victims = chosen
		}
	}
	if victims == nil && running < m.maxRunning() {
		return m.shift(ctx, envs, hosts, self, d)
	}
	for _, v := range victims {
		_, err := m.Store.UpdateEnvironment(ctx, v.ID, func(e *core.Environment) (*core.Revision, []core.Event, error) {
			if e.Goal != core.GoalRunning || !m.idle(*e) {
				return nil, nil, core.ErrNoChange
			}
			e.Goal, e.Asleep, e.Problem = core.GoalStopped, true, nil
			return nil, []core.Event{{Type: "action", Actor: actor, Message: "Stopped because it is idle and " + self.Name + " needs the memory"}}, nil
		})
		if err != nil {
			return err
		}
		m.Notify(v.ID)
	}
	return nil
}

// idle: unused for longer than its own policy allows, and nothing in progress.
func (m *Manager) idle(e core.Environment) bool {
	limit := e.Layers.Policy.IdleStopAfter.D()
	return e.Name != core.MainEnvName && e.State.Settled() && limit > 0 && time.Since(e.LastUsed) >= limit &&
		!plan.ResetPending(e) && !m.JobRunning(e.ID)
}

// JobRunning reports whether an on-demand job runs in the environment that
// somebody started. An automatic one gives way and keeps nobody waiting.
func (m *Manager) JobRunning(id core.EnvID) bool {
	m.mu.Lock()
	w := m.workers[id]
	m.mu.Unlock()
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.asked()
}

// WouldQueue gives the reason why an environment of this size would have to wait
// now, or none.
func (m *Manager) WouldQueue(ctx context.Context, e core.Environment, reserve, limit int64) (core.Reason, error) {
	envs, err := m.Store.Environments(ctx, false)
	if err != nil {
		return "", err
	}
	hosts, running := m.loads(envs, e.ID)
	if len(hosts) == 0 {
		return core.ReasonNoHost, nil
	}
	d := demand{reserve: reserve, limit: limit}
	if _, ok := m.find(envs, hosts, running, e, d, false); !ok && !stays(hosts, e, d) {
		return core.ReasonNoCapacity, nil
	}
	return "", nil
}

// Destination checks the host that somebody chose for an environment that runs,
// or picks the one with the most room.
func (m *Manager) Destination(ctx context.Context, e core.Environment, to core.HostID) (core.HostID, error) {
	envs, err := m.Store.Environments(ctx, false)
	if err != nil {
		return "", err
	}
	all, _ := m.loads(envs, e.ID)
	d := demand{reserve: e.Reserved, limit: e.Limits}
	others := slices.DeleteFunc(all, func(l load) bool { return l.id == e.Host })
	m.mu.Lock()
	_, known := m.hosts[to]
	m.mu.Unlock()
	at := slices.IndexFunc(others, func(l load) bool { return l.id == to })
	switch {
	case to == "" && len(others) == 0:
		return "", core.Errorf(core.ReasonNoHost, "no other host takes environments")
	case to == "":
		id, ok := choose(others, d)
		if !ok {
			return "", core.Errorf(core.ReasonNoCapacity, "no other host has %d MiB free", d.reserve>>20)
		}
		return id, nil
	case !known:
		return "", core.Errorf(core.ReasonNotFound, "host %s does not exist", to)
	case to == e.Host:
		return "", core.Errorf(core.ReasonConflict, "%s is on host %s already", e.Name, to)
	case at < 0:
		return "", core.Errorf(core.ReasonNoHost, "host %s takes no environments now", to)
	case !others[at].fits(d):
		return "", core.Errorf(core.ReasonNoCapacity, "host %s does not have %d MiB free", to, d.reserve>>20)
	}
	return to, nil
}

// leaving is whether an environment goes to another host now, and to which: ""
// for any that has room.
type leaving struct {
	now bool
	to  core.HostID
}

// mustLeave decides whether an environment goes to another host: its host is
// lost, it was asked to move, or an admin drains its host. One environment at a
// time leaves draining hosts.
func (m *Manager) mustLeave(ctx context.Context, e core.Environment) (leaving, error) {
	stay := leaving{}
	if e.Host == "" || e.Reserved == 0 {
		return stay, nil
	}
	others := slices.DeleteFunc(m.usable(), func(l load) bool { return l.id == e.Host })
	if e.MoveTo != "" && !m.lost(e.Host) {
		return m.asked(ctx, e, others)
	}
	if len(others) == 0 {
		return stay, nil // it waits until its host returns
	}
	if m.lost(e.Host) {
		return leaving{now: !holdsData(e)}, nil // its data may come back with the host
	}
	m.mu.Lock()
	h := m.hosts[e.Host]
	turn := h != nil && h.Draining && (m.draining == "" || m.draining == e.ID)
	if turn {
		m.draining = e.ID
	}
	m.mu.Unlock()
	if !turn {
		return stay, nil
	}
	envs, err := m.Store.Environments(ctx, false)
	if err != nil {
		return stay, err
	}
	hosts, running := m.loads(envs, e.ID)
	// The same question as in reserve: one that leaves only to be refused there
	// gives the turn to the next one, which does the same, without end.
	_, room := m.find(envs, hosts, running, e, demand{reserve: e.Reserved, limit: e.Limits}, true)
	if !room {
		m.leftDraining(e.ID)
	}
	return leaving{now: room}, nil
}

// asked decides about an environment with MoveTo. Without a chance the wish is
// dropped at once, so that nothing about the environment changes.
func (m *Manager) asked(ctx context.Context, e core.Environment, others []load) (leaving, error) {
	envs, err := m.Store.Environments(ctx, false)
	if err != nil {
		return leaving{}, err
	}
	hosts, _ := m.loads(envs, e.ID)
	var why string
	switch at := slices.IndexFunc(hosts, func(l load) bool { return l.id == e.MoveTo }); {
	case e.MoveTo == e.Host:
		why = "it is there already"
	case !slices.ContainsFunc(others, func(l load) bool { return l.id == e.MoveTo }) || at < 0:
		why = "host " + string(e.MoveTo) + " takes no environments now"
	case !hosts[at].fits(demand{reserve: e.Reserved, limit: e.Limits}):
		why = "host " + string(e.MoveTo) + " has no room any more"
	default:
		// With the host away for a moment, the worker looks again when it is back.
		_, connected := m.Pool.Runner(e.Host)
		return leaving{now: connected, to: e.MoveTo}, nil
	}
	return leaving{}, m.dropMove(ctx, e.ID, e.MoveTo, why)
}

// dropMove forgets a wish to move. The event says why.
func (m *Manager) dropMove(ctx context.Context, id core.EnvID, to core.HostID, why string) error {
	_, err := m.Store.UpdateEnvironment(ctx, id, func(e *core.Environment) (*core.Revision, []core.Event, error) {
		if e.MoveTo != to {
			return nil, nil, core.ErrNoChange
		}
		e.MoveTo = ""
		return nil, []core.Event{{Type: "move", Actor: actor, State: e.State, Step: core.StepPlace, Message: "Stays on host " + string(e.Host) + ": " + why}}, nil
	})
	return err
}

// leftDraining gives the turn back and reports whether e had it.
func (m *Manager) leftDraining(id core.EnvID) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.draining != id {
		return false
	}
	m.draining = ""
	return true
}

// nextDraining gives the turn back and wakes the environments that still are on
// draining hosts.
func (m *Manager) nextDraining(done core.EnvID) {
	if m.leftDraining(done) {
		m.pokeAll(func(id core.EnvID) bool {
			h := m.hosts[m.workers[id].host]
			return h != nil && h.Draining && id != done
		})
	}
}

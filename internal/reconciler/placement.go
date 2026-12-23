package reconciler

import (
	"cmp"
	"context"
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
}

func (l load) fits(d demand) bool {
	return l.reserved+d.reserve <= l.capacity && l.limit+d.limit <= l.limitCapacity
}

func (l load) empty() load { l.reserved, l.limit = 0, 0; return l }

// choose returns the host with the most free capacity that fits.
func choose(hosts []load, d demand) (core.HostID, bool) {
	fitting := slices.DeleteFunc(slices.Clone(hosts), func(l load) bool { return !l.fits(d) })
	if len(fitting) == 0 {
		return "", false
	}
	best := slices.MinFunc(fitting, func(a, b load) int {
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
		out = append(out, load{id: id, capacity: c, limitCapacity: int64(float64(c) * overcommit)})
	}
	slices.SortFunc(out, func(a, b load) int { return cmp.Compare(a.id, b.id) })
	return out
}

// loads adds what every environment but self holds. running counts those.
func (m *Manager) loads(envs []core.Environment, self core.EnvID) (hosts []load, running int) {
	hosts = m.usable()
	m.mu.Lock()
	defer m.mu.Unlock()
	add := func(id core.HostID, d demand) {
		if i := slices.IndexFunc(hosts, func(l load) bool { return l.id == id }); i >= 0 {
			hosts[i].reserved += d.reserve
			hosts[i].limit += d.limit
		}
	}
	for _, e := range envs {
		if e.ID == self {
			continue
		}
		g, moving := m.granted[e.ID]
		if moving {
			add(g.host, g.demand)
		}
		if e.Reserved > 0 && (!moving || g.host != e.Host) {
			add(e.Host, demand{reserve: e.Reserved, limit: e.Limits})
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
	return int(^uint(0) >> 1)
}

// reserve finds room for e. The room is held in memory until store or drop is
// called, so that credentials can be replaced before the placement is stored.
func (m *Manager) reserve(ctx context.Context, e core.Environment, d demand, move bool) (*reservation, error) {
	release, err := hold(ctx, m.placing)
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
	stays := e.Reserved > 0 && !move
	pinned := plan.Pinned(e) && !plan.ResetPending(e) && e.Host != ""

	id, ok := e.Host, false
	if !m.ahead(envs, hosts, e) && running < m.maxRunning() {
		if stays || pinned {
			ok = slices.ContainsFunc(hosts, func(l load) bool { return l.id == e.Host && l.fits(d) })
		}
		if !ok && !pinned {
			if move {
				hosts = slices.DeleteFunc(hosts, func(l load) bool { return l.id == e.Host })
			}
			id, ok = choose(hosts, d)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !ok {
		d.queued = true
		m.queue[e.ID] = d
		switch {
		case pinned && m.hosts[e.Host] == nil:
			return nil, core.Errorf(core.ReasonNoCapacity, "the environment keeps data on host %s, which was removed; reset the data to move it", e.Host)
		case pinned:
			return nil, core.Errorf(core.ReasonNoCapacity, "the environment keeps data on host %s, which has no room or takes no environments; reset the data to move it", e.Host)
		}
		return nil, m.noRoom(usable, d)
	}
	delete(m.queue, e.ID)
	m.granted[e.ID] = grant{id, d}
	return &reservation{m: m, env: e.ID, grant: grant{id, d}}, nil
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
		if !asked && time.Since(m.started) < checkEvery {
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
	release, err := hold(ctx, r.m.placing)
	if err != nil {
		return err
	}
	defer release()
	defer r.drop()
	return run.record(ctx, func(e *core.Environment) []core.Event {
		if e.Host == r.host && e.Applied.StartedRev != 0 {
			e.Reserved, e.Limits = max(e.Reserved, r.reserve), max(e.Limits, r.limit)
		} else {
			e.Reserved, e.Limits = r.reserve, r.limit
		}
		moved := e.Host != r.host
		e.Host, e.QueuedAt = r.host, nil
		if !moved {
			return nil
		}
		return []core.Event{{Type: "state", Actor: actor, State: e.State, Step: core.StepPlace, Message: "Placed on host " + string(r.host)}}
	})
}

// unqueue notes that an environment does not wait for room now.
func (m *Manager) unqueue(id core.EnvID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d, ok := m.queue[id]; ok && d.queued {
		m.queue[id] = demand{}
	} else if !ok {
		m.queue[id] = demand{}
	}
}

// capacityChanged lets the queue try again.
func (m *Manager) capacityChanged() {
	m.pokeAll(func(id core.EnvID) bool { return m.queue[id].queued })
}

// makeRoom stops idle environments, the longest unused first, when that gives
// the environment at the head of the queue a place.
func (m *Manager) makeRoom(ctx context.Context, self core.Environment, d demand) error {
	release, err := hold(ctx, m.placing)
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
	var victims []core.Environment
	for _, h := range hosts {
		var chosen []core.Environment
		left := running
		free := func(e core.Environment) {
			if e.Host == h.id {
				h.reserved -= e.Reserved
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
			victims = append([]core.Environment{}, chosen...)
		}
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
		!plan.ResetPending(e) && !m.jobsRunning(e.ID)
}

func (m *Manager) jobsRunning(id core.EnvID) bool {
	m.mu.Lock()
	w := m.workers[id]
	m.mu.Unlock()
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.jobs) > 0
}

// JobRunning reports whether an on-demand job runs in the environment.
func (m *Manager) JobRunning(id core.EnvID) bool { return m.jobsRunning(id) }

// WouldQueue gives the reason why an environment of this size would have to wait
// now, or none.
func (m *Manager) WouldQueue(ctx context.Context, e core.Environment, reserve, limit int64) (core.Reason, error) {
	envs, err := m.Store.Environments(ctx, false)
	if err != nil {
		return "", err
	}
	hosts, running := m.loads(envs, e.ID)
	_, ok := choose(hosts, demand{reserve: reserve, limit: limit})
	switch {
	case len(hosts) == 0:
		return core.ReasonNoHost, nil
	case !ok || running >= m.maxRunning() || m.ahead(envs, hosts, e):
		return core.ReasonNoCapacity, nil
	}
	return "", nil
}

// mustLeave decides whether an environment has to go to another host: its host
// is lost, or an admin drains it. One environment at a time leaves draining hosts.
func (m *Manager) mustLeave(ctx context.Context, e core.Environment) (bool, error) {
	if e.Host == "" || e.Reserved == 0 || (plan.Pinned(e) && !plan.ResetPending(e)) {
		return false, nil
	}
	others := slices.DeleteFunc(m.usable(), func(l load) bool { return l.id == e.Host })
	if len(others) == 0 {
		return false, nil // it waits until its host returns
	}
	if m.lost(e.Host) {
		return true, nil
	}
	m.mu.Lock()
	h := m.hosts[e.Host]
	turn := h != nil && h.Draining && (m.draining == "" || m.draining == e.ID)
	if turn {
		m.draining = e.ID
	}
	m.mu.Unlock()
	if !turn {
		return false, nil
	}
	envs, err := m.Store.Environments(ctx, false)
	if err != nil {
		return false, err
	}
	hosts, _ := m.loads(envs, e.ID)
	hosts = slices.DeleteFunc(hosts, func(l load) bool { return l.id == e.Host })
	_, room := choose(hosts, demand{reserve: e.Reserved, limit: e.Limits})
	if !room {
		m.leftDraining(e.ID)
	}
	return room, nil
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

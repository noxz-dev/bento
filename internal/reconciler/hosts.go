package reconciler

import (
	"cmp"
	"context"
	"slices"
	"time"

	"bento/internal/core"
)

const (
	hostsEvery     = 10 * time.Second
	heartbeatSaved = 30 * time.Second // heartbeats reach the store no more often than this
)

// host is a runner as this process knows it. The manager is the only writer of
// host records in the store.
type host struct {
	core.Host
	// seen is the last sign of life, or the start of this process: time in which
	// nobody listened does not count towards losing a host.
	seen     time.Time
	saved    time.Time
	hotSince time.Time // when it became short of memory or CPU; zero when it is not
	gone     bool      // seen as lost by watchHosts
	reported time.Time
	projects map[core.EnvID]core.ProjectState // of the newest state report
}

func (h *host) lost() bool { return time.Since(h.seen) >= hostLost }

// lost also covers a host that was removed.
func (m *Manager) lost(id core.HostID) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.hosts[id]
	return h == nil || h.lost()
}

func (m *Manager) runner(id core.HostID) (core.Runner, error) {
	if id == "" {
		return nil, core.Errorf(core.ReasonRunnerUnavailable, "the environment has no host yet")
	}
	r, ok := m.Pool.Runner(id)
	if !ok {
		return nil, core.Errorf(core.ReasonRunnerUnavailable, "host %s is not connected", id)
	}
	return r, nil
}

// ---- core.RunnerEvents ------------------------------------------------------

func (m *Manager) HostConnected(i core.HostInfo) {
	m.hostUpdate(i.ID, true, func(h *host) {
		h.HostInfo, h.Connected, h.LastHeartbeat, h.seen = i, true, time.Now(), time.Now()
	})
	m.pokeHost(i.ID)
	m.capacityChanged()
}

func (m *Manager) HostHeartbeat(i core.HostInfo) {
	m.hostUpdate(i.ID, false, func(h *host) {
		h.HostInfo, h.Connected, h.LastHeartbeat, h.seen = i, true, time.Now(), time.Now()
	})
}

func (m *Manager) HostDisconnected(id core.HostID) {
	m.hostUpdate(id, true, func(h *host) { h.Connected = false })
}

func (m *Manager) StateReported(r core.StateReport) {
	now := map[core.EnvID]core.ProjectState{}
	for _, p := range r.Projects {
		if p.Env != "" {
			now[p.Env] = p
		}
	}
	var changed []core.EnvID
	m.mu.Lock()
	if h := m.hosts[r.Host]; h != nil {
		for id, p := range now {
			if before, ok := h.projects[id]; !ok || !sameContainers(before, p) {
				changed = append(changed, id)
			}
		}
		for id := range h.projects {
			if _, ok := now[id]; !ok {
				changed = append(changed, id)
			}
		}
		h.projects, h.reported, h.seen = now, time.Now(), time.Now()
	}
	m.mu.Unlock()
	for _, id := range changed {
		m.Notify(id)
	}
}

func sameContainers(a, b core.ProjectState) bool {
	return slices.EqualFunc(a.Containers, b.Containers, func(x, y core.ContainerState) bool {
		sameStart := x.StartedAt.Equal(y.StartedAt)
		x.MemoryBytes, x.CPU, x.StartedAt = y.MemoryBytes, y.CPU, y.StartedAt
		return sameStart && x == y
	})
}

// ---- host records -----------------------------------------------------------

// hostUpdate changes the record in memory and writes it. Heartbeats alone are
// written now and then.
func (m *Manager) hostUpdate(id core.HostID, write bool, change func(*host)) {
	m.mu.Lock()
	ctx := m.ctx
	h := m.hosts[id]
	if h == nil {
		h = &host{Host: core.Host{JoinedAt: time.Now()}, seen: time.Now()}
		h.ID = id
		m.hosts[id] = h
		write = true
	}
	change(h)
	h.feel()
	if h.gone && !h.lost() {
		h.gone = false
	}
	write = write || time.Since(h.saved) >= heartbeatSaved
	m.mu.Unlock()
	if !write || ctx == nil {
		return
	}
	if err := m.saveHost(ctx, id); err != nil && ctx.Err() == nil {
		m.Log.Error("save host", "host", id, "error", err)
	}
}

// saveHost writes the newest record. The lock keeps an older one from landing later.
func (m *Manager) saveHost(ctx context.Context, id core.HostID) error {
	release, err := hold(ctx, m.saving)
	if err != nil {
		return err
	}
	defer release()
	m.mu.Lock()
	h := m.hosts[id]
	if h == nil {
		m.mu.Unlock()
		return nil
	}
	h.saved = time.Now()
	record := h.Host
	m.mu.Unlock()
	return m.Store.SaveHost(ctx, record)
}

// SetDraining starts or ends the drain of a host.
func (m *Manager) SetDraining(ctx context.Context, id core.HostID, drain bool) error {
	m.mu.Lock()
	h, reading := m.hosts[id], m.ctx == nil
	if h != nil {
		h.Draining = drain
	}
	m.mu.Unlock()
	if h == nil && reading { // the API answers before Run has read the hosts
		return core.Errorf(core.ReasonRunnerUnavailable, "host %s is not known yet, because the control service is starting", id)
	}
	if h == nil {
		return core.Errorf(core.ReasonNotFound, "host %s does not exist", id)
	}
	if err := m.saveHost(ctx, id); err != nil {
		return err
	}
	m.pokeHost(id)
	m.capacityChanged()
	return nil
}

// ForgetHost removes a host. Its environments are treated like those of a lost host.
func (m *Manager) ForgetHost(ctx context.Context, id core.HostID) error {
	release, err := hold(ctx, m.saving)
	if err != nil {
		return err
	}
	defer release()
	if err := m.Store.DeleteHost(ctx, id); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.hosts, id)
	m.mu.Unlock()
	m.pokeAll(nil)
	return nil
}

// watchHosts reacts to hosts that became lost.
func (m *Manager) watchHosts(ctx context.Context) {
	t := time.NewTicker(hostsEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		var lost []core.HostID
		m.mu.Lock()
		for id, h := range m.hosts {
			if h.lost() && !h.gone {
				h.gone = true
				lost = append(lost, id)
			}
		}
		m.mu.Unlock()
		for _, id := range lost {
			m.Log.Warn("host lost", "host", id)
			m.pokeHost(id)
		}
		m.lastPass.Store(time.Now().UnixNano())
	}
}

// pokeHost wakes the environments that are placed on a host or seen there.
func (m *Manager) pokeHost(id core.HostID) {
	m.pokeAll(func(env core.EnvID) bool {
		w := m.workers[env] // pokeAll holds the lock
		if w.host == id {
			return true
		}
		h := m.hosts[id]
		if h == nil {
			return false
		}
		_, seen := h.projects[env]
		return seen
	})
}

// strays lists the hosts that run a copy of an environment although it is not
// placed there: a host that was cut off and came back.
func (m *Manager) strays(e core.Environment) []core.HostID {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []core.HostID
	for id, h := range m.hosts {
		if _, seen := h.projects[e.ID]; seen && (id != e.Host || e.State == core.StateDestroyed) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// whereabouts is the host that has the environment's project: the one in the
// store if it can be true, else another one that reports it. known is false
// while a host may still turn up with it, also one that joined after the snapshot.
func (m *Manager) whereabouts(e core.Environment) (at core.HostID, known bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	silent := time.Since(m.started) < hostLost
	var found []core.HostID
	for id, h := range m.hosts {
		if h.reported.IsZero() {
			silent = silent || !h.lost()
		} else if _, has := h.projects[e.ID]; has && !(id != e.Host && h.lost()) {
			found = append(found, id)
		}
	}
	slices.Sort(found)
	switch home := m.hosts[e.Host]; {
	case slices.Contains(found, e.Host):
		return e.Host, true
	case len(found) > 0 && (home == nil || home.lost() || !home.reported.IsZero()):
		return found[0], true
	}
	return e.Host, !silent
}

// outOfSight reports whether a host is lost, which may run anything.
func (m *Manager) outOfSight() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, h := range m.hosts {
		if h.lost() {
			return true
		}
	}
	return false
}

func (m *Manager) removedStray(id core.HostID, env core.EnvID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if h := m.hosts[id]; h != nil {
		delete(h.projects, env)
	}
}

// observed is the newest report about an environment from its host. known is
// false when the host has not reported since the given time.
func (m *Manager) observed(e core.Environment, since time.Time) (p core.ProjectState, present, known bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.hosts[e.Host]
	if h == nil || h.reported.IsZero() || !h.reported.After(since) {
		return p, false, false
	}
	p, present = h.projects[e.ID]
	return p, present, true
}

// saw replaces what the newest report said about one environment by a later
// answer of its host. Otherwise a report from the middle of a start would make
// an environment degraded that has just become ready.
func (m *Manager) saw(host core.HostID, p core.ProjectState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if h := m.hosts[host]; h != nil && h.projects != nil {
		h.projects[p.Env] = p
	}
}

// Hosts returns every host with its capacity and what is reserved on it.
func (m *Manager) Hosts(ctx context.Context) ([]core.HostView, error) {
	envs, err := m.Store.Environments(ctx, false)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	views := map[core.HostID]*core.HostView{}
	for id, h := range m.hosts {
		views[id] = &core.HostView{Host: h.Host, Capacity: m.capacity(h.HostInfo), Environments: []string{}}
		if !h.hotSince.IsZero() && !h.lost() {
			views[id].HotSince = new(h.hotSince)
		}
	}
	m.mu.Unlock()
	for _, e := range envs {
		if v := views[e.Host]; v != nil && e.Reserved > 0 {
			v.Reserved += e.Reserved
			v.Limits += e.Limits
			v.Environments = append(v.Environments, e.Name)
		}
	}
	out := make([]core.HostView, 0, len(views))
	for _, v := range views {
		out = append(out, *v)
	}
	slices.SortFunc(out, func(a, b core.HostView) int { return cmp.Compare(a.ID, b.ID) })
	return out, nil
}

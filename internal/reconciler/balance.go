package reconciler

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler/plan"
)

const (
	balanceEvery = 30 * time.Second
	// A host is hot from hotAt on, and until it is below coolAt: a value that
	// swings around one limit would never last.
	hotAt  = 0.90
	coolAt = 0.80
	// targetAt is how full a move may make another host.
	targetAt = 0.75
	// worthIt is the least part of a host that a move has to free.
	worthIt = 0.05
	// hotFor is how long a host has to be hot, how long after a move or a start of
	// this process its effect is awaited, and how long nobody used what moves.
	hotFor = 5 * time.Minute
	// hotForUsed is how long a host has to be hot before somebody is interrupted.
	hotForUsed = 15 * time.Minute
	movesEvery = time.Hour // per environment
)

// strain is how much of a host is in use, each from 0 to 1.
type strain struct{ memory, cpu float64 }

func strainOf(h core.HostInfo) strain {
	s := strain{cpu: h.CPUUsed}
	if h.MemoryTotal > 0 {
		s.memory = float64(h.MemoryUsed) / float64(h.MemoryTotal)
	}
	return s
}

func (s strain) worst() float64 { return max(s.memory, s.cpu) }

// feel notes since when the host is short of memory or CPU.
func (h *host) feel() {
	switch worst := strainOf(h.HostInfo).worst(); {
	case worst >= hotAt && h.hotSince.IsZero():
		h.hotSince = time.Now()
	case worst < coolAt:
		h.hotSince = time.Time{}
	}
}

// watchBalance moves environments away from hosts that stay hot.
func (m *Manager) watchBalance(ctx context.Context) {
	t := time.NewTicker(balanceEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := m.cool(ctx); err != nil && ctx.Err() == nil {
			m.Log.Error("balance the hosts", "error", err)
		}
	}
}

// movable: Bento may move it without being asked. One with data on its host
// stays, because the pause is as long as the copy takes.
func (m *Manager) movable(e core.Environment) bool {
	m.mu.Lock()
	_, stuck := m.stuck[e.ID]
	m.mu.Unlock()
	return e.Name != core.MainEnvName && e.Goal == core.GoalRunning && e.State == core.StateReady && e.Reserved > 0 &&
		e.Problem == nil && e.QueuedAt == nil && e.MoveTo == "" && e.Saving == "" &&
		(e.MovedAt == nil || time.Since(*e.MovedAt) >= movesEvery) &&
		!stuck && !plan.Pinned(e) && !plan.ResetPending(e) && plan.Settled(e, target(e)) && !m.JobRunning(e.ID)
}

// moving reports whether an environment is on its way, and when the last one arrived.
func moving(envs []core.Environment) (now bool, last time.Time) {
	for _, e := range envs {
		now = now || e.MoveTo != "" && e.Goal == core.GoalRunning && !exhausted(e)
		if e.MovedAt != nil && e.MovedAt.After(last) {
			last = *e.MovedAt
		}
	}
	return now, last
}

// use is what the containers of an environment took from its host lately.
func (h *host) use(id core.EnvID) (memory int64, cpu float64) {
	for _, c := range h.projects[id].Containers {
		memory += c.MemoryBytes
		cpu += c.CPU
	}
	return memory, cpu
}

// part is a use as a part of the host. A runner that does not tell its CPUs
// counts as one whose CPUs are free.
func (h *host) part(memory int64, cpu float64) strain {
	s := strain{}
	if h.MemoryTotal > 0 {
		s.memory = float64(memory) / float64(h.MemoryTotal)
	}
	if h.CPUs > 0 {
		s.cpu = cpu / float64(h.CPUs)
	}
	return s
}

// bears reports whether a host stays cool with this use on top.
func (h *host) bears(memory int64, cpu float64) bool {
	now, more := strainOf(h.HostInfo), h.part(memory, cpu)
	return h.hotSince.IsZero() && now.memory+more.memory < targetAt && now.cpu+more.cpu < targetAt
}

// cool asks one environment to leave the host that has been hot the longest.
func (m *Manager) cool(ctx context.Context) error {
	if !m.Config().Capacity.Balances() || time.Since(m.started) < hotFor {
		return nil
	}
	release, err := core.Hold(ctx, m.placing)
	if err != nil {
		return err
	}
	defer release()
	envs, err := m.Store.Environments(ctx, false)
	if err != nil {
		return err
	}
	if now, last := moving(envs); now || time.Since(last) < hotFor {
		return nil
	}
	hosts, _ := m.loads(envs, "")
	var candidates []core.Environment
	for _, e := range envs {
		if m.movable(e) {
			candidates = append(candidates, e)
		}
	}
	e, to, why := m.relief(candidates, hosts)
	if to == "" {
		return nil
	}
	return m.ask(ctx, e, to, why)
}

// relief picks what leaves which hot host, and why.
func (m *Manager) relief(envs []core.Environment, hosts []load) (best core.Environment, to core.HostID, why string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var hot []*host
	for _, h := range m.hosts {
		if !h.hotSince.IsZero() && time.Since(h.hotSince) >= hotFor && !h.lost() && h.Connected {
			hot = append(hot, h)
		}
	}
	slices.SortFunc(hot, func(a, b *host) int { return cmp.Or(a.hotSince.Compare(b.hotSince), cmp.Compare(a.ID, b.ID)) })
	for _, h := range hot {
		now := strainOf(h.HostInfo)
		short, of := "memory", func(s strain) float64 { return s.memory }
		if now.cpu > now.memory {
			short, of = "CPU", func(s strain) float64 { return s.cpu }
		}
		most := 0.0
		for _, e := range envs {
			if e.Host != h.ID || time.Since(e.LastUsed) < hotFor && time.Since(h.hotSince) < hotForUsed {
				continue
			}
			memory, cpu := h.use(e.ID)
			part := of(h.part(memory, cpu))
			if part < worthIt || part <= most {
				continue
			}
			others := slices.DeleteFunc(slices.Clone(hosts), func(l load) bool {
				t := m.hosts[l.id]
				return l.id == h.ID || t == nil || !t.bears(memory, cpu)
			})
			if id, ok := choose(others, demand{reserve: e.Reserved, limit: e.Limits}); ok {
				best, to, most = e, id, part
				why = fmt.Sprintf("the %s of %s has been short for %d minutes, and this environment uses %.0f %% of it",
					short, h.ID, int(time.Since(h.hotSince).Minutes()), part*100)
			}
		}
		if to != "" {
			return best, to, why
		}
	}
	return best, "", ""
}

// shift moves the smallest environment whose place on its host is what the
// first one in the queue needs. The room may be there already, but in pieces
// on several hosts.
func (m *Manager) shift(ctx context.Context, envs []core.Environment, hosts []load, queued core.Environment, d demand) error {
	if now, _ := moving(envs); now || !m.Config().Capacity.Balances() {
		return nil
	}
	var best core.Environment
	var to core.HostID
	for _, e := range envs {
		at := slices.IndexFunc(hosts, func(l load) bool { return l.id == e.Host })
		if e.ID == queued.ID || at < 0 || time.Since(e.LastUsed) < hotFor || to != "" && e.Reserved >= best.Reserved || !m.movable(e) {
			continue
		}
		m.mu.Lock()
		held := m.held(e)
		m.mu.Unlock()
		rest := hosts[at]
		rest.reserved, rest.limit = rest.reserved-held, rest.limit-e.Limits
		if !rest.fits(d) {
			continue
		}
		m.mu.Lock()
		h := m.hosts[e.Host]
		others := slices.DeleteFunc(slices.Clone(hosts), func(l load) bool {
			t := m.hosts[l.id]
			return l.id == e.Host || h == nil || t == nil || !t.bears(h.use(e.ID))
		})
		m.mu.Unlock()
		if id, ok := choose(others, demand{reserve: e.Reserved, limit: e.Limits}); ok {
			best, to = e, id
		}
	}
	if to == "" {
		return nil
	}
	return m.ask(ctx, best, to, queued.Name+" waits for the room on "+string(best.Host))
}

// ask gives an environment another host to go to. The history says why.
func (m *Manager) ask(ctx context.Context, e core.Environment, to core.HostID, why string) error {
	_, err := m.Store.UpdateEnvironment(ctx, e.ID, func(now *core.Environment) (*core.Revision, []core.Event, error) {
		if now.Host != e.Host || !m.movable(*now) {
			return nil, nil, core.ErrNoChange
		}
		now.MoveTo = to
		return nil, []core.Event{{Type: "move", Actor: actor, State: now.State, Step: core.StepPlace,
			Message: "Moves to host " + string(to) + ", because " + why}}, nil
	})
	if err == nil {
		m.Notify(e.ID)
	}
	return err
}

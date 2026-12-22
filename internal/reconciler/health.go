package reconciler

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler/plan"
)

const (
	defaultHealthTimeout = time.Minute
	serverHealthTimeout  = 2 * time.Minute // dedicated databases create their files first
	healthEvery          = 5 * time.Second // while waiting; state reports come sooner
)

// healthy says whether a container serves, and why not.
func healthy(c core.ContainerState, probed bool) (bool, string) {
	switch {
	case c.State != "running":
		return false, "is " + c.State
	case c.Health == "healthy", c.Health == "" && !probed:
		return true, ""
	case c.Health == "":
		return false, "has no health result yet"
	}
	return false, "is " + c.Health
}

func (r *run) probed(service string) bool {
	return service != r.m.GateService && r.rev.Descriptors[service].Health != nil
}

func (r *run) healthTimeout(service string) time.Duration {
	if h := r.rev.Descriptors[service].Health; h != nil && h.Timeout > 0 {
		return h.Timeout.D()
	}
	if _, ok := r.m.Central().Dependencies[service]; ok {
		return serverHealthTimeout
	}
	return defaultHealthTimeout
}

// waitHealthy returns when all services serve, or names the first that does
// not within its time. It asks the runner itself, because the newest report may
// be from before the apply.
func (r *run) waitHealthy(ctx context.Context, runner core.Runner, services []string) error {
	began := time.Now()
	for {
		projects, err := runner.Projects(ctx)
		if err != nil {
			return err
		}
		states := map[string]core.ContainerState{}
		for _, p := range projects {
			if p.Env == r.e.ID {
				r.m.saw(r.e.Host, p)
				for _, c := range p.Containers {
					states[c.Service] = c
				}
			}
		}
		next, waiting := healthEvery, false
		for _, name := range services {
			c, exists := states[name]
			ok, why := healthy(c, r.probed(name))
			if exists && ok {
				continue
			}
			if !exists {
				why = "has no container"
			}
			left := r.healthTimeout(name) - time.Since(began)
			if left <= 0 {
				reason := core.ReasonHealthTimeout
				if name == r.m.GateService {
					reason = core.ReasonGateDown
				}
				e := core.Errorf(reason, "%s %s after %s", name, why, r.healthTimeout(name))
				e.Component = name
				return e
			}
			next, waiting = min(next, left), true
		}
		if !waiting {
			return nil
		}
		if err := r.wait(ctx, next); err != nil {
			return err
		}
	}
}

// observe compares a settled environment with what its host reports.
func (w *worker) observe(ctx context.Context, e core.Environment) time.Duration {
	var err error
	switch {
	case e.Goal == core.GoalStopped:
		err = w.stayStopped(ctx, e)
	case e.State != core.StateFailed && plan.Settled(e, target(e)):
		var missing bool
		if missing, err = w.health(ctx, e); missing {
			return again
		}
	}
	if err != nil && ctx.Err() == nil {
		w.m.log(e).Error("check the environment", "error", err)
	}
	return checkEvery
}

// stayStopped stops containers that a host brought back after it was away.
func (w *worker) stayStopped(ctx context.Context, e core.Environment) error {
	p, _, known := w.m.observed(e, w.appliedAt)
	if !known || !slices.ContainsFunc(p.Containers, func(c core.ContainerState) bool { return c.State == "running" }) {
		return nil
	}
	r, err := w.m.runner(e.Host)
	if err != nil {
		return nil
	}
	return r.Stop(ctx, w.m.project(e))
}

// health updates ready and degraded. missing means that containers are gone and
// have to be started again.
func (w *worker) health(ctx context.Context, e core.Environment) (missing bool, err error) {
	rev, err := w.m.Store.Revision(ctx, e.ID, e.Applied.StartedRev)
	if err != nil {
		return false, err
	}
	tenants := plan.Tenants(rev, w.m.Central(), e.Applied.Provisioned)
	if w.m.lost(e.Host) {
		return false, w.degrade(ctx, e, core.Problem{Reason: core.ReasonRunnerUnavailable, Message: "host " + string(e.Host) + " does not answer"})
	}
	p, present, known := w.m.observed(e, w.appliedAt)
	if !known {
		return false, w.recovered(ctx, e, false)
	}
	expected := append(plan.Services(rev), plan.Dedicated(tenants)...)
	states := map[string]core.ContainerState{}
	for _, c := range p.Containers {
		states[c.Service] = c
	}
	for _, name := range append(expected, w.m.GateService) {
		if _, ok := states[name]; ok && present {
			continue
		}
		w.m.log(e).Warn("a container is gone and is started again", "component", name)
		_, err := w.m.Store.UpdateEnvironment(ctx, e.ID, func(now *core.Environment) (*core.Revision, []core.Event, error) {
			if now.Applied.StartedRev == 0 || now.Goal != core.GoalRunning {
				return nil, nil, core.ErrNoChange
			}
			now.Applied.StartedRev = 0
			return nil, []core.Event{{Type: "state", Actor: actor, State: now.State, Step: core.StepStart, Revision: now.Applied.Revision,
				Message: "The container of " + name + " is gone and is started again"}}, nil
		})
		return err == nil, err
	}
	if ok, why := healthy(states[w.m.GateService], false); !ok {
		return false, w.degrade(ctx, e, core.Problem{Reason: core.ReasonGateDown, Component: w.m.GateService, Message: "the gate " + why})
	}
	slices.Sort(expected)
	for _, name := range expected {
		if ok, why := healthy(states[name], rev.Descriptors[name].Health != nil); !ok {
			return false, w.degrade(ctx, e, core.Problem{Reason: core.ReasonServiceUnhealthy, Component: name, Message: name + " " + why})
		}
	}
	for _, t := range tenants {
		if t.Mode != core.ModeShared {
			continue
		}
		if h, checked := w.m.sharedHealth(t.Name); checked && !h.OK && h.At.After(w.appliedAt) {
			return false, w.degrade(ctx, e, core.Problem{Reason: core.ReasonSharedServerDown, Component: t.Name, Message: fmt.Sprintf("the shared server %s does not answer", t.Name)})
		}
	}
	if name := w.m.firstServiceDown(rev); name != "" {
		return false, w.degrade(ctx, e, core.Problem{Reason: core.ReasonSharedServerDown, Component: name, Message: fmt.Sprintf("the shared service %s does not answer", name)})
	}
	return false, w.recovered(ctx, e, true)
}

// firstServiceDown names a shared service that the revision uses and that fails its check.
func (m *Manager) firstServiceDown(rev core.Revision) string {
	for _, name := range slices.Sorted(maps.Keys(rev.Dependencies)) {
		if rev.Dependencies[name] == core.ModeShared && m.serviceDown(name) {
			return name
		}
	}
	return ""
}

// serviceDown reports whether a shared service fails its check.
func (m *Manager) serviceDown(name string) bool {
	if m.SharedServices == nil {
		return false
	}
	h, checked := m.SharedServices()[name]
	_, service := m.Central().Shared()[name]
	return service && checked && !h.OK
}

func (w *worker) degrade(ctx context.Context, e core.Environment, p core.Problem) error {
	p.Since, p.Revision = time.Now(), e.Revision
	return w.setHealth(ctx, e, core.StateDegraded, &p)
}

// recovered clears a degradation. Without a report from the host only an
// environment that never was in doubt counts as ready.
func (w *worker) recovered(ctx context.Context, e core.Environment, seen bool) error {
	if !seen && e.State == core.StateDegraded {
		return nil
	}
	return w.setHealth(ctx, e, core.StateReady, nil)
}

func (w *worker) setHealth(ctx context.Context, e core.Environment, s core.State, p *core.Problem) error {
	same := func(e core.Environment) bool {
		if e.State != s {
			return false
		}
		if e.Problem == nil || !degradation(e.Problem.Reason) {
			return p == nil || e.Problem != nil // why the newest revision does not run stays visible
		}
		return p != nil && p.Reason == e.Problem.Reason && p.Component == e.Problem.Component
	}
	if same(e) {
		return nil
	}
	_, err := w.m.Store.UpdateEnvironment(ctx, e.ID, func(now *core.Environment) (*core.Revision, []core.Event, error) {
		if now.Goal != e.Goal || now.Revision != e.Revision || now.Applied.StartedRev != e.Applied.StartedRev || same(*now) {
			return nil, nil, core.ErrNoChange
		}
		now.State = s
		if now.Problem == nil || degradation(now.Problem.Reason) {
			now.Problem = p
		}
		ev := core.Event{Type: "state", Actor: actor, State: s, Revision: now.Applied.Revision, Message: "Every service is healthy"}
		if p != nil {
			ev.Reason, ev.Message = p.Reason, p.Message
		}
		return nil, []core.Event{ev}, nil
	})
	return err
}

// ---- shared servers ---------------------------------------------------------

const (
	sharedCheckTimeout = 10 * time.Second
	sharedRetry        = 5 * time.Second
)

// watchShared checks every shared server the catalog names. One that is down is
// checked more often, because environments count as degraded until it is back.
func (m *Manager) watchShared(ctx context.Context) {
	for {
		next := checkEvery
		if !m.checkShared(ctx) {
			next = sharedRetry
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(next):
		}
	}
}

// checkShared reports whether all of them answer.
func (m *Manager) checkShared(ctx context.Context) bool {
	deps := m.Central().Dependencies
	changed, all := false, true
	for _, name := range slices.Sorted(maps.Keys(deps)) {
		dep := deps[name]
		if len(dep.Modes) > 0 && !slices.Contains(dep.Modes, core.ModeShared) {
			continue
		}
		if dep.Name == "" {
			dep.Name = name
		}
		err := m.checkServer(ctx, dep)
		if ctx.Err() != nil {
			return false
		}
		h := core.SharedHealth{OK: err == nil, At: time.Now()}
		if err != nil {
			h.Message, all = err.Error(), false
		}
		m.mu.Lock()
		before, known := m.shared[name]
		m.shared[name] = h
		m.mu.Unlock()
		if known && before.OK != h.OK || !known && !h.OK {
			changed = true
			m.Log.Info("shared server", "dependency", name, "ok", h.OK, "message", h.Message)
		}
	}
	if changed {
		m.pokeAll(nil)
	}
	return all
}

func (m *Manager) checkServer(ctx context.Context, dep core.Dependency) error {
	ctx, cancel := context.WithTimeout(ctx, sharedCheckTimeout)
	defer cancel()
	d, err := m.Drivers.Shared(ctx, dep)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Check(ctx)
}

func (m *Manager) sharedHealth(name string) (core.SharedHealth, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h, ok := m.shared[name]
	return h, ok
}

// SharedHealth is the last check of every shared server.
func (m *Manager) SharedHealth() map[string]core.SharedHealth {
	m.mu.Lock()
	defer m.mu.Unlock()
	return maps.Clone(m.shared)
}

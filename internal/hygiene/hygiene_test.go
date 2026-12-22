package hygiene_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/hygiene"
	"bento/internal/reconciler"
	"bento/internal/reconciler/reconcilertest"
)

const day = 24 * time.Hour

// fixture is a world with a running reconciler and a control service that does
// only what hygiene asks for.
type fixture struct {
	*reconcilertest.World
	t *testing.T
	h *hygiene.Hygiene
	m *reconciler.Manager

	mu       sync.Mutex
	calls    []string
	sent     []core.Notification
	mailDown bool
}

func bubble(t *testing.T, test func(t *testing.T, f *fixture)) {
	t.Helper()
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := &fixture{World: reconcilertest.New(t), t: t}
		f.AddHost("h1", 64<<30)
		f.restart()
		time.Sleep(time.Minute) // the host reports
		test(t, f)
	})
}

// still is a world without hosts and without a reconciler, where days pass at
// no cost. Whatever the control service asks for is done at once.
func still(t *testing.T, test func(t *testing.T, f *fixture)) {
	t.Helper()
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := &fixture{World: reconcilertest.New(t), t: t}
		f.build(quiet{})
		test(t, f)
	})
}

// quiet is a reconciler with nothing to do.
type quiet struct{ hygiene.Reconciler }

func (quiet) Notify(core.EnvID)                       {}
func (quiet) Activity(core.EnvID) reconciler.Activity { return reconciler.Activity{} }
func (quiet) JobRunning(core.EnvID) bool              { return false }

// settle does what the reconciler would.
func (f *fixture) settle(id core.EnvID) {
	f.edit(id, func(e *core.Environment) {
		switch now := time.Now(); e.Goal {
		case core.GoalRunning:
			e.State, e.StoppedAt, e.LastUsed = core.StateReady, nil, now
		case core.GoalStopped:
			e.State, e.StoppedAt = core.StateStopped, &now
		case core.GoalDestroyed:
			e.State, e.DestroyedAt = core.StateDestroyed, &now
		}
	})
}

// goal changes what the environment should be and waits until it is.
func (f *fixture) goal(id core.EnvID, g core.Goal) {
	f.t.Helper()
	f.Change(id, func(e *core.Environment) { e.Goal = g })
	if f.m == nil {
		f.settle(id)
		return
	}
	f.Await(id, 10*time.Minute, map[core.Goal]core.State{
		core.GoalRunning: core.StateReady, core.GoalStopped: core.StateStopped, core.GoalDestroyed: core.StateDestroyed,
	}[g])
}

func (f *fixture) restart() {
	f.Stop()
	f.m = f.Start()
	f.build(f.m)
}

func (f *fixture) build(r hygiene.Reconciler) {
	cfg := func() *config.Config { return f.Config }
	f.h = hygiene.New(hygiene.Deps{
		Store: f.Store, Pool: f.World, Control: control{f}, Reconciler: r, Resolver: f.Resolver,
		Drivers: &reconciler.Drivers{Factory: f.Servers, Config: cfg, Secrets: f.Secrets},
		Blobs:   f.Blobs, Notifier: mailbox{f}, Config: cfg, Central: f.Central, Rand: f.Rand,
	})
}

type mailbox struct{ f *fixture }

func (m mailbox) Notify(_ context.Context, n core.Notification) error {
	m.f.mu.Lock()
	defer m.f.mu.Unlock()
	if m.f.mailDown {
		return errors.New("no connection")
	}
	m.f.sent = append(m.f.sent, n)
	return nil
}

type control struct{ f *fixture }

func (c control) change(op string, actor core.Identity, env string, change func(*core.Environment)) (core.ChangeResult, error) {
	e, err := c.f.Store.Environment(context.Background(), core.EnvID(env))
	if err != nil {
		return core.ChangeResult{}, err
	}
	c.f.mu.Lock()
	c.f.calls = append(c.f.calls, op+" "+e.Name)
	c.f.mu.Unlock()
	if !actor.Same(core.SystemIdentity) {
		c.f.t.Errorf("%s by %s", op, actor)
	}
	c.f.Change(e.ID, change)
	if c.f.m == nil {
		c.f.settle(e.ID)
	}
	return core.ChangeResult{Name: e.Name, Changed: true}, nil
}

func (c control) Stop(_ context.Context, actor core.Identity, env string) (core.ChangeResult, error) {
	return c.change("stop", actor, env, func(e *core.Environment) { e.Goal = core.GoalStopped })
}

func (c control) Destroy(_ context.Context, actor core.Identity, env string, req core.ConfirmRequest) (core.ChangeResult, error) {
	if !req.Confirm {
		return core.ChangeResult{}, core.Errorf(core.ReasonConfirmNeeded, "confirm")
	}
	return c.change("destroy", actor, env, func(e *core.Environment) { e.Goal = core.GoalDestroyed })
}

func (c control) Refresh(ctx context.Context, actor core.Identity, env string, _ bool) (core.ChangeResult, error) {
	b, ok, err := c.f.Store.VerifiedBaseline(ctx)
	if err != nil || !ok {
		return core.ChangeResult{}, errors.Join(err, errors.New("no verified baseline"))
	}
	return c.change("refresh", actor, env, func(e *core.Environment) { e.Layers.Baseline = b })
}

func (f *fixture) took() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.calls
	f.calls = nil
	return out
}

func (f *fixture) mail() []core.Notification {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.sent
	f.sent = nil
	return out
}

func (f *fixture) want(calls ...string) {
	f.t.Helper()
	if got := f.took(); !slices.Equal(got, calls) {
		f.t.Errorf("did %q, want %q", got, calls)
	}
}

// pass looks at the lifetimes now.
func (f *fixture) pass(calls ...string) {
	f.t.Helper()
	if err := f.h.Lifetimes(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
	f.want(calls...)
}

// ready creates an environment that nothing ends, and waits for it.
func (f *fixture) ready(name string, change ...func(*core.Environment)) core.EnvID {
	f.t.Helper()
	id := f.Create(name, append([]func(*core.Environment){func(e *core.Environment) {
		e.ExpiresAt = after(365 * day)
		e.Layers.Policy.IdleStopAfter = 0
	}}, change...)...)
	if f.m == nil {
		f.settle(id)
	}
	f.Await(id, 10*time.Minute, core.StateReady)
	return id
}

func after(d time.Duration) *time.Time { t := time.Now().Add(d); return &t }

func expires(d time.Duration) func(*core.Environment) {
	return func(e *core.Environment) { e.ExpiresAt = after(d) }
}

func idleAfter(d time.Duration) func(*core.Environment) {
	return func(e *core.Environment) { e.Layers.Policy.IdleStopAfter = core.Duration(d) }
}

func byAgent(e *core.Environment) {
	e.Owners = []core.Identity{{Kind: core.IdentityAgent, ID: "bot", Responsible: "ben@test"}}
}

// member adds a pull request; "" removes it.
func member(state core.PRState) func(*core.Environment) {
	return func(e *core.Environment) {
		e.Layers.Members = map[string]core.Member{}
		if state != "" {
			m := core.Member{PRKey: core.PRKey{Repo: "docs", Number: 7}, State: state}
			e.Layers.Members[m.PRKey.String()] = m
		}
	}
}

// setMember changes the pull request without a new revision, as the end of one does.
func (f *fixture) setMember(id core.EnvID, state core.PRState) {
	f.t.Helper()
	_, err := f.Store.UpdateEnvironment(reconcilertest.Outside(), id, func(e *core.Environment) (*core.Revision, []core.Event, error) {
		member(state)(e)
		return nil, nil, nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) edit(id core.EnvID, change func(*core.Environment)) {
	f.t.Helper()
	_, err := f.Store.UpdateEnvironment(reconcilertest.Outside(), id, func(e *core.Environment) (*core.Revision, []core.Event, error) {
		change(e)
		return nil, nil, nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

func text(ns []core.Notification) string {
	var out []string
	for _, n := range ns {
		out = append(out, fmt.Sprintf("%s to %v: %s", n.Audience, n.To, n.Body))
	}
	return strings.Join(out, "\n")
}

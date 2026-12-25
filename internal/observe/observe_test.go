package observe_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/hygiene"
	"bento/internal/intake"
	"bento/internal/observe"
	"bento/internal/reconciler/reconcilertest"
)

const day = 24 * time.Hour

// fixture is a healthy installation. A test breaks parts of it.
type fixture struct {
	*reconcilertest.World
	t *testing.T
	o *observe.Observer

	host     core.HostView
	hostSeen time.Time // zero: it answers all the time
	hostsErr error
	shared   map[string]core.SharedHealth
	snapshot time.Time // zero: just now
	never    bool      // no snapshot at all
	git      intake.Health
	polled   time.Time // zero: just now
	noPoll   bool
	certEnds time.Time
	baseline hygiene.BaselineCheck
	sweep    core.SweepReport
	loops    []observe.Loop
	client   *http.Client

	sent []core.Notification
	down bool // of the notifier
}

func bubble(t *testing.T, test func(t *testing.T, f *fixture)) {
	t.Helper()
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := &fixture{World: reconcilertest.New(t), t: t, shared: map[string]core.SharedHealth{"postgres": {OK: true}}}
		f.host = core.HostView{Host: core.Host{Connected: true}, Capacity: 100 << 30, Reserved: 50 << 30}
		f.host.ID, f.host.Version, f.host.DockerVersion = "h1", "v1", "29.0"
		f.host.DiskTotal, f.host.DiskFree = 100<<30, 50<<30
		f.restart()
		test(t, f)
	})
}

func orNow(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now()
	}
	return t
}

// restart is a new process on the same store.
func (f *fixture) restart() {
	f.o = observe.New(observe.Deps{
		Store: f.Store, Registry: f.Registry, Notifier: f, Loops: f.loops, Client: f.client,
		Hosts: func(context.Context) ([]core.HostView, error) {
			h := f.host
			h.LastHeartbeat = orNow(f.hostSeen)
			return []core.HostView{h}, f.hostsErr
		},
		Shared: func() map[string]core.SharedHealth { return f.shared },
		Snapshot: func() time.Time {
			if f.never {
				return time.Time{}
			}
			return orNow(f.snapshot)
		},
		Git: func() intake.Health {
			g := f.git
			if !f.noPoll {
				g.LastPoll = orNow(f.polled)
			}
			return g
		},
		Baseline:        func(context.Context) (hygiene.BaselineCheck, error) { return f.baseline, nil },
		Sweep:           func(context.Context) (core.SweepReport, error) { return f.sweep, nil },
		Config:          func() *config.Config { return f.Config },
		Central:         f.Central,
		CertificateEnds: func() time.Time { return f.certEnds },
	})
}

func (f *fixture) Notify(_ context.Context, n core.Notification) error {
	if f.down {
		return errors.New("the chat is down")
	}
	f.sent = append(f.sent, n)
	return nil
}

// pass evaluates every minute for the given time and returns what was sent.
func (f *fixture) pass(d time.Duration) []core.Notification {
	f.t.Helper()
	f.sent = nil
	for end := time.Now().Add(d); ; time.Sleep(time.Minute) {
		if err := f.o.Evaluate(f.t.Context()); err != nil && !f.down {
			f.t.Fatal(err)
		}
		if !time.Now().Before(end) {
			return f.sent
		}
	}
}

// quiet fails when anything is sent within the time.
func (f *fixture) quiet(d time.Duration, when string) {
	f.t.Helper()
	if sent := f.pass(d); len(sent) > 0 {
		f.t.Fatalf("%s: sent %+v", when, sent)
	}
}

func (f *fixture) env(name string, change func(*core.Environment)) core.EnvID {
	f.t.Helper()
	id := f.Create(name, func(e *core.Environment) {
		e.Creator = core.Identity{Kind: core.IdentityAgent, ID: "bot", Responsible: "ann@test"}
	})
	f.edit(id, func(e *core.Environment) {
		m := core.Member{PRKey: core.PRKey{Repo: "web", Number: 1}, State: core.PROpen, Author: core.Identity{Kind: core.IdentityUser, ID: "ben@test"}}
		e.State, e.Layers.Members = core.StateReady, map[string]core.Member{m.PRKey.String(): m}
	})
	f.edit(id, change)
	return id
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

func contains(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(text, p) {
			t.Errorf("%q is missing in %q", p, text)
		}
	}
}

package observe_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/hygiene"
	"bento/internal/observe"
)

// row is what a rule of the alert table is held to.
type row struct {
	after time.Duration
	// edge is a state that just does not count.
	edge       func(f *fixture)
	begin, end func(f *fixture)
	subject    string
	body       []string
}

func state(s core.State) func(*core.Environment) {
	return func(e *core.Environment) {
		e.State, e.Problem = s, nil
		if s != core.StateReady {
			e.Problem = &core.Problem{Reason: core.ReasonApplyFailed, Message: "the image of api is gone"}
		}
	}
}

func table() map[string]row {
	var id core.EnvID
	become := func(s core.State) func(f *fixture) { return func(f *fixture) { f.Edit(id, state(s)) } }
	create := func(f *fixture) { id = f.env("demo", func(*core.Environment) {}) }
	return map[string]row{
		"runner-silent": {after: 3 * time.Minute, subject: "Host h1 is silent",
			begin: func(f *fixture) { f.hostSeen = time.Now(); f.host.Connected = false },
			end:   func(f *fixture) { f.hostSeen = time.Time{}; f.host.Connected = true }},
		"snapshot-old": {after: 30 * time.Minute, subject: "Snapshots fail",
			begin: func(f *fixture) { f.snapshot = time.Now() },
			end:   func(f *fixture) { f.snapshot = time.Time{} }},
		"git-unreachable": {after: 10 * time.Minute, subject: "Git host", body: []string{"api: timeout"},
			begin: func(f *fixture) { f.polled = time.Now(); f.git.Failing = map[core.RepoName]string{"api": "timeout"} },
			end:   func(f *fixture) { f.polled = time.Time{}; f.git.Failing = nil }},
		"registry-unreachable": {after: 10 * time.Minute, subject: "registry", body: []string{"does not answer"},
			begin: func(f *fixture) { f.Registry.SetDown(true) },
			end:   func(f *fixture) { f.Registry.SetDown(false) }},
		"shared-down": {after: time.Minute, subject: "postgres is down", body: []string{"no route"},
			begin: func(f *fixture) { f.shared = map[string]core.SharedHealth{"postgres": {Message: "no route"}} },
			end:   func(f *fixture) { f.shared = map[string]core.SharedHealth{"postgres": {OK: true}} }},
		"capacity-low": {subject: "Memory", body: []string{"9% of the capacity"},
			edge:  func(f *fixture) { f.host.Reserved = 90 << 30 },
			begin: func(f *fixture) { f.host.Reserved = 91 << 30 },
			end:   func(f *fixture) { f.host.Reserved = 87 << 30 }},
		"queue-long": {after: 30 * time.Minute, subject: "demo waits for memory",
			edge:  create,
			begin: func(f *fixture) { f.Edit(id, func(e *core.Environment) { now := time.Now(); e.QueuedAt = &now }) },
			end:   func(f *fixture) { f.Edit(id, func(e *core.Environment) { e.QueuedAt = nil }) }},
		"environment-failed": {subject: "demo failed", body: []string{"the image of api is gone", string(core.ReasonApplyFailed)},
			edge: create, begin: become(core.StateFailed), end: become(core.StateReady)},
		"environment-degraded": {after: 15 * time.Minute, subject: "demo is degraded", body: []string{"the image of api is gone"},
			edge: create, begin: become(core.StateDegraded), end: become(core.StateReady)},
		"git-token-rejected": {subject: "rejects the token",
			begin: func(f *fixture) { f.git.TokenRejected, f.noPoll = true, true },
			end:   func(f *fixture) { f.git.TokenRejected, f.noPoll = false, false }},
		"git-token-expiring": {subject: "token of the Git host expires",
			edge:  func(f *fixture) { f.Config.Git.TokenExpires = time.Now().Add(16 * day).Format(time.DateOnly) },
			begin: func(f *fixture) { f.Config.Git.TokenExpires = time.Now().Add(14 * day).Format(time.DateOnly) },
			end:   func(f *fixture) { f.Config.Git.TokenExpires = time.Now().Add(300 * day).Format(time.DateOnly) }},
		"certificate-expiring": {subject: "certificate expires", body: []string{"without a restart"},
			edge:  func(f *fixture) { f.certEnds = time.Now().Add(15 * day) },
			begin: func(f *fixture) { f.certEnds = time.Now().Add(14 * day) },
			end:   func(f *fixture) { f.certEnds = time.Now().Add(90 * day) }},
		"disk-low": {subject: "disk of host h1", body: []string{"14% is free"},
			edge:  func(f *fixture) { f.host.DiskFree = 15 << 30 },
			begin: func(f *fixture) { f.host.DiskFree = 14 << 30 },
			end:   func(f *fixture) { f.host.DiskFree = 18 << 30 }},
		"baseline-failed": {subject: "newest main images", body: []string{"api did not start"},
			edge: func(f *fixture) { f.baseline = hygiene.BaselineCheck{FinishedAt: time.Now(), OK: true} },
			begin: func(f *fixture) {
				f.baseline = hygiene.BaselineCheck{FinishedAt: time.Now(), Message: "api did not start"}
			},
			end: func(f *fixture) { f.baseline = hygiene.BaselineCheck{FinishedAt: time.Now(), OK: true} }},
		"sweep-halted": {subject: "orphan sweep", body: []string{"bento-x-1"},
			edge:  func(f *fixture) { f.sweep = core.SweepReport{ReportOnly: true, Orphans: []string{"bento-x-1"}} },
			begin: func(f *fixture) { f.sweep = core.SweepReport{Halted: true, Orphans: []string{"bento-x-1"}} },
			end:   func(f *fixture) { f.sweep = core.SweepReport{} }},
	}
}

func TestEveryAlert(t *testing.T) {
	for _, rule := range observe.Rules {
		t.Run(rule.Name, func(t *testing.T) {
			c, ok := table()[rule.Name]
			if !ok {
				t.Fatal("this row of the alert table has no test")
			}
			bubble(t, func(t *testing.T, f *fixture) {
				f.quiet(time.Hour, "while all is well")
				if c.edge != nil {
					c.edge(f)
					f.quiet(time.Hour, "at the edge")
				}
				c.begin(f)
				if c.after > 0 {
					f.quiet(c.after-time.Minute, "before the delay is over")
					time.Sleep(time.Minute)
				}
				sent := f.pass(0)
				if len(sent) != 1 || sent[0].Resolved {
					t.Fatalf("after %s: sent %+v, want one alert", c.after, sent)
				}
				raised := sent[0]
				contains(t, raised.Subject, c.subject)
				contains(t, raised.Body, c.body...)
				wantAudience, wantTo := "", []string(nil)
				if rule.Audience == observe.People {
					wantAudience, wantTo = "demo", []string{"ann@test", "ben@test"}
				}
				if raised.Audience != wantAudience || !slices.Equal(raised.To, wantTo) {
					t.Errorf("sent to %q %v, want %q %v", raised.Audience, raised.To, wantAudience, wantTo)
				}

				time.Sleep(time.Minute)
				f.quiet(time.Hour, "while it lasts")
				f.restart()
				f.quiet(time.Hour, "after a restart")

				c.end(f)
				over := f.pass(0)
				if len(over) != 1 || !over[0].Resolved || over[0].Subject != raised.Subject || over[0].Audience != raised.Audience || !slices.Equal(over[0].To, raised.To) {
					t.Fatalf("at the end: sent %+v, want the end of %q", over, raised.Subject)
				}
				time.Sleep(time.Minute)
				f.quiet(time.Hour, "after the end")
			})
		})
	}
}

// What was down together with bento, or has not been looked at since the start,
// is neither raised nor over.
func TestStartIsQuiet(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		f.quiet(time.Minute, "while all is well")
		f.hostSeen, f.snapshot, f.polled = time.Now(), time.Now(), time.Now()
		time.Sleep(2 * day)
		f.restart()
		f.quiet(2*time.Minute, "right after a long stop")
		f.hostSeen, f.snapshot, f.polled = time.Time{}, time.Time{}, time.Time{}
		f.quiet(time.Hour, "once everything reported")
	})
}

func TestNothingKnownYetEndsNoAlert(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		f.shared = map[string]core.SharedHealth{"postgres": {}}
		f.git.TokenRejected, f.noPoll = true, true
		f.host.DiskFree = 1 << 30
		if sent := f.pass(5 * time.Minute); len(sent) != 3 {
			t.Fatalf("sent %+v, want three alerts", sent)
		}
		f.restart()
		f.shared, f.git.TokenRejected, f.host.DiskTotal = nil, false, 0
		f.quiet(4*time.Minute, "before the first checks")
	})
}

// Without a channel an alert is only on the System page. It is sent as soon as
// there is one, unless it is over by then.
func TestAlertsWaitForAChannel(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "hook")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, alerts := range map[string]config.Alerts{
		"none":                      {},
		"an empty file":             {WebhookFile: empty},
		"a relay without operators": {SMTP: "relay.test:25"},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, f *fixture) {
				delivered := func(want ...bool) {
					t.Helper()
					var got []bool
					open, err := f.o.Open(t.Context())
					for _, a := range open {
						got = append(got, a.Delivered)
					}
					if err != nil || !slices.Equal(got, want) {
						t.Errorf("delivered %v, %v, want %v", got, err, want)
					}
				}
				f.Config.Alerts, f.notifier = alerts, notifier(t, alerts)
				f.restart()
				f.host.DiskFree, f.sweep.Halted = 1<<30, true
				f.env("demo", func(e *core.Environment) {
					state(core.StateFailed)(e)
					e.Creator, e.Layers.Members = core.Identity{}, nil
				})
				f.snapshot = time.Now()
				f.pass(time.Hour)
				delivered(false, false, false, false)

				f.notifier, f.sweep.Halted, f.down = nil, false, true
				f.restart()
				f.quiet(time.Hour, "while the chat is down")
				delivered(false, false, false)
				f.down = false
				if sent := f.pass(time.Hour); len(sent) != 3 || slices.ContainsFunc(sent, func(n core.Notification) bool { return n.Resolved }) {
					t.Errorf("sent %+v, want the three alerts that are still out", sent)
				}
				delivered(true, true, true)
			})
		})
	}
}

// Older versions stored the word operators as the audience.
func TestAlertsFromBeforeAnUpdateReachTheOperators(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		f.host.DiskFree = 1 << 30
		known := `{"disk-low/h1":{"since":"2000-01-01T00:00:00Z","audience":"operators","subject":"The disk"},
			"sweep-halted/":{"since":"2000-01-01T00:00:00Z","raised":true,"audience":"operators","subject":"The sweep"}}`
		if err := f.Store.SetKV(t.Context(), "alerts", []byte(known)); err != nil {
			t.Fatal(err)
		}
		if sent := f.pass(0); len(sent) != 2 || sent[0].Audience != "" || sent[1].Audience != "" || sent[0].Resolved == sent[1].Resolved {
			t.Errorf("sent %+v, want an alert and the end of one, both to the operators", sent)
		}
	})
}

func TestARejectedTokenDoesNotResolveTheOutage(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		f.polled = time.Now()
		if sent := f.pass(11 * time.Minute); len(sent) != 1 {
			t.Fatalf("sent %+v, want the outage", sent)
		}
		f.git.TokenRejected = true
		if sent := f.pass(time.Hour); len(sent) != 1 || sent[0].Resolved {
			t.Errorf("sent %+v, want the alert about the token only", sent)
		}
		f.git.TokenRejected, f.polled = false, time.Time{}
		if sent := f.pass(0); len(sent) != 2 || !sent[0].Resolved || !sent[1].Resolved {
			t.Errorf("sent %+v, want the end of both", sent)
		}
	})
}

func TestNeverTakenSnapshot(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		f.never = true
		f.quiet(29*time.Minute, "before the delay is over")
		sent := f.pass(2 * time.Minute)
		if len(sent) != 1 {
			t.Fatalf("sent %+v, want one alert", sent)
		}
		contains(t, sent[0].Body, "No snapshot was ever taken")
	})
}

// A value that swings around its limit is one alert.
func TestRecoveryNeedsAMargin(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		f.host.DiskFree = 14 << 30
		if sent := f.pass(0); len(sent) != 1 {
			t.Fatalf("sent %+v", sent)
		}
		for range 5 {
			f.host.DiskFree = 16 << 30
			f.quiet(time.Minute, "just above the limit")
			f.host.DiskFree = 14 << 30
			f.quiet(time.Minute, "below the limit again")
		}
	})
}

func TestShortProblemsAreNoAlerts(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		id := f.env("demo", func(*core.Environment) {})
		for range 4 {
			f.Edit(id, state(core.StateDegraded))
			f.Registry.SetDown(true)
			f.quiet(8*time.Minute, "while it lasts")
			f.Edit(id, state(core.StateReady))
			f.Registry.SetDown(false)
			f.quiet(time.Minute, "in between")
		}
	})
}

// Retrying a failed environment says nothing until the result is there.
func TestRetryKeepsTheAlert(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		id := f.env("demo", state(core.StateFailed))
		if sent := f.pass(0); len(sent) != 1 {
			t.Fatalf("sent %+v", sent)
		}
		f.Edit(id, state(core.StateStarting))
		f.quiet(10*time.Minute, "during the retry")
		f.Edit(id, state(core.StateFailed))
		f.quiet(10*time.Minute, "after the retry failed")
		f.Edit(id, state(core.StateStarting))
		f.quiet(time.Minute, "during the next retry")
		f.Edit(id, state(core.StateReady))
		if sent := f.pass(0); len(sent) != 1 || !sent[0].Resolved {
			t.Fatalf("sent %+v, want the end", sent)
		}
	})
}

func TestDestroyedEnvironmentEndsInSilence(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		id := f.env("demo", state(core.StateFailed))
		if sent := f.pass(0); len(sent) != 1 {
			t.Fatalf("sent %+v", sent)
		}
		f.Edit(id, func(e *core.Environment) { e.Goal, e.State = core.GoalDestroyed, core.StateDestroying })
		f.quiet(time.Minute, "during the removal")
		f.Edit(id, func(e *core.Environment) { now := time.Now(); e.State, e.DestroyedAt = core.StateDestroyed, &now })
		f.quiet(time.Hour, "afterwards")
	})
}

func TestUndeliveredAlertsAreRepeated(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		f.sweep.Halted = true
		f.down = true
		f.quiet(5*time.Minute, "while the chat is down")
		if err := f.o.Evaluate(t.Context()); err == nil {
			t.Error("a failed delivery is not reported")
		}
		f.down = false
		if sent := f.pass(5 * time.Minute); len(sent) != 1 || sent[0].Resolved {
			t.Fatalf("sent %+v, want the alert once", sent)
		}
		f.sweep.Halted = false
		f.down = true
		f.quiet(5*time.Minute, "while the chat is down again")
		f.down = false
		if sent := f.pass(5 * time.Minute); len(sent) != 1 || !sent[0].Resolved {
			t.Fatalf("sent %+v, want the end once", sent)
		}
	})
}

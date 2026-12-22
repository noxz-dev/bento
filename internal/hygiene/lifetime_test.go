package hygiene_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"bento/internal/core"
	"bento/internal/hygiene"
)

func TestIdleStop(t *testing.T) {
	still(t, func(t *testing.T, f *fixture) {
		id := f.ready("shop", idleAfter(4*time.Hour))
		time.Sleep(4*time.Hour - time.Minute)
		f.pass()
		f.edit(id, func(e *core.Environment) { e.LastUsed = time.Now() }) // a request
		time.Sleep(4 * time.Hour)
		f.pass() // the proxy stores the last request up to a minute late
		time.Sleep(2 * time.Minute)
		f.pass("stop shop")
		f.Await(id, time.Minute, core.StateStopped)
		f.pass()
	})
}

func TestIdleStopSpares(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		f.ready("forever")
		busy := f.ready("busy", idleAfter(time.Hour))
		f.JobTakes("e2e", 19*time.Minute)
		time.Sleep(time.Hour + 2*time.Minute)
		if _, err := f.m.RunJob(t.Context(), busy, core.RunJobRequest{Component: "e2e"}, "anna"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Minute)
		f.pass()
		time.Sleep(10 * time.Minute) // the job ends, which counts as use
		f.pass()

		f.Await(f.Create("slow", expires(day), idleAfter(time.Minute), func(e *core.Environment) {
			c := f.Git.Commit("web", "feature", nil) // its image never arrives
			e.Layers.Overrides = map[string]core.Override{"web": {Ref: "feature", Commit: c, Source: "user:anna@test"}}
		}), time.Minute, core.StateResolving)
		time.Sleep(10 * time.Minute)
		f.pass()

		time.Sleep(time.Hour)
		f.pass("stop busy", "stop slow") // failed for want of its image
	})
}

func TestExpiry(t *testing.T) {
	for name, c := range map[string]struct {
		owner  func(*core.Environment)
		notice time.Duration
		to     string
	}{
		"people": {func(*core.Environment) {}, day, "anna@test"},
		"agents": {byAgent, time.Hour, "ben@test"},
	} {
		t.Run(name, func(t *testing.T) {
			still(t, func(t *testing.T, f *fixture) {
				id := f.ready("shop", c.owner)
				f.edit(id, expires(3*day))
				time.Sleep(3*day - c.notice - time.Minute)
				f.pass()
				if got := f.mail(); len(got) != 0 {
					t.Errorf("warned early: %s", text(got))
				}
				time.Sleep(time.Minute)
				f.pass()
				f.pass()
				got := f.mail()
				if len(got) != 1 || !slices.Equal(got[0].To, []string{c.to}) || got[0].Audience != "shop" || !strings.Contains(got[0].Body, "lifetime") {
					t.Errorf("warnings: %s", text(got))
				}
				time.Sleep(c.notice - time.Second)
				f.pass()
				time.Sleep(time.Second)
				f.pass("destroy shop")
				f.Await(id, time.Minute, core.StateDestroyed)
			})
		})
	}
}

func TestExtensionWarnsAgain(t *testing.T) {
	still(t, func(t *testing.T, f *fixture) {
		id := f.ready("shop")
		f.edit(id, expires(day))
		f.pass()
		f.mail()
		f.edit(id, expires(day+2*time.Hour))
		time.Sleep(time.Hour)
		f.pass()
		if got := f.mail(); len(got) != 0 {
			t.Errorf("warned early: %s", text(got))
		}
		time.Sleep(time.Hour)
		f.pass()
		if got := f.mail(); len(got) != 1 {
			t.Errorf("warnings: %s", text(got))
		}
	})
}

func TestGraceAfterTheLastPullRequest(t *testing.T) {
	for _, end := range []core.PRState{core.PRAbandoned, core.PRCompleted, ""} {
		t.Run("ends "+string(end), func(t *testing.T) {
			still(t, func(t *testing.T, f *fixture) {
				id := f.ready("shop")
				f.edit(id, func(e *core.Environment) { member(core.PROpen)(e); e.ExpiresAt = nil })
				time.Sleep(100 * day)
				f.pass()
				f.setMember(id, end)
				f.pass()
				time.Sleep(29 * time.Minute)
				f.pass()

				f.setMember(id, core.PROpen) // reopened
				f.pass()
				time.Sleep(time.Hour)
				f.pass()

				f.setMember(id, end)
				f.pass()
				time.Sleep(30 * time.Minute)
				f.pass("destroy shop")
			})
		})
	}
}

func TestLivesUntilBothReasonsAreOver(t *testing.T) {
	still(t, func(t *testing.T, f *fixture) {
		first := f.ready("lifetime-longer")
		f.setMember(first, core.PROpen)
		f.edit(first, expires(10*day))
		second := f.ready("pull-longer")
		f.setMember(second, core.PROpen)
		f.edit(second, expires(day))
		f.setMember(first, core.PRAbandoned)
		time.Sleep(3 * day)
		f.pass()
		f.setMember(second, core.PRAbandoned)
		f.pass()
		time.Sleep(29 * time.Minute)
		f.pass()
		time.Sleep(time.Minute)
		f.pass("destroy pull-longer")
		time.Sleep(7 * day)
		f.pass("destroy lifetime-longer")
	})
}

func TestForgottenEnvironment(t *testing.T) {
	still(t, func(t *testing.T, f *fixture) {
		id := f.ready("shop")
		f.setMember(id, core.PROpen)
		f.goal(id, core.GoalStopped)
		time.Sleep(13*day - time.Minute)
		f.pass()
		if got := f.mail(); len(got) != 0 {
			t.Errorf("warned early: %s", text(got))
		}
		time.Sleep(time.Minute)
		f.pass()
		if got := f.mail(); len(got) != 1 || !strings.Contains(got[0].Body, "stopped since") {
			t.Errorf("warnings: %s", text(got))
		}
		time.Sleep(day)
		f.pass("destroy shop")
	})
}

func TestStartEndsTheForgetting(t *testing.T) {
	still(t, func(t *testing.T, f *fixture) {
		id := f.ready("shop")
		f.goal(id, core.GoalStopped)
		time.Sleep(13*day + time.Hour)
		f.pass()
		f.goal(id, core.GoalRunning)
		time.Sleep(5 * day)
		f.pass()
	})
}

// After an outage the end of the 14 days may be long over, but nobody was told.
func TestForgottenIsNeverDestroyedWithoutNotice(t *testing.T) {
	still(t, func(t *testing.T, f *fixture) {
		id := f.ready("shop")
		f.goal(id, core.GoalStopped)
		time.Sleep(30 * day)
		f.pass()
		if got := f.mail(); len(got) != 1 {
			t.Errorf("warnings: %s", text(got))
		}
		time.Sleep(day - time.Second)
		f.pass()
		time.Sleep(time.Second)
		f.pass("destroy shop")
	})
}

func TestWarningIsDeliveredLater(t *testing.T) {
	still(t, func(t *testing.T, f *fixture) {
		id := f.ready("shop")
		f.edit(id, expires(day))
		f.mailDown = true
		if err := f.h.Lifetimes(t.Context()); err == nil {
			t.Error("the failed delivery is not reported")
		}
		events, err := f.Store.RecentEvents(t.Context(), core.EventFilter{Env: id, Type: "action", Limit: 1})
		if err != nil || len(events) != 1 || !strings.Contains(events[0].Message, "will be destroyed") {
			t.Errorf("timeline %+v, %v", events, err)
		}
		f.mailDown = false
		f.pass()
		f.pass()
		if got := f.mail(); len(got) != 1 {
			t.Errorf("warnings: %s", text(got))
		}
	})
}

func TestRunLooksEveryMinute(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		no := false
		f.Config.Baseline.Verify = &no
		id := f.ready("shop")
		f.edit(id, expires(10*time.Minute))
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error)
		go func() { done <- f.h.Run(ctx) }()
		f.Await(id, 12*time.Minute, core.StateDestroyed)
		if age := time.Since(f.h.LastPass()); age > time.Minute {
			t.Errorf("last pass %s ago", age)
		}
		time.Sleep(time.Hour)
		if r, err := f.h.LastSweep(t.Context()); err != nil || r.At.IsZero() {
			t.Errorf("sweep %+v, %v", r, err)
		}
		if _, ok, err := f.Store.KV(t.Context(), hygiene.DataSizesKey); !ok || err != nil {
			t.Errorf("sizes not measured, %v", err)
		}
		cancel()
		<-done
	})
}

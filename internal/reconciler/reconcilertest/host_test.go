package reconcilertest

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/core"
)

// The real runner makes a new run of a job wait for the run before it. A fake
// host that ran both at once would let through what no host allows.
func TestANewRunOfAJobWaitsForTheOneBefore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := New(t).AddHost("h1", 4<<30)
		run := func(id, component string) chan core.JobResult {
			out := make(chan core.JobResult, 1)
			go func() {
				res, err := h.RunJob(context.Background(), core.JobRequest{
					RunID: id, Component: component, Project: core.Project{Name: "bento-k3f9q2", Env: "k3f9q2"}, Timeout: core.Duration(time.Hour),
				})
				if err != nil {
					t.Errorf("run %s: %v", id, err)
				}
				out <- res
			}()
			return out
		}
		first, second, other := run("a", "e2e"), run("b", "e2e"), run("c", "seed")
		a, b, c := <-first, <-second, <-other
		if a.StartedAt.After(b.StartedAt) {
			a, b = b, a
		}
		if b.StartedAt.Before(a.FinishedAt) {
			t.Errorf("two runs of one job overlap: one ran from %s to %s, the next started at %s", a.StartedAt.Format("15:04:05"), a.FinishedAt.Format("15:04:05"), b.StartedAt.Format("15:04:05"))
		}
		if !c.StartedAt.Before(a.FinishedAt) {
			t.Errorf("a run of another job waited too: it started at %s, the first run ended at %s", c.StartedAt.Format("15:04:05"), a.FinishedAt.Format("15:04:05"))
		}
		if again := <-run("a", "e2e"); !again.FinishedAt.Equal(a.FinishedAt) && !again.FinishedAt.Equal(b.FinishedAt) {
			t.Errorf("repeating a run gave another result")
		}
	})
}

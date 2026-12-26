package e2e_test

import (
	"context"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"

	"bento/internal/core"
)

func TestBento(t *testing.T) {
	if os.Getenv("BENTO_E2E") == "" {
		t.Skip("needs Docker and a few minutes; run make test-e2e")
	}
	// Cleaning up must also happen after Ctrl-C and when the time runs out.
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if end, ok := t.Deadline(); ok {
		ctx, cancel = context.WithDeadline(ctx, end.Add(-90*time.Second))
		defer cancel()
	}
	s := start(t, ctx)

	t.Run("the shared servers have no way out", s.serversHaveNoWayOut)
	t.Run("side by side", func(t *testing.T) {
		for _, scenario := range []struct {
			name string
			run  func(*testing.T)
		}{
			{"a feature in two repositories", s.featureInTwoRepositories},
			{"pull requests leave", s.pullRequestsLeave},
			{"environments are isolated", s.environmentsAreIsolated},
			{"a failing migration", s.failingMigration},
			{"a crashing worker", s.crashingWorker},
			{"a schema conflict", s.schemaConflict},
			{"an agent works alone", s.agentWorksAlone},
			{"a service sleeps", s.serviceSleeps},
			{"a verdict on a pull request", s.verdictOnAPullRequest},
		} {
			t.Run(scenario.name, func(t *testing.T) {
				t.Parallel()
				scenario.run(t)
			})
		}
	})
	// These stop processes and hosts that every environment uses.
	t.Run("control dies", s.controlDies)
	t.Run("a runner dies", s.runnerDies)
	t.Run("a visit wakes it", s.visitWakes)
	t.Run("drain and queue", s.drainAndQueue)
	t.Run("restored from a snapshot", s.restoredFromSnapshot)
	t.Run("restored from an older snapshot", s.restoredFromOlderSnapshot)
	t.Run("the grace period ends", s.graceEnds)
	t.Run("nothing is left", s.nothingIsLeft)
}

// nothingIsLeft destroys every environment and looks for traces.
func (s *stack) nothingIsLeft(t *testing.T) {
	all, err := s.admin.List(s.ctx, nobody)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range all {
		s.watch(t, e.Name)
		s.cli(t, "rm", e.Name, "--yes")
	}
	for _, e := range all {
		s.gone(t, core.Status{Summary: e})
	}
	for _, name := range s.resources(t, "") {
		t.Errorf("left on a shared server: %s", name)
	}
	platform := s.lab.Loaded().Naming().Platform()
	for _, name := range s.docker.leftovers(t, s.lab.Prefix, "-", "-") {
		if !strings.Contains(name, " "+platform+"-") && !strings.Contains(name, " "+platform+"_") {
			t.Errorf("left on Docker: %s", name)
		}
	}
}

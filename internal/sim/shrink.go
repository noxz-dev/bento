package sim

import (
	"slices"
	"testing"
	"time"
)

// Shrink looks for a short part of a failing scenario that still breaks the
// same invariant. keep are the indexes of the steps that stay.
func Shrink(t *testing.T, failed Result, bad Sabotage, budget time.Duration) (keep []int, small Result) {
	want, brief := failed.Violations[0].Invariant, !failed.Violations[0].Late
	keep = make([]int, len(failed.Steps))
	for i := range keep {
		keep[i] = i
	}
	small = failed
	// Nothing after the step that broke it matters.
	if last := failed.Violations[0].Step; last >= 0 && last+1 < len(keep) {
		keep = keep[:last+1]
	}
	keep = Minimize(keep, time.Now().Add(budget), func(candidate []int) bool {
		res := run(t, failed.Seed, pickSteps(failed.Steps, candidate), bad, brief)
		if !res.Failed() || res.Violations[0].Invariant != want {
			return false
		}
		small = res
		return true
	})
	if len(small.Steps) != len(keep) { // only the cut at the end was made
		small = Run(t, failed.Seed, pickSteps(failed.Steps, keep), bad)
	}
	return keep, small
}

// Minimize leaves out ever smaller runs of steps as long as fails still says
// yes (delta debugging). It stops when no single step can go, or at the deadline.
func Minimize(keep []int, deadline time.Time, fails func([]int) bool) []int {
	try := func(candidate []int) bool {
		if len(candidate) == 0 || time.Now().After(deadline) || !fails(candidate) {
			return false
		}
		keep = candidate
		return true
	}
	for chunk := max(len(keep)/2, 1); time.Now().Before(deadline); chunk = max(chunk/2, 1) {
		removed := false
		for from := 0; from < len(keep); {
			if try(slices.Concat(keep[:from], keep[min(from+chunk, len(keep)):])) {
				removed = true
				continue // the same place holds other steps now
			}
			from += chunk
		}
		if chunk == 1 && !removed {
			break
		}
	}
	return keep
}

func pickSteps(all []Step, keep []int) []Step {
	out := make([]Step, 0, len(keep))
	for _, i := range keep {
		if i >= 0 && i < len(all) {
			out = append(out, all[i])
		}
	}
	return out
}

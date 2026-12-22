package sim

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"bento/internal/reconciler/reconcilertest"
)

func TestDebug(t *testing.T) {
	which := os.Getenv("SIM_DEBUG")
	if which == "" {
		t.Skip()
	}
	bad := Sabotages[which]
	inner := bad.before
	var calls []string
	bad.before = func(s *Sim, c *reconcilertest.Call) bool {
		skip := inner != nil && inner(s, c)
		calls = append(calls, fmt.Sprintf("%s %s %s%s skip=%v", time0(s), c.Op, s.nameOf(c.Env), c.Host, skip))
		return skip
	}
	steps := tour
	if os.Getenv("SIM_STEPS") == "away" {
		steps = away
	}
	res := Run(t, 1, steps, bad)
	fmt.Println(strings.Join(calls, "\n"))
	fmt.Println(res.Violations)
	fmt.Println(strings.Join(res.Trace, "\n"))
	if os.Getenv("SIM_LOG") != "" {
		fmt.Println(res.Log)
	}
}

func time0(s *Sim) string { return fmt.Sprint(sinceStart(s)) }

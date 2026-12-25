package e2e_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"bento/internal/core"
)

// slowDocker stands before the real docker of the runners. The lab's registry
// and its builds share the host's Docker, so every image is there already and a
// pull costs nothing. It hides an image until the runner has pulled it, and
// makes each pull take as long as it would over a network.
const slowDocker = `#!/bin/sh
real=%q seen=%q delay=%q registry=%q
for last; do :; done
mark="$seen/$(printf %%s "$last" | tr '/:@' '___')"
case "$1 $last" in
"image $registry"/*)
	if [ "$2" = inspect ] && [ ! -e "$mark" ]; then echo "Error response from daemon: No such image: $last" >&2; exit 1; fi ;;
"pull $registry"/*)
	sleep "$delay"; "$real" "$@" && touch "$mark"; exit ;;
esac
exec "$real" "$@"
`

// TestStartup measures how long a push takes until its environment is ready. It
// asserts nothing about the time. BENTO_E2E_STARTUP is the number of rounds and
// BENTO_E2E_PULL how many seconds a pull takes.
func TestStartup(t *testing.T) {
	rounds, _ := strconv.Atoi(os.Getenv("BENTO_E2E_STARTUP"))
	if rounds == 0 {
		t.Skip("measures; run make startup")
	}
	delay := os.Getenv("BENTO_E2E_PULL")
	if delay == "" {
		delay = "0"
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if end, ok := t.Deadline(); ok {
		ctx, cancel = context.WithDeadline(ctx, end.Add(-90*time.Second))
		defer cancel()
	}
	real, err := exec.LookPath("docker")
	if err != nil {
		t.Fatal(err)
	}
	shim, seen := t.TempDir(), t.TempDir()
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	s := start(t, ctx)
	// Only now is the registry's address known. The runners look docker up for each call.
	script := fmt.Sprintf(slowDocker, real, seen, delay, s.lab.Registry)
	if err := os.WriteFile(filepath.Join(shim, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"cold", "warm"} {
		for i := range rounds {
			if kind == "cold" { // a host that has no image of the platform
				marks, _ := filepath.Glob(filepath.Join(seen, "*"))
				for _, m := range marks {
					os.Remove(m)
				}
			}
			s.measureStart(t, fmt.Sprintf("%s-%d", kind, i))
		}
	}
}

func (s *stack) measureStart(t *testing.T, name string) {
	branch := "feature/" + name
	pushed := time.Now()
	commit := s.push(t, "api", branch, map[string]string{"VERSION": name + "\n"})
	s.create(t, name, map[core.RepoName]string{"api": branch})
	build, err := s.lab.WaitBuild(s.ctx, "api", commit)
	if err != nil {
		t.Fatal(err)
	}
	built := pushed.Add(time.Duration(build.Seconds * float64(time.Second)))
	st := s.ready(t, name, commits{"api": commit})
	events, err := s.admin.Timeline(s.ctx, nobody, core.AuditFilter{Env: string(st.ID), Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(events, func(a, b core.Event) int { return a.At.Compare(b.At) })
	var out strings.Builder
	last, state := pushed, core.State("before")
	for _, e := range events {
		if e.Type != "state" || e.State == state || e.State == "" {
			continue
		}
		fmt.Fprintf(&out, " %s=%.1f", state, e.At.Sub(last).Seconds())
		last, state = e.At, e.State
	}
	t.Logf("TIMING %s total=%.1f build=%.1f after_build=%.1f%s", name, last.Sub(pushed).Seconds(), build.Seconds, last.Sub(built).Seconds(), &out)
	s.destroy(t, name)
	s.gone(t, st)
}

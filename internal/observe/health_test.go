package observe_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"bento/internal/core"
	"bento/internal/observe"
	"bento/internal/reconciler"
)

func failing(t *testing.T, h http.Handler) []string {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	var v struct {
		OK      bool
		Failing []string
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if want := map[bool]int{true: 200, false: 503}[len(v.Failing) == 0]; w.Code != want || v.OK != (want == 200) {
		t.Errorf("status %d, ok %v with failing checks %v", w.Code, v.OK, v.Failing)
	}
	return v.Failing
}

func TestReadyzNamesTheFailingCheck(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		check := func(want ...string) {
			t.Helper()
			if got := failing(t, f.o.Readyz()); !slices.Equal(got, want) {
				t.Errorf("failing %v, want %v", got, want)
			}
		}
		check()
		f.host.Connected = false
		check("runner")
		f.host.Connected = true
		f.shared["postgres"] = core.SharedHealth{Message: "secret detail"}
		check("shared:postgres")
		f.shared["postgres"] = core.SharedHealth{OK: true}
		f.never = true
		check("snapshot")
		f.never, f.snapshot = false, time.Now().Add(-31*time.Minute)
		check("snapshot")
	})
}

func TestReadyzNamesTheStore(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		r := httptest.NewRequest("GET", "/readyz", nil)
		ctx, cancel := context.WithCancel(r.Context())
		cancel()
		w := httptest.NewRecorder()
		f.o.Readyz().ServeHTTP(w, r.WithContext(ctx))
		contains(t, w.Body.String(), `"store"`, "cannot be read")
	})
}

func TestStuckLoopIsNotAlive(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		var last time.Time
		calls := 0
		f.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(""))}, nil
		})}
		f.Config.Alerts.Heartbeat = "https://beat.test/key"
		f.loops = []observe.Loop{{Name: "hygiene", Last: func() time.Time { return last }, Max: 10 * time.Minute}}
		f.restart()
		alive := func(want bool) {
			t.Helper()
			calls = 0
			names := failing(t, f.o.Healthz())
			err := f.o.Heartbeat(t.Context())
			if want && (len(names) > 0 || err != nil || calls != 1) {
				t.Errorf("failing %v, heartbeat %v with %d calls, want alive", names, err, calls)
			}
			if !want && (!slices.Equal(names, []string{"hygiene"}) || err == nil || calls != 0) {
				t.Errorf("failing %v, heartbeat %v with %d calls, want hygiene to be stuck", names, err, calls)
			}
		}
		time.Sleep(14 * time.Minute)
		alive(true) // the first pass may take longer
		time.Sleep(2 * time.Minute)
		alive(false)
		last = time.Now()
		alive(true)
		time.Sleep(11 * time.Minute)
		alive(false)
	})
}

type roundTrip func(*http.Request) (*http.Response, error)

func (r roundTrip) RoundTrip(q *http.Request) (*http.Response, error) { return r(q) }

func TestRunBeatsAndAlertsEveryMinute(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		beats := make(chan time.Time, 100)
		f.client = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			beats <- time.Now()
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(""))}, nil
		})}
		f.Config.Alerts.Heartbeat = "https://beat.test/key"
		f.sweep.Halted = true
		f.restart()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- f.o.Run(ctx) }()
		time.Sleep(10*time.Minute + time.Second)
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("Run ended with %v", err)
		}
		synctest.Wait()
		if len(beats) != 11 || len(f.sent) != 1 {
			t.Errorf("%d heartbeats and %d alerts in ten minutes, want 11 and 1", len(beats), len(f.sent))
		}
	})
}

func TestHeartbeatKeepsItsAddressSecret(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		f.client = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) { return nil, errors.New("refused") })}
		f.Config.Alerts.Heartbeat = "https://beat.test/key"
		f.restart()
		if err := f.o.Heartbeat(t.Context()); err == nil || strings.Contains(err.Error(), "key") {
			t.Errorf("error %v, want one without the address", err)
		}
	})
}

func TestMetrics(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		f.env("fine", func(*core.Environment) {})
		f.env("broken", state(core.StateFailed))
		queued := time.Now()
		f.env("waiting", func(e *core.Environment) { e.State, e.QueuedAt = core.StateProvisioning, &queued })
		f.snapshot, f.hostSeen = time.Now(), time.Now()
		f.shared["redis"] = core.SharedHealth{}
		f.git.Failing = map[core.RepoName]string{}
		_ = f.pass(0)
		f.git.Failing["web"] = "timeout"
		time.Sleep(90 * time.Second)

		f.o.StepDone(reconciler.StepResult{Step: core.StepStart, Duration: 2 * time.Second})
		f.o.StepDone(reconciler.StepResult{Step: core.StepStart, Err: core.Errorf(core.ReasonApplyFailed, "gone")})
		f.o.StepDone(reconciler.StepResult{Step: core.StepStart, Err: errors.New("superseded")})
		f.o.StepDone(reconciler.StepResult{Step: core.StepReport, Ready: 25 * time.Second})
		registry := f.o.CountRegistryFailures(f.Registry)
		f.Registry.SetDown(true)
		_, _, _ = registry.Resolve(t.Context(), "reg.test/p/api", "x")
		late, cancel := context.WithTimeout(t.Context(), 0)
		defer cancel()
		_, _, _ = registry.Resolve(late, "reg.test/p/api", "x")
		ended, cancel := context.WithCancel(t.Context())
		cancel()
		_, _, _ = registry.Resolve(ended, "reg.test/p/api", "x") // says nothing about the registry
		f.Registry.SetDown(false)
		_, _, _ = registry.Resolve(t.Context(), "reg.test/p/api", "x")
		f.o.Registerer().MustRegister(prometheus.NewCounter(prometheus.CounterOpts{Name: "bento_other_total"}))

		w := httptest.NewRecorder()
		f.o.Metrics().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		if w.Code != 200 {
			t.Fatalf("status %d: %s", w.Code, w.Body)
		}
		contains(t, w.Body.String(),
			`bento_environments{state="ready"} 1`, `bento_environments{state="failed"} 1`, `bento_environments{state="stopped"} 0`,
			`bento_queue_length 1`, `bento_queue_wait_seconds{env="waiting"} 90`,
			`bento_reconcile_step_duration_seconds_count{step="`+string(core.StepStart)+`"} 3`,
			`bento_reconcile_step_failures_total{reason="`+string(core.ReasonApplyFailed)+`",step="`+string(core.StepStart)+`"} 1`,
			`reason="other"`,
			`bento_revision_ready_seconds_bucket{le="20"} 0`, `bento_revision_ready_seconds_bucket{le="30"} 1`, `bento_revision_ready_seconds_count 1`,
			`bento_host_memory_bytes{host="h1",kind="reserved"} 5.36870912e+10`, `bento_host_disk_bytes{host="h1",kind="free"}`,
			`bento_runner_connected{host="h1"} 1`, `bento_runner_heartbeat_age_seconds{host="h1"} 90`,
			`bento_runner_info{docker_version="29.0",host="h1",version="v1"} 1`,
			`bento_intake_poll_age_seconds{repository="web"} 90`, `bento_intake_poll_age_seconds{repository="api"} 0`,
			`bento_snapshot_age_seconds 90`, `bento_shared_up{name="postgres"} 1`, `bento_shared_up{name="redis"} 0`,
			`bento_registry_failures_total 2`, `bento_git_token_rejected 0`, `bento_sweep_halted 0`, `bento_other_total 0`)
	})
}

func TestARepositoryThatLeftTheCatalogHasNoPollAge(t *testing.T) {
	bubble(t, func(t *testing.T, f *fixture) {
		const age = `bento_intake_poll_age_seconds{repository="web"}`
		scrape := func() string {
			w := httptest.NewRecorder()
			f.o.Metrics().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
			return w.Body.String()
		}
		contains(t, scrape(), age)
		maps.DeleteFunc(f.Cat.Components, func(_ string, d core.Descriptor) bool { return d.Repository == "web" })
		if strings.Contains(scrape(), age) {
			t.Error("its age goes on growing")
		}
	})
}

package observe

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"bento/internal/core"
	"bento/internal/reconciler"
)

// metrics that count. Everything else is read from the facts at each scrape.
type metrics struct {
	steps    *prometheus.HistogramVec
	ready    prometheus.Histogram
	failures *prometheus.CounterVec
	registry prometheus.Counter
}

func newMetrics() metrics {
	return metrics{
		steps: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "bento_reconcile_step_duration_seconds", Help: "Duration of executed reconcile steps.",
			Buckets: []float64{.05, .25, 1, 5, 15, 30, 60, 120, 300, 600, 1800}}, []string{"step"}),
		ready: prometheus.NewHistogram(prometheus.HistogramOpts{Name: "bento_revision_ready_seconds", Help: "Time from the creation of a revision until it is ready for the first time.",
			Buckets: []float64{5, 10, 15, 20, 30, 45, 60, 90, 120, 180, 300, 600, 900}}),
		failures: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "bento_reconcile_step_failures_total", Help: "Failed reconcile steps by reason code."}, []string{"step", "reason"}),
		registry: prometheus.NewCounter(prometheus.CounterOpts{Name: "bento_registry_failures_total", Help: "Registry checks that got no answer."}),
	}
}

func (m metrics) register(o *Observer) {
	o.registry.MustRegister(m.steps, m.ready, m.failures, m.registry, collector{o},
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
}

// Registerer takes the metrics of other packages, such as the proxy's.
func (o *Observer) Registerer() prometheus.Registerer { return o.registry }

// Metrics serves /metrics.
func (o *Observer) Metrics() http.Handler {
	return promhttp.HandlerFor(o.registry, promhttp.HandlerOpts{ErrorHandling: promhttp.ContinueOnError})
}

// StepDone is for reconciler.Deps.Observe.
func (o *Observer) StepDone(r reconciler.StepResult) {
	o.metrics.steps.WithLabelValues(string(r.Step)).Observe(r.Duration.Seconds())
	if r.Ready > 0 {
		o.metrics.ready.Observe(r.Ready.Seconds())
	}
	if r.Err == nil {
		return
	}
	// Waiting for an image and a newer intent also end a step with an error, but
	// one without a reason code.
	reason := "other"
	if e, ok := errors.AsType[*core.Error](r.Err); ok {
		reason = string(e.Reason)
	}
	o.metrics.failures.WithLabelValues(string(r.Step), reason).Inc()
}

// CountRegistryFailures wraps the registry client that everything else uses.
func (o *Observer) CountRegistryFailures(r core.Registry) core.Registry {
	return countingRegistry{r, o.metrics.registry}
}

type countingRegistry struct {
	core.Registry
	failures prometheus.Counter
}

func (c countingRegistry) Resolve(ctx context.Context, image, tag string) (core.Digest, bool, error) {
	d, found, err := c.Registry.Resolve(ctx, image, tag)
	if err != nil && !errors.Is(ctx.Err(), context.Canceled) {
		c.failures.Inc()
	}
	return d, found, err
}

func gauge(name, help string, labels ...string) *prometheus.Desc {
	return prometheus.NewDesc("bento_"+name, help, labels, nil)
}

var (
	descEnvironments = gauge("environments", "Environments by state.", "state")
	descQueue        = gauge("queue_length", "Environments that wait for memory.")
	descQueueWait    = gauge("queue_wait_seconds", "How long a queued environment has been waiting.", "env")
	descMemory       = gauge("host_memory_bytes", "Memory of a host: total, used, capacity for environments, reserved by them.", "host", "kind")
	descDisk         = gauge("host_disk_bytes", "Disk of a host: total, free.", "host", "kind")
	descConnected    = gauge("runner_connected", "Whether the runner is connected.", "host")
	descHeartbeat    = gauge("runner_heartbeat_age_seconds", "Time since the last heartbeat of a runner.", "host")
	descRunner       = gauge("runner_info", "Versions of a runner.", "host", "version", "docker_version")
	descPoll         = gauge("intake_poll_age_seconds", "Time since a repository was last read.", "repository")
	descToken        = gauge("git_token_rejected", "Whether the Git host rejects the token.")
	descSnapshot     = gauge("snapshot_age_seconds", "Time since the last successful snapshot.")
	descShared       = gauge("shared_up", "Whether a shared server or service passes its check.", "name")
	descBaseline     = gauge("baseline_ok", "Whether the last check of the newest main images passed.")
	descSweep        = gauge("sweep_halted", "Whether the orphan sweep waits for a confirmation.")
)

const scrapeTimeout = 10 * time.Second

type collector struct{ o *Observer }

func (c collector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{descEnvironments, descQueue, descQueueWait, descMemory, descDisk, descConnected, descHeartbeat, descRunner,
		descPoll, descToken, descSnapshot, descShared, descBaseline, descSweep} {
		ch <- d
	}
}

func (c collector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), scrapeTimeout)
	defer cancel()
	f := c.o.facts(ctx)
	set := func(d *prometheus.Desc, v float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, labels...)
	}
	flag := func(d *prometheus.Desc, on bool, labels ...string) {
		v := 0.0
		if on {
			v = 1
		}
		set(d, v, labels...)
	}
	if f.EnvironmentsErr == nil {
		states, queued := map[core.State]int{}, 0
		for _, s := range []core.State{core.StateRequested, core.StateResolving, core.StateProvisioning, core.StateMigrating, core.StateStarting,
			core.StateReady, core.StateDegraded, core.StateStopped, core.StateFailed, core.StateDestroying} {
			states[s] = 0
		}
		for _, e := range f.Environments {
			states[e.State]++
			if e.QueuedAt != nil {
				queued++
				set(descQueueWait, f.Now.Sub(*e.QueuedAt).Seconds(), e.Name)
			}
		}
		for s, n := range states {
			set(descEnvironments, float64(n), string(s))
		}
		set(descQueue, float64(queued))
	}
	for _, h := range f.Hosts {
		id := string(h.ID)
		for kind, v := range map[string]int64{"total": h.MemoryTotal, "used": h.MemoryUsed, "capacity": h.Capacity, "reserved": h.Reserved} {
			set(descMemory, float64(v), id, kind)
		}
		set(descDisk, float64(h.DiskTotal), id, "total")
		set(descDisk, float64(h.DiskFree), id, "free")
		flag(descConnected, h.Connected, id)
		set(descHeartbeat, f.Now.Sub(h.LastHeartbeat).Seconds(), id)
		set(descRunner, 1, id, h.Version, h.DockerVersion)
	}
	for repo, at := range c.o.repositories(f.Git, f.Now) {
		set(descPoll, f.Now.Sub(at).Seconds(), string(repo))
	}
	flag(descToken, f.Git.TokenRejected)
	if !f.Snapshot.IsZero() {
		set(descSnapshot, f.Now.Sub(f.Snapshot).Seconds())
	}
	for name, h := range f.Shared {
		flag(descShared, h.OK, name)
	}
	if f.BaselineErr == nil && !f.Baseline.FinishedAt.IsZero() {
		flag(descBaseline, f.Baseline.OK)
	}
	if f.SweepErr == nil {
		flag(descSweep, f.Sweep.Halted)
	}
}

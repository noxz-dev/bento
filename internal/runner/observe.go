package runner

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"

	"bento/internal/build"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/gate"
)

const (
	refreshEvery     = 30 * time.Second
	refreshAtMost    = time.Second
	probeTick        = time.Second
	probeStarting    = 2 * time.Second
	probeHealthy     = 10 * time.Second
	probeTimeout     = 5 * time.Second
	maxHealthAnswer  = 1 << 20
	unhealthyAfter   = 3 // failed probes in a row, once a service was healthy
	defaultStartTime = time.Minute
	gateDialTimeout  = 10 * time.Second
	publishedWait    = 300 * time.Millisecond
	logKeep          = 7 * 24 * time.Hour
	logCap           = 4 << 30 // bytes on disk
)

// observer holds what is known about the containers on this host.
type observer struct {
	changed chan struct{} // the state report has something new
	poke    chan struct{} // look at the containers again
	ready   chan struct{} // closed when the first report is complete
	once    sync.Once

	refreshing sync.Mutex

	mu         sync.Mutex
	containers []container
	health     map[string]*probed // by container ID
	memory     map[string]int64   // by container ID, 12 characters
	cpu        map[string]float64 // likewise, 1 is one whole CPU
	ticks      cpuTicks           // at the last heartbeat
	cpuUsed    float64
	last       []byte // report without memory numbers, to notice a change
	host       core.HostInfo
	hostAt     time.Time
	dockerRoot string
}

type probed struct {
	started time.Time // State.StartedAt it belongs to
	status  string
	fails   int
	next    time.Time
}

func newObserver() *observer {
	return &observer{
		changed: make(chan struct{}, 1), poke: make(chan struct{}, 1), ready: make(chan struct{}),
		health: map[string]*probed{}, memory: map[string]int64{},
	}
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// watchEvents turns docker's events into a look at the containers. Events are
// only a hint: a missed one is made up for by the next regular look.
func (r *runner) watchEvents(ctx context.Context) {
	for ctx.Err() == nil {
		err := r.docker.Run(ctx, Command{Args: []string{
			"events", "--filter", "type=container", "--filter", "label=" + labelPrefix + "=" + r.opts.Prefix,
			"--filter", "label=" + labelHost + "=" + string(r.opts.HostID), "--format", "{{.Action}}",
		}, Stdout: &lineWriter{f: func(action string) {
			if !strings.HasPrefix(action, "exec_") {
				signal(r.observer.poke)
			}
		}}})
		if ctx.Err() != nil {
			return
		}
		slog.Warn("docker events ended", "error", err)
		signal(r.observer.poke)
		pause(ctx, 5*time.Second)
	}
}

// lineWriter calls f for each complete line written to it.
type lineWriter struct {
	f   func(string)
	buf []byte
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			return len(p), nil
		}
		w.f(strings.TrimSpace(string(w.buf[:i])))
		w.buf = w.buf[i+1:]
	}
}

// observe looks at the containers on each hint and at regular times.
func (r *runner) observe(ctx context.Context) {
	for {
		if err := r.refresh(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("containers could not be listed", "error", err)
		}
		r.opts.Alive() // also after an error: a restart does not help when Docker is down
		if !pause(ctx, refreshAtMost) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-r.observer.poke:
		case <-time.After(refreshEvery):
		}
	}
}

// refresh reads the containers of this installation and brings the log
// readers and the report in line with them.
func (r *runner) refresh(ctx context.Context) error {
	o := r.observer
	o.refreshing.Lock()
	defer o.refreshing.Unlock()
	open := r.capture.Open()
	list, err := r.ownContainers(ctx)
	if err != nil {
		return err
	}
	list = slices.DeleteFunc(list, container.helper)
	present := map[string]bool{}
	for _, c := range list {
		present[c.short()] = true
		if !c.State.StartedAt.IsZero() {
			if _, err := r.capture.Track(r.ctx, c, r.revisionOf(c)); err != nil {
				slog.Error("a log cannot be stored", "instance", c.short(), "error", err)
			}
		}
	}
	for _, id := range open {
		if !present[id] {
			r.capture.End(id, time.Time{})
		}
	}
	if r.tunnels != nil {
		r.tunnels.sync(r.ctx, r.wg, list)
	}
	o.mu.Lock()
	o.containers = list
	for id := range o.health {
		if !slices.ContainsFunc(list, func(c container) bool { return c.ID == id }) {
			delete(o.health, id)
		}
	}
	o.mu.Unlock()
	r.settle(list)
	r.keepers.sync(r.ctx, r.wg, list, r.projects.mark)
	r.notice()
	return nil
}

// notice signals a report when anything but memory and CPU use differs from the last one.
func (r *runner) notice() {
	projects := r.states()
	for _, p := range projects {
		for i := range p.Containers {
			p.Containers[i].MemoryBytes, p.Containers[i].CPU = 0, 0
		}
	}
	raw, _ := json.Marshal(projects)
	o := r.observer
	o.mu.Lock()
	differs := !bytes.Equal(raw, o.last)
	o.last = raw
	o.mu.Unlock()
	if differs {
		signal(o.changed)
	}
}

// Projects reads the current state instead of answering from memory.
func (r *runner) Projects(ctx context.Context) ([]core.ProjectState, error) {
	if err := r.refresh(ctx); err != nil {
		return nil, core.Wrap(core.ReasonApplyFailed, err, "read the containers")
	}
	return r.states(), nil
}

// report waits for the first complete look, so that a restarted runner does
// not report healthy services as starting.
func (r *runner) report(ctx context.Context) (core.StateReport, error) {
	select {
	case <-r.observer.ready:
	case <-ctx.Done():
		return core.StateReport{}, ctx.Err()
	}
	return core.StateReport{Host: r.opts.HostID, Projects: r.states()}, nil
}

// states lists every project of this installation: those with a container and
// those that only have a directory left.
func (r *runner) states() []core.ProjectState {
	byName := map[string]*core.ProjectState{}
	for _, rec := range r.projects.all() {
		byName[rec.Name] = &core.ProjectState{Name: rec.Name, Env: rec.Env, Revision: rec.Revision, Containers: []core.ContainerState{}}
	}
	o := r.observer
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, c := range o.containers {
		if c.door() {
			continue // part of the service behind it
		}
		name := c.label(labelProject)
		p := byName[name]
		if p == nil {
			p = &core.ProjectState{Name: name, Env: core.EnvID(c.label(labelEnv))}
			byName[name] = p
		}
		state := core.ContainerState{
			Service: c.component(), Instance: c.short(), State: c.State.Status, Health: o.healthOf(c),
			ExitCode: c.State.ExitCode, Restarts: c.RestartCount, MemoryBytes: o.memory[c.short()], CPU: o.cpu[c.short()],
			Commit: core.Commit(c.label(labelCommit)), StartedAt: c.State.StartedAt,
		}
		if c.sleeper() {
			door, ok := doorOf(o.containers, c)
			switch {
			case !ok:
				continue // nobody reaches it, so it is as good as gone
			case !door.up():
				state.State, state.Health, state.ExitCode, state.Restarts = door.State.Status, core.Unhealthy, door.State.ExitCode, door.RestartCount
			case r.projects.mark(name, c.label(labelService)) != "":
				state.State, state.Health, state.ExitCode, state.MemoryBytes, state.CPU = core.Asleep, core.Healthy, 0, 0, 0
			}
		}
		p.Containers = append(p.Containers, state)
	}
	out := make([]core.ProjectState, 0, len(byName))
	for _, p := range byName {
		slices.SortFunc(p.Containers, func(a, b core.ContainerState) int {
			return cmp.Or(strings.Compare(a.Service, b.Service), strings.Compare(a.Instance, b.Instance))
		})
		out = append(out, *p)
	}
	slices.SortFunc(out, func(a, b core.ProjectState) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// healthOf needs o.mu.
func (o *observer) healthOf(c container) string {
	switch {
	case c.State.Status == "created":
		return core.HealthStarting
	case !c.State.Running || c.State.Restarting:
		return core.Unhealthy
	}
	if p := o.health[c.ID]; p != nil && p.started.Equal(c.State.StartedAt) {
		return p.status
	}
	return core.HealthStarting
}

// probe checks each running container's health through its gate.
func (r *runner) probe(ctx context.Context) {
	o := r.observer
	t := time.NewTicker(probeTick)
	defer t.Stop()
	for {
		r.probeDue(ctx, time.Now())
		if ctx.Err() == nil {
			o.once.Do(func() { close(o.ready) })
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (r *runner) probeDue(ctx context.Context, now time.Time) {
	o := r.observer
	type due struct {
		c     container
		p     *probed
		entry *core.Health
	}
	var list []due
	o.mu.Lock()
	for _, c := range o.containers {
		if !c.State.Running || c.State.Restarting {
			continue
		}
		p := o.health[c.ID]
		if p == nil || !p.started.Equal(c.State.StartedAt) {
			p = &probed{started: c.State.StartedAt, status: core.HealthStarting}
			o.health[c.ID] = p
		}
		if now.Before(p.next) {
			continue
		}
		rec, _ := r.projects.get(c.label(labelProject))
		var h *core.Health
		if !c.job() {
			h = rec.Services[c.label(labelService)].Health
		}
		list = append(list, due{c, p, h})
	}
	o.mu.Unlock()
	var g errgroup.Group
	g.SetLimit(32)
	for _, d := range list {
		g.Go(func() error {
			ok := r.probeOne(ctx, d.c, d.entry)
			if ctx.Err() != nil {
				return nil
			}
			start := defaultStartTime
			if d.entry != nil {
				start = cmp.Or(d.entry.Timeout.D(), defaultStartTime)
			}
			o.mu.Lock()
			d.p.update(ok, time.Now(), start)
			o.mu.Unlock()
			return nil
		})
	}
	g.Wait()
	if len(list) > 0 {
		checked := make([]container, 0, len(list))
		for _, d := range list {
			checked = append(checked, d.c)
		}
		r.settle(checked)
		r.notice()
	}
}

func (p *probed) update(ok bool, now time.Time, start time.Duration) {
	p.next = now.Add(probeStarting)
	switch {
	case ok:
		p.status, p.fails = core.Healthy, 0
		p.next = now.Add(probeHealthy)
	case p.status == core.Healthy:
		if p.fails++; p.fails >= unhealthyAfter {
			p.status = core.Unhealthy
		}
	case p.status == core.HealthStarting && now.Sub(p.started) > start:
		p.status = core.Unhealthy
	}
}

// probeOne reports whether a running container is healthy. Without a health
// entry, running is healthy unless the image brings a check of its own. A
// project without a gate, such as the platform's, is probed on its published
// ports.
func (r *runner) probeOne(ctx context.Context, c container, h *core.Health) bool {
	image := c.State.Health == nil || c.State.Health.Status == "healthy" || c.State.Health.Status == "none"
	if h == nil {
		return image
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	service := c.label(labelService)
	env := core.EnvID(c.label(labelEnv))
	addr, gated := r.route(env, service, h.Port)
	if !gated && addr == "" {
		return image && len(c.NetworkSettings.Networks) > 0 // nobody reaches it without one
	}
	conn, _, err := r.connect(ctx, env, service, h.Port)
	if err != nil {
		return false
	}
	defer conn.Close()
	if h.HTTP == "" {
		return gated || stays(conn)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(service, strconv.Itoa(h.Port))+h.HTTP, nil)
	if err != nil {
		return false
	}
	req.Close = true
	req.Header.Set("User-Agent", "bento-health")
	if req.Write(conn) != nil {
		return false
	}
	resp, err := http.ReadResponse(bufio.NewReader(io.LimitReader(conn, maxHealthAnswer)), req) // headers can go on for ever
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode < 400
}

// stays reports whether a connection to a published port is kept. Docker's own
// proxy accepts before it knows whether the service does, and closes when not.
func stays(conn net.Conn) bool {
	conn.SetReadDeadline(time.Now().Add(publishedWait))
	_, err := conn.Read(make([]byte, 1))
	return err == nil || errors.Is(err, os.ErrDeadlineExceeded)
}

// OpenStream connects to a service of an environment, through its gate or, in
// a project without one, to the port that Docker published for it.
func (r *runner) OpenStream(ctx context.Context, env core.EnvID, service string, port int) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, gateDialTimeout)
	defer cancel()
	conn, refused, err := r.connect(ctx, env, service, port)
	if err != nil && !refused {
		// A container may have been replaced a moment ago, and with it the port.
		if rerr := r.refresh(ctx); rerr == nil {
			conn, _, err = r.connect(ctx, env, service, port)
		}
	}
	return conn, err
}

// connect opens one connection. refused means that the gate answered, so a new
// look at the containers would not help.
func (r *runner) connect(ctx context.Context, env core.EnvID, service string, port int) (conn net.Conn, refused bool, err error) {
	addr, gated := r.route(env, service, port)
	unhealthy := func(format string, a ...any) error {
		e := core.Errorf(core.ReasonServiceUnhealthy, "%s does not accept connections: %s", service, fmt.Sprintf(format, a...))
		e.Component = service
		return e
	}
	if addr == "" {
		if gated {
			return nil, false, core.Errorf(core.ReasonGateDown, "environment %s has no running gate on this host", env)
		}
		return nil, false, unhealthy("it does not run, or port %d is not published", port)
	}
	conn, err = (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		if gated {
			return nil, false, core.Wrap(core.ReasonGateDown, err, "the gate does not answer")
		}
		return nil, false, unhealthy("%v", err)
	}
	if !gated {
		return conn, false, nil
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	err = gate.Connect(conn, service, port)
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err == nil {
		return conn, false, nil
	}
	conn.Close()
	if refusal, ok := errors.AsType[*gate.ConnectError](err); ok {
		return nil, true, unhealthy("%s", refusal.Message)
	}
	return nil, false, core.Wrap(core.ReasonGateDown, err, "the gate does not answer")
}

// route finds the loopback address that leads to a service: the gate's, or the
// service's own when the project has no gate. An environment that is not here
// counts as gated.
func (r *runner) route(env core.EnvID, service string, port int) (addr string, gated bool) {
	o := r.observer
	o.mu.Lock()
	defer o.mu.Unlock()
	here := false
	for _, c := range o.containers {
		if c.label(labelEnv) != string(env) {
			continue
		}
		here = true
		if c.label(labelService) == core.GateService {
			gated = true
			if a := c.published(gate.IngressPort); a != "" && c.State.Running {
				return a, true
			}
		} else if rec, _ := r.projects.get(c.label(labelProject)); rec.Services[core.GateService].Service != "" {
			gated = true // someone removed its container
		}
		if c.label(labelService) == service && !c.job() && c.State.Running {
			addr = cmp.Or(addr, c.published(port))
		}
	}
	if gated || !here {
		return "", true
	}
	return addr, false
}

// Logs answers from this host's disk.
func (r *runner) Logs(_ context.Context, q core.LogQuery) (core.LogPage, error) {
	return r.capture.page(q)
}

// usage reads memory use, which docker can only sample.
func (r *runner) usage(ctx context.Context) {
	for {
		o := r.observer
		args := []string{"stats", "--no-stream", "--format", "{{.ID}}\t{{.MemUsage}}\t{{.CPUPerc}}"}
		o.mu.Lock()
		for _, c := range o.containers {
			if c.State.Running {
				args = append(args, c.ID)
			}
		}
		o.mu.Unlock()
		var out string
		var err error
		if len(args) > 4 {
			out, err = output(ctx, r.docker, args...)
			if err != nil && !missing(err) && ctx.Err() == nil {
				slog.Warn("memory use not read", "error", err)
			}
		}
		if err == nil {
			memory, cpu := map[string]int64{}, map[string]float64{}
			for line := range strings.Lines(out) {
				id, use, _ := strings.Cut(strings.TrimSpace(line), "\t")
				use, percent, _ := strings.Cut(use, "\t")
				if n, err := strconv.ParseFloat(strings.TrimSuffix(percent, "%"), 64); err == nil {
					cpu[shortID(id)] = n / 100
				}
				used, _, _ := strings.Cut(use, "/")
				if n, err := config.ParseBytes(used); err == nil {
					memory[shortID(id)] = int64(n)
				}
			}
			o.mu.Lock()
			o.memory, o.cpu = memory, cpu
			o.mu.Unlock()
		}
		if !pause(ctx, refreshEvery) {
			return
		}
	}
}

// info describes the host for a heartbeat. What docker says is kept for a
// while, so a slow daemon does not make the host look lost.
func (r *runner) info(ctx context.Context) core.HostInfo {
	o := r.observer
	o.mu.Lock()
	info, at, root := o.host, o.hostAt, o.dockerRoot
	var used int64
	var cpu float64
	for _, n := range o.memory {
		used += n
	}
	for _, n := range o.cpu {
		cpu += n
	}
	o.mu.Unlock()
	if time.Since(at) > 5*time.Minute {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		out, err := output(ctx, r.docker, "info", "--format", "{{.ServerVersion}}\t{{.MemTotal}}\t{{.DockerRootDir}}\t{{.NCPU}}")
		if f := strings.Split(out, "\t"); err == nil && len(f) == 4 {
			info.DockerVersion, root = f[0], f[2]
			info.MemoryTotal, _ = strconv.ParseInt(f[1], 10, 64)
			info.CPUs, _ = strconv.Atoi(f[3])
			o.mu.Lock()
			o.host, o.hostAt, o.dockerRoot = info, time.Now(), root
			o.mu.Unlock()
		} else if err != nil {
			slog.Warn("docker does not describe itself", "error", err)
		}
	}
	info.ID, info.Version, info.Platform, info.StartedAt = r.opts.HostID, r.opts.Version, r.opts.Platform, r.started
	info.Build, info.Arch, info.SelfUpdate = build.ID(), build.Platform, r.opts.Update != nil
	info.UpdateProblem, info.Sleeps = r.opts.UpdateProblem(), true
	info.MemoryUsed = used
	if n, ok := memoryInUse(); ok {
		info.MemoryUsed = n
	}
	if n, ok := o.cpuInUse(); ok {
		info.CPUUsed = n
	} else if info.CPUs > 0 {
		info.CPUUsed = min(cpu/float64(info.CPUs), 1)
	}
	var disk syscall.Statfs_t
	if syscall.Statfs(root, &disk) != nil { // docker may run in a virtual machine
		if syscall.Statfs(r.opts.DataDir, &disk) != nil {
			return info
		}
	}
	info.DiskTotal = int64(disk.Blocks) * int64(disk.Bsize)
	info.DiskFree = int64(disk.Bavail) * int64(disk.Bsize)
	return info
}

// memoryInUse is the whole host's use, which includes what is not a container.
func memoryInUse() (int64, bool) {
	if runtime.GOOS != "linux" {
		return 0, false
	}
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, false
	}
	values := map[string]int64{}
	for line := range strings.Lines(string(raw)) {
		if f := strings.Fields(line); len(f) >= 2 {
			n, _ := strconv.ParseInt(f[1], 10, 64)
			values[strings.TrimSuffix(f[0], ":")] = n << 10
		}
	}
	return values["MemTotal"] - values["MemAvailable"], values["MemTotal"] > 0
}

// cpuTicks is the time that all CPUs together have spent since the host started.
type cpuTicks struct{ busy, total uint64 }

// cpuInUse is the whole host's use since the last heartbeat.
func (o *observer) cpuInUse() (float64, bool) {
	if runtime.GOOS != "linux" {
		return 0, false
	}
	raw, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, false
	}
	now, ok := parseTicks(string(raw))
	if !ok {
		return 0, false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.ticks.total > 0 && now.total > o.ticks.total && now.busy >= o.ticks.busy {
		o.cpuUsed = float64(now.busy-o.ticks.busy) / float64(now.total-o.ticks.total)
	}
	o.ticks = now
	return o.cpuUsed, true
}

// parseTicks reads the first line of /proc/stat: user, nice, system, idle,
// iowait, irq, softirq and steal. What follows is part of user already.
func parseTicks(stat string) (t cpuTicks, ok bool) {
	line, _, _ := strings.Cut(stat, "\n")
	f := strings.Fields(line)
	if len(f) < 6 || f[0] != "cpu" {
		return t, false
	}
	for i, field := range f[1:min(len(f), 9)] {
		n, err := strconv.ParseUint(field, 10, 64)
		if err != nil {
			return t, false
		}
		t.total += n
		if i != 3 && i != 4 {
			t.busy += n
		}
	}
	return t, true
}

// housekeeping deletes old results, logs and images.
func (r *runner) housekeeping(ctx context.Context) {
	for {
		if !pause(ctx, 10*time.Minute) {
			return
		}
		r.jobs.prune(time.Now())
		if list, err := r.ownContainers(ctx, labelRun); err == nil {
			r.resumeJobs(list)
		}
		r.capture.prune(logKeep, logCap)
		if err := r.images.prune(ctx, r.projects.images()); err != nil && ctx.Err() == nil {
			slog.Warn("images not pruned", "error", err)
		}
	}
}

package reconcilertest

import (
	"context"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"bento/internal/core"
)

// Host is a Docker host with its runner. It outlives the control process, like
// a real one, and does what Compose does: only services that differ are recreated.
type Host struct {
	w    *World
	Info core.HostInfo

	mu        sync.Mutex
	connected bool
	projects  map[string]*project
	jobs      map[string]*job
	instances int
}

type project struct {
	env        core.EnvID
	revision   int
	containers map[string]*container
}

type container struct {
	service  string
	commit   core.Commit
	hash     string
	instance string
	values   map[string]core.Value
	started  time.Time
	stopped  bool
	probed   bool
}

type job struct {
	done chan struct{}
	res  core.JobResult
}

const (
	startup = 3 * time.Second
	jobTime = 10 * time.Second
)

// SetConnected cuts the connection to the control process or brings it back.
// The containers keep running.
func (h *Host) SetConnected(up bool) {
	h.mu.Lock()
	changed := h.connected != up
	h.connected = up
	h.mu.Unlock()
	m := h.w.current()
	if !changed || m == nil {
		return
	}
	if up {
		m.HostConnected(h.Info)
		m.StateReported(h.report())
	} else {
		m.HostDisconnected(h.Info.ID)
	}
}

// Kill removes a container behind the runner's back.
func (h *Host) Kill(env core.EnvID, service string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range h.projects {
		if p.env == env {
			delete(p.containers, service)
		}
	}
}

// Running maps the running services of an environment to their commits.
func (h *Host) Running(env core.EnvID) map[string]core.Commit {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]core.Commit{}
	for _, p := range h.projects {
		for name, c := range p.containers {
			if p.env == env && !c.stopped {
				out[name] = c.commit
			}
		}
	}
	return out
}

// Instances maps the services of an environment to their container IDs.
func (h *Host) Instances(env core.EnvID) map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]string{}
	for _, p := range h.projects {
		for name, c := range p.containers {
			if p.env == env {
				out[name] = c.instance
			}
		}
	}
	return out
}

func (h *Host) Projects(ctx context.Context) ([]core.ProjectState, error) {
	if err := h.available(ctx); err != nil {
		return nil, err
	}
	return h.report().Projects, nil
}

func (h *Host) available(ctx context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.connected {
		return core.Errorf(core.ReasonRunnerUnavailable, "host %s is not connected", h.Info.ID)
	}
	return ctx.Err()
}

func (h *Host) report() core.StateReport {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := core.StateReport{Host: h.Info.ID, Projects: []core.ProjectState{}}
	for _, name := range slices.Sorted(maps.Keys(h.projects)) {
		p := h.projects[name]
		s := core.ProjectState{Name: name, Env: p.env, Revision: p.revision}
		for _, service := range slices.Sorted(maps.Keys(p.containers)) {
			s.Containers = append(s.Containers, h.state(p, p.containers[service]))
		}
		r.Projects = append(r.Projects, s)
	}
	return r
}

func (h *Host) state(p *project, c *container) core.ContainerState {
	s := core.ContainerState{Service: c.service, Instance: c.instance, State: "running", Commit: c.commit, StartedAt: c.started, MemoryBytes: 100 << 20}
	switch {
	case c.stopped:
		s.State = "exited"
	case !c.probed:
	case time.Since(c.started) < startup:
		s.Health = "starting"
	case h.w.isBroken(c.service, c.commit) || !h.loggedIn(p, c.values):
		s.Health = "unhealthy"
	default:
		s.Health = "healthy"
	}
	return s
}

// loggedIn checks every database URL a container was started with.
func (h *Host) loggedIn(p *project, values map[string]core.Value) bool {
	for name, v := range values {
		if dep, ok := strings.CutSuffix(name, "_DB_URL"); ok {
			session, err := h.w.server(p.env, strings.ToLower(dep), p).Login(v.V)
			if err != nil {
				return false
			}
			session.Close()
		}
	}
	return true
}

func (h *Host) Apply(ctx context.Context, req core.ApplyRequest) (core.ApplyResult, error) {
	var res core.ApplyResult
	done, err := h.w.call(ctx, "apply")
	if err != nil {
		return res, err
	}
	if err := h.available(ctx); err != nil {
		return res, err
	}
	var file struct {
		Services map[string]map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal(req.Project.Compose, &file); err != nil {
		return res, err
	}
	h.mu.Lock()
	p := h.projects[req.Project.Name]
	if p == nil {
		p = &project{env: req.Project.Env, containers: map[string]*container{}}
		h.projects[req.Project.Name] = p
	}
	if req.Project.Revision < p.revision {
		h.mu.Unlock()
		return res, core.Errorf(core.ReasonConflict, "revision %d is older than %d", req.Project.Revision, p.revision)
	}
	p.revision = req.Project.Revision
	wanted := map[string]core.ProjectEntry{}
	for _, entry := range req.Project.Services {
		if entry.Kind != core.KindJob {
			wanted[entry.Service] = entry
		}
	}
	services := req.Services
	if len(services) == 0 {
		services = slices.Sorted(maps.Keys(wanted))
		for name := range p.containers {
			if _, ok := wanted[name]; !ok {
				delete(p.containers, name)
			}
		}
	}
	for _, name := range services {
		raw, _ := yaml.Marshal(file.Services[name])
		hash := string(raw)
		for _, key := range slices.Sorted(maps.Keys(req.Values[name])) {
			hash += key + "=" + req.Values[name][key].V + "\n"
		}
		old := p.containers[name]
		if old != nil && old.hash == hash && !slices.Contains(req.Recreate, name) {
			if old.stopped {
				old.stopped, old.started = false, time.Now()
			}
			continue
		}
		h.instances++
		p.containers[name] = &container{
			service: name, commit: wanted[name].Commit, hash: hash, instance: fmt.Sprintf("%s-%d", h.Info.ID, h.instances),
			values: req.Values[name], started: time.Now(), probed: wanted[name].Health != nil,
		}
		res.Recreated = append(res.Recreated, name)
	}
	h.mu.Unlock()
	h.w.note("apply", req.Project.Env, res.Recreated...)
	return res, done()
}

func (h *Host) Stop(ctx context.Context, name string) error {
	return h.mutate(ctx, "stop", name, func() {
		if p := h.projects[name]; p != nil {
			for _, c := range p.containers {
				c.stopped = true
			}
		}
	})
}

func (h *Host) Remove(ctx context.Context, name string) error {
	return h.mutate(ctx, "remove", name, func() {
		if p := h.projects[name]; p != nil {
			h.w.Servers.Delete(string(p.env) + "/postgres")
			delete(h.projects, name)
		}
	})
}

func (h *Host) mutate(ctx context.Context, op, name string, change func()) error {
	done, err := h.w.call(ctx, op)
	if err != nil {
		return err
	}
	if err := h.available(ctx); err != nil {
		return err
	}
	h.mu.Lock()
	var env core.EnvID
	if p := h.projects[name]; p != nil {
		env = p.env
	}
	change()
	h.mu.Unlock()
	h.w.note(op, env)
	return done()
}

func (h *Host) RunJob(ctx context.Context, req core.JobRequest) (core.JobResult, error) {
	done, err := h.w.call(ctx, "job")
	if err != nil {
		return core.JobResult{}, err
	}
	if err := h.available(ctx); err != nil {
		return core.JobResult{}, err
	}
	h.mu.Lock()
	j := h.jobs[req.RunID]
	if j == nil {
		j = &job{done: make(chan struct{})}
		h.jobs[req.RunID] = j
		p := h.projects[req.Project.Name]
		h.w.note("job", req.Project.Env, req.Component)
		h.w.life.Go(func() { h.runJob(j, p, req) })
	}
	h.mu.Unlock()
	select {
	case <-j.done:
		return j.res, done()
	case <-ctx.Done():
		return core.JobResult{}, ctx.Err()
	}
}

func (h *Host) runJob(j *job, p *project, req core.JobRequest) {
	defer close(j.done)
	j.res = core.JobResult{StartedAt: time.Now(), Instance: "job-" + req.RunID}
	d := h.w.jobDuration(req.Component)
	select {
	case <-time.After(min(d, req.Timeout.D())):
	case <-h.w.end:
		return
	}
	j.res.FinishedAt = time.Now()
	var commit core.Commit
	for _, e := range req.Project.Services {
		if e.Service == req.Component {
			commit = e.Commit
		}
	}
	h.mu.Lock()
	reachable := p != nil && p.containers[core.GateService] != nil && h.loggedIn(p, req.Values[req.Component])
	h.mu.Unlock()
	switch {
	case d > req.Timeout.D():
		j.res.TimedOut, j.res.ExitCode = true, 137
	case h.w.isBroken(req.Component, commit) || !reachable:
		j.res.ExitCode = 1
	default:
		j.res.Report, j.res.ReportName = []byte("param="+req.Values[req.Component]["BENTO_PARAM_GREP"].V), "junit.xml"
	}
}

func (h *Host) Logs(ctx context.Context, q core.LogQuery) (core.LogPage, error) {
	if err := h.available(ctx); err != nil {
		return core.LogPage{}, err
	}
	return core.LogPage{Lines: []core.LogLine{{Text: "line of " + q.Component}}}, nil
}

// stream only says where it leads; the fake servers need no bytes.
type stream struct {
	net.Conn
	env     core.EnvID
	service string
}

func (h *Host) OpenStream(ctx context.Context, env core.EnvID, service string, _ int) (net.Conn, error) {
	if err := h.available(ctx); err != nil {
		return nil, err
	}
	a, b := net.Pipe()
	b.Close()
	return stream{a, env, service}, nil
}

// beat reports like a runner: a heartbeat every ten seconds, and the state
// when it changed.
func (h *Host) beat() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	last, beats := "", 0
	for {
		select {
		case <-h.w.end:
			return
		case <-t.C:
		}
		m := h.w.current()
		if h.available(context.Background()) != nil || m == nil {
			last = ""
			continue
		}
		if beats++; beats%10 == 0 {
			m.HostHeartbeat(h.Info)
		}
		r := h.report()
		if now := fmt.Sprint(r); now != last {
			last = now
			m.StateReported(r)
		}
	}
}

package reconcilertest

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"bento/internal/core"
	"bento/internal/driver/fake"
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
	remote    bool          // somebody else carries calls and reports
	lost      bool          // gone for good
	startup   time.Duration // 0: the default
	uses      map[core.EnvID]use
	images    map[string]chan struct{} // closed when the image is there
	pulls     []string
	kept      [][]string
	noFetch   int                  // calls of Fetch that fail
	old       bool                 // the runner is too old to know Fetch and CancelJob
	slept     map[string]time.Time // when a service was last reported asleep, by environment and service
}

// use is what each container of an environment takes.
type use struct {
	memory int64
	cpu    float64
}

type project struct {
	env        core.EnvID
	host       core.HostID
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
	crashing bool
	restarts int
	sleeps   bool // it has a door, which is part of it here
	asleep   bool
	waking   bool // it runs again, and is reported as asleep until its health is known
}

type job struct {
	ctx    context.Context // ends when the run is cancelled
	cancel context.CancelFunc
	done   chan struct{}
	res    core.JobResult
	of     string // project and component
}

func newJob(of string) *job {
	j := &job{done: make(chan struct{}), of: of}
	j.ctx, j.cancel = context.WithCancel(context.Background())
	return j
}

const (
	startup = 3 * time.Second
	jobTime = 10 * time.Second
)

// SetConnected cuts the connection to the control process or brings it back.
// The containers keep running.
func (h *Host) SetConnected(up bool) {
	h.mu.Lock()
	changed := h.connected != up && !h.lost
	if changed {
		h.connected = up
	}
	h.mu.Unlock()
	m := h.w.Manager()
	if !changed || m == nil || h.remote {
		return
	}
	if up {
		m.HostConnected(h.info())
		m.StateReported(h.Report())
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
	return h.Report().Projects, nil
}

func (h *Host) available(ctx context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.connected {
		return core.Errorf(core.ReasonRunnerUnavailable, "host %s is not connected", h.Info.ID)
	}
	return ctx.Err()
}

// Report is what the runner of the host would report now.
func (h *Host) Report() core.StateReport {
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
	s := core.ContainerState{Service: c.service, Instance: c.instance, State: "running", Commit: c.commit, StartedAt: c.started, MemoryBytes: 100 << 20, Restarts: c.restarts}
	if u, ok := h.uses[p.env]; ok {
		s.MemoryBytes, s.CPU = u.memory, u.cpu
	}
	starting := time.Since(c.started) < cmp.Or(h.startup, startup)
	c.waking = c.waking && starting
	switch {
	case c.stopped:
		s.State = "exited"
	case c.crashing:
		s.State, s.ExitCode = "restarting", 1
	case c.asleep, c.waking:
		s.State, s.Health, s.MemoryBytes, s.CPU = core.Asleep, core.Healthy, 0, 0
		h.slept[string(p.env)+"/"+c.service] = time.Now()
	case !c.probed:
	case starting:
		s.Health = core.HealthStarting
	case h.w.isBroken(c.service, c.commit) || !h.loggedIn(p, c.values):
		s.Health = core.Unhealthy
	default:
		s.Health = core.Healthy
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

func composeServices(p core.Project) (map[string]map[string]any, error) {
	var file struct {
		Services map[string]map[string]any `yaml:"services"`
	}
	err := yaml.Unmarshal(p.Compose, &file)
	return file.Services, err
}

func commitOf(service map[string]any) core.Commit {
	labels, _ := service["labels"].(map[string]any)
	commit, _ := labels["bento.commit"].(string)
	return core.Commit(commit)
}

// CommitOf reads the commit of a component where a runner does, in the Compose file.
func CommitOf(p core.Project, component string) core.Commit {
	services, _ := composeServices(p)
	for _, entry := range p.Services {
		if entry.Door == component {
			component = entry.Service
			break
		}
	}
	return commitOf(services[component])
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
	seen := Call{Op: "apply", Env: req.Project.Env, Host: h.Info.ID, Name: req.Project.Name, Apply: &req}
	if h.w.before(&seen) {
		return res, done()
	}
	services, err := composeServices(req.Project)
	if err != nil {
		return res, err
	}
	for name, s := range services {
		if s["profiles"] == nil && (len(req.Services) == 0 || slices.Contains(req.Services, name)) {
			if err := h.pull(ctx, s["image"]); err != nil {
				return res, err
			}
		}
	}
	h.mu.Lock()
	p := h.projects[req.Project.Name]
	if p == nil {
		p = h.newProject(req.Project.Name, req.Project.Env)
	}
	if req.Project.Revision < p.revision {
		h.mu.Unlock()
		seen.Err = core.Errorf(core.ReasonConflict, "revision %d is older than %d", req.Project.Revision, p.revision)
		h.w.after(seen)
		return res, seen.Err
	}
	p.revision = req.Project.Revision
	wanted, values := map[string]core.ProjectEntry{}, maps.Clone(req.Values)
	for _, entry := range req.Project.Services {
		if services[entry.Service]["profiles"] == nil { // a job has one
			wanted[entry.Service] = entry
		}
	}
	for _, entry := range req.Project.Services {
		if entry.Door == "" {
			continue
		}
		// A service and its door are one, as in what a runner reports.
		service := services[entry.Service]
		service["door"] = services[entry.Door]
		services[entry.Door], wanted[entry.Door], values[entry.Door] = service, entry, values[entry.Service]
		delete(services, entry.Service)
		delete(wanted, entry.Service)
	}
	names := req.Services
	if len(names) == 0 {
		names = slices.Sorted(maps.Keys(wanted))
		for name := range p.containers {
			if _, ok := wanted[name]; !ok {
				delete(p.containers, name)
			}
		}
	}
	for _, name := range names {
		raw, _ := yaml.Marshal(services[name])
		hash := string(raw)
		for _, key := range slices.Sorted(maps.Keys(values[name])) {
			hash += key + "=" + values[name][key].V + "\n"
		}
		old := p.containers[name]
		if old != nil && old.hash == hash && !slices.Contains(req.Recreate, name) {
			if old.stopped || old.asleep {
				old.stopped, old.asleep, old.started = false, false, time.Now()
				seen.Recreated = append(seen.Recreated, name)
			}
			continue
		}
		h.instances++
		p.containers[name] = &container{
			service: name, commit: commitOf(services[name]), hash: hash, instance: fmt.Sprintf("%s-%d", h.Info.ID, h.instances),
			values: values[name], started: time.Now(), probed: wanted[name].Health != nil, sleeps: wanted[name].Door != "",
		}
		if password := values[name]["POSTGRES_PASSWORD"].V; password != "" {
			h.w.server(p.env, name, p).Initialize(password)
		}
		res.Recreated = append(res.Recreated, name)
	}
	h.mu.Unlock()
	h.w.note("apply", res.Recreated...)
	seen.Recreated = append(seen.Recreated, res.Recreated...)
	h.w.after(seen)
	return res, done()
}

// newProject needs h.mu.
func (h *Host) newProject(name string, env core.EnvID) *project {
	p := &project{env: env, host: h.Info.ID, containers: map[string]*container{}}
	h.projects[name] = p
	return p
}

func (h *Host) Stop(ctx context.Context, name string) error {
	return h.mutate(ctx, "stop", name, func() {
		if p := h.projects[name]; p != nil {
			for _, c := range p.containers {
				c.stopped, c.asleep, c.waking = true, false, false
			}
		}
	})
}

func (h *Host) Remove(ctx context.Context, name string) error {
	return h.mutate(ctx, "remove", name, func() {
		if p := h.projects[name]; p != nil {
			h.w.forgetServers(p)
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
	h.mu.Unlock()
	seen := Call{Op: op, Env: env, Host: h.Info.ID, Name: name}
	if h.w.before(&seen) {
		return done()
	}
	h.mu.Lock()
	change()
	h.mu.Unlock()
	h.w.note(op)
	h.w.after(seen)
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
	if h.w.jobFails(refused + req.Component) {
		return core.JobResult{}, core.Errorf(core.ReasonApplyFailed, "no space left on device")
	}
	j, fresh, err := h.jobTurn(ctx, req)
	if err != nil {
		return core.JobResult{}, err
	}
	if fresh {
		seen := Call{Op: "job", Env: req.Project.Env, Host: h.Info.ID, Name: req.Project.Name, Job: &req}
		skip := h.w.before(&seen)
		h.mu.Lock()
		p := h.projects[req.Project.Name]
		h.mu.Unlock()
		h.w.note("job", req.Component)
		if skip {
			j.res = core.JobResult{StartedAt: time.Now(), FinishedAt: time.Now(), Instance: "job-" + req.RunID}
			close(j.done)
		} else {
			h.w.life.Go(func() { h.runJob(j, p, req) })
		}
	}
	select {
	case <-j.done:
		return j.res, done()
	case <-ctx.Done():
		return core.JobResult{}, ctx.Err()
	}
}

// jobTurn returns the run of that ID. A new one is registered once no other
// run of the same job is left on this host: the real runner makes a new run
// wait for the one before, because both would work on the same data.
func (h *Host) jobTurn(ctx context.Context, req core.JobRequest) (j *job, fresh bool, err error) {
	of := req.Project.Name + " " + req.Component
	for {
		h.mu.Lock()
		if j := h.jobs[req.RunID]; j != nil {
			h.mu.Unlock()
			return j, false, nil
		}
		var before *job
		for _, other := range h.jobs {
			select {
			case <-other.done:
				continue
			default:
			}
			if other.of == of {
				before = other
				break
			}
		}
		if before == nil {
			j := newJob(of)
			h.jobs[req.RunID] = j
			h.mu.Unlock()
			return j, true, nil
		}
		h.mu.Unlock()
		select {
		case <-before.done:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
}

func (h *Host) CancelJob(ctx context.Context, project, run string) error {
	done, err := h.w.call(ctx, "cancel job")
	if err != nil {
		return err
	}
	if err := h.available(ctx); err != nil {
		return err
	}
	h.mu.Lock()
	if h.old {
		h.mu.Unlock()
		return core.Errorf(core.ReasonInvalidRequest, "unknown method %q", "cancel_job")
	}
	j := h.jobs[run]
	if j == nil {
		j = newJob("")
		j.res.Cancelled = true
		close(j.done)
		h.jobs[run] = j
	}
	h.mu.Unlock()
	j.cancel()
	select {
	case <-j.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	h.w.note("cancel job", run)
	return done()
}

func (h *Host) runJob(j *job, p *project, req core.JobRequest) {
	defer close(j.done)
	services, _ := composeServices(req.Project)
	h.pull(j.ctx, services[req.Component]["image"])
	j.res = core.JobResult{StartedAt: time.Now(), Instance: "job-" + req.RunID}
	d := h.w.jobDuration(req.Component)
	select {
	case <-time.After(min(d, req.Timeout.D())):
	case <-j.ctx.Done():
		j.res.Cancelled = true
		h.w.after(Call{Op: "job", Env: req.Project.Env, Host: h.Info.ID, Name: req.Project.Name, Job: &req, Result: j.res})
		return
	case <-h.w.end:
		return
	}
	j.res.FinishedAt = time.Now()
	commit := CommitOf(req.Project, req.Component)
	h.mu.Lock()
	reachable := !h.lost && p != nil && p.containers[core.GateService] != nil && h.loggedIn(p, req.Values[req.Component])
	h.mu.Unlock()
	seen := Call{Op: "job", Env: req.Project.Env, Host: h.Info.ID, Name: req.Project.Name, Job: &req}
	switch {
	case d > req.Timeout.D():
		j.res.TimedOut, j.res.ExitCode = true, 137
	case h.w.isBroken(req.Component, commit) || !reachable || h.w.jobFails(req.Component):
		j.res.ExitCode = 1
	case h.w.Tests != nil && h.w.Central().Components[req.Component].Verify != nil:
		var report string
		if report, j.res.ExitCode = h.w.Tests(seen); report != "" {
			j.res.Report, j.res.ReportName = []byte(report), "junit.xml"
		}
	default:
		j.res.Report, j.res.ReportName = []byte("param="+req.Values[req.Component]["BENTO_PARAM_GREP"].V), "junit.xml"
		h.leaveMark(p, req, commit)
	}
	seen.Result = j.res
	h.w.after(seen)
}

// leaveMark notes what a data job did to a database, so that a test can ask
// the data and need not believe the control process.
func (h *Host) leaveMark(p *project, req core.JobRequest, commit core.Commit) {
	stage := h.w.Central().Components[req.Component].Stage
	if stage != core.StageMigrate && stage != core.StageBootstrap {
		return
	}
	left := map[string]string{MarkBootstrapped: string(commit)}
	if stage == core.StageMigrate {
		left = map[string]string{MarkMigrated: string(commit)}
		for path, hash := range h.w.migrations(req.Component, commit) {
			left[MarkMigration+path+"@"+hash] = string(commit)
		}
	}
	for name, v := range req.Values[req.Component] {
		dep, ok := strings.CutSuffix(name, "_DB_URL")
		u, err := url.Parse(v.V)
		if !ok || err != nil {
			continue
		}
		h.mu.Lock()
		server := h.w.serverOf(p.env, strings.ToLower(dep), p)
		h.mu.Unlock()
		stores := h.w.stores(p.env, server)
		i := slices.IndexFunc(stores, func(st fake.Store) bool { return st.Resource == strings.TrimPrefix(u.Path, "/") })
		if i < 0 {
			continue
		}
		database := incarnation(stores[i])
		h.w.mu.Lock()
		if h.w.marks[server] == nil {
			h.w.marks[server] = map[string]map[string]string{}
		}
		if h.w.marks[server][database] == nil {
			h.w.marks[server][database] = map[string]string{}
		}
		maps.Copy(h.w.marks[server][database], left)
		h.w.mu.Unlock()
	}
}

// Marks that data jobs leave on the database of an environment.
const (
	MarkMigration    = "migration:" // followed by path@hash of one applied file
	MarkMigrated     = "migrated"   // commit of the last migrator that ran
	MarkBootstrapped = "bootstrapped"
)

// incarnation names a database. One that was dropped and created again is
// another one, and so has no marks.
func incarnation(st fake.Store) string { return fmt.Sprintf("%s|%d", st.Resource, st.Incarnation) }

// stores are the databases of an environment on a server. On its own server
// they may have the names of the environment that the data was saved from.
func (w *World) stores(env core.EnvID, server string) (out []fake.Store) {
	owner, _, own := strings.Cut(server, "/")
	if own && owner != string(env) {
		return nil
	}
	for _, t := range w.Servers.Server(server).Tenants() {
		if own || t.Env == env {
			out = append(out, t.Stores...)
		}
	}
	return out
}

// Marks returns what the data jobs left in the databases that an environment
// has now, on the shared servers and on its own.
func (w *World) Marks(env core.EnvID) map[string]string {
	out := map[string]string{}
	for _, server := range w.Servers.Servers() {
		for _, st := range w.stores(env, server) {
			w.mu.Lock()
			maps.Copy(out, w.marks[server][incarnation(st)])
			w.mu.Unlock()
		}
	}
	return out
}

// forgetServers deletes the volumes of a project.
func (w *World) forgetServers(p *project) {
	for _, name := range w.Servers.Servers() {
		if strings.HasPrefix(name, string(p.env)+"/") && strings.HasSuffix(name, "@"+string(p.host)) {
			w.forgetServer(name)
		}
	}
}

// forgetServer deletes a server with its data and the marks on it.
func (w *World) forgetServer(server string) {
	w.Servers.Delete(server)
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.marks, server)
}

func (w *World) serverOf(env core.EnvID, dep string, p *project) string {
	if p.containers[dep] != nil {
		return dedicatedServer(env, dep, p.host)
	}
	return dep
}

func (w *World) migrations(component string, at core.Commit) map[string]string {
	if w.Migrations != nil {
		return w.Migrations(component, at)
	}
	out := map[string]string{}
	d := w.Central().Components[component]
	for _, dir := range d.Migrations {
		hashes, _ := w.Git.ListHashes(Outside(), d.Repository, at, dir)
		for _, f := range hashes {
			out[f.Path] = f.Hash
		}
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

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
	host    core.HostID
	service string
}

func (h *Host) OpenStream(ctx context.Context, env core.EnvID, service string, _ int) (net.Conn, error) {
	if err := h.available(ctx); err != nil {
		return nil, err
	}
	a, b := net.Pipe()
	if !h.remote {
		b.Close()
		return stream{a, env, h.Info.ID, service}, nil
	}
	// Over the runner protocol only bytes arrive, so the stream says itself where it leads.
	h.w.life.Go(func() {
		b.SetWriteDeadline(time.Now().Add(time.Minute))
		b.Write([]byte(string(env) + " " + string(h.Info.ID)))
		b.Close()
	})
	return a, nil
}

// Uses sets what every running container of an environment takes from the host.
func (h *Host) Uses(env core.EnvID, memory int64, cpu float64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.uses == nil {
		h.uses = map[core.EnvID]use{}
	}
	h.uses[env] = use{memory, cpu}
}

// Sleep lets a service sleep, or wakes it, as requests or their absence do. It
// reports whether anything changed.
func (h *Host) Sleep(env core.EnvID, service string, sleep bool) (changed bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range h.projects {
		if c := p.containers[service]; c != nil && p.env == env {
			changed = h.sleep(p, c, sleep) || changed
		}
	}
	return changed
}

// sleep needs h.mu. Only what is healthy falls asleep.
func (h *Host) sleep(p *project, c *container, sleep bool) bool {
	switch {
	case !c.sleeps || c.stopped || c.crashing || sleep == c.asleep:
		return false
	case !sleep:
		c.asleep, c.waking, c.started = false, true, time.Now()
	case h.state(p, c).Health != core.Healthy || c.waking:
		return false
	default:
		c.asleep = true
	}
	return true
}

// Nod lets each service that can sleep fall asleep or wake up when turn says so.
func (h *Host) Nod(turn func(asleep bool) bool) (changed bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, name := range sortedKeys(h.projects) {
		p := h.projects[name]
		for _, service := range sortedKeys(p.containers) {
			if c := p.containers[service]; c.sleeps && turn(c.asleep) {
				changed = h.sleep(p, c, !c.asleep) || changed
			}
		}
	}
	return changed
}

// Slept is when a service was last reported asleep.
func (h *Host) Slept(env core.EnvID, service string) time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.slept[string(env)+"/"+service]
}

// info adds what the containers take.
func (h *Host) info() core.HostInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	i := h.Info
	for _, p := range h.projects {
		for _, c := range p.containers {
			if u := h.uses[p.env]; !c.stopped && !c.asleep {
				i.MemoryUsed += u.memory
				if i.CPUs > 0 {
					i.CPUUsed += u.cpu / float64(i.CPUs)
				}
			}
		}
	}
	return i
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
		m := h.w.Manager()
		if h.available(context.Background()) != nil || m == nil {
			last = ""
			continue
		}
		if beats++; beats%10 == 0 {
			m.HostHeartbeat(h.info())
		}
		r := h.Report()
		if now := fmt.Sprint(r); now != last {
			last = now
			m.StateReported(r)
		}
	}
}

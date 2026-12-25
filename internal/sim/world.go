// Package sim runs the real control plane against a simulated world, as the
// chapter "Simulation testing" of docs/DESIGN.md asks: one seed makes a
// scenario of actions and faults, the simulator applies it step by step inside
// a testing/synctest bubble, and checks the invariants listed in invariants.go.
//
// Real code: control, intake, hygiene, reconciler, resolver, catalog, render,
// secret, store (SQLite), pool and the runner protocol over in-memory pipes,
// and the Azure DevOps adapter against the fake Git host. Simulated: the Git
// host, the registry, the database servers and the Docker hosts.
//
// How far a seed repeats: the scenario is a function of the seed alone, and
// the clock is simulated. The order in which goroutines run at one instant is
// Go's, and no seed controls it. With one processor it was the same from run
// to run wherever it was measured, so every seed runs in a process of its own
// with one processor. More processors (-sim.procs) find races that need two
// things to happen at once, and such a failure may need several runs to show
// again.
//
// To run it: go test ./internal/sim plays a few seeds, make sim SEEDS=1-300
// many, and a failure prints the command that plays its shortest part again.
// With -sim.detail the failure also shows every revision, event and status.
package sim

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/config"
	"bento/internal/control"
	"bento/internal/core"
	"bento/internal/hygiene"
	"bento/internal/intake"
	"bento/internal/logs"
	"bento/internal/pool"
	"bento/internal/protocol"
	"bento/internal/provider/azuredevops"
	"bento/internal/provider/fakehost"
	"bento/internal/reconciler"
	"bento/internal/reconciler/reconcilertest"
	"bento/internal/verifier"
)

const (
	gib = int64(1) << 30
	mib = int64(1) << 20
)

var repos = []core.RepoName{"api", "worker", "web", "migrator", "jobs"}

// A person works on the Git host and signs in to bento with the same address.
type person struct {
	git fakehost.User
	id  core.Identity
}

func newPerson(name string) person {
	mail := strings.ToLower(name) + "@example.test"
	return person{fakehost.User{Name: mail, Display: name}, core.Identity{Kind: core.IdentityUser, ID: mail, Name: name}}
}

var (
	people = []person{newPerson("Anna"), newPerson("Ben"), newPerson("Cara")}
	// dora has no pull requests. She only uses the API.
	dora = newPerson("Dora")
	root = core.Identity{Kind: core.IdentityUser, ID: "root@example.test", Name: "Root", Admin: true}
	bot  = core.Identity{Kind: core.IdentityAgent, ID: "bot", Responsible: people[0].id.ID}
)

func identity(u core.GitUser) (core.Identity, bool) {
	if u.Email == "" {
		return core.Identity{}, false
	}
	return core.Identity{Kind: core.IdentityUser, ID: strings.ToLower(u.Email), Name: u.Name}, true
}

// process is one life of the control process.
type process struct {
	ctx     context.Context
	manager *reconciler.Manager
	pool    *pool.Pool
	ops     *control.Service
	intake  *intake.Intake
	hygiene *hygiene.Hygiene
	tests   *verifier.Verifier
	serving sync.WaitGroup // connections of runners
}

// events is what the pool reports to, as in package serve.
type events struct {
	*reconciler.Manager
	*logs.Archive
}

// Sim is one run: a world, the control process on it, and what is known about
// what people asked for.
type Sim struct {
	t    *testing.T
	seed uint64
	bad  Sabotage
	at   *atomic.Int64 // the step that is played, for the watchdog of Run
	ask  *atomic.Bool  // set by the watchdog: the next hook writes down the world
	// brief ends the run once the system has settled at the end, without the
	// time for the sweep. late says that this point is passed.
	brief, late bool

	w     *reconcilertest.World
	git   *fakehost.Host
	gitUp *gitLink
	links map[core.HostID]*link
	mail  *mailbox
	logs  *logBuffer
	log   *slog.Logger
	began time.Time

	ctx  context.Context // ends with the run
	stop context.CancelFunc
	bg   sync.WaitGroup // agents, timers of faults and builds

	mu   sync.Mutex
	proc *process
	held int           // how many faults keep the control process down on purpose
	down time.Duration // how long a crashed control process stays down

	starting chan struct{} // a lock: one start of the control process at a time
	// turn is held by whoever changes the world or the model: the steps, and
	// the timers that end faults. It is a channel because a goroutine that
	// waits for a mutex keeps the fake clock from moving.
	turn     chan struct{}
	heals    []func()
	unused   atomic.Bool          // nobody asks any service for anything
	drained  map[core.HostID]bool // hosts that an admin drains now
	relapsed bool                 // a restore may have brought back a drain that had ended
	gitDown  int                  // faults that keep everybody from the Git host
	tokenBad int                  // faults that make the Git host refuse the token of the control process
	on       map[string]int       // other faults that are on, by kind and target
	gitGone  int                  // faults that keep the control process from it
	out      *outage
	blobs    *blobs
	planted  map[core.HostID]string // projects on the hosts that are not bento's

	gmu   sync.Mutex // guards what the hooks read of the model
	model *model
	seen  *observer

	trace []string
	read  readMarks

	vmu        sync.Mutex
	step       int
	violations []Violation
}

// readMarks is how far the checks have read what only grows.
type readMarks struct {
	log   int
	event int64
}

// tune makes what the design calls starting values short enough to happen
// within one run. The mechanisms stay the same.
func tune(c *config.Config) {
	c.Quotas.People.ChangesPerMinute, c.Quotas.Agents.ChangesPerMinute = 10000, 10000
	c.Quotas.People.Lifetime, c.Quotas.People.MaxLifetime, c.Quotas.People.IdleStop = hours(4), hours(12), minutes(100)
	c.Quotas.Agents.Lifetime, c.Quotas.Agents.MaxLifetime, c.Quotas.Agents.IdleStop = minutes(90), hours(3), minutes(40)
	c.Intake.ImageTimeout = minutes(10)
}

func hours(n int) core.Duration   { return core.Duration(time.Duration(n) * time.Hour) }
func minutes(n int) core.Duration { return core.Duration(time.Duration(n) * time.Minute) }

// newSim builds the world and starts the control process. It has to be called
// inside a synctest bubble.
func newSim(t *testing.T, seed uint64, bad Sabotage, set ...func(*Sim)) *Sim {
	s := &Sim{
		t: t, seed: seed, bad: bad, links: map[core.HostID]*link{}, drained: map[core.HostID]bool{}, mail: &mailbox{}, logs: &logBuffer{}, began: time.Now(),
		down: 20 * time.Second, turn: make(chan struct{}, 1), starting: make(chan struct{}, 1), step: -1, on: map[string]int{},
	}
	for _, set := range set { // before the control process starts and reads it
		set(s)
	}
	s.ctx, s.stop = context.WithCancel(context.Background())
	s.log = slog.New(slog.NewTextHandler(s.logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	s.model, s.seen = newModel(), newObserver(s)

	s.git = fakehost.New("")
	s.git.SetTokenOwner(fakehost.User{Name: "bento@example.test", Display: "Bento"})
	for _, r := range repos {
		s.git.CreateRepository(r)
	}
	adapter, err := azuredevops.New(config.Git{URL: "https://git.test/c/p"}, func() (string, error) { return "", nil })
	if err != nil {
		t.Fatal(err)
	}
	s.gitUp = &gitLink{Provider: adapter.WithTransport(s.git), s: s, last: map[core.RepoName][]core.PullRequest{}}

	var key [32]byte
	copy(key[:], fmt.Sprintf("bento-sim-%d", seed))
	s.w = reconcilertest.NewWith(t, reconcilertest.Options{Provider: s.gitUp, Seed: key, Config: tune, Log: s.log, EveryWrite: true})
	s.w.Process, s.w.Before, s.w.After, s.w.Migrations, s.w.Placed = s.process, s.seen.before, s.seen.after, s.migrations, s.placed
	api := s.w.Cat.Components["api"]
	api.Sleep = &core.Sleep{After: minutes(10)}
	s.w.SetComponent("api", api)
	e2e := s.w.Cat.Components["e2e"]
	e2e.Verify = &core.Verify{When: core.VerifyReady}
	s.w.SetComponent("e2e", e2e)
	s.w.JobTakes("e2e", testTakes)
	s.w.Tests = report
	s.blobs = &blobs{BlobStore: s.w.Blobs}
	s.w.Blobs = s.blobs
	t.Cleanup(s.end) // runs before the cleanup of the world, which it has to precede

	for _, r := range repos {
		files := map[string][]byte{"README.md": []byte("main of " + string(r))}
		if r == migratorRepo {
			s.migration(files, "main", "db/001_init.sql", "-- db/001_init.sql")
		}
		s.pushed(r, "main", must(s.git.Commit(r, "main", files)))
		s.w.Build(r, s.head(r, "main"))
	}
	for name := range s.w.Cat.Components {
		s.w.PullTakes(name, 5*time.Second)
	}
	s.addHost("h1", 4*gib)
	s.addHost("h2", 3*gib)
	// What the sweep must never touch: another installation's project and a container of somebody else.
	s.planted = map[core.HostID]string{"h1": "other-shop-k3f9q2", "h2": "monitoring"}
	for id, name := range s.planted {
		s.w.Hosts[id].Plant(name, "", nil)
	}
	if bad.ghost {
		s.w.Hosts["h2"].Plant(s.w.Config.Naming().Project("ghost", "k3f9q2"), "k3f9q2", nil)
	}
	s.gitUp.setStale(bad.staleGit)
	// The installation is older than a day. A new one only reports orphans for
	// its first day, and no run is that long. Runs that restore or lose the
	// store go through such a day.
	old := fmt.Sprintf(`{"report_until":%q,"seen":{}}`, time.Now().UTC().Format(time.RFC3339))
	if err := s.w.Store.SetKV(outside(), "sweep", []byte(old)); err != nil {
		t.Fatal(err)
	}
	s.start()
	return s
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// end stops everything the simulator started, so that the bubble can end.
func (s *Sim) end() {
	s.turn <- struct{}{} // for good: no timer changes the world any more
	s.mu.Lock()
	s.held++
	s.mu.Unlock()
	s.w.Stop()
	s.stop()
	for _, l := range s.links {
		l.sever()
	}
	s.bg.Wait()
}

// process is the hook of the world: it builds the parts that run beside the manager.
func (s *Sim) process(ctx context.Context, m *reconciler.Manager) []func(context.Context) error {
	w := s.w
	cfg := func() *config.Config { return w.Config }
	p := &process{ctx: ctx, manager: m}
	refused := &logs.Refused{}
	p.pool = pool.New(w.Store, events{m, &logs.Archive{Store: w.Store, Blobs: w.Blobs, Refused: refused}}, protocol.DevVersion, nil)
	p.pool.Rand = w.Rand
	m.Pool = watched{RunnerPool: p.pool, seen: s.seen}
	p.ops = control.New(control.Deps{
		Store: w.Store, Manager: m, Pool: watched{RunnerPool: p.pool, seen: s.seen}, Resolver: w.Resolver, Provider: w.Provider, Secrets: w.Secrets, Blobs: w.Blobs,
		Config: cfg, Central: w.Central, Identity: identity, Rand: w.Rand, Refused: refused, Log: s.log,
		OpenPullRequests: func() (map[core.RepoName]intake.Reading, map[core.RepoName]string) {
			return p.intake.Open(), p.intake.Health().Failing
		},
		PokeIntake:   func(repo core.RepoName) { p.intake.Poke(repo) },
		DataBytes:    func(context.Context, core.EnvID) (map[string]int64, error) { return nil, nil },
		SharedHealth: func() map[string]core.SharedHealth { return nil },
		LastSnapshot: func() time.Time { return time.Time{} },
		PokePlatform: func() {},
	})
	p.hygiene = hygiene.New(hygiene.Deps{
		Store: w.Store, Pool: watched{RunnerPool: p.pool, seen: s.seen, sweep: true}, Control: p.ops, Reconciler: m,
		Resolver: w.Resolver, Drivers: sweepDrivers{w.Drivers(), s.seen},
		Blobs: w.Blobs, Notifier: s.mail, Config: cfg, Central: w.Central, Rand: w.Rand, Log: s.log,
	})
	p.ops.UseHygiene(p.hygiene)
	p.tests = verifier.New(verifier.Deps{Store: w.Store, Blobs: w.Blobs, Reconciler: s.tester(m), Log: s.log})
	p.ops.UseTests(p.tests)
	testing := p.tests.Run
	if s.bad.untested {
		testing = func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	}
	p.intake = intake.New(intake.Deps{
		Provider: w.Provider, Store: w.Store, Resolver: w.Resolver, Control: p.ops.Intake(), Config: w.Config,
		Central: w.Central, Identity: identity,
	})
	s.mu.Lock()
	s.proc = p
	s.mu.Unlock()
	s.bg.Go(func() { s.supervise(p) })
	return []func(context.Context) error{p.intake.Run, p.hygiene.Run, testing, func(ctx context.Context) error {
		<-ctx.Done()
		p.serving.Wait()
		return ctx.Err()
	}}
}

// start starts the control process unless one runs or something keeps it
// down. The supervisor and the end of a fault can both get here.
func (s *Sim) start() {
	s.starting <- struct{}{}
	defer func() { <-s.starting }()
	s.mu.Lock()
	idle := s.held == 0 && (s.proc == nil || s.proc.ctx.Err() != nil)
	s.mu.Unlock()
	if !idle {
		return
	}
	s.w.Start()
	for _, l := range s.allLinks() {
		l.wake()
	}
}

// supervise restarts a control process that died, as systemd does.
func (s *Sim) supervise(p *process) {
	<-p.ctx.Done()
	s.mu.Lock()
	held, down := s.held > 0, s.down
	if s.proc == p {
		s.proc = nil
	}
	s.mu.Unlock()
	if held || s.bad.noRestart {
		return
	}
	s.log.Info("the control process died", "back_in", down)
	s.w.Stop() // waits for the rest of it
	select {
	case <-time.After(down):
	case <-s.ctx.Done():
		return
	}
	s.start()
}

// current returns the control process, or nil while there is none.
func (s *Sim) current() *process {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.proc == nil || s.proc.ctx.Err() != nil {
		return nil
	}
	return s.proc
}

// halt stops the control process on purpose. resume starts it again, once
// every halt had its resume: a restore can fall into a longer restart.
func (s *Sim) halt() {
	s.mu.Lock()
	s.held++
	s.mu.Unlock()
	s.w.Stop()
	synctest.Wait()
}

func (s *Sim) resume() {
	s.mu.Lock()
	s.held--
	s.mu.Unlock()
	s.start()
}

// up waits until a control process runs. It gives up after five minutes.
func (s *Sim) up() *process {
	for range 300 {
		if p := s.current(); p != nil {
			return p
		}
		time.Sleep(time.Second)
	}
	return nil
}

// call runs an operation as a client would: it waits for the control process,
// and repeats a call that the process did not survive, which the design says
// is always safe.
func call[T any](s *Sim, do func(ctx context.Context, ops *control.Service) (T, error)) (T, error) {
	var zero T
	for range 4 {
		p := s.up()
		if p == nil {
			return zero, errors.New("the control process does not come back")
		}
		out, err := do(p.ctx, p.ops)
		if p.ctx.Err() == nil {
			return out, err
		}
		synctest.Wait()
	}
	return zero, errors.New("the control process died during every attempt")
}

// link is the runner of one host: the real runner end of the protocol over
// pipes, in front of the simulated Docker host.
type link struct {
	s     *Sim
	id    core.HostID
	host  *reconcilertest.Host
	agent *protocol.Agent
	ping  chan struct{} // the state changed

	memory int64 // what the host really has for environments

	mu        sync.Mutex
	cut       bool
	wires     []net.Conn
	cutSince  time.Time
	longCut   time.Time // end of the last cut that lasted long enough for the host to count as lost
	loseReply int       // calls whose answer is lost
	twice     int       // calls delivered twice
	delay     time.Duration
	old       *core.StateReport // reported once after the next reconnect
	hot       int               // faults that keep its CPU busy
}

func (s *Sim) addHost(id core.HostID, memory int64) *link {
	l := &link{s: s, id: id, host: s.w.AddRemoteHost(id, memory), ping: make(chan struct{}, 1), memory: memory}
	info := l.host.Info
	info.Version, info.CPUs = protocol.DevVersion, 4
	if s.bad.bigHost && id == "h2" {
		info.MemoryTotal += 8 * gib
	}
	l.agent = &protocol.Agent{
		Session: string(id) + "-1", Dial: l.dial, Runner: runner{l},
		Info: func(context.Context) core.HostInfo { return l.load(info) }, State: l.state, Changed: l.ping, OnLink: func(string, error) {},
	}
	s.mu.Lock()
	s.links[id] = l
	s.mu.Unlock()
	s.bg.Go(func() { l.agent.Run(s.ctx) })
	s.bg.Go(l.nod)
	return l
}

// nod lets services sleep and wake up at random, whatever else happens to them.
// While the system settles, all of them stay asleep.
func (l *link) nod() {
	r := rand.New(rand.NewPCG(l.s.seed, uint64(len(l.id))+uint64(l.id[len(l.id)-1])))
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	for before := false; ; {
		select {
		case <-l.s.ctx.Done():
			return
		case <-t.C:
		}
		changed := l.host.Nod(func(asleep bool) bool {
			if l.s.unused.Load() {
				return !asleep
			}
			return r.IntN(6) == 0
		})
		if changed || before { // what woke up before is healthy now
			l.wake()
		}
		before = changed
	}
}

// link finds a host from a goroutine of the world. Only steps add hosts.
func (s *Sim) link(id core.HostID) *link {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.links[id]
}

func (s *Sim) allLinks() []*link {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Collect(maps.Values(s.links))
}

func (l *link) dial(_ context.Context, kind string) (net.Conn, error) {
	p := l.s.current()
	l.mu.Lock()
	defer l.mu.Unlock()
	if p == nil || l.cut || l.host.Lost() {
		return nil, errors.New("no route to the control process")
	}
	a, b := net.Pipe()
	l.wires = append(l.wires, a, b)
	p.serving.Go(func() {
		p.pool.Serve(p.ctx, l.id, kind, b)
		a.Close()
		b.Close()
	})
	return a, nil
}

func (l *link) state(context.Context) (core.StateReport, error) {
	l.mu.Lock()
	old := l.old
	l.old = nil
	l.mu.Unlock()
	if old != nil {
		l.wake() // the true state follows
		return *old, nil
	}
	report := l.host.Report()
	hot := l.isHot()
	// Use changes every hour, from less than the default reserve to nearly the
	// default limit, so that what Bento learns goes up and down within a run.
	hour := uint64(time.Since(l.s.began) / time.Hour)
	memory := int64(60+(l.s.seed+hour)*170%430) * mib
	for _, p := range report.Projects {
		for i := range p.Containers {
			if p.Containers[i].State == core.Asleep {
				continue
			}
			p.Containers[i].MemoryBytes = memory
			if hot {
				p.Containers[i].CPU = 0.3
			}
		}
	}
	return report, nil
}

func (l *link) heat(more int) {
	l.mu.Lock()
	l.hot += more
	l.mu.Unlock()
	l.wake()
}

func (l *link) isHot() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.hot > 0
}

func (l *link) load(info core.HostInfo) core.HostInfo {
	if l.isHot() {
		info.CPUUsed = 0.95
	}
	return info
}

// wake makes the runner report now.
func (l *link) wake() {
	select {
	case l.ping <- struct{}{}:
	default:
	}
}

// sever closes the connections. The runner connects again when it can.
func (l *link) sever() {
	l.mu.Lock()
	wires := l.wires
	l.wires = nil
	l.mu.Unlock()
	for _, c := range wires {
		c.Close()
	}
}

// givenUpAfter is how long a host is cut off until it may count as lost. The
// control process waits three minutes from the last heartbeat, which can be a
// little older than the cut.
const givenUpAfter = 150 * time.Second

func (l *link) setCut(cut bool) {
	l.mu.Lock()
	if cut && !l.cut {
		l.cutSince = time.Now()
	}
	if !cut && l.cut && time.Since(l.cutSince) >= givenUpAfter {
		l.longCut = time.Now()
	}
	l.cut = cut
	l.mu.Unlock()
	if cut {
		l.sever()
	}
}

// wasAway tells whether the control process gave the host up at some time
// since then: a host that is cut off for three minutes counts as lost.
func (l *link) wasAway(since time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.longCut.After(since) || l.cut && time.Since(l.cutSince) >= givenUpAfter
}

func (l *link) reachable() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return !l.cut && !l.host.Lost()
}

// runner is what the runner end does with the calls of the control process.
// It delays them, repeats them and loses their answers when a fault says so.
type runner struct{ l *link }

// deliver runs a call as the network delivers it.
func deliver[T any](r runner, ctx context.Context, op string, do func() (T, error)) (T, error) {
	l := r.l
	l.mu.Lock()
	delay := l.delay
	twice := l.twice > 0 && op == "apply"
	if twice {
		l.twice--
	}
	lose := l.loseReply > 0
	if lose {
		l.loseReply--
	}
	l.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done(): // the caller is gone, but the message is on its way
		}
	}
	out, err := do()
	if twice {
		out, err = do()
	}
	if lose {
		l.sever()
	}
	return out, err
}

func (r runner) Apply(ctx context.Context, req core.ApplyRequest) (core.ApplyResult, error) {
	return deliver(r, ctx, "apply", func() (core.ApplyResult, error) { return r.l.host.Apply(ctx, req) })
}

func (r runner) RunJob(ctx context.Context, req core.JobRequest) (core.JobResult, error) {
	return deliver(r, ctx, "job", func() (core.JobResult, error) { return r.l.host.RunJob(ctx, req) })
}

func (r runner) CancelJob(ctx context.Context, project, run string) error {
	_, err := deliver(r, ctx, "cancel job", func() (struct{}, error) { return struct{}{}, r.l.host.CancelJob(ctx, project, run) })
	return err
}

func (r runner) Stop(ctx context.Context, project string) error {
	_, err := deliver(r, ctx, "stop", func() (struct{}, error) { return struct{}{}, r.l.host.Stop(ctx, project) })
	return err
}

func (r runner) Remove(ctx context.Context, project string) error {
	_, err := deliver(r, ctx, "remove", func() (struct{}, error) { return struct{}{}, r.l.host.Remove(ctx, project) })
	return err
}

func (r runner) Fetch(ctx context.Context, req core.FetchRequest) error {
	return r.l.host.Fetch(ctx, req)
}

func (r runner) Prepare(ctx context.Context, p core.Project) error {
	_, err := deliver(r, ctx, "prepare", func() (struct{}, error) { return struct{}{}, r.l.host.Prepare(ctx, p) })
	return err
}

func (r runner) ReadVolume(ctx context.Context, project, volume string, w io.Writer) error {
	return r.l.host.ReadVolume(ctx, project, volume, w)
}

func (r runner) WriteVolume(ctx context.Context, project, volume string, archive io.Reader) error {
	return r.l.host.WriteVolume(ctx, project, volume, archive)
}

func (r runner) RemoveVolume(ctx context.Context, project, volume string) error {
	_, err := deliver(r, ctx, "remove volume", func() (struct{}, error) { return struct{}{}, r.l.host.RemoveVolume(ctx, project, volume) })
	return err
}

func (r runner) Projects(ctx context.Context) ([]core.ProjectState, error) {
	return r.l.host.Projects(ctx)
}

func (r runner) Logs(ctx context.Context, q core.LogQuery) (core.LogPage, error) {
	return r.l.host.Logs(ctx, q)
}

func (r runner) OpenStream(ctx context.Context, env core.EnvID, service string, port int) (net.Conn, error) {
	return r.l.host.OpenStream(ctx, env, service, port)
}

func (s *Sim) envOf(project string) core.EnvID {
	id, _ := s.w.Config.Naming().ParseID(project)
	return id
}

// ---- the Git host as the control process reaches it ---------------------------------

// gitLink is the adapter of the Git host with the faults of the network in
// front of it. Its writes are places where the control process can die.
type gitLink struct {
	core.Provider
	s *Sim

	mu    sync.Mutex
	stale bool // lists are as old as the last one that was read
	last  map[core.RepoName][]core.PullRequest
}

func (g *gitLink) ListPullRequests(ctx context.Context, repo core.RepoName) ([]core.PullRequest, error) {
	g.mu.Lock()
	old, known := g.last[repo]
	stale := g.stale && known
	g.mu.Unlock()
	if stale {
		return slices.Clone(old), nil
	}
	prs, err := g.Provider.ListPullRequests(ctx, repo)
	if err == nil {
		g.mu.Lock()
		g.last[repo] = slices.Clone(prs)
		g.mu.Unlock()
	}
	return prs, err
}

func (g *gitLink) setStale(stale bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stale = stale
}

func (g *gitLink) Reply(ctx context.Context, key core.PRKey, thread, text string) error {
	done, err := g.s.w.Effect(ctx, "comment")
	if err != nil {
		return err
	}
	if err := g.Provider.Reply(ctx, key, thread, text); err != nil {
		return err
	}
	return done()
}

func (g *gitLink) Report(ctx context.Context, key core.PRKey, r core.PRReport) error {
	done, err := g.s.w.Effect(ctx, "report")
	if err != nil {
		return err
	}
	if g.s.bad.deafGit {
		return done()
	}
	if err := g.Provider.Report(ctx, key, r); err != nil {
		return err
	}
	return done()
}

// mailbox keeps what bento sends to people and operators.
type mailbox struct {
	mu   sync.Mutex
	sent []core.Notification
}

func (m *mailbox) Notify(_ context.Context, n core.Notification) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, n)
	return nil
}

func (m *mailbox) text() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var b strings.Builder
	for _, n := range m.sent {
		b.WriteString(n.Subject + "\n" + n.Body + "\n")
	}
	return b.String()
}

// logBuffer keeps the log of the control process, which must not hold a secret.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// since returns what was written after the first n bytes.
func (l *logBuffer) since(n int) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return string(l.b.Bytes()[min(n, l.b.Len()):])
}

// tail returns the last lines, for a failure report.
func (l *logBuffer) tail(n int) string {
	lines := strings.Split(strings.TrimSpace(l.String()), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

// blobs is the object storage, which can fail.
type blobs struct {
	core.BlobStore
	mu   sync.Mutex
	down bool
}

func (b *blobs) setDown(down bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.down = down
}

func (b *blobs) err() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.down {
		return errors.New("the object storage does not answer")
	}
	return nil
}

func (b *blobs) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	if err := b.err(); err != nil {
		return err
	}
	return b.BlobStore.Put(ctx, key, r, size)
}

func (b *blobs) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if err := b.err(); err != nil {
		return nil, err
	}
	return b.BlobStore.Get(ctx, key)
}

func (b *blobs) List(ctx context.Context, prefix string) ([]core.BlobInfo, error) {
	if err := b.err(); err != nil {
		return nil, err
	}
	return b.BlobStore.List(ctx, prefix)
}

func (b *blobs) Delete(ctx context.Context, key string) error {
	if err := b.err(); err != nil {
		return err
	}
	return b.BlobStore.Delete(ctx, key)
}

// note adds a line to the trace. Only what the seed decides, and what a
// settled system looks like, may go in: the same seed has to give the same trace.
func (s *Sim) note(format string, a ...any) {
	s.trace = append(s.trace, fmt.Sprintf(format, a...))
}

package local

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"bento/internal/cli"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/local/bundle"
	"bento/internal/render"
	"bento/internal/runner"
	"bento/internal/secret"
	"bento/internal/serve"
)

// engine runs one local environment: a control service of its own with a runner
// of its own, because each environment keeps the catalog and the versions it was
// created with.
type engine struct {
	home   home
	name   string
	person core.Identity
	docker runner.Docker
	log    *slog.Logger

	view   atomic.Pointer[view]
	built  sync.Map // digests that are image IDs, of now and of before
	store  core.Store
	system *serve.System
	stop   context.CancelFunc
	ended  chan struct{} // closed when everything has stopped
	gone   chan struct{} // closed when the environment and its files are removed
	failed atomic.Pointer[error]
	// trouble is why the runner does not run right now. It starts again by itself.
	trouble atomic.Pointer[core.Error]
	retired sync.Once
}

// view is a spec with what is worked out from it.
type view struct {
	Spec
	core.Provider
	platform map[string]core.Descriptor
	central  core.Catalog // without the components that this machine has no version of
}

func viewOf(ctx context.Context, s Spec) (*view, error) {
	p := s.provider()
	all, err := platform(ctx, s.Bundle, p, s.Built)
	central := s.Bundle.Catalog
	central.Components = maps.Clone(central.Components)
	maps.DeleteFunc(central.Components, func(name string, d core.Descriptor) bool {
		_, built := s.Built[name]
		return !built && d.Scope != core.ScopeShared && s.Bundle.Baseline.Commits[name] == ""
	})
	return &view{Spec: s, Provider: p, platform: all, central: central}, err
}

// provider and images look at the view of the moment, so that a new description
// needs no restart.
type provider struct {
	core.Provider // never used; the methods below replace what local mode reads
	e             *engine
}

func (p provider) now() core.Provider { return p.e.view.Load().Provider }

func (p provider) DefaultBranch(ctx context.Context, repo core.RepoName) (string, error) {
	return p.now().DefaultBranch(ctx, repo)
}
func (p provider) ResolveRef(ctx context.Context, repo core.RepoName, branch string) (core.Commit, error) {
	return p.now().ResolveRef(ctx, repo, branch)
}
func (p provider) ReadFiles(ctx context.Context, repo core.RepoName, at core.Commit, path string) (map[string][]byte, error) {
	return p.now().ReadFiles(ctx, repo, at, path)
}
func (p provider) ListHashes(ctx context.Context, repo core.RepoName, at core.Commit, dir string) ([]core.FileHash, error) {
	return p.now().ListHashes(ctx, repo, at, dir)
}
func (p provider) Compare(ctx context.Context, repo core.RepoName, base, head core.Commit) (core.Comparison, error) {
	return p.now().Compare(ctx, repo, base, head)
}

// unremembering is a store that keeps nothing it is told about commits and images.
// On a server those never change. Here one content may be built twice, and what
// it takes over from main changes with a refresh.
type unremembering struct{ core.Store }

func (unremembering) Image(context.Context, string, core.Commit) (core.Digest, bool, error) {
	return "", false, nil
}
func (unremembering) SaveImage(context.Context, string, core.Commit, core.Digest) error { return nil }
func (unremembering) GitCache(context.Context, core.RepoName, core.Commit, string) ([]byte, bool, error) {
	return nil, false, nil
}
func (unremembering) SaveGitCache(context.Context, core.RepoName, core.Commit, string, []byte) error {
	return nil
}

// Images is the registry of a local environment: the images that the command
// built from the checkouts, by their ID, and the ones the bundle names.
type Images struct{ e *engine }

func (i Images) Resolve(_ context.Context, image, tag string) (core.Digest, bool, error) {
	v := i.e.view.Load()
	for name, b := range v.Built {
		if string(b.Commit) == tag && b.Image != "" && v.platform[name].Image == image {
			return b.Image, true, nil
		}
	}
	d := v.Bundle.Images.Of(image, core.Commit(tag))
	return d, d != "", nil
}

// publicNginx stands in where the platform's registry has no nginx image. Only
// the stand-in runs it then.
const publicNginx = "nginx:stable-alpine"

func (e *engine) config(s settings, port int) *config.Config {
	v := e.view.Load()
	dir := e.home.env(e.name)
	c := &config.Config{
		BaseDomain: "localhost", ControlHost: "nowhere.invalid", InsecureTLS: true,
		Listen: net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), DataDir: dir, Prefix: s.Prefix, NetworkPool: s.NetworkPool,
		Registry: config.Registry{URL: v.Bundle.Registry.URL, Insecure: v.Bundle.Registry.Insecure},
		Nginx:    cmp.Or(v.Bundle.Nginx, publicNginx), Limits: v.Bundle.Limits.Config(),
	}
	c.ApplyDefaults(dir)
	// There are no limits, and no queue: nobody else gives back memory that this
	// environment could wait for. The command warns when Docker has too little.
	c.Quotas, c.Capacity = config.Quotas{}, config.Capacity{SystemReserve: -1 << 50, Max: "auto", Overcommit: 100}
	// All images are known before a change starts, so there is nothing to wait for.
	c.Intake.ImageTimeout = core.Duration(time.Second)
	return c
}

func (e *engine) render(in render.Input) (render.Output, error) {
	v := e.view.Load()
	in.Local = &render.Local{Built: map[string]bool{}, LeftOut: maps.Clone(v.platform), Shared: v.Bundle.Shared, CA: v.CA}
	for name := range in.Revision.Descriptors {
		delete(in.Local.LeftOut, name)
	}
	for name, d := range in.Digests {
		if _, ok := e.built.Load(d); ok {
			in.Local.Built[name] = true
		}
	}
	return render.Render(in)
}

// open lets anyone on this machine open an environment.
type open struct{ person core.Identity }

func (o open) Authenticate(*http.Request) (core.Identity, bool, error) { return o.person, true, nil }
func (o open) AuthenticateBento(*http.Request) (core.Identity, bool, error) {
	return o.person, true, nil
}
func (o open) Challenge(w http.ResponseWriter, r *http.Request, _ string) { http.NotFound(w, r) }
func (o open) Routes() http.Handler                                       { return http.NotFoundHandler() }

func (e *engine) look(ctx context.Context, s Spec) error {
	v, err := viewOf(ctx, s)
	if err != nil {
		return err
	}
	for _, b := range s.Built {
		if b.Image != "" {
			e.built.Store(b.Image, true)
		}
	}
	e.view.Store(v)
	return nil
}

// start runs the parts for the environment that spec describes. ctx is the life
// of the process.
func start(ctx context.Context, e *engine, spec Spec, own core.SecretSource, s settings, port int, retired func(*engine)) error {
	if err := e.look(ctx, spec); err != nil {
		return err
	}
	st, generated, err := vault(e.home.env(e.name))
	if err != nil {
		return err
	}
	e.store, e.ended, e.gone = st, make(chan struct{}), make(chan struct{})
	cfg := e.config(s, port)
	e.system, err = serve.Assemble(serve.Parts{
		Config: func() *config.Config { return cfg }, Central: func() core.Catalog { return e.view.Load().central },
		Store: unremembering{st}, Blobs: e.home.blobs(e.name), Secrets: secrets{generated, own}, Provider: provider{e: e}, Registry: Images{e},
		Rand: rand.Reader, Version: cli.Version, Log: e.log.With("environment", e.name),
		Render: e.render, GateService: render.StandIn, Edge: open{e.person},
	})
	if err != nil {
		return errors.Join(err, st.Close())
	}
	ctx, e.stop = context.WithCancel(ctx)
	var wg sync.WaitGroup
	part := func(name string, run func(context.Context) error) {
		wg.Go(func() {
			if err := run(ctx); err != nil && ctx.Err() == nil {
				e.log.Error("a part of the environment ended", "environment", e.name, "part", name, "error", err)
				err = core.Wrap(core.ReasonInternal, err, "the %s of %s has ended; bento local up starts it again", name, e.name)
				e.failed.CompareAndSwap(nil, &err)
			}
		})
	}
	part("control service", e.system.RunEnvironments)
	wg.Go(func() {
		e.keepRunning(ctx, func() error {
			if err := e.rightDocker(ctx, spec); err != nil {
				return err
			}
			return runner.Run(ctx, runner.Options{
				DataDir: filepath.Join(e.home.env(e.name), "runner"), HostID: spec.Host, Version: cli.Version, Prefix: s.Prefix, NetworkPool: s.NetworkPool,
				NewRedactor: func(values []string) runner.Redactor { return secret.NewRedactor(values) },
				Docker:      e.docker, Dial: e.dial(ctx, &wg, spec.Host), SkipChecks: true,
			})
		})
	})
	wg.Go(func() { e.watch(ctx, retired) })
	go func() {
		wg.Wait()
		if err := st.Close(); err != nil {
			e.log.Error("close the store", "environment", e.name, "error", err)
		}
		close(e.ended)
	}()
	return nil
}

const (
	firstRetry = 500 * time.Millisecond
	lastRetry  = 5 * time.Second // a person who has just started Docker waits for it
)

// keepRunning starts the runner again when it ends, which it does when Docker
// does not answer at its start.
func (e *engine) keepRunning(ctx context.Context, run func() error) {
	wait := firstRetry
	for {
		err := run()
		if ctx.Err() != nil {
			return
		}
		before := e.trouble.Load()
		if before == nil { // it was connected
			wait = firstRetry
		}
		now := e.explain(ctx, err)
		if before == nil || before.Message != now.Message {
			e.log.Error("the runner of an environment ended and starts again", "environment", e.name, "error", err)
		}
		e.trouble.Store(now)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, lastRetry)
	}
}

func (e *engine) explain(ctx context.Context, err error) *core.Error {
	if known, ok := errors.AsType[*core.Error](err); ok {
		return known
	}
	if _, problem := output(ctx, e.docker, "version", "--format", "{{.Server.Version}}"); problem != nil {
		said, _, _ := strings.Cut(problem.Error(), "\n")
		return core.Errorf(core.ReasonRunnerUnavailable, "Docker does not answer, so nothing can be done with %s. Start Docker and repeat the command. Docker says: %s", e.name, said)
	}
	return core.Errorf(core.ReasonRunnerUnavailable, "the runner of %s ended and starts again; repeat the command in a moment. It says: %v", e.name, err)
}

// rightDocker refuses a Docker that the environment is not on. The runner would
// find no containers there and start everything anew.
func (e *engine) rightDocker(ctx context.Context, s Spec) error {
	if s.Docker == (endpoint{}) {
		return nil
	}
	at, err := endpointOf(ctx, e.docker)
	if err == nil && !at.same(s.Docker) {
		return core.Errorf(core.ReasonRunnerUnavailable, "the background process uses the Docker at %s, and %s is on the one at %s; bento local up in a terminal with the right DOCKER_HOST or Docker context corrects this", at.Host, e.name, s.Docker.Host)
	}
	return err
}

// resume continues with what was wanted when the process ended.
func (e *engine) resume(ctx context.Context) error {
	envs, err := e.store.Environments(ctx, true)
	if err != nil || len(envs) > 0 && envs[0].Goal == core.GoalDestroyed {
		return err // watch finishes the removal
	}
	_, err = e.arrange(ctx, false)
	return err
}

const reportTime = 10 * time.Second

// reported waits until the runner has said what runs, so that the first request
// after a restart is not told that the host is away.
func (e *engine) reported(ctx context.Context) {
	envs, err := e.store.Environments(ctx, false)
	if err != nil || len(envs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, reportTime)
	defer cancel()
	look := time.NewTicker(20 * time.Millisecond)
	defer look.Stop()
	for {
		host := e.view.Load().Host
		_, connected := e.system.Pool.Runner(host)
		if _, known := e.system.Pool.Observed(host, envs[0].ID); connected && (known || envs[0].Applied.StartedRev == 0) {
			return
		}
		if e.trouble.Load() != nil {
			return
		}
		select {
		case <-look.C:
		case <-e.ended:
			return
		case <-ctx.Done():
			return
		}
	}
}

// dial connects the runner to the control service inside this process.
func (e *engine) dial(life context.Context, wg *sync.WaitGroup, host core.HostID) func(context.Context, string) (net.Conn, error) {
	return func(_ context.Context, kind string) (net.Conn, error) {
		e.trouble.Store(nil) // it connects when it has seen what runs
		near, far := net.Pipe()
		wg.Go(func() {
			if err := e.system.Pool.Serve(life, host, kind, addressed{far}); err != nil && life.Err() == nil {
				e.log.Debug("the connection to the runner ended", "environment", e.name, "kind", kind, "error", err)
			}
		})
		return addressed{near}, nil
	}
}

// addressed gives a pipe an address like that of a network connection. The
// ClickHouse protocol sends it, and the server refuses one without a port.
type addressed struct{ net.Conn }

func (addressed) LocalAddr() net.Addr  { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }
func (addressed) RemoteAddr() net.Addr { return addressed{}.LocalAddr() }

func (e *engine) arrange(ctx context.Context, again bool) (core.ChangeResult, error) {
	v := e.view.Load()
	return e.system.Control.Arrange(ctx, e.person, e.name, v.layers(v.platform), again)
}

// watch waits until the environment is destroyed, and then removes what the
// teardown of a server would leave to other parts of Bento.
func (e *engine) watch(ctx context.Context, retired func(*engine)) {
	events := e.store.Subscribe(ctx)
	look := time.NewTicker(5 * time.Second) // a slow reader misses events
	defer look.Stop()
	for {
		envs, err := e.store.Environments(ctx, true)
		if err == nil && len(envs) > 0 && envs[0].State == core.StateDestroyed {
			go retired(e)
			return
		}
		select {
		case <-ctx.Done():
			return
		case _, ok := <-events:
			if !ok {
				events = nil
			}
		case <-look.C:
		}
	}
}

// remove deletes the images that were built for the environment and its files.
func (e *engine) remove(ctx context.Context) error {
	e.stop()
	<-e.ended
	built, err := e.home.images(e.name)
	_, problem := removeImages(ctx, e.docker, e.name, built, nil)
	return errors.Join(err, problem, os.RemoveAll(e.home.env(e.name)))
}

// change takes over a new description.
func (e *engine) change(ctx context.Context, s Spec) (core.ChangeResult, error) {
	if err := e.look(ctx, s); err != nil {
		return core.ChangeResult{}, err
	}
	return e.arrange(ctx, true)
}

// fits says whether a new description needs no other settings than the ones the
// parts were started with.
func (e *engine) fits(s Spec) bool {
	now := e.view.Load().Bundle
	return now.CreatedAt.Equal(s.Bundle.CreatedAt) && sameSettings(now, s.Bundle) && e.failed.Load() == nil && e.trouble.Load() == nil
}

func sameSettings(a, b bundle.Bundle) bool { return a.Registry == b.Registry && a.Nginx == b.Nginx }

// serves says whether the environment answers under a host name.
func (e *engine) serves(host string) bool {
	label, ok := strings.CutSuffix(host, ".localhost")
	_, env, dashed := strings.Cut(label, "-")
	return ok && dashed && env == e.name
}

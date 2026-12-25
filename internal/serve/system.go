// Package serve puts the parts of Bento together into processes.
package serve

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"bento/internal/api"
	"bento/internal/auth"
	"bento/internal/blob"
	"bento/internal/build"
	"bento/internal/catalog"
	"bento/internal/cli"
	"bento/internal/config"
	"bento/internal/control"
	"bento/internal/core"
	"bento/internal/driver"
	"bento/internal/hygiene"
	"bento/internal/intake"
	"bento/internal/local/bundle"
	"bento/internal/logs"
	"bento/internal/mcp"
	"bento/internal/observe"
	"bento/internal/platform"
	"bento/internal/pool"
	"bento/internal/protocol"
	"bento/internal/proxy"
	"bento/internal/reconciler"
	"bento/internal/reconciler/plan"
	"bento/internal/render"
	"bento/internal/resolver"
	"bento/internal/verifier"
	"bento/internal/web"
)

// Parts are the replaceable edges and the settings of one installation.
type Parts struct {
	Config   func() *config.Config // see files.watch for what may change while running
	Central  func() core.Catalog
	Store    core.Store
	Blobs    core.BlobStore
	Secrets  core.SecretSource
	Provider core.Provider
	Registry core.Registry
	Files    func() core.FileState // of Config and Central; nil when they are no files
	WebDir   string                // serve the dashboard from here instead of the embedded copy
	Log      *slog.Logger

	// The rest has the server's parts as default.
	Render plan.Renderer
	// CertificateEnds is the end of the certificate in use, nil without TLS.
	CertificateEnds func() time.Time
	GateService     string              // see reconciler.Deps
	Edge            proxy.Authenticator // who may open environments
}

// System is a control process without its listener.
type System struct {
	Parts
	Pool     *pool.Pool
	Manager  *reconciler.Manager
	Resolver *resolver.Resolver
	Control  *control.Service
	Intake   *intake.Intake
	Hygiene  *hygiene.Hygiene
	Verifier *verifier.Verifier
	Platform *platform.Platform
	Observer *observe.Observer
	Auth     *auth.Service
	Proxy    *proxy.Proxy
	snapshot *blob.Snapshotter
}

// events passes what the runners report to everyone who needs it.
type events struct {
	*reconciler.Manager
	*logs.Archive
	connected func()
}

func (e events) HostConnected(i core.HostInfo) {
	e.Manager.HostConnected(i)
	e.connected()
}

// People matches accounts on the Git host to sign-ins, by the mapping of the
// config or by e-mail address.
func People(cfg func() *config.Config) func(core.GitUser) (core.Identity, bool) {
	return func(u core.GitUser) (core.Identity, bool) {
		mail := u.Email
		for account, to := range cfg().Identities {
			if account != "" && (strings.EqualFold(account, u.ID) || strings.EqualFold(account, u.Email)) {
				mail = to
			}
		}
		if mail == "" {
			return core.Identity{}, false
		}
		return core.Identity{Kind: core.IdentityUser, ID: strings.ToLower(mail), Name: u.Name}, true
	}
}

func Assemble(p Parts) (*System, error) {
	if p.Log == nil {
		p.Log = slog.Default()
	}
	cfg := p.Config()
	if p.Render == nil {
		p.Render = render.Render
	}
	s := &System{Parts: p}
	notifier, err := observe.NewNotifier(cfg, p.Log)
	if err != nil {
		return nil, err
	}
	s.Observer = observe.New(observe.Deps{
		Store: p.Store, Notifier: notifier, Config: p.Config, Central: p.Central, Log: p.Log, CertificateEnds: p.CertificateEnds,
		Hosts:    func(ctx context.Context) ([]core.HostView, error) { return s.Manager.Hosts(ctx) },
		Shared:   func() map[string]core.SharedHealth { return s.Platform.Health() },
		Snapshot: func() time.Time { return s.snapshot.Last() },
		Git:      func() intake.Health { return s.Intake.Health() },
		Baseline: func(ctx context.Context) (hygiene.BaselineCheck, error) { return s.Hygiene.LastBaselineCheck(ctx) },
		Sweep:    func(ctx context.Context) (core.SweepReport, error) { return s.Hygiene.LastSweep(ctx) },
		Loops: []observe.Loop{
			{Name: "reconciler", Last: func() time.Time { return s.Manager.LastPass() }, Max: 5 * time.Minute},
			// A pass can be slow while the Git host is, without being hung.
			{Name: "intake", Last: func() time.Time { return s.Intake.LastPass() }, Max: max(30*time.Minute, 5*cfg.Intake.PollEvery.D())},
			{Name: "hygiene", Last: func() time.Time { return s.Hygiene.LastPass() }, Max: 10 * time.Minute},
			{Name: "verifier", Last: func() time.Time { return s.Verifier.LastPass() }, Max: 10 * time.Minute},
			{Name: "platform", Last: func() time.Time { return s.Platform.LastPass() }, Max: 30 * time.Minute},
		},
	})
	registry := s.Observer.CountRegistryFailures(p.Registry)
	s.Observer.Registry = registry
	s.snapshot = &blob.Snapshotter{Store: p.Store, Blobs: p.Blobs, Dir: cfg.DataDir}

	loader := &catalog.Loader{Provider: p.Provider, Store: p.Store, Central: p.Central}
	s.Resolver = resolver.New(resolver.Deps{Provider: p.Provider, Registry: registry, Store: p.Store, Loader: loader, Central: p.Central, Config: cfg})
	drivers := &reconciler.Drivers{Factory: driver.NewFactory(cfg.Naming()), Config: p.Config, Secrets: p.Secrets}
	if s.Auth, err = auth.New(auth.Options{Config: cfg, Store: p.Store, Central: p.Central, Rand: rand.Reader, Log: p.Log}); err != nil {
		return nil, err
	}
	shared := auth.NewPlatform(cfg)
	refused := &logs.Refused{}

	s.Manager = reconciler.New(reconciler.Deps{
		Store: p.Store, Resolver: s.Resolver, Render: p.Render, GateImage: core.GateImage + ":" + build.Tag(cli.Version), GateService: p.GateService,
		Drivers: drivers, Secrets: p.Secrets, Prober: prober{s}, Hook: shared, Blobs: p.Blobs, Config: p.Config,
		Central: p.Central, Rand: rand.Reader, Log: p.Log, Observe: s.Observer.StepDone,
		SharedServices: func() map[string]core.SharedHealth { return s.Platform.Health() },
	})
	s.Pool = pool.New(p.Store, events{s.Manager, &logs.Archive{Store: p.Store, Blobs: p.Blobs, Refused: refused}, func() { s.Platform.Poke() }}, cli.Version, s.Auth.Tokens.Runner)
	s.Pool.Settings = func() (protocol.HostSettings, error) { return hostSettings(p.Config()) }
	s.Pool.Program = func(platform string) (*os.File, bool, error) {
		if platform != build.Platform {
			return nil, false, nil
		}
		f, err := build.Open()
		return f, err == nil, err
	}
	s.Pool.DialShared = s.Manager.DialShared
	s.Manager.Pool = s.Pool
	s.Platform = platform.New(platform.Deps{
		Store: p.Store, Pool: s.Pool, Resolver: s.Resolver, Loader: loader, Drivers: drivers, Secrets: p.Secrets,
		Config: p.Config, Central: p.Central, Log: p.Log,
	})
	people := People(p.Config)
	s.Control = control.New(control.Deps{
		Store: p.Store, Manager: s.Manager, Pool: s.Pool, Resolver: s.Resolver, Provider: p.Provider, Secrets: p.Secrets,
		Blobs: p.Blobs, Config: p.Config, Central: p.Central, Identity: people, TestLogin: shared.TestLogin, Refused: refused,
		Rand: rand.Reader, Log: p.Log,
		DataBytes: func(ctx context.Context, id core.EnvID) (map[string]int64, error) {
			return hygiene.DataBytes(ctx, p.Store, id)
		},
		SharedHealth: s.Platform.Health, LastSnapshot: s.snapshot.Last, PokePlatform: s.Platform.Poke,
		Version: cli.Version, Files: p.Files, Alerts: s.Observer.Open, TakeSnapshot: s.snapshot.Now,
		OpenPullRequests: func() (map[core.RepoName]intake.Reading, map[core.RepoName]string) {
			return s.Intake.Open(), s.Intake.Health().Failing
		},
		PokeIntake: func(repo core.RepoName) { s.Intake.Poke(repo) },
		RevokeHost: s.Pool.Revoke,
		UpdateRunner: func(ctx context.Context, host core.HostID) error {
			return s.Pool.Update(ctx, host, protocol.Update{Version: cli.Version, Build: build.ID()})
		},
	})
	s.Hygiene = hygiene.New(hygiene.Deps{
		Store: p.Store, Pool: s.Pool, Control: s.Control, Reconciler: s.Manager, Resolver: s.Resolver, Drivers: drivers,
		Blobs: p.Blobs, Notifier: notifier, Config: p.Config, Central: p.Central, Rand: rand.Reader, Log: p.Log,
	})
	s.Control.UseHygiene(s.Hygiene)
	s.Verifier = verifier.New(verifier.Deps{Store: p.Store, Blobs: p.Blobs, Reconciler: s.Manager, Log: p.Log})
	s.Intake = intake.New(intake.Deps{
		Provider: p.Provider, Store: p.Store, Resolver: s.Resolver, Control: s.Control.Intake(), Config: cfg,
		Central: p.Central, Identity: people,
	})
	edge := p.Edge
	if edge == nil {
		edge = s.Auth
	}
	s.Proxy = proxy.New(proxy.Deps{
		Config: cfg, Store: p.Store, Pool: s.Pool, Auth: edge, Start: s.Control.Start, Metrics: s.Observer.Registerer(), Log: p.Log,
		Control: api.New(api.Deps{
			Ops: s.Control, Auth: s.Auth, Quota: func(k core.IdentityKind) config.Quota { return p.Config().Quota(k) }, Passwords: !cfg.Auth.Provided(), Version: cli.Version, ImageHint: s.imageHint, Static: web.Handler(p.WebDir),
			Webhook: func(r *http.Request) error {
				repo, err := p.Provider.ParseWebhook(r)
				if err == nil {
					s.Intake.Poke(repo)
				}
				return err
			},
			MCP: mcp.Handler(s.Control, s.Auth, cli.Version), Runner: s.Pool.Handler(),
			Health: s.Observer.Healthz(), Ready: s.Observer.Readyz(), Metrics: s.Observer.Metrics(),
			Local: &bundle.Source{
				Store: p.Store, Provider: p.Provider, Registry: registry, Resolver: s.Resolver,
				Central: p.Central, Config: p.Config, TestLogin: shared.TestLogin,
			},
			Preview: s.Control.Preview, Secure: !cfg.InsecureTLS, Log: p.Log,
		}),
	})
	return s, nil
}

// hostSettings is what a host that joins has to know of the config.
func hostSettings(cfg *config.Config) (protocol.HostSettings, error) {
	r := cfg.Registry.ForRunners()
	password, err := config.Secret(r.TokenFile, r.TokenEnv)
	if err != nil {
		return protocol.HostSettings{}, core.Wrap(core.ReasonInternal, err, "the registry login for runners cannot be read on the server")
	}
	return protocol.HostSettings{
		Prefix: cfg.Prefix, NetworkPool: cfg.NetworkPool, SandboxRuntime: cfg.SandboxRuntime,
		Registry: protocol.JoinRegistry{URL: r.URL, Insecure: r.Insecure, User: r.User, Password: password},
	}, nil
}

// prober breaks the circle between the reconciler and the proxy.
type prober struct{ s *System }

func (p prober) Probe(ctx context.Context, e core.Environment, component string, x core.Expose) error {
	return p.s.Proxy.Probe(ctx, e, component, x)
}

// imageHint only makes the resolver look sooner. A failed build ends the wait.
func (s *System) imageHint(ctx context.Context, h api.ImageHint) error {
	if err := s.Store.SaveBuildResult(ctx, h.Repository, h.Commit, h.Succeeded); err != nil {
		return err
	}
	s.Intake.Poke(h.Repository)
	envs, err := s.Store.Environments(ctx, false)
	for _, e := range envs {
		s.Manager.Notify(e.ID)
	}
	return err
}

// Run works until ctx ends, or until a part fails. The last snapshot is taken
// after everything else has stopped.
func (s *System) Run(ctx context.Context) error {
	snapshots, stopSnapshots := context.WithCancel(context.WithoutCancel(ctx))
	defer stopSnapshots()
	last := make(chan error, 1)
	go func() { last <- s.snapshot.Run(snapshots) }()

	s.Control.UseTests(s.Verifier)
	err := s.run(ctx, map[string]func(context.Context) error{
		"reconciler": s.Manager.Run, "intake": s.Intake.Run, "hygiene": s.Hygiene.Run, "verifier": s.Verifier.Run,
		"platform": s.Platform.Run, "alerts": s.Observer.Run, "proxy": s.Proxy.Run,
	})
	stopSnapshots()
	if err := <-last; err != nil && !errors.Is(err, context.Canceled) {
		s.Log.Error("last snapshot", "error", err)
	}
	return err
}

// RunEnvironments is Run without everything that a server does by itself: it
// polls no Git host, ends no environment, keeps no shared servers and no
// snapshots, and alerts nobody.
func (s *System) RunEnvironments(ctx context.Context) error {
	return s.run(ctx, map[string]func(context.Context) error{"reconciler": s.Manager.Run, "proxy": s.Proxy.Run})
}

// run ends when ctx does or when one of the parts ends by itself.
func (s *System) run(ctx context.Context, parts map[string]func(context.Context) error) error {
	ctx, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	var wg sync.WaitGroup
	for name, run := range parts {
		wg.Go(func() {
			if err := run(ctx); ctx.Err() == nil {
				s.Log.Error("a part ended", "part", name, "error", err)
				fail(errors.Join(errors.New(name+" ended"), err))
			}
		})
	}
	wg.Wait()
	if err := context.Cause(ctx); !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

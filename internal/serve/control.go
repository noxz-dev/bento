package serve

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"reflect"
	"sync/atomic"
	"time"

	"bento/internal/auth"
	"bento/internal/blob"
	"bento/internal/catalog"
	"bento/internal/cli"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/hygiene"
	"bento/internal/observe"
	"bento/internal/provider/azuredevops"
	"bento/internal/registry"
	"bento/internal/secret"
	"bento/internal/store"
)

// Control runs the control process until ctx ends.
func Control(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("bento serve", flag.ContinueOnError)
	path := flags.String("config", config.DefaultPath, "the config file")
	webDir := flags.String("web-dir", "", "serve the dashboard from this folder instead of the embedded copy")
	if err := flags.Parse(args); err != nil {
		return err
	}
	files, err := openFiles(*path)
	if err != nil {
		return err
	}
	cfg := files.config()
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}

	blobs := blob.NewDir(cfg.Blob.Dir)
	if cfg.Blob.Bucket != "" {
		if blobs, err = blob.NewS3(cfg.Blob); err != nil {
			return err
		}
	}
	db := databasePath(cfg)
	fresh, restored := !exists(db), false
	if fresh {
		var at time.Time
		if restored, at, err = blob.Restore(ctx, blobs, db); err != nil {
			return fmt.Errorf("no local database, and the snapshots cannot be read: %w", err)
		} else if restored {
			slog.Info("restored the newest snapshot", "taken", at)
		}
	}
	// A new key would make every stored secret unreadable, so it is made only with a new database.
	key, err := secret.LoadKey(cfg.KeyFile, fresh && !restored)
	if err != nil {
		return err
	}
	st, err := store.Open(db)
	if err != nil {
		return err
	}
	defer st.Close()
	if restored {
		if err := hygiene.MarkRestored(ctx, st); err != nil {
			return err
		}
	}
	if err := auth.AdoptLocalRunner(ctx, cfg, st); err != nil {
		return err
	}
	git, err := azuredevops.New(cfg.Git, func() (string, error) { return config.Secret(cfg.Git.TokenFile, cfg.Git.TokenEnv) })
	if err != nil {
		return err
	}
	system, err := Assemble(Parts{
		Config: files.config, Central: files.central, Store: st, Blobs: blobs, Secrets: secret.New(st, key, rand.Reader),
		Provider: git, Registry: registry.New(cfg.Registry, func() (string, error) { return config.Secret(cfg.Registry.TokenFile, cfg.Registry.TokenEnv) }),
		Rand: rand.Reader, Version: cli.Version, WebDir: *webDir,
	})
	if err != nil {
		return err
	}

	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	// Requests end when the process stops, also the event streams and tunnels that would never end by themselves.
	requests, endRequests := context.WithCancel(context.WithoutCancel(ctx))
	defer endRequests()
	server := &http.Server{
		Handler: system.Proxy, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
		BaseContext: func(net.Listener) context.Context { return requests },
		ErrorLog:    slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug),
	}
	ctx, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	go func() {
		var err error
		if cfg.InsecureTLS {
			err = server.Serve(listener)
		} else {
			err = server.ServeTLS(listener, cfg.Certificate.Cert, cfg.Certificate.Key)
		}
		if !errors.Is(err, http.ErrServerClosed) {
			fail(err)
		}
	}()
	go files.watch(ctx, system.Platform.Poke)

	manager := observe.SystemdFromEnv()
	if err := manager.Ready(); err != nil {
		slog.Warn("systemd not reached", "error", err)
	}
	go manager.Watch(ctx, system.Observer.Live)
	slog.Info("bento serves", "address", listener.Addr().String(), "control_host", cfg.ControlHost, "version", cli.Version)

	err = system.Run(ctx)
	manager.Stopping()
	endRequests()
	closing, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if server.Shutdown(closing) != nil {
		server.Close()
	}
	return err
}

// files are the config and the central catalog, read again when they change.
type files struct {
	path string
	cfg  atomic.Pointer[config.Config]
	cat  atomic.Pointer[core.Catalog]
}

func openFiles(path string) (*files, error) {
	f := &files{path: path}
	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	cat, err := catalog.LoadCentral(cfg.Catalog)
	if err != nil {
		return nil, err
	}
	if errs := catalog.Validate(cat.Components, cat, cfg.Registry.URL, cfg.BaseDomain); len(errs) > 0 {
		return nil, errs[0]
	}
	f.cfg.Store(cfg)
	f.cat.Store(&cat)
	return f, nil
}

func (f *files) config() *config.Config { return f.cfg.Load() }
func (f *files) central() core.Catalog  { return *f.cat.Load() }

// watch takes over new limits and a new catalog. Other settings need a restart.
func (f *files) watch(ctx context.Context, changed func()) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	seen := ""
	for {
		stamp := ""
		for _, p := range []string{f.path, f.config().Catalog} {
			if info, err := os.Stat(p); err == nil {
				stamp += fmt.Sprint(info.ModTime().UnixNano(), info.Size(), " ")
			}
		}
		if seen != "" && stamp != seen {
			fresh, err := openFiles(f.path)
			if err != nil {
				slog.Error("the changed config is not used", "error", err)
			} else {
				next := *f.config()
				next.Limits = fresh.config().Limits
				next.Quotas = fresh.config().Quotas
				next.Egress = fresh.config().Egress
				if after := *fresh.config(); !reflect.DeepEqual(next, after) {
					slog.Warn("some changed settings are used after a restart only")
				}
				f.cfg.Store(&next)
				f.cat.Store(fresh.cat.Load())
				slog.Info("limits, quotas, egress and catalog reloaded")
				changed()
			}
		}
		seen = stamp
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

package serve

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync"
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
	path := flags.String("config", config.DefaultPath, "the config `file`")
	webDir := flags.String("web-dir", "", "serve the dashboard from this `folder` instead of the embedded copy")
	if err := cli.ParseRole(flags, args); err != nil {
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
	var cert *certificate
	var certificateEnds func() time.Time
	if !cfg.InsecureTLS {
		if cert, err = loadCertificate(cfg.Certificate); err != nil {
			return err
		}
		certificateEnds = cert.ends
	}
	st, keys, err := openState(ctx, cfg, blobs)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := auth.AdoptLocalRunner(ctx, cfg, st); err != nil {
		return err
	}
	git, err := azuredevops.New(cfg.Git, func() (string, error) { return config.Secret(cfg.Git.TokenFile, cfg.Git.TokenEnv) })
	if err != nil {
		return err
	}
	system, err := Assemble(Parts{
		Config: files.config, Central: files.central, Store: st, Blobs: blobs, Secrets: secret.New(st, keys[0], rand.Reader, keys[1:]...),
		Provider: git, Registry: registry.New(cfg.Registry, func() (string, error) { return config.Secret(cfg.Registry.TokenFile, cfg.Registry.TokenEnv) }),
		WebDir: *webDir, Files: files.now, CertificateEnds: certificateEnds,
	})
	if err != nil {
		return err
	}

	system.Control.UseTests(system.Verifier) // before the first request; local mode has no verdicts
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
	if cert != nil {
		server.TLSConfig = &tls.Config{GetCertificate: cert.get}
	}
	ctx, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	go func() {
		var err error
		if cfg.InsecureTLS {
			err = server.Serve(listener)
		} else {
			err = server.ServeTLS(listener, "", "")
		}
		if !errors.Is(err, http.ErrServerClosed) {
			fail(err)
		}
	}()
	if cfg.MetricsListen != "" {
		metrics, err := net.Listen("tcp", cfg.MetricsListen)
		if err != nil {
			return fmt.Errorf("metrics_listen: %w", err)
		}
		defer metrics.Close()
		go func() {
			_ = (&http.Server{Handler: system.Observer.Metrics(), ReadHeaderTimeout: 10 * time.Second, ErrorLog: server.ErrorLog}).Serve(metrics)
		}()
	}
	go files.watch(ctx, system.Platform.Poke)
	if cert != nil {
		go cert.watch(ctx)
	}
	if !cfg.Alerts.ReachOperators() {
		slog.Warn("alerts reach nobody: set alerts.webhook, or alerts.smtp with alerts.operators")
	}
	if cfg.Blob.LostWith(cfg.DataDir) {
		slog.Warn("snapshots stay on this server and are lost with it: set blob.bucket", "dir", cfg.Blob.Dir)
	}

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

// openState opens the database with the key of its secrets. Without a database
// it restores the newest snapshot, or begins empty when there is none.
func openState(ctx context.Context, cfg *config.Config, blobs core.BlobStore) (*store.Store, [][]byte, error) {
	db := cfg.Database()
	restored, at, err := blob.Restore(ctx, blobs, db, func(path string) error {
		// Without the key the secrets of the snapshot are lost, and only the operator has it.
		keys, err := secret.LoadKeys(cfg.KeyFile, false)
		if err != nil {
			return err
		}
		st, err := store.Open(path)
		if err != nil {
			return err
		}
		return errors.Join(secret.Fits(ctx, st, keys), hygiene.MarkRestored(ctx, st, blobs), st.Close())
	})
	if err != nil {
		return nil, nil, fmt.Errorf("no local database, and the newest snapshot cannot be restored: %w", err)
	}
	if restored {
		slog.Info("restored the newest snapshot", "taken", at)
	}
	// A new key would make every stored secret unreadable, so it is made only with a new database.
	keys, err := secret.LoadKeys(cfg.KeyFile, !exists(db))
	if err != nil {
		return nil, nil, err
	}
	st, err := store.Open(db)
	return st, keys, err
}

// files are the config and the central catalog, read again when they change.
type files struct {
	path string
	read string // their stamp when they were read
	cfg  atomic.Pointer[config.Config]
	cat  atomic.Pointer[core.Catalog]

	mu    sync.Mutex
	state core.FileState // what the last look at the files found
}

// now is for the page System, because nobody reads the log after an edit.
func (f *files) now() core.FileState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state
}

func (f *files) found(problem string, restart []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if problem != "" && f.state.Error == "" {
		f.state.Since = time.Now()
	}
	f.state.Error = problem
	if problem == "" {
		f.state.Restart = restart
	}
}

// changedSettings names the settings that differ, as they are written in the file.
func changedSettings(a, b *config.Config) []string {
	var out []string
	x, y := reflect.ValueOf(*a), reflect.ValueOf(*b)
	for i := range x.NumField() {
		if !reflect.DeepEqual(x.Field(i).Interface(), y.Field(i).Interface()) {
			name, _, _ := strings.Cut(x.Type().Field(i).Tag.Get("yaml"), ",")
			out = append(out, name)
		}
	}
	return out
}

func stamp(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return fmt.Sprint(info.ModTime().UnixNano(), info.Size(), " ")
}

func openFiles(path string) (*files, error) {
	// Each stamp is taken first: a file that changes while it is read gets another look.
	// With an error, f has only the part that was read.
	f := &files{path: path, read: stamp(path), state: core.FileState{Path: path}}
	cfg, err := config.Load(path)
	if err != nil {
		return f, err
	}
	f.cfg.Store(cfg)
	f.read += stamp(cfg.Catalog)
	cat, err := catalog.LoadCentral(cfg.Catalog)
	if err != nil {
		return f, err
	}
	if errs := catalog.Validate(cat.Components, cat, cfg.Registry.URL, cfg.BaseDomain); len(errs) > 0 {
		return f, errs[0]
	}
	if cfg.Auth.Kind == "shared" {
		// Not fatal: environments keep working, and bento admin-link still lets an admin in.
		if err := catalog.CheckSignIn(cfg.Auth.Service, cat); err != nil {
			slog.Error("nobody can sign in to Bento until the catalog is corrected; bento admin-link signs an admin in", "error", err)
		}
	}
	f.cat.Store(&cat)
	return f, nil
}

func (f *files) config() *config.Config { return f.cfg.Load() }
func (f *files) central() core.Catalog  { return *f.cat.Load() }

// watch takes over new limits, quotas, egress, git.token_expires and the
// catalog. Other settings need a restart.
func (f *files) watch(ctx context.Context, changed func()) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	seen, catalogPath := f.read, f.config().Catalog
	for {
		if now := stamp(f.path) + stamp(catalogPath); now != seen {
			seen = now
			fresh, err := openFiles(f.path)
			if cfg := fresh.config(); cfg != nil {
				// Also when the catalog is refused: its correction has to be seen.
				seen, catalogPath = fresh.read, cfg.Catalog
			}
			if err != nil {
				slog.Error("the changed config is not used", "error", err)
				f.found(err.Error(), nil)
			} else {
				next := *f.config()
				next.Catalog = fresh.config().Catalog
				next.Limits = fresh.config().Limits
				next.Quotas = fresh.config().Quotas
				next.Egress = fresh.config().Egress
				next.Git.TokenExpires = fresh.config().Git.TokenExpires
				restart := changedSettings(&next, fresh.config())
				if len(restart) > 0 {
					slog.Warn("some changed settings are used after a restart only", "settings", restart)
				}
				f.found("", restart)
				f.cfg.Store(&next)
				f.cat.Store(fresh.cat.Load())
				slog.Info("limits, quotas, egress and catalog reloaded")
				changed()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

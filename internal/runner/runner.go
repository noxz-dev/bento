// Package runner is the host runner: it applies rendered Compose projects on
// one Docker host, runs jobs, captures logs and carries streams to the gates.
// It decides nothing and listens on no port.
package runner

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/protocol"
	"bento/internal/urls"
)

type Options struct {
	ControlURL string // https://bento.example.com
	TokenFile  string // host token
	DataDir    string
	HostID     core.HostID // default: the machine's name
	Version    string
	Platform   bool   // this host also runs the shared servers and the control process
	Prefix     string // of project names and the bento.prefix label; default env

	Registry      config.Registry
	RegistryToken func() (string, error) // default: Registry's file or variable
	AlertWebhook  string
	// NetworkPool is the range project networks get their addresses from, one /26
	// each. Default DefaultNetworkPool.
	NetworkPool string
	HostRoutes  Routes // default: the routing table of this machine
	// SandboxRuntime runs every container except the gates, e.g. runsc.
	SandboxRuntime string
	Insecure       bool // allow a plain http ControlURL
	HTTPClient     *http.Client
	// GateBinary is a linux build of bento for the gate image. Default: the
	// running program, which only fits when the runner itself is on linux.
	GateBinary string

	// NewRedactor builds the redactor for a project's secret values. Required.
	NewRedactor func(values []string) Redactor

	LogKeep time.Duration // default 7 days
	LogCap  int64         // bytes on disk, default 4 GiB

	Docker Docker // default: the docker command
	// Dial replaces the WebSocket, for in-memory transports.
	Dial func(ctx context.Context, kind string) (net.Conn, error)
	// SkipChecks starts without the host checks of Check.
	SkipChecks bool
	ownToken   bool // Dial uses TokenFile, so the runner renews it
	// Update prepares another program for the next start; nil: not offered.
	Update func(ctx context.Context, u protocol.Update) error
	// UpdateProblem says why the last update is not in use; empty or nil for nothing.
	UpdateProblem func() string
	// Connected is called when the control connection is up.
	Connected func()
	// Alive is called whenever the main loop has made progress, for a watchdog.
	Alive func()
}

func (o *Options) defaults() error {
	if o.DataDir == "" {
		return errors.New("runner: DataDir is required")
	}
	if o.NewRedactor == nil {
		return errors.New("runner: NewRedactor is required; logs are never stored unredacted")
	}
	if o.HostID == "" {
		name, err := os.Hostname()
		if err != nil {
			return fmt.Errorf("read the host name: %w", err)
		}
		o.HostID = core.HostID(strings.ToLower(name))
	}
	if o.Prefix == "" {
		o.Prefix = core.DefaultEnvPrefix
	}
	if o.Version == "" {
		o.Version = protocol.DevVersion
	}
	if o.Docker == nil {
		o.Docker = CLI{}
	}
	if o.HTTPClient == nil {
		o.HTTPClient = http.DefaultClient
	}
	if o.LogKeep == 0 {
		o.LogKeep = 7 * 24 * time.Hour
	}
	if o.LogCap == 0 {
		o.LogCap = 4 << 30
	}
	if o.RegistryToken == nil {
		reg := o.Registry
		o.RegistryToken = func() (string, error) { return config.Secret(reg.TokenFile, reg.TokenEnv) }
	}
	if o.NetworkPool == "" {
		o.NetworkPool = DefaultNetworkPool
	}
	if o.HostRoutes == nil {
		o.HostRoutes = hostRoutes
	}
	if o.UpdateProblem == nil {
		o.UpdateProblem = func() string { return "" }
	}
	if o.Connected == nil {
		o.Connected = func() {}
	}
	if o.Alive == nil {
		o.Alive = func() {}
	}
	if o.Dial == nil {
		o.ownToken = true
		if err := checkControlURL(o.ControlURL, o.Insecure); err != nil {
			return err
		}
		o.Dial = protocol.WebSocketDialer(o.ControlURL, o.Version, func() (string, error) {
			return config.Secret(o.TokenFile, "")
		}, o.HTTPClient)
	}
	return nil
}

func checkControlURL(raw string, insecure bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("control address %q must be a URL like https://bento.example.com", raw)
	}
	if u.Scheme == "http" && !insecure && !urls.OwnMachine(u.Hostname()) {
		return fmt.Errorf("control address %s is not encrypted and would expose the host token; use https", raw)
	}
	return nil
}

type runner struct {
	opts    Options
	docker  Docker
	ctx     context.Context // life of the process; work that must outlast a connection uses it
	wg      *sync.WaitGroup
	started time.Time

	projects *projects
	secrets  *secrets
	capture  *capture
	locks    keyLocks
	subnets  *subnets
	images   images
	jobs     jobs
	observer *observer
	alert    *alert
	tunnels  *tunnels // nil on the host of the shared servers
}

// Run serves one Docker host until ctx ends.
func Run(ctx context.Context, opts Options) error {
	if err := opts.defaults(); err != nil {
		return err
	}
	pool, err := parsePool(opts.NetworkPool)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(opts.DataDir, 0o700); err != nil {
		return err
	}
	unlock, err := lockDir(opts.DataDir)
	if err != nil {
		return err
	}
	defer unlock()
	if !opts.SkipChecks {
		if err := failedCheck(Check(ctx, opts.Docker, CheckOptions{NetworkPool: opts.NetworkPool, HostRoutes: opts.HostRoutes})); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()

	r := &runner{opts: opts, docker: opts.Docker, ctx: ctx, wg: &wg, started: time.Now()}
	r.projects = &projects{dir: filepath.Join(opts.DataDir, "projects"), host: opts.HostID, prefix: opts.Prefix, runtime: opts.SandboxRuntime}
	r.subnets = &subnets{docker: opts.Docker, pool: pool, routes: opts.HostRoutes}
	r.secrets = &secrets{build: opts.NewRedactor, projects: map[string]*projectSecrets{}}
	r.images = images{docker: opts.Docker, registry: opts.Registry, token: opts.RegistryToken, version: opts.Version, gateBinary: opts.GateBinary}
	r.jobs = jobs{dir: filepath.Join(opts.DataDir, "jobs"), active: map[string]*job{}}
	r.observer = newObserver()
	r.alert = newAlert(opts.AlertWebhook, opts.HTTPClient, opts.HostID)
	agent := &protocol.Agent{
		Session: rand.Text(), Dial: opts.Dial, Runner: r,
		Info: r.info, State: r.report, Changed: r.observer.changed, Update: opts.Update,
		OnLink: func(kind string, err error) {
			if kind == protocol.KindControl {
				r.alert.link(err)
				if err == nil {
					opts.Connected()
				}
			} else if kind == protocol.KindData && err == nil {
				r.capture.wake()
			}
		},
	}
	if !opts.Platform {
		agent.Tunnel, r.tunnels = true, &tunnels{dial: agent.DialShared, gates: map[string]context.CancelFunc{}}
	}
	r.capture = &capture{
		docker: opts.Docker, dir: filepath.Join(opts.DataDir, "logs"), host: opts.HostID,
		redact: r.secrets.redact, send: agent.SendLogs, wg: &wg,
	}
	if err := errors.Join(r.projects.open(), r.capture.open(), r.jobs.open()); err != nil {
		return err
	}
	if err := r.recover(ctx); err != nil {
		return err
	}
	for _, loop := range []func(context.Context){
		r.capture.upload, r.watchEvents, r.observe, r.probe, r.usage, r.housekeeping, r.alert.watch,
	} {
		wg.Go(func() { loop(ctx) })
	}
	if opts.ownToken {
		wg.Go(func() { r.keepTokenFresh(ctx) })
	}
	slog.Info("runner is up", "host", opts.HostID, "version", opts.Version)
	return agent.Run(ctx)
}

// recover picks up what was running before this process started: secret
// values come back first, so that no log line is stored without them.
func (r *runner) recover(ctx context.Context) error {
	list, err := r.ownContainers(ctx)
	if err != nil {
		return err
	}
	byProject := map[string][]container{}
	for _, c := range list {
		byProject[c.label(labelProject)] = append(byProject[c.label(labelProject)], c)
	}
	for name, cs := range byProject {
		rec, known := r.projects.get(name)
		r.secrets.recover(rec, known, cs)
	}
	r.resumeJobs(list)
	return r.refresh(ctx)
}

// ownContainers lists what this runner applied. Other runners on the same
// daemon answer for theirs.
func (r *runner) ownContainers(ctx context.Context, labels ...string) ([]container, error) {
	return containers(ctx, r.docker, slices.Concat([]string{labelPrefix + "=" + r.opts.Prefix, labelHost + "=" + string(r.opts.HostID)}, labels)...)
}

func (r *runner) own(c container) bool {
	return c.label(labelPrefix) == r.opts.Prefix && c.label(labelHost) == string(r.opts.HostID)
}

// lockDir keeps a second runner away from the same data directory.
func lockDir(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another runner uses %s: %w", dir, err)
	}
	return func() {
		// Closing is not enough: a process that another goroutine is starting may
		// hold a copy of the file for a moment.
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

// keyLocks serialises work per name.
type keyLocks struct {
	mu   sync.Mutex
	held map[string]chan struct{}
}

// acquire waits no longer than ctx, so a call whose connection dropped while
// it was queued never starts.
func (k *keyLocks) acquire(ctx context.Context, name string) (release func(), err error) {
	k.mu.Lock()
	if k.held == nil {
		k.held = map[string]chan struct{}{}
	}
	ch := k.held[name]
	if ch == nil {
		ch = make(chan struct{}, 1)
		k.held[name] = ch
	}
	k.mu.Unlock()
	select {
	case ch <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if ctx.Err() != nil {
		<-ch
		return nil, ctx.Err()
	}
	return func() { <-ch }, nil
}

func (r *runner) checkProject(name string) error {
	if !projectRE.MatchString(name) || !strings.HasPrefix(name, r.opts.Prefix+"-") {
		return core.Errorf(core.ReasonInvalidRequest, "%q is not a project of this installation", name)
	}
	return nil
}

func (r *runner) lockProject(ctx context.Context, project string) (release func(), err error) {
	if err := r.checkProject(project); err != nil {
		return nil, err
	}
	return r.locks.acquire(ctx, "project/"+project)
}

// workLimit frees a project whose docker command hangs.
const workLimit = 30 * time.Minute

// locked runs work under a project's lock. The work belongs to the runner and
// finishes even when the caller's connection drops; the repeated call then
// finds it done.
func locked[T any](ctx context.Context, r *runner, project string, work func(ctx context.Context) (T, error)) (T, error) {
	var zero T
	release, err := r.lockProject(ctx, project)
	if err != nil {
		return zero, err
	}
	type result struct {
		v   T
		err error
	}
	done := make(chan result, 1)
	r.wg.Go(func() {
		defer release()
		ctx, cancel := context.WithTimeout(r.ctx, workLimit)
		defer cancel()
		v, err := work(ctx)
		done <- result{v, err}
	})
	select {
	case res := <-done:
		return res.v, res.err
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

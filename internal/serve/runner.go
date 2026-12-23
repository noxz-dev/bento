package serve

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"bento/internal/cli"
	"bento/internal/config"
	"bento/internal/gate"
	"bento/internal/observe"
	"bento/internal/protocol"
	"bento/internal/runner"
	"bento/internal/secret"
	"bento/internal/selfupdate"
	"bento/internal/urls"
)

// Gate runs the environment gate, configured by one environment variable.
func Gate(ctx context.Context, args []string) error {
	if err := cli.ParseRole(flag.NewFlagSet("bento gate", flag.ContinueOnError), args); err != nil {
		return err
	}
	if os.Getenv(gate.ConfigEnv) == "" {
		return fmt.Errorf("%s is not set; a runner starts the gate and passes it", gate.ConfigEnv)
	}
	var cfg gate.Config
	if err := json.Unmarshal([]byte(os.Getenv(gate.ConfigEnv)), &cfg); err != nil {
		return fmt.Errorf("%s: %w", gate.ConfigEnv, err)
	}
	return gate.Run(ctx, cfg)
}

// Runner runs the runner of this Docker host until ctx ends.
func Runner(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("bento runner", flag.ContinueOnError)
	path := flags.String("config", cli.RunnerConfigPath(), "the runner's config `file`")
	gateBinary := flags.String("gate-binary", gateBuild(), "a Linux build of bento for the gate, when this host is not Linux")
	if err := cli.ParseRole(flags, args); err != nil {
		return err
	}
	c, err := cli.LoadRunnerConfig(*path)
	if err != nil {
		return err
	}
	webhook, err := config.Secret(c.AlertFile, "")
	if err != nil {
		return fmt.Errorf("read the alert address: %w", err)
	}
	if webhook == "" {
		webhook = c.AlertWebhook
	}
	client := &http.Client{Transport: urls.Transport}
	updater, err := selfupdate.New(c.DataDir)
	if err != nil {
		return err
	}
	var update func(context.Context, protocol.Update) error
	var updated atomic.Bool
	asked := ctx // ends when systemd or a person stops the runner
	ctx, again := context.WithCancel(ctx)
	defer again()
	go updater.Watch(ctx, again)
	if selfupdate.Supported() {
		if err := updater.Become(); err != nil {
			slog.Warn("the update of this runner is not used", "error", err)
		}
		update = func(ctx context.Context, u protocol.Update) error {
			token, err := config.Secret(c.TokenFile, "")
			if err != nil {
				return err
			}
			if err := updater.Fetch(ctx, client, c.Server, token, u); err != nil {
				return err
			}
			slog.Info("restarting as another bento", "version", u.Version)
			updated.Store(true)
			time.AfterFunc(time.Second, again) // the answer goes out first
			return nil
		}
	}
	alive, stopping := signs(ctx, observe.SystemdFromEnv())
	defer stopping()
	err = runner.Run(ctx, runner.Options{
		Update: update, UpdateProblem: updater.Problem, Connected: updater.Connected,
		Alive:      alive,
		ControlURL: c.Server, TokenFile: c.TokenFile, DataDir: c.DataDir, HostID: c.Host, Version: cli.Version,
		Platform: c.Platform, Prefix: c.Prefix, Registry: c.Registry, AlertWebhook: webhook,
		NetworkPool: c.NetworkPool, HTTPClient: client,
		SandboxRuntime: c.SandboxRuntime, Insecure: c.Insecure, GateBinary: *gateBinary,
		NewRedactor: func(values []string) runner.Redactor { return secret.NewRedactor(values) },
	})
	if asked.Err() == nil && (updated.Load() || updater.GaveUp()) {
		return updater.Restart()
	}
	return err
}

// gateBuild finds the Linux build that make build puts beside this program.
func gateBuild() string {
	if path := os.Getenv("BENTO_GATE_BINARY"); path != "" || runtime.GOOS == "linux" {
		return path
	}
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if _, err := os.Stat(exe + "-linux"); err != nil {
		return ""
	}
	return exe + "-linux"
}

// stuckAfter is how long the runner's main loop may take for one round. A round
// reads the containers, which takes long on a busy Docker daemon.
const stuckAfter = 3 * time.Minute

// signs tells systemd that the runner is ready when its main loop has made the
// first round, and keeps the watchdog quiet as long as rounds follow. The
// connection to the control service does not count: containers keep running
// without it, and a restart would not bring it back.
func signs(ctx context.Context, systemd observe.Systemd) (alive, stopping func()) {
	var last atomic.Int64
	var first sync.Once
	alive = func() {
		last.Store(time.Now().UnixNano())
		first.Do(func() {
			if err := systemd.Ready(); err != nil {
				slog.Warn("systemd not reached", "error", err)
			}
			go systemd.Watch(ctx, func() error {
				if quiet := time.Since(time.Unix(0, last.Load())); quiet > stuckAfter {
					return fmt.Errorf("the main loop has been stuck for %s", quiet.Round(time.Second))
				}
				return nil
			})
		})
	}
	return alive, func() { systemd.Stopping() }
}

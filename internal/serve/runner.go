package serve

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"

	"bento/internal/cli"
	"bento/internal/config"
	"bento/internal/gate"
	"bento/internal/runner"
	"bento/internal/secret"
	"bento/internal/urls"
)

// Gate runs the environment gate, configured by one environment variable.
func Gate(ctx context.Context, _ []string) error {
	var cfg gate.Config
	if err := json.Unmarshal([]byte(os.Getenv(gate.ConfigEnv)), &cfg); err != nil {
		return fmt.Errorf("%s: %w", gate.ConfigEnv, err)
	}
	return gate.Run(ctx, cfg)
}

// Runner runs the runner of this Docker host until ctx ends.
func Runner(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("bento runner", flag.ContinueOnError)
	path := flags.String("config", cli.DefaultRunnerConfig, "the runner's config file")
	gateBinary := flags.String("gate-binary", os.Getenv("BENTO_GATE_BINARY"), "a Linux build of bento for the gate, when this host is not Linux")
	if err := flags.Parse(args); err != nil {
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
	return runner.Run(ctx, runner.Options{
		ControlURL: c.Server, TokenFile: c.TokenFile, DataDir: c.DataDir, HostID: c.Host, Version: cli.Version,
		Platform: c.Platform, Prefix: c.Prefix, Registry: c.Registry, AlertWebhook: webhook,
		NetworkPool: c.NetworkPool, HTTPClient: &http.Client{Transport: urls.Transport},
		SandboxRuntime: c.SandboxRuntime, Insecure: c.Insecure, GateBinary: *gateBinary,
		NewRedactor: func(values []string) runner.Redactor { return secret.NewRedactor(values) },
	})
}

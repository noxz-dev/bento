package cli

import (
	"bytes"
	"cmp"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/runner"
	"bento/internal/urls"
)

// DefaultRunnerConfig is the file bento runner reads. bento install and bento
// runner join write it.
const DefaultRunnerConfig = "/etc/bento/runner.yaml"

const runnerDataDir = "/var/lib/bento-runner"

// RunnerConfig is everything a runner host has to know. The token itself is in
// TokenFile.
type RunnerConfig struct {
	Server         string          `yaml:"server"`
	Host           core.HostID     `yaml:"host"`
	TokenFile      string          `yaml:"token_file"`
	DataDir        string          `yaml:"data_dir"`
	Platform       bool            `yaml:"platform,omitempty"` // this host also runs the shared servers
	Prefix         string          `yaml:"prefix,omitempty"`
	Registry       config.Registry `yaml:"registry"`
	AlertWebhook   string          `yaml:"alert_webhook,omitempty"`
	AlertFile      string          `yaml:"alert_webhook_file,omitempty"`
	SandboxRuntime string          `yaml:"sandbox_runtime,omitempty"`
	Insecure       bool            `yaml:"insecure_http,omitempty"`
	// NetworkPool is where this host takes project networks from, one /26 each.
	NetworkPool string `yaml:"network_pool,omitempty"`
}

func LoadRunnerConfig(path string) (RunnerConfig, error) {
	var c RunnerConfig
	raw, err := os.ReadFile(path)
	if err != nil {
		return c, fmt.Errorf("read the runner's config: %w (run bento install or bento runner join to create it)", err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("config %s: %w", path, err)
	}
	if c.Server == "" || c.TokenFile == "" || c.DataDir == "" || c.Registry.URL == "" {
		return c, fmt.Errorf("config %s: server, token_file, data_dir and registry.url are required", path)
	}
	c.NetworkPool = cmp.Or(c.NetworkPool, runner.DefaultNetworkPool)
	return c, nil
}

func (a *App) writeRunnerConfig(path string, c RunnerConfig) error {
	raw, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o644)
}

func hostID() core.HostID {
	name, _ := os.Hostname()
	return core.HostID(name)
}

// runnerJoin registers another machine as a host. bento install --role runner
// creates the unit afterwards.
func (c *call) runnerJoin() error {
	host := c.flags.String("host", string(hostID()), "`name` of this host")
	registry := c.flags.String("registry", "", "`address` of the registry, such as registry.internal/platform")
	registryUser := c.flags.String("registry-user", "", "`user` of the registry")
	registryToken := c.flags.String("registry-token-file", "", "`file` with a read-only registry token")
	registryInsecure := c.flags.Bool("registry-insecure", false, "the registry speaks plain HTTP")
	configPath := c.flags.String("config", c.path(DefaultRunnerConfig), "`file` to write")
	dataDir := c.flags.String("data-dir", runnerDataDir, "`directory` for the host token, projects and logs")
	networkPool := c.flags.String("network-pool", runner.DefaultNetworkPool, "address `range` for project networks, free on this host")
	alertFile := c.flags.String("alert-webhook-file", "", "`file` with the address that gets the alerts of this host, as when the control service does not answer")
	platform := c.flags.Bool("platform", false, "this host also runs the shared servers; its token needs --platform, too")
	prefix := c.flags.String("prefix", "", "`prefix` of the server's config, when it sets one")
	insecure := c.flags.Bool("insecure-http", false, "allow a server address with http, for development")
	args, err := c.parse(1, 1)
	if err != nil {
		return err
	}
	if *registry == "" {
		return c.wrong("--registry is required")
	}
	if p, err := netip.ParsePrefix(*networkPool); err != nil || !p.Addr().Is4() || p.Bits() > 26 {
		return c.wrong("--network-pool %q is not an IPv4 range such as %s", *networkPool, runner.DefaultNetworkPool)
	}
	server, err := serverURL(args[0])
	if err != nil {
		return err
	}
	if *dataDir != runnerDataDir {
		*dataDir = c.local(*dataDir)
	}
	if *alertFile != "" {
		*alertFile = c.local(*alertFile)
		if _, err := os.Stat(*alertFile); err != nil {
			return c.wrong("--alert-webhook-file: %s", err)
		}
	}
	create := "bento token create runner " + *host
	if *platform {
		create += " --platform"
	}
	token, err := c.readSecret("Token from " + create + ":")
	if err != nil {
		return err
	}
	rc := RunnerConfig{Server: server, Host: core.HostID(*host), TokenFile: *dataDir + "/token", DataDir: *dataDir, Insecure: *insecure,
		Platform: *platform, Prefix: *prefix, NetworkPool: *networkPool, AlertFile: *alertFile,
		Registry: config.Registry{URL: *registry, User: *registryUser, TokenFile: *registryToken, Insecure: *registryInsecure}}
	tokenFile := rc.TokenFile
	if *dataDir == runnerDataDir {
		tokenFile = c.path(tokenFile)
	}
	err = runner.Join(c.ctx, runner.JoinOptions{ControlURL: server, Token: token, HostID: rc.Host, Platform: *platform, TokenFile: tokenFile, Insecure: *insecure, HTTPClient: &http.Client{Timeout: time.Minute, Transport: urls.Transport}})
	if err != nil {
		return err
	}
	if err := c.writeRunnerConfig(c.local(*configPath), rc); err != nil {
		return err
	}
	next := "bento install --role runner"
	if c.GOOS != "linux" {
		next = "bento runner --config " + *configPath
	}
	return c.done(nil, "%s is registered as a host. Run %s to start its runner.", cmp.Or(*host, "This machine"), next)
}

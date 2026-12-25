package cli

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/runner"
	"bento/internal/urls"
)

// DefaultRunnerConfig is the file bento runner reads on a server. bento install
// and bento runner join write it.
const DefaultRunnerConfig = "/etc/bento/runner.yaml"

const (
	runnerDataDir     = "/var/lib/bento-runner"
	registryLoginFile = "registry-token" // in the data directory
)

// RunnerConfigPath is the file bento runner reads when none is named. A machine
// without Linux is somebody's own, so there it is among the person's settings.
func RunnerConfigPath() string {
	if dir, err := os.UserConfigDir(); err == nil && runtime.GOOS != "linux" {
		return personalRunnerConfig(filepath.Join(dir, "bento"))
	}
	return DefaultRunnerConfig
}

func personalRunnerConfig(configDir string) string { return filepath.Join(configDir, "runner.yaml") }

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
	// Empty means config.DefaultNetworkPool.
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

// writable fails when a file cannot be written later. The token of a join can be
// spent only once, so the config has to work first.
func writable(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	_, missing := os.Stat(path)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	err = f.Close()
	if missing != nil {
		err = errors.Join(err, os.Remove(path))
	}
	return err
}

func hostID() core.HostID {
	name, _ := os.Hostname()
	return core.HostID(name)
}

// runnerJoin registers another machine as a host. The server knows the rest; the
// flags are for hosts that differ. bento install --role runner creates the unit
// afterwards.
func (c *call) runnerJoin() error {
	defaultConfig, defaultData := c.path(DefaultRunnerConfig), runnerDataDir
	if c.GOOS != "linux" {
		defaultConfig, defaultData = personalRunnerConfig(c.ConfigDir), filepath.Join(c.ConfigDir, "runner")
	}
	host := c.flags.String("host", "", "`name` of this host; the token names it when left out")
	registry := c.flags.String("registry", "", "`address` of the registry, when this host reaches it under another one than the server")
	registryUser := c.flags.String("registry-user", "", "`user` of the registry, for a login of this host's own")
	registryToken := c.flags.String("registry-token-file", "", "`file` with a read-only registry token of this host's own; the server sends none then")
	registryInsecure := c.flags.Bool("registry-insecure", false, "the registry speaks plain HTTP")
	configPath := c.flags.String("config", defaultConfig, "`file` to write")
	dataDir := c.flags.String("data-dir", defaultData, "`directory` for the host token, projects and logs")
	networkPool := c.flags.String("network-pool", "", "address `range` for project networks, free on this host; the server's when left out")
	alertFile := c.flags.String("alert-webhook-file", "", "`file` with the address that gets the alerts of this host, as when the control service does not answer")
	platform := c.flags.Bool("platform", false, "refuse a token that does not make this the host of the shared servers")
	prefix := c.flags.String("prefix", "", "`prefix` of the server's config; the server sends it")
	insecure := c.flags.Bool("insecure-http", false, "allow http to a server on another machine, for development")
	args, err := c.parse(1, 1)
	if err != nil {
		return err
	}
	if _, err := runner.ParsePool(cmp.Or(*networkPool, config.DefaultNetworkPool)); err != nil {
		return c.wrong("%s", err)
	}
	server, err := serverURL(args[0])
	if err != nil {
		return err
	}
	// The config names the directory as the runner sees it, without Root.
	onDisk := c.path(*dataDir)
	if *dataDir != runnerDataDir {
		*dataDir = c.local(*dataDir)
		onDisk = *dataDir
	}
	for name, file := range map[string]*string{"--alert-webhook-file": alertFile, "--registry-token-file": registryToken} {
		if *file == "" {
			continue
		}
		*file = c.local(*file)
		if _, err := os.Stat(*file); err != nil {
			return c.wrong("%s: %s", name, err)
		}
	}
	if err := writable(c.local(*configPath)); err != nil {
		return advise("Run it with sudo, or name another file with --config.", core.Wrap(core.ReasonInvalidRequest, err, "the config of the runner cannot be written"))
	}
	token, err := c.ReadSecret(c.ctx, "Token from bento token create runner:")
	if err != nil {
		return err
	}
	got, err := runner.Join(c.ctx, runner.JoinOptions{ControlURL: server, Token: strings.TrimSpace(token), HostID: core.HostID(*host), Platform: *platform, OwnLogin: *registryToken != "",
		TokenFile: filepath.Join(onDisk, "token"), Insecure: *insecure, HTTPClient: &http.Client{Timeout: time.Minute, Transport: urls.Transport}})
	if e, ok := errors.AsType[*core.Error](err); ok && e.Reason == core.ReasonUnauthorized {
		return advise("Create a new one with bento token create runner.", e)
	}
	if err != nil {
		return err
	}
	rc := RunnerConfig{Server: server, Host: got.Host, TokenFile: filepath.Join(*dataDir, "token"), DataDir: *dataDir, Insecure: *insecure,
		Platform: got.Platform, Prefix: cmp.Or(*prefix, got.Prefix), NetworkPool: cmp.Or(*networkPool, got.NetworkPool),
		SandboxRuntime: got.SandboxRuntime, AlertFile: *alertFile,
		Registry: config.Registry{URL: got.Registry.URL, User: cmp.Or(*registryUser, got.Registry.User), TokenFile: *registryToken, Insecure: got.Registry.Insecure || *registryInsecure}}
	if *registry != "" {
		rc.Registry.URL, rc.Registry.Insecure = *registry, *registryInsecure
	}
	if rc.Registry.URL == "" {
		return core.Errorf(core.ReasonInvalidRequest, "the server named no registry; create a new token and join with --registry")
	}
	if got.Registry.Password != "" {
		if err := writePrivate(filepath.Join(onDisk, registryLoginFile), []byte(got.Registry.Password+"\n")); err != nil {
			return err
		}
		rc.Registry.TokenFile = filepath.Join(*dataDir, registryLoginFile)
	}
	if err := c.writeRunnerConfig(c.local(*configPath), rc); err != nil {
		return err
	}
	if rc.Platform {
		fmt.Fprintln(c.Err, "This host runs the shared servers and receives their admin passwords.")
	}
	next := "bento install --role runner"
	if c.GOOS != "linux" {
		next = "bento runner"
		if *configPath != defaultConfig {
			next += " --config " + *configPath
		}
	}
	return c.done(nil, "This machine is registered as the host %s. Run %s to start its runner.", rc.Host, next)
}

// joinCommand is what an operator runs on a new host.
func joinCommand(server string) string {
	command := "bento runner join " + server
	if u, err := url.Parse(server); err == nil && u.Scheme == "http" && !urls.OwnMachine(u.Hostname()) {
		command += " --insecure-http"
	}
	return command
}

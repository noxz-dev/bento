package cli

import (
	"bytes"
	"cmp"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/runner"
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
	configPath := c.flags.String("config", c.path(DefaultRunnerConfig), "`file` to write")
	insecure := c.flags.Bool("insecure-http", false, "allow a server address with http, for development")
	args, err := c.parse(1, 1)
	if err != nil {
		return err
	}
	if *registry == "" {
		return c.wrong("--registry is required")
	}
	server, err := serverURL(args[0])
	if err != nil {
		return err
	}
	token, err := c.readSecret("Token from bento token create runner " + *host + ":")
	if err != nil {
		return err
	}
	rc := RunnerConfig{Server: server, Host: core.HostID(*host), TokenFile: runnerDataDir + "/token", DataDir: runnerDataDir, Insecure: *insecure,
		Registry: config.Registry{URL: *registry, User: *registryUser, TokenFile: *registryToken}}
	err = runner.Join(c.ctx, runner.JoinOptions{ControlURL: server, Token: token, HostID: rc.Host, TokenFile: c.path(rc.TokenFile), Insecure: *insecure})
	if err != nil {
		return err
	}
	if err := c.writeRunnerConfig(c.local(*configPath), rc); err != nil {
		return err
	}
	return c.done(nil, "%s is registered as a host. Run bento install --role runner to start its runner.", cmp.Or(*host, "This machine"))
}

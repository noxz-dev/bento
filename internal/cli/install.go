package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/template"

	"bento/internal/auth"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/runner"
	"bento/internal/secret"
	"bento/internal/urls"
)

const (
	controlUser    = "bento"
	runnerUser     = "bento-runner"
	controlService = "bento.service"
	runnerService  = "bento-runner.service"
	unitDir        = "/etc/systemd/system"
	daemonFile     = "/etc/docker/daemon.json"
)

type unit struct {
	Binary, Config, DataDir string
}

// The control process listens on the network, so it runs without root, without
// Docker and with little else. The only right it keeps is to bind port 443.
var controlUnit = template.Must(template.New("control").Parse(`[Unit]
Description=Bento control service
After=network-online.target
Wants=network-online.target

[Service]
Type=notify
NotifyAccess=main
WatchdogSec=60
User=bento
Group=bento
ExecStart={{.Binary}} serve --config {{.Config}}
Restart=always
RestartSec=2
TimeoutStartSec=300
TimeoutStopSec=60
OOMScoreAdjust=-900
UMask=0077
ReadWritePaths={{.DataDir}}
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
ProtectClock=yes
ProtectHostname=yes
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
RestrictNamespaces=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
LockPersonality=yes
SystemCallArchitectures=native
InaccessiblePaths=-/run/docker.sock -/var/run/docker.sock

[Install]
WantedBy=multi-user.target
`))

// Access to Docker is as good as root, so the runner's other limits only keep
// mistakes small. It listens on nothing.
var runnerUnit = template.Must(template.New("runner").Parse(`[Unit]
Description=Bento runner
After=network-online.target docker.service
Wants=network-online.target
Requires=docker.service

[Service]
Type=notify
NotifyAccess=main
WatchdogSec=60
User=bento-runner
Group=bento-runner
SupplementaryGroups=docker
Environment=HOME={{.DataDir}}
ExecStart={{.Binary}} runner --config {{.Config}}
Restart=always
RestartSec=2
TimeoutStartSec=300
TimeoutStopSec=60
OOMScoreAdjust=-900
UMask=0077
ReadWritePaths={{.DataDir}}
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes

[Install]
WantedBy=multi-user.target
`))

// step is one change to the server. Every step may run again.
type step struct {
	text  string
	apply func() error
}

// installResult is what bento install --json prints.
type installResult struct {
	Steps     []string        `json:"steps"`
	Docker    json.RawMessage `json:"docker,omitempty"` // the settings that Docker gets
	Changed   bool            `json:"changed"`
	Dashboard string          `json:"dashboard,omitempty"`
	Access    *access         `json:"access,omitempty"`
}

func (c *call) install() error {
	role := c.flags.String("role", "both", "control, runner or both")
	configPath := c.flags.String("config", c.path(config.DefaultPath), "config `file` of the control service")
	runnerPath := c.flags.String("runner-config", c.path(DefaultRunnerConfig), "config `file` of the runner")
	binary := c.flags.String("binary", "", "`path` of the bento binary for the units; this program when left out")
	dryRun := c.flags.Bool("dry-run", false, "show what would change")
	userns := c.flags.Bool("userns-remap", false, "also remap user namespaces in Docker; existing images and volumes are hidden until it is switched off")
	changeDocker := c.flags.Bool("change-docker", false, "change the Docker settings and restart Docker without a question; --yes does not cover this")
	noStart := c.flags.Bool("no-start", false, "write the units without starting them")
	c.confirmFlag()
	if _, err := c.parse(0, 0); err != nil {
		return err
	}
	*configPath, *runnerPath = c.local(*configPath), c.local(*runnerPath) // the units need whole paths
	control, run := *role != "runner", *role != "control"
	if !slices.Contains([]string{"both", "control", "runner"}, *role) {
		return c.wrong("--role is control, runner or both")
	}
	if c.GOOS != "linux" {
		return advise("On this machine run bento serve and bento runner yourself.", core.Errorf(core.ReasonInvalidRequest, "bento install needs a Linux server with systemd"))
	}
	if !*dryRun && c.Euid != 0 {
		return advise("Run it with sudo, or with --dry-run to see the changes.", core.Errorf(core.ReasonInvalidRequest, "bento install changes system files"))
	}
	if *binary == "" {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		*binary = exe
	}

	var cfg *config.Config
	if control {
		var err error
		if cfg, err = config.Load(*configPath); err != nil {
			return err
		}
	}
	var rc RunnerConfig
	var daemon *daemonChange
	if run {
		var err error
		rc, err = LoadRunnerConfig(*runnerPath)
		if control && errors.Is(err, fs.ErrNotExist) {
			rc, err = RunnerConfig{Host: hostID(), TokenFile: runnerDataDir + "/token", DataDir: runnerDataDir}, nil
		}
		if err != nil {
			return err
		}
		if control {
			rc.NetworkPool = cfg.NetworkPool
		}
		if daemon, err = c.checkDocker(rc.NetworkPool, *userns); err != nil {
			return err
		}
	}

	var steps []step
	if control {
		steps = append(steps, c.controlSteps(cfg, *configPath, *binary)...)
	}
	if run {
		steps = append(steps, c.runnerSteps(cfg, rc, *runnerPath, *binary)...)
	}
	var units []string
	if control {
		units = append(units, controlService)
	}
	if run {
		units = append(units, runnerService)
	}
	steps = append(steps, step{"reload systemd", func() error { return c.system("systemctl", "daemon-reload") }})
	if !*noStart {
		steps = append(steps, step{"start " + strings.Join(units, " and ") + ", now and at boot", func() error {
			if err := c.system("systemctl", append([]string{"enable"}, units...)...); err != nil {
				return err
			}
			return c.system("systemctl", append([]string{"restart"}, units...)...)
		}})
	}

	var out installResult
	say := c.say
	if c.json {
		say = func(string, ...any) {}
	}
	say("bento install will:")
	for _, s := range steps {
		out.Steps = append(out.Steps, s.text)
		say("  - %s", s.text)
	}
	if daemon != nil {
		out.Docker = json.RawMessage(daemon.after)
		say("\nDocker needs other settings. %s would change from\n%s\nto\n%s", daemonFile, indent(daemon.before), indent(daemon.after))
		say("Docker has to restart for this. %d containers run on this server, and all of them stop for a moment.", daemon.running)
	}
	if *dryRun {
		say("\nNothing was changed.")
		if c.json {
			c.printJSON(out)
		}
		return nil
	}
	if daemon != nil && !*changeDocker {
		// A question of its own, because other people's containers may run here.
		if !c.Interactive || c.json {
			return core.Errorf(core.ReasonConfirmNeeded, "Docker needs other settings and a restart. Add --change-docker to allow both")
		}
		yes := c.yes
		c.yes = false
		err := c.confirm("Change the Docker settings and restart Docker?")
		if c.yes = yes; err != nil {
			return err
		}
	}
	if err := c.confirm("Install Bento?"); err != nil {
		return err
	}
	if daemon != nil {
		if err := c.applyDaemon(daemon); err != nil {
			return err
		}
	}
	for _, s := range steps {
		if err := s.apply(); err != nil {
			return fmt.Errorf("%s: %w", s.text, err)
		}
	}
	out.Changed = true
	say("\nDone.")
	if control {
		out.Dashboard = urls.Control(cfg)
		say("The dashboard is at %s", out.Dashboard)
		if cfg.Auth.Kind == "admin-link" {
			if !c.json {
				return c.printAdminLink(cfg)
			}
			link, err := auth.CreateAdminLink(cfg)
			if err != nil {
				return err
			}
			a := c.access(cfg, link)
			out.Access = &a
		}
	}
	if c.json {
		c.printJSON(out)
	}
	return nil
}

func (c *call) system(name string, args ...string) error {
	_, err := c.Exec(c.ctx, c.Root, name, args...)
	return err
}

func (c *call) userSteps(user, home string, groups ...string) step {
	text := "create the system user " + user
	if len(groups) > 0 {
		text += " in the groups " + strings.Join(groups, " and ")
	}
	return step{text + ", unless it exists", func() error {
		if _, err := c.Exec(c.ctx, c.Root, "id", "-u", user); err != nil {
			if err := c.system("useradd", "--system", "--user-group", "--no-create-home", "--home-dir", home, "--shell", "/usr/sbin/nologin", user); err != nil {
				return err
			}
		}
		if len(groups) > 0 {
			return c.system("usermod", "--append", "--groups", strings.Join(groups, ","), user)
		}
		return nil
	}}
}

func (c *call) writeUnit(name string, t *template.Template, u unit) step {
	path := filepath.Join(unitDir, name)
	return step{"write " + path, func() error {
		var buf bytes.Buffer
		if err := t.Execute(&buf, u); err != nil {
			return err
		}
		if err := os.MkdirAll(c.path(unitDir), 0o755); err != nil {
			return err
		}
		return os.WriteFile(c.path(path), buf.Bytes(), 0o644)
	}}
}

func (c *call) directory(path, owner string) step {
	return step{"create " + path + " for " + owner + " only", func() error {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return err
		}
		return errors.Join(os.Chmod(path, 0o700), c.system("chown", owner+":"+owner, path))
	}}
}

func (c *call) controlSteps(cfg *config.Config, configPath, binary string) []step {
	return []step{
		c.userSteps(controlUser, cfg.DataDir),
		{"make sure that " + controlUser + " has no access to Docker", func() error {
			groups, err := c.Exec(c.ctx, c.Root, "id", "-nG", controlUser)
			if err != nil {
				return err
			}
			if slices.Contains(strings.Fields(groups), "docker") {
				return core.Errorf(core.ReasonConflict, "the user %s is in the group docker, which is as good as root; run gpasswd -d %s docker", controlUser, controlUser)
			}
			return nil
		}},
		c.directory(cfg.DataDir, controlUser),
		{"create the key " + cfg.KeyFile + ", unless it exists. Back it up: without it nobody can read the stored secrets", func() error {
			// A new key next to an old database could not read it.
			_, err := os.Stat(cfg.Database())
			if _, err := secret.LoadKeys(cfg.KeyFile, errors.Is(err, fs.ErrNotExist)); err != nil {
				return err
			}
			return c.system("chown", controlUser+":"+controlUser, cfg.KeyFile)
		}},
		{"let the group " + controlUser + " read the config and the files it names", func() error { return c.shareConfig(cfg, configPath) }},
		c.writeUnit(controlService, controlUnit, unit{binary, configPath, cfg.DataDir}),
	}
}

// shareConfig makes the files in the config's own directory readable. A file
// elsewhere, such as a certificate another program manages, is only checked.
func (c *call) shareConfig(cfg *config.Config, configPath string) error {
	files := []string{configPath, cfg.Catalog, cfg.Certificate.Cert, cfg.Certificate.Key, cfg.Git.TokenFile, cfg.Git.WebhookSecretFile,
		cfg.Registry.TokenFile, cfg.Blob.SecretKeyFile, cfg.Auth.ClientSecretFile, cfg.Alerts.WebhookFile}
	if cfg.Registry.Runners != nil {
		files = append(files, cfg.Registry.Runners.TokenFile) // hosts that join get it from the control service
	}
	for _, f := range files {
		if f == "" {
			continue
		}
		info, err := os.Stat(f)
		if err != nil {
			return advise("Create the file, or correct its path in "+configPath+".", core.Wrap(core.ReasonInvalidRequest, err, "the config names %s", f))
		}
		if filepath.Dir(f) == filepath.Dir(configPath) {
			if err := errors.Join(c.system("chgrp", controlUser, f), os.Chmod(f, info.Mode().Perm()&0o740|0o040)); err != nil {
				return err
			}
			continue
		}
		if err := c.system("runuser", "-u", controlUser, "--", "test", "-r", f); err != nil {
			return advise("Give the group "+controlUser+" read access to it.", core.Errorf(core.ReasonInvalidRequest, "the user %s cannot read %s", controlUser, f))
		}
	}
	return nil
}

func (c *call) runnerSteps(cfg *config.Config, rc RunnerConfig, runnerPath, binary string) []step {
	steps := []step{
		c.userSteps(runnerUser, rc.DataDir, "docker"),
		c.directory(c.path(rc.DataDir), runnerUser),
	}
	registryLogin := filepath.Join(rc.DataDir, registryLoginFile)
	if cfg != nil { // the runner beside the control service needs no join
		steps = append(steps,
			step{"let " + runnerUser + " read the registry token", func() error { return c.system("usermod", "--append", "--groups", controlUser, runnerUser) }},
			step{"register this server as the host " + string(rc.Host) + ", unless it is one", func() error {
				rc.Server, rc.Insecure = urls.Control(cfg), cfg.InsecureTLS
				rc.Platform, rc.Prefix, rc.Registry, rc.SandboxRuntime = true, cfg.Prefix, cfg.Registry.ForRunners(), cfg.SandboxRuntime
				rc.AlertWebhook, rc.AlertFile = cfg.Alerts.Webhook, cfg.Alerts.WebhookFile
				if _, err := os.Stat(c.path(rc.TokenFile)); errors.Is(err, fs.ErrNotExist) {
					token, err := auth.CreateLocalRunner(cfg, rc.Host)
					if err != nil {
						return err
					}
					if err := writePrivate(c.path(rc.TokenFile), []byte(token+"\n")); err != nil {
						return err
					}
				}
				return c.writeRunnerConfig(runnerPath, rc)
			}})
	}
	return append(steps,
		step{"give " + rc.TokenFile + " to " + runnerUser + " only", func() error { return c.system("chown", runnerUser+":"+runnerUser, c.path(rc.TokenFile)) }},
		step{"give " + registryLogin + " to " + runnerUser + " only, if the host got one when it joined", func() error {
			if _, err := os.Stat(c.path(registryLogin)); errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return c.system("chown", runnerUser+":"+runnerUser, c.path(registryLogin))
		}},
		c.writeUnit(runnerService, runnerUnit, unit{binary, runnerPath, rc.DataDir}),
	)
}

type daemonChange struct {
	before, after string
	running       int
}

// checkDocker fails on what only a person can fix, and returns the settings that
// bento install can change, or nil.
func (c *call) checkDocker(networkPool string, userns bool) (*daemonChange, error) {
	add := map[string]any{} // settings to change
	for _, r := range runner.Check(c.ctx, c.Docker, runner.CheckOptions{NetworkPool: networkPool}) {
		switch {
		case r.OK:
		case r.Required:
			return nil, advise(r.Fix, core.Errorf(core.ReasonInvalidRequest, "%s", r.Message))
		case len(r.DaemonConfig) == 0:
			c.warn("%s %s", r.Message, r.Fix)
		case r.Name == "userns-remap" && !userns:
			c.warn("%s %s Or add --userns-remap.", r.Message, r.Fix)
		default:
			maps.Copy(add, r.DaemonConfig)
		}
	}
	if len(add) == 0 {
		return nil, nil
	}
	current := map[string]any{}
	raw, err := os.ReadFile(c.path(daemonFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &current); err != nil {
			return nil, advise("Correct the file first.", core.Wrap(core.ReasonInvalidRequest, err, "%s is not valid JSON", daemonFile))
		}
	}
	after := maps.Clone(current)
	maps.Copy(after, add)
	change := &daemonChange{before: pretty(current), after: pretty(after)}
	var out bytes.Buffer
	if err := c.Docker.Run(c.ctx, runner.Command{Args: []string{"ps", "--quiet"}, Stdout: &out}); err != nil {
		return nil, fmt.Errorf("count the containers that a restart of Docker stops: %w", err)
	}
	change.running = len(strings.Fields(out.String()))
	return change, nil
}

func (c *call) applyDaemon(d *daemonChange) error {
	path := c.path(daemonFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	back := "Remove " + daemonFile
	if raw, err := os.ReadFile(path); err == nil {
		if err := os.WriteFile(path+".before-bento", raw, 0o644); err != nil {
			return err
		}
		back = "Copy " + daemonFile + ".before-bento back over it"
	}
	if err := os.WriteFile(path, []byte(d.after+"\n"), 0o644); err != nil {
		return err
	}
	if err := c.system("systemctl", "restart", "docker"); err != nil {
		return advise(back+" and restart Docker.", core.Wrap(core.ReasonApplyFailed, err, "Docker did not start with the new settings in %s", daemonFile))
	}
	return nil
}

func pretty(v any) string {
	raw, _ := json.MarshalIndent(v, "", "  ")
	return string(raw)
}

func indent(s string) string { return "  " + strings.ReplaceAll(s, "\n", "\n  ") }

func (c *call) adminLink() error {
	configPath := c.flags.String("config", c.path(config.DefaultPath), "config `file` of the control service")
	if _, err := c.parse(0, 0); err != nil {
		return err
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	return c.printAdminLink(cfg)
}

func (c *call) printAdminLink(cfg *config.Config) error {
	link, err := auth.CreateAdminLink(cfg)
	if err != nil {
		return err
	}
	if c.json {
		c.printJSON(c.access(cfg, link))
		return nil
	}
	fmt.Fprintln(c.Err, "Open this link to sign in as admin. It works once, within a day:")
	fmt.Fprintln(c.Out, link)
	return nil
}

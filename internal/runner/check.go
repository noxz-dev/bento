package runner

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"bento/internal/config"
)

// CheckResult is one answer about the host, for bento doctor and bento install.
type CheckResult struct {
	Name     string `json:"name"`
	OK       bool   `json:"ok"`
	Required bool   `json:"required"` // the runner does not start while it fails
	Message  string `json:"message"`
	Fix      string `json:"fix,omitempty"` // what to do, when not OK
	// DaemonConfig are the settings for /etc/docker/daemon.json that fix it.
	DaemonConfig map[string]any `json:"daemon_config,omitempty"`
}

type CheckOptions struct {
	NetworkPool string // default config.DefaultNetworkPool
	HostRoutes  Routes // default: the routing table of this machine
}

const minDocker = 28

var installDocker = fmt.Sprintf("Install Docker %d or newer", minDocker)

// Check looks at the settings a host needs. It creates and removes one empty network.
func Check(ctx context.Context, d Docker, opts CheckOptions) []CheckResult {
	if opts.HostRoutes == nil {
		opts.HostRoutes = hostRoutes
	}
	pool, err := ParsePool(cmp.Or(opts.NetworkPool, config.DefaultNetworkPool))
	if err != nil {
		return []CheckResult{{Name: "address-pools", Required: true, Message: err.Error() + ".", Fix: "Correct network_pool in the config."}}
	}
	version, err := output(ctx, d, "version", "--format", "{{.Server.Version}}")
	if err != nil {
		return []CheckResult{{Name: "docker", Required: true, Message: "Docker does not answer: " + err.Error(),
			Fix: installDocker + ", start it, and give the runner's user access to it."}}
	}
	return []CheckResult{
		checkVersion(version),
		checkCompose(ctx, d),
		checkPool(ctx, d, pool, opts.HostRoutes), // before a network comes and goes in the pool
		checkIsolation(ctx, d, pool),
		checkUserns(ctx, d),
	}
}

func failedCheck(results []CheckResult) error {
	var errs []error
	for _, c := range results {
		if !c.OK && c.Required {
			errs = append(errs, fmt.Errorf("host check %s: %s %s", c.Name, c.Message, c.Fix))
		}
	}
	return errors.Join(errs...)
}

func checkVersion(version string) CheckResult {
	c := CheckResult{Name: "docker-version", Required: true, Message: "Docker " + version + "."}
	major, _, _ := strings.Cut(version, ".")
	if n, err := strconv.Atoi(major); err != nil || n < minDocker {
		c.Fix = installDocker + ". In older releases, other machines on the network can reach ports that are published to loopback only."
		return c
	}
	c.OK = true
	return c
}

func checkCompose(ctx context.Context, d Docker) CheckResult {
	c := CheckResult{Name: "docker-compose", Required: true}
	version, err := output(ctx, d, "compose", "version", "--short")
	if err != nil {
		c.Message, c.Fix = "The Compose plugin does not answer.", "Install the docker-compose-plugin package."
		return c
	}
	c.OK, c.Message = true, "Compose "+version+"."
	return c
}

func checkIsolation(ctx context.Context, d Docker, pool netip.Prefix) CheckResult {
	c := CheckResult{Name: "isolated-networks", Required: true}
	name := "bento-check-" + strings.ToLower(rand.Text()[:10])
	err := freeNetwork(ctx, d, pool, name, "--internal", "--opt", "com.docker.network.bridge.gateway_mode_ipv4=isolated")
	if err != nil {
		c.Message = "A network in isolated gateway mode cannot be created: " + err.Error()
		c.Fix = installDocker + ". If the network pool is used up, set network_pool to a larger range."
		return c
	}
	if _, err := output(context.WithoutCancel(ctx), d, "network", "rm", name); err != nil {
		c.Message = "The test network " + name + " cannot be removed: " + err.Error()
		c.Fix = "Remove it with docker network rm " + name + "."
		return c
	}
	c.OK, c.Message = true, "Networks in isolated gateway mode work."
	return c
}

func checkUserns(ctx context.Context, d Docker) CheckResult {
	c := CheckResult{Name: "userns-remap"}
	raw, err := output(ctx, d, "info", "--format", "{{json .SecurityOptions}}")
	if err != nil {
		c.Message = "The security options of Docker cannot be read: " + err.Error() + "."
		c.Fix = "Check that docker info works."
		return c
	}
	if c.OK = strings.Contains(raw, "name=userns"); c.OK {
		c.Message = "Root inside a container is an unprivileged user on the host."
		return c
	}
	c.Message = "User namespaces are not remapped, so root inside a container is root on the host if it breaks out."
	c.Fix = "Set userns-remap in /etc/docker/daemon.json and restart Docker. Existing images and volumes have to be loaded again."
	c.DaemonConfig = map[string]any{"userns-remap": "default"}
	return c
}

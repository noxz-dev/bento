package runner

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/bits"
	"net/netip"
	"strconv"
	"strings"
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
	Environments int // how many the host should hold; default 25
}

const (
	minDocker           = 28
	networksPerEnv      = 2
	defaultEnvironments = 25
	// defaultPools is how many bridge networks fit into Docker's built-in pools.
	defaultPools = 31
)

// Check looks at the settings a host needs. It creates and removes one empty network.
func Check(ctx context.Context, d Docker, opts CheckOptions) []CheckResult {
	if opts.Environments == 0 {
		opts.Environments = defaultEnvironments
	}
	version, err := output(ctx, d, "version", "--format", "{{.Server.Version}}")
	if err != nil {
		return []CheckResult{{Name: "docker", Required: true, Message: "Docker does not answer: " + err.Error(),
			Fix: "Install Docker 28 or newer, start it, and give the runner's user access to it."}}
	}
	return []CheckResult{
		checkVersion(version),
		checkCompose(ctx, d),
		checkIsolation(ctx, d),
		checkPools(ctx, d, opts.Environments),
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
		c.Fix = "Install Docker 28 or newer. In older releases, other machines on the network can reach ports that are published to loopback only."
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

func checkIsolation(ctx context.Context, d Docker) CheckResult {
	c := CheckResult{Name: "isolated-networks", Required: true}
	name := "bento-check-" + strings.ToLower(rand.Text()[:10])
	_, err := output(ctx, d, "network", "create", "--internal", "--opt", "com.docker.network.bridge.gateway_mode_ipv4=isolated", name)
	if err == nil {
		_, err = output(context.WithoutCancel(ctx), d, "network", "rm", name)
	}
	if err != nil {
		c.Message = "A network in isolated gateway mode cannot be created: " + err.Error()
		c.Fix = "Install Docker 28 or newer. If the address pools are used up, add larger ones and restart Docker."
		return c
	}
	c.OK, c.Message = true, "Networks in isolated gateway mode work."
	return c
}

func checkPools(ctx context.Context, d Docker, environments int) CheckResult {
	c := CheckResult{Name: "address-pools"}
	raw, err := output(ctx, d, "info", "--format", "{{json .DefaultAddressPools}}")
	if err != nil {
		c.Message = "Docker does not describe its address pools: " + err.Error()
		return c
	}
	var pools []struct {
		Base string
		Size int
	}
	_ = json.Unmarshal([]byte(raw), &pools)
	total := 0
	for _, p := range pools {
		if base, err := netip.ParsePrefix(p.Base); err == nil && base.Addr().Is4() && p.Size >= base.Bits() {
			total += 1 << min(p.Size-base.Bits(), bits.UintSize-2)
		}
	}
	if len(pools) == 0 {
		total = defaultPools
	}
	networks, err := output(ctx, d, "network", "ls", "--quiet", "--filter", "driver=bridge")
	if err != nil {
		c.Message = "Docker does not list its networks: " + err.Error()
		return c
	}
	used := len(strings.Fields(networks))
	c.Message = fmt.Sprintf("Docker has room for %d networks, %d exist, and %d environments need %d.", total, used, environments, environments*networksPerEnv)
	if c.OK = total >= environments*networksPerEnv+used; !c.OK {
		// A host that is only short of networks still serves fewer environments.
		c.Fix = "Add larger address pools to /etc/docker/daemon.json and restart Docker. Pick a range your company network does not use."
		c.DaemonConfig = map[string]any{"default-address-pools": []map[string]any{{"base": "10.201.0.0/16", "size": 24}}}
	}
	return c
}

func checkUserns(ctx context.Context, d Docker) CheckResult {
	c := CheckResult{Name: "userns-remap"}
	raw, err := output(ctx, d, "info", "--format", "{{json .SecurityOptions}}")
	if c.OK = err == nil && strings.Contains(raw, "name=userns"); c.OK {
		c.Message = "Root inside a container is an unprivileged user on the host."
		return c
	}
	c.Message = "User namespaces are not remapped, so root inside a container is root on the host if it breaks out."
	c.Fix = "Set userns-remap in /etc/docker/daemon.json and restart Docker. Existing images and volumes have to be loaded again."
	c.DaemonConfig = map[string]any{"userns-remap": "default"}
	return c
}

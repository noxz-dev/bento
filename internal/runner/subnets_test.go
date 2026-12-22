package runner_test

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"bento/internal/core"
	"bento/internal/runner"
)

// Docker can refuse a subnet that looked free: another process took it a
// moment ago, or its virtual machine uses it for itself.
func TestAnotherSubnetWhenDockerRefusesOne(t *testing.T) {
	var opts runner.Options
	var tried [][]string
	subnetsNow := func() []string {
		raw, _ := os.ReadFile(filepath.Join(opts.DataDir, "projects", "env-net-k3f9q2", "networks.yaml"))
		var out []string
		for line := range strings.Lines(string(raw)) {
			if _, subnet, ok := strings.Cut(strings.TrimSpace(line), "- subnet: "); ok {
				out = append(out, subnet)
			}
		}
		return out
	}
	refusals := 2
	d := &fakeDocker{answers: map[string]func(runner.Command) (string, error){
		"compose": func(c runner.Command) (string, error) {
			if !slices.Contains(c.Args, "up") {
				return "", nil
			}
			tried = append(tried, subnetsNow())
			if refusals--; refusals >= 0 {
				return "", &runner.ExitError{Code: 1, Stderr: "Error response from daemon: invalid pool request: Pool overlaps with other one on this address space"}
			}
			return "", nil
		},
	}}
	opts = fakeOptions(t, d)
	opts.NetworkPool = "10.9.0.0/22" // 16 subnets, of which the routes leave 8
	opts.HostRoutes = func(context.Context) ([]netip.Prefix, error) {
		return []netip.Prefix{netip.MustParsePrefix("10.9.0.0/23"), netip.MustParsePrefix("192.168.0.0/16")}, nil
	}
	r := connect(t, opts)
	req := core.ApplyRequest{
		Project: core.Project{Name: "env-net-k3f9q2", Env: "k3f9q2", Revision: 1, Compose: append(compose("a"), "networks: {inside: {internal: true}, outside: {}}\n"...)},
		Values:  core.Values{"api": {"TOKEN": {V: "value-of-token", Sensitive: true}}},
	}
	if _, err := r.Apply(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if len(tried) != 3 {
		t.Fatalf("subnets tried: %v", tried)
	}
	seen := map[string]bool{}
	for _, subnets := range tried {
		if len(subnets) != 2 {
			t.Errorf("not one subnet per network: %v", subnets)
		}
		for _, s := range subnets {
			p := netip.MustParsePrefix(s)
			if seen[s] || p.Bits() != 26 || !netip.MustParsePrefix("10.9.2.0/23").Contains(p.Addr()) {
				t.Errorf("subnet %s was refused before, or is outside the free part of the pool: %v", s, tried)
			}
			seen[s] = true
		}
	}

	for _, pool := range []string{"10.9.0.0", "10.9.0.0/27", "fd00::/8"} {
		o := fakeOptions(t, d)
		o.NetworkPool = pool
		if err := runner.Run(t.Context(), o); err == nil || !strings.Contains(err.Error(), "network pool") {
			t.Errorf("pool %s: %v", pool, err)
		}
	}
}

func TestSubnets(t *testing.T) {
	// Four subnets, of which someone else on this daemon has one.
	pool := netip.MustParsePrefix("10.231.252.0/24")
	h := newHost(t, func(o *runner.Options) {
		// OrbStack drops the route of a removed network a moment later, and this pool has none to spare.
		o.NetworkPool, o.HostRoutes = pool.String(), noRoutes
	})
	foreign := netip.MustParsePrefix("10.231.252.64/26")
	mustDocker(t, "network", "create", "--subnet", foreign.String(), h.prefix+"-foreign")

	p := h.project("net", "nnnnnn")
	p.add(h.prefix, "keep", shell("sleep 1000"), nil)
	p.services["keep"].(m)["networks"] = []string{"inside", "outside"}
	h.apply(p)
	first := p.subnets(t)
	if len(first) != 2 || first["inside"].Overlaps(first["outside"]) {
		t.Fatalf("subnets: %v", first)
	}
	for name, s := range first {
		if s.Bits() != 26 || !pool.Contains(s.Addr()) || s.Overlaps(foreign) {
			t.Errorf("%s has %s", name, s)
		}
	}

	// The project's directory is lost. Its networks keep their addresses.
	h.stop()
	if err := os.RemoveAll(filepath.Join(h.opts.DataDir, "projects", p.Name)); err != nil {
		t.Fatal(err)
	}
	h.start()
	if got := h.apply(p).Recreated; len(got) != 0 {
		t.Errorf("recreated %v", got)
	}
	if again := p.subnets(t); again["inside"] != first["inside"] || again["outside"] != first["outside"] {
		t.Errorf("the subnets changed from %v to %v", first, again)
	}

	other := h.project("full", "ffffff")
	other.add(h.prefix, "keep", shell("sleep 1000"), nil)
	if _, err := h.runner().Apply(t.Context(), other.request()); !core.IsReason(err, core.ReasonApplyFailed) || !strings.Contains(err.Error(), "network_pool") {
		t.Errorf("a pool that is used up: %v", err)
	}
	if err := h.runner().Remove(t.Context(), p.Name); err != nil {
		t.Fatal(err)
	}
	h.apply(other) // the subnets of the removed project are free again
}

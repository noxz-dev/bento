package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"

	"bento/internal/core"
)

// DefaultNetworkPool is where project networks get their addresses when no
// other range is configured.
const DefaultNetworkPool = "10.231.0.0/16"

const (
	subnetBits = 26 // 61 containers per network
	// subnetTries bounds how often Docker may refuse a choice, which happens when
	// another runner on the same daemon made it a moment earlier.
	subnetTries = 20
)

// Routes lists the address ranges the machine has routes to, without the
// default route.
type Routes func(ctx context.Context) ([]netip.Prefix, error)

// subnets chooses address ranges for project networks. Docker's own pools hold
// about 30 networks and need a restart of the daemon to grow.
type subnets struct {
	docker Docker
	pool   netip.Prefix
	routes Routes
	mu     sync.Mutex // held from a choice until it is stored
}

func parsePool(pool string) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(pool)
	if err != nil || !p.Addr().Is4() || p.Bits() > subnetBits {
		return p, fmt.Errorf("network pool %q must be an IPv4 range of at least a /%d, like %s", pool, subnetBits, DefaultNetworkPool)
	}
	return p.Masked(), nil
}

func poolSize(pool netip.Prefix) uint32 { return 1 << (subnetBits - pool.Bits()) }

func subnetAt(pool netip.Prefix, i uint32) netip.Prefix {
	b := pool.Addr().As4()
	n := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	n += i << (32 - subnetBits)
	return netip.PrefixFrom(netip.AddrFrom4([4]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}), subnetBits)
}

func overlapsAny(p netip.Prefix, taken []netip.Prefix) bool {
	return slices.ContainsFunc(taken, p.Overlaps)
}

// free returns a subnet of the pool that overlaps nothing in taken. The search
// starts at a place that depends on key, so that two runners on one daemon
// rarely want the same one.
func free(pool netip.Prefix, key string, taken []netip.Prefix) (netip.Prefix, bool) {
	h := fnv.New32a()
	h.Write([]byte(key))
	n := poolSize(pool)
	for i := range n {
		if p := subnetAt(pool, (h.Sum32()+i)%n); !overlapsAny(p, taken) {
			return p, true
		}
	}
	return netip.Prefix{}, false
}

// dockerNetwork is the part of `docker network inspect` the runner reads.
type dockerNetwork struct {
	ID     string `json:"Id"`
	Name   string
	Labels map[string]string
	IPAM   struct{ Config []struct{ Subnet string } }
}

func (n dockerNetwork) subnets() (out []netip.Prefix) {
	for _, c := range n.IPAM.Config {
		if p, err := netip.ParsePrefix(c.Subnet); err == nil {
			out = append(out, p.Masked())
		}
	}
	return out
}

// networks lists Docker's networks that carry all labels.
func networks(ctx context.Context, d Docker, labels ...string) ([]dockerNetwork, error) {
	args := []string{"network", "ls", "--quiet", "--no-trunc"}
	for _, l := range labels {
		args = append(args, "--filter", "label="+l)
	}
	ids, err := output(ctx, d, args...)
	if err != nil {
		return nil, fmt.Errorf("list networks: %w", err)
	}
	if ids == "" {
		return nil, nil
	}
	raw, err := output(ctx, d, append([]string{"network", "inspect"}, strings.Fields(ids)...)...)
	if err != nil && !missing(err) { // one may have gone since the listing
		return nil, fmt.Errorf("inspect networks: %w", err)
	}
	var list []dockerNetwork
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &list); err != nil {
			return nil, fmt.Errorf("read docker network inspect: %w", err)
		}
	}
	return list, nil
}

// address gives every network of the project a subnet and keeps those it has.
// A new one is none of refused.
func (r *runner) address(ctx context.Context, project string, names []string, refused []netip.Prefix) error {
	s := r.subnets
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, _ := r.projects.get(project)
	have := maps.Clone(rec.Subnets)
	if have == nil {
		have = map[string]netip.Prefix{}
	}
	if !slices.ContainsFunc(names, func(name string) bool { return !have[name].IsValid() }) {
		return nil
	}
	existing, err := networks(ctx, s.docker)
	if err != nil {
		return core.Wrap(core.ReasonApplyFailed, err, "find a free subnet")
	}
	taken := slices.Clone(refused)
	for _, n := range existing {
		taken = append(taken, n.subnets()...)
		name := n.Labels[labelNetwork]
		if _, known := have[name]; !known && slices.Contains(names, name) && n.Labels[labelProject] == project && len(n.subnets()) == 1 {
			have[name] = n.subnets()[0] // the project's directory was lost, its network was not
		}
	}
	for _, other := range r.projects.all() {
		taken = slices.AppendSeq(taken, maps.Values(other.Subnets)) // chosen, but perhaps not created yet
	}
	routes, err := s.routes(ctx)
	if err != nil {
		return core.Wrap(core.ReasonApplyFailed, err, "read the routes of the host")
	}
	for _, name := range names {
		if _, known := have[name]; known {
			continue
		}
		p, ok := free(s.pool, project+"/"+name, slices.Concat(taken, routes))
		if !ok {
			e := core.Errorf(core.ReasonApplyFailed, "the network pool %s has no free /%d left for %s", s.pool, subnetBits, project)
			if i := slices.IndexFunc(routes, s.pool.Overlaps); i >= 0 {
				e.Message += fmt.Sprintf("; the host has a route to %s in it", routes[i])
			}
			e.Message += "; set network_pool to a larger or another range"
			return e
		}
		have[name] = p
		taken = append(taken, p)
	}
	return r.projects.setSubnets(project, have)
}

// overlap reports whether Docker refused a network because of its subnet.
func overlap(err error) bool {
	e, ok := isExit(err)
	if !ok {
		return false
	}
	s := strings.ToLower(e.Stderr)
	return strings.Contains(s, "overlap") || strings.Contains(s, "conflicts with network")
}

func nameTaken(err error) bool {
	e, ok := isExit(err)
	return ok && strings.Contains(e.Stderr, "is already in use by container")
}

// readdress gives another subnet to the networks that Docker did not create.
// said is Docker's message. A subnet that no network explains is added to
// refused. It reports whether there was anything to change.
func (r *runner) readdress(ctx context.Context, project, said string, refused *[]netip.Prefix) (bool, error) {
	existing, err := networks(ctx, r.docker)
	if err != nil {
		return false, err
	}
	var visible []netip.Prefix
	created := map[string]bool{}
	for _, n := range existing {
		visible = append(visible, n.subnets()...)
		if n.Labels[labelProject] == project {
			created[n.Labels[labelNetwork]] = true
		}
	}
	rec, _ := r.projects.get(project)
	names := slices.Collect(maps.Keys(rec.Subnets))
	absent := slices.DeleteFunc(slices.Clone(names), func(n string) bool { return created[n] })
	// Compose names the network that failed. The others may be fine.
	named := slices.DeleteFunc(slices.Clone(absent), func(n string) bool {
		return !strings.Contains(said, "failed to create network "+project+"_"+n+":")
	})
	if len(named) > 0 {
		absent = named
	}
	if len(absent) == 0 {
		return false, nil
	}
	slog.Info("docker refused a subnet, another one is tried", "project", project, "networks", absent)
	kept := maps.Clone(rec.Subnets)
	for _, n := range absent {
		if !overlapsAny(kept[n], visible) {
			*refused = append(*refused, kept[n])
		}
		delete(kept, n)
	}
	if err := r.projects.setSubnets(project, kept); err != nil {
		return false, err
	}
	return true, r.address(ctx, project, names, *refused)
}

// checkPool verifies that nothing else on the host uses the pool's addresses.
func checkPool(ctx context.Context, d Docker, pool netip.Prefix, routes Routes) CheckResult {
	c := CheckResult{Name: "address-pools"}
	list, err := routes(ctx)
	if err != nil {
		c.Message, c.Fix = "The routes of the host cannot be read: "+err.Error(), "Check that no route uses addresses of "+pool.String()+"."
		return c
	}
	existing, err := networks(ctx, d)
	if err != nil {
		c.Message, c.Fix = "Docker does not list its networks: "+err.Error(), "Check that Docker runs."
		return c
	}
	var own, foreign []netip.Prefix
	for _, n := range existing {
		own = append(own, n.subnets()...)
	}
	for _, route := range list {
		// Every Docker network has a route as well, and OrbStack adds some to addresses inside it.
		docker := slices.ContainsFunc(own, func(n netip.Prefix) bool { return n.Bits() <= route.Bits() && n.Contains(route.Addr()) })
		if route.Overlaps(pool) && !docker {
			foreign = append(foreign, route)
		}
	}
	if len(foreign) == 0 {
		c.OK, c.Message = true, fmt.Sprintf("The network pool %s is free of other routes and holds %d networks. An environment needs two.", pool, poolSize(pool))
		return c
	}
	_, some := free(pool, "", foreign)
	c.Required = !some
	c.Message = fmt.Sprintf("The host has a route to %s, which overlaps the network pool %s.", foreign[0], pool)
	c.Fix = "Set network_pool to an address range that neither this host nor your company network uses."
	return c
}

// freeNetwork creates a network in the pool. args are further options of
// docker network create.
func freeNetwork(ctx context.Context, d Docker, pool netip.Prefix, name string, args ...string) error {
	var refused []netip.Prefix
	for {
		existing, err := networks(ctx, d)
		if err != nil {
			return err
		}
		taken := slices.Clone(refused)
		for _, n := range existing {
			taken = append(taken, n.subnets()...)
		}
		p, ok := free(pool, name, taken)
		if !ok {
			return errors.New("the network pool " + pool.String() + " is used up")
		}
		_, err = output(ctx, d, slices.Concat([]string{"network", "create", "--subnet", p.String()}, args, []string{name})...)
		if err == nil || !overlap(err) || len(refused) >= subnetTries {
			return err
		}
		refused = append(refused, p)
	}
}

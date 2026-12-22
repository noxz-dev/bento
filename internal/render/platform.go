package render

import (
	"maps"
	"net"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"bento/internal/catalog"
	"bento/internal/config"
	"bento/internal/core"
)

// serversNetwork holds the managed servers. Tenants can make some of them connect
// to an address in a statement, and they run outside every gate. Without
// masquerading no answer finds its way back to them, while the ports they publish
// keep working.
//
// A container on both networks leaves through the first by name, so this one has
// to come after core.PlatformProject.
const serversNetwork = "servers"

// Platform builds the one project that every environment shares: the managed
// database servers and the shared services.
//
// admin holds the admin password of each managed server by dependency name. The
// config of a shared service may use {{ secret.NAME }}, which comes from
// secrets. A shared service without a digest is left out: the servers
// have to start before a first baseline exists.
func Platform(cfg *config.Config, cat core.Catalog, digests map[string]core.Digest, admin map[string]string, secrets func(name, component string) (string, error)) (core.Project, core.Values, error) {
	fail := func(err error) (core.Project, core.Values, error) { return core.Project{}, nil, err }
	if errs := catalog.Validate(cat.Components, cat, cfg.Registry.URL, cfg.BaseDomain); len(errs) > 0 {
		return fail(errs[0])
	}
	p := newProject(cfg, "", core.PlatformProject)
	p.networks = m{core.PlatformProject: m{}}
	bind := cfg.Shared.Bind
	if bind == "" {
		bind = "172.17.0.1"
		if runtime.GOOS == "darwin" {
			bind = "127.0.0.1"
		}
	}
	taken := map[int]string{}
	publish := func(name string, ports []int) ([]string, error) {
		var out []string
		for _, port := range ports {
			host := publishedPort(cfg, name, port)
			if other, clash := taken[host]; clash {
				return nil, invalid(name, "host port %d is already used by %s; map port %d to a free one under shared_servers.ports.%s", host, other, port, name)
			}
			taken[host] = name
			out = append(out, net.JoinHostPort(bind, strconv.Itoa(host))+":"+strconv.Itoa(port))
		}
		return out, nil
	}
	for _, name := range slices.Sorted(maps.Keys(cat.Dependencies)) {
		dep := cat.Dependencies[name]
		if dep.Server != nil || !slices.Contains(dep.Modes, core.ModeShared) {
			continue
		}
		if admin[name] == "" {
			return fail(core.Errorf(core.ReasonInternal, "%s: the managed server has no admin password", name))
		}
		published, err := publish(name, serverPorts(dep))
		if err != nil {
			return fail(err)
		}
		if err := p.server(dep, admin[name], m{serversNetwork: m{}}, published); err != nil {
			return fail(err)
		}
		// Docker answers the names of containers, and asks nobody else.
		p.services[name].(m)["dns"] = []string{"127.0.0.1"}
	}
	networks := maps.Clone(p.networks)
	if len(p.services) > 0 {
		networks[serversNetwork] = m{}
		p.networks[serversNetwork] = m{"driver_opts": m{"com.docker.network.bridge.enable_ip_masquerade": "false"}}
	}
	shared := cat.Shared()
	maps.DeleteFunc(shared, func(name string, d core.Descriptor) bool { return d.Shared.URL != "" || digests[name] == "" })
	for name := range shared {
		p.running[name] = true
	}
	for _, name := range slices.Sorted(maps.Keys(shared)) {
		d := shared[name]
		published, err := publish(name, []int{d.Shared.Port})
		if err != nil {
			return fail(err)
		}
		values, err := fill(name, d, func(key string) (core.Value, error) {
			root, rest, _ := strings.Cut(key, ".")
			switch {
			case root == "secret":
				v, err := secrets(rest, name)
				return core.Value{V: v, Sensitive: true}, err
			case key == "env.base_domain":
				return core.Value{V: cfg.BaseDomain}, nil
			case root == "shared" && cat.Components[strings.TrimSuffix(rest, ".url")].Shared != nil:
				n := strings.TrimSuffix(rest, ".url")
				if s := cat.Components[n].Shared; s.URL == "" {
					return core.Value{V: httpURL(n, s.Port)}, nil
				} else {
					return core.Value{V: s.URL}, nil
				}
			}
			return core.Value{}, invalid(name, "{{ %s }} belongs to one environment; a shared service serves all of them", key)
		}, func(string, ...any) {})
		if err != nil {
			return fail(err)
		}
		if err := p.component(name, d, "", digests[name], networks, values); err != nil {
			return fail(err)
		}
		p.services[name].(m)["ports"] = published
	}
	// Under memory pressure an environment goes first, never what all of them use.
	for _, s := range p.services {
		delete(s.(m), "oom_score_adj")
	}
	file, err := p.marshal(cfg.Naming().Platform())
	if err != nil {
		return fail(err)
	}
	return core.Project{Name: cfg.Naming().Platform(), EnvName: core.PlatformProject, Compose: file, Services: p.entries}, p.values, nil
}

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

// Platform builds the one project that every environment shares: the managed
// database servers and the shared services.
//
// admin holds the admin password of each managed server by dependency name. The
// config of a shared service may use {{ secret.NAME }}, which is looked up as
// "secret.NAME". A shared service without a digest is left out: the servers
// have to start before a first baseline exists.
func Platform(cfg *config.Config, cat core.Catalog, digests map[string]core.Digest, admin map[string]string) (core.Project, core.Values, error) {
	fail := func(err error) (core.Project, core.Values, error) { return core.Project{}, nil, err }
	if errs := catalog.Validate(cat.Components, cat, cfg.Registry.URL, cfg.BaseDomain); len(errs) > 0 {
		return fail(errs[0])
	}
	p := newProject(cfg, "", core.PlatformProject)
	networks := m{core.PlatformProject: m{}}
	p.networks = networks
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
		if err := p.server(dep, admin[name], networks, published); err != nil {
			return fail(err)
		}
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
			if v, ok := admin[key]; ok && root == "secret" {
				return core.Value{V: v, Sensitive: true}, nil
			}
			switch {
			case root == "secret":
				return core.Value{}, core.Errorf(core.ReasonSecretMissing, "secret %s is not set or not granted to %s", rest, name)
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

// Package render turns a revision into a Compose project, the values its
// containers start with and the config of its gate.
package render

import (
	"cmp"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"bento/internal/catalog"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/gate"
	"bento/internal/urls"
)

const (
	// GateImage is the repository of the gate image; the tag is bento's version.
	GateImage = "bento-gate"
	// ReportDir is where a job leaves files that outlive it.
	ReportDir = "/bento/report"
	// AdminUser is the administrator of every database server bento starts itself.
	AdminUser = "bento"

	insideNetwork  = "inside"
	outsideNetwork = "outside"
	sharedServices = "the shared services"

	dependencyPIDs    = 4096 // ClickHouse alone starts several hundred threads
	dependencyTimeout = core.Duration(2 * time.Minute)
	// dependencyGrace is how long a database may write what it still holds.
	dependencyGrace  = time.Minute
	rabbitManagement = 15672
)

type Input struct {
	Config          *config.Config
	Env             core.Environment
	Revision        core.Revision
	Catalog         core.Catalog
	Digests         map[string]core.Digest           // component -> digest
	GateImage       string                           // full reference of the gate image on the runner
	DriverOutputs   map[string]map[string]core.Value // dependency -> outputs
	Secrets         func(name, component string) (string, error)
	Generated       func(name string) (string, error) // random values of this environment
	AdminLogin      *core.Login                       // nil when a shared authentication service exists
	DependencyAdmin map[string]string                 // dedicated dependency -> generated admin password
	ExtraEgress     []config.AdminEgress
	// TunnelKey is set when the environment runs on another host than the managed
	// shared servers. Its gate then reaches them through the runner, unless the
	// config gives them an address of their own.
	TunnelKey func() (string, error)
	Local     *Local // nil on a server
}

type Output struct {
	Project        core.Project
	Values         core.Values
	Reserve, Limit int64
	Notes          []string          // what a plan has to point out
	ValueHash      map[string]string // service -> hash of its values
	Gate           gate.Config
}

// Render builds the project of one environment.
func Render(in Input) (Output, error) {
	r := &renderer{in: in, cfg: in.Config, components: map[string]core.Descriptor{}, dependencies: map[string]core.Mode{}}
	for _, err := range catalog.Validate(in.platform(), in.Catalog, in.Config.Registry.URL, in.Config.BaseDomain) {
		if in.Local != nil && err.Component != "" {
			if _, runs := in.Revision.Descriptors[err.Component]; !runs {
				continue
			}
		}
		return Output{}, err
	}
	if err := r.selectParts(); err != nil {
		return Output{}, err
	}
	r.p = newProject(in.Config, in.Env.ID, in.Env.Name)
	for name, d := range r.components {
		r.p.running[name] = d.Kind == core.KindService
	}
	r.p.networks = m{
		insideNetwork:  m{"internal": true, "driver_opts": m{"com.docker.network.bridge.gateway_mode_ipv4": "isolated"}},
		outsideNetwork: m{},
	}
	first := r.gate
	if in.Local != nil {
		r.p.networks, r.p.built = m{insideNetwork: m{}}, in.Local.Built
		first = r.standIn
	}
	for _, step := range []func() error{first, r.dedicated, r.addComponents} {
		if err := step(); err != nil {
			return Output{}, err
		}
	}
	project := in.Config.Naming().Project(in.Env.Name, in.Env.ID)
	file, err := r.p.marshal(project)
	if err != nil {
		return Output{}, err
	}
	out := Output{
		Project: core.Project{
			Name: project, Env: in.Env.ID, EnvName: in.Env.Name, Revision: in.Revision.Number,
			Compose: file, Services: r.p.entries,
		},
		Values: r.p.values, Notes: r.notes, ValueHash: map[string]string{}, Gate: r.gateConfig,
	}
	for service, values := range r.p.values {
		out.ValueHash[service] = valueHash(values)
	}
	if r.gateHash != "" {
		out.ValueHash[core.GateService] = r.gateHash
	}
	out.Reserve, out.Limit = r.size()
	return out, nil
}

type renderer struct {
	in           Input
	cfg          *config.Config
	components   map[string]core.Descriptor // that run in this environment
	dependencies map[string]core.Mode       // that they need
	shared       []string                   // shared services reached through the gate, sorted
	p            *project
	gateConfig   gate.Config
	gateHash     string
	notes        []string
}

func (r *renderer) names() []string { return slices.Sorted(maps.Keys(r.components)) }

func (r *renderer) note(format string, a ...any) {
	r.notes = append(r.notes, fmt.Sprintf(format, a...))
}

// selectParts decides what is a container of this environment and what is
// reached through the gate.
func (r *renderer) selectParts() error {
	modes := r.in.Revision.Dependencies
	for name, d := range r.in.Revision.Descriptors {
		if d.Scope != core.ScopeShared {
			r.components[name] = catalog.WithDefaults(d)
		}
	}
	for name, central := range r.in.Catalog.Shared() {
		if modes[name] != core.ModeDedicated {
			continue
		}
		d, ok := r.in.Revision.Descriptors[name]
		if !ok {
			d = central
		}
		if d.Image == "" && d.Nginx == "" {
			return invalid(name, "a dedicated copy needs an image, and the catalog only has the address of the shared one")
		}
		r.components[name] = catalog.WithDefaults(d)
	}
	shared := map[string]bool{}
	for _, name := range r.names() {
		needs := r.components[name].Needs
		for dep := range needs.Dependencies {
			mode := cmp.Or(modes[dep], core.ModeShared)
			if !slices.Contains(r.in.Catalog.Dependencies[dep].Modes, mode) && len(r.in.Catalog.Dependencies[dep].Modes) > 0 {
				return invalid(dep, "the catalog does not allow mode %s; it lists %v", mode, r.in.Catalog.Dependencies[dep].Modes)
			}
			r.dependencies[dep] = mode
		}
		for _, s := range needs.Shared {
			if modes[s] != core.ModeDedicated {
				shared[s] = true
			}
		}
	}
	r.shared = slices.Sorted(maps.Keys(shared))
	return nil
}

func (r *renderer) dependencyNames() []string { return slices.Sorted(maps.Keys(r.dependencies)) }

// ---- gate -------------------------------------------------------------------

func (r *renderer) gate() error {
	g := gate.Config{Env: r.in.Env.Name, Ingress: []gate.Target{}, Forwards: []gate.Forward{}, Shared: []gate.Shared{}, Egress: []gate.Allow{}}
	tunnel := r.in.TunnelKey != nil && r.cfg.Shared.Address == config.HostAlias
	var aliases []string
	listens := map[int]string{gate.IngressPort: "the gate itself", gate.ProxyPort: "the gate itself"}
	forward := func(component string, f gate.Forward) error {
		if other, taken := listens[f.Port]; taken {
			return invalid(component, "port %d of %s is already used by %s; an environment can forward each port to one server", f.Port, f.Name, other)
		}
		listens[f.Port] = f.Name
		g.Forwards = append(g.Forwards, f)
		return nil
	}
	for _, name := range r.dependencyNames() {
		dep := r.in.Catalog.Dependencies[name]
		if r.dependencies[name] == core.ModeDedicated {
			for _, port := range serverPorts(dep) {
				g.Ingress = append(g.Ingress, gate.Target{Service: name, Port: port})
			}
			continue
		}
		aliases = append(aliases, name)
		for _, port := range dep.Ports {
			host, hostPort := r.cfg.Shared.Address, publishedPort(r.cfg, name, port)
			if dep.Server != nil {
				host, hostPort = dep.Server.Host, port
			}
			f := gate.Forward{Name: name, Port: port, Upstream: net.JoinHostPort(host, strconv.Itoa(hostPort)), Private: true, Tunnel: tunnel && dep.Server == nil}
			if err := forward(name, f); err != nil {
				return err
			}
		}
	}
	for _, name := range r.shared {
		s := r.in.Catalog.Components[name].Shared
		if s == nil {
			return invalid(name, "the central catalog does not say how this shared service is reached")
		}
		port := sharedPort(s)
		if other, taken := listens[port]; taken && other != sharedServices {
			return invalid(name, "port %d is already used by %s; set another shared.port", port, other)
		}
		listens[port] = sharedServices // they may share a port, a TCP forward may not join them
		upstream := s.URL
		if upstream == "" {
			upstream = "http://" + net.JoinHostPort(r.cfg.Shared.Address, strconv.Itoa(publishedPort(r.cfg, name, port)))
		}
		aliases = append(aliases, name)
		g.Shared = append(g.Shared, gate.Shared{Name: name, Port: port, Upstream: upstream, Tunnel: tunnel && s.URL == "", Refuse: controlOnly(s)})
	}
	if err := r.egress(&g, forward); err != nil {
		return err
	}
	for _, name := range r.names() {
		d := r.components[name]
		ports := map[int]bool{}
		if d.Expose != nil {
			ports[d.Expose.Port] = true
		}
		if d.Health != nil {
			ports[d.Health.Port] = true
		}
		if d.Scope == core.ScopeShared {
			ports[sharedPort(d.Shared)] = true
		}
		for _, port := range slices.Sorted(maps.Keys(ports)) {
			g.Ingress = append(g.Ingress, gate.Target{Service: name, Port: port})
		}
	}
	// Docker answers the gate's own aliases with the gate's own address.
	for _, u := range upstreamHosts(g) {
		if slices.Contains(aliases, u) {
			return invalid(u, "the server's address may not be the bare name %q; write its full host name", u)
		}
	}
	value := core.Value{}
	if slices.ContainsFunc(g.Forwards, func(f gate.Forward) bool { return f.Tunnel }) || slices.ContainsFunc(g.Shared, func(s gate.Shared) bool { return s.Tunnel }) {
		var err error
		if g.TunnelKey, err = r.in.TunnelKey(); err != nil {
			return err
		}
		value.Sensitive, value.Pieces = true, []string{g.TunnelKey}
	}
	r.gateConfig = g
	raw, err := json.Marshal(g)
	if err != nil {
		return core.Wrap(core.ReasonInternal, err, "cannot write the gate config")
	}
	value.V = string(raw)
	// A plan is made before the environment has a host, so its place may not look
	// like a change of the gate.
	if raw, err = json.Marshal(anywhere(g)); err != nil {
		return core.Wrap(core.ReasonInternal, err, "cannot write the gate config")
	}
	r.gateHash = valueHash(map[string]core.Value{gate.ConfigEnv: {V: string(raw)}})
	fields := m{
		"ports": []string{"127.0.0.1::" + strconv.Itoa(gate.IngressPort)},
		"networks": m{
			insideNetwork:  m{"aliases": aliases},
			outsideNetwork: m{},
		},
	}
	if len(aliases) == 0 {
		fields["networks"] = m{insideNetwork: m{}, outsideNetwork: m{}}
	}
	if r.cfg.Shared.Address == config.HostAlias {
		fields["extra_hosts"] = []string{config.HostAlias + ":host-gateway"}
	}
	r.p.entries = append(r.p.entries, core.ProjectEntry{Service: core.GateService, Kind: core.KindService})
	return r.p.add(container{
		name: core.GateService, image: r.in.GateImage, trusted: true,
		limit: r.cfg.Limit(core.GateService), pids: r.cfg.PIDs(core.GateService), fields: fields,
		values: map[string]core.Value{gate.ConfigEnv: value},
	})
}

// anywhere is the config without what depends on the host.
func anywhere(g gate.Config) gate.Config {
	g.TunnelKey = ""
	g.Forwards, g.Shared = slices.Clone(g.Forwards), slices.Clone(g.Shared)
	for i := range g.Forwards {
		g.Forwards[i].Tunnel = false
	}
	for i := range g.Shared {
		g.Shared[i].Tunnel = false
	}
	return g
}

func upstreamHosts(g gate.Config) []string {
	var out []string
	for _, f := range g.Forwards {
		host, _, _ := net.SplitHostPort(f.Upstream)
		out = append(out, host)
	}
	for _, s := range g.Shared {
		if u, err := url.Parse(s.Upstream); err == nil {
			out = append(out, u.Hostname())
		}
	}
	return out
}

// egress merges what the components declare with what an admin allowed.
func (r *renderer) egress(g *gate.Config, forward func(string, gate.Forward) error) error {
	type target struct {
		host string
		port int
	}
	private := map[target]bool{}
	allowed := map[target]bool{} // value: private
	ports := func(port int) []int {
		if port == 0 {
			return []int{80, 443}
		}
		return []int{port}
	}
	for _, e := range r.in.ExtraEgress {
		_, runs := r.components[e.Component]
		if e.Component != "" && e.Component != "*" && !runs {
			continue
		}
		for _, port := range ports(e.Port) {
			t := target{strings.ToLower(e.Host), port}
			private[t] = private[t] || e.Private
			allowed[t] = private[t]
		}
	}
	tcp := map[target]bool{}
	for _, name := range r.names() {
		for _, e := range r.components[name].Egress {
			if catalog.FromRepository(r.components[name]) && catalog.Covers(e.Host, r.cfg.Shared.Address) {
				return invalid(name, "egress %s leads to the shared servers; list what you need under needs, shared services under needs.shared", e.Host)
			}
			t := target{strings.ToLower(e.Host), e.Port}
			if e.TCP {
				if tcp[t] {
					continue
				}
				tcp[t] = true
				err := forward(name, gate.Forward{
					Name: t.host, Port: t.port, Upstream: net.JoinHostPort(t.host, strconv.Itoa(t.port)), Private: private[t],
				})
				if err != nil {
					return err
				}
				continue
			}
			for _, port := range ports(e.Port) {
				t.port = port
				allowed[t] = private[t]
			}
		}
	}
	for t, p := range allowed {
		g.Egress = append(g.Egress, gate.Allow{Host: t.host, Port: t.port, Private: p})
	}
	slices.SortFunc(g.Egress, func(a, b gate.Allow) int {
		return cmp.Or(strings.Compare(a.Host, b.Host), cmp.Compare(a.Port, b.Port))
	})
	return nil
}

// controlOnly are the paths of a shared service that take the word of the control
// service. The token of the test identity is not among them: jobs fetch the one
// of their own environment there, which the gate names in X-Bento-Environment.
func controlOnly(s *core.SharedSpec) []string {
	var out []string
	for _, p := range []string{s.EnvHook, s.Redeem} {
		if p = strings.TrimSuffix(p, "/"); p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

func sharedPort(s *core.SharedSpec) int { return cmp.Or(s.Port, 80) }

// publishedPort is the host port of a managed shared server or service.
func publishedPort(cfg *config.Config, name string, port int) int {
	return cfg.Shared.Published(name, port)
}

// ---- dedicated servers ------------------------------------------------------

func (r *renderer) dedicated() error {
	for _, name := range r.dependencyNames() {
		if r.dependencies[name] != core.ModeDedicated {
			continue
		}
		password := r.in.DependencyAdmin[name]
		if password == "" {
			return core.Errorf(core.ReasonInternal, "%s: the dedicated server has no admin password", name)
		}
		var open []string
		if r.in.Local != nil {
			open = published(serverPorts(r.in.Catalog.Dependencies[name])...)
		}
		if err := r.p.server(r.in.Catalog.Dependencies[name], password, m{insideNetwork: m{}}, open); err != nil {
			return err
		}
	}
	return nil
}

// serverPorts are the ports bento itself needs beside the ones services use.
func serverPorts(dep core.Dependency) []int {
	ports := slices.Clone(dep.Ports)
	if dep.Engine == core.EngineRabbitMQ && !slices.Contains(ports, rabbitManagement) {
		ports = append(ports, rabbitManagement)
	}
	return ports
}

// server adds a database or broker that bento starts itself.
func (p *project) server(dep core.Dependency, password string, networks any, published []string) error {
	memory, err := serverMemory(p.cfg, dep)
	if err != nil {
		return err
	}
	secret, plain := core.Value{V: password, Sensitive: true}, func(s string) core.Value { return core.Value{V: s} }
	values, writable := map[string]core.Value{}, []string(nil)
	fields := m{"networks": networks}
	switch dep.Engine {
	case core.EnginePostgres:
		values["POSTGRES_USER"], values["POSTGRES_PASSWORD"], values["POSTGRES_DB"] = plain(AdminUser), secret, plain("postgres")
		writable = []string{"/var/run/postgresql"}
		dep.Command = PostgresCommand(dep.Command)
	case core.EngineMongoDB:
		values["MONGO_INITDB_ROOT_USERNAME"], values["MONGO_INITDB_ROOT_PASSWORD"] = plain(AdminUser), secret
		writable = []string{"/data/configdb"}
	case core.EngineClickHouse:
		values["CLICKHOUSE_USER"], values["CLICKHOUSE_PASSWORD"], values["CLICKHOUSE_DEFAULT_ACCESS_MANAGEMENT"] = plain(AdminUser), secret, plain("1")
		dep.Command = ClickHouseCommand(dep.Command)
	case core.EngineRabbitMQ:
		values["RABBITMQ_DEFAULT_USER"], values["RABBITMQ_DEFAULT_PASS"] = plain(AdminUser), secret
		// The broker files its data under its host name, which would otherwise change with the container.
		fields["hostname"] = dep.Name
	}
	if len(dep.Command) > 0 {
		fields["command"] = dep.Command
	}
	if len(published) > 0 {
		fields["ports"] = published
	}
	fields["stop_grace_period"] = dependencyGrace.String()
	volume := core.DataVolume(dep.Name)
	p.volumes[volume] = m{}
	fields["volumes"] = []any{m{"type": "volume", "source": volume, "target": dep.DataPath}}
	p.entries = append(p.entries, core.ProjectEntry{
		Service: dep.Name, Kind: core.KindService, Health: &core.Health{Port: dep.Ports[0], Timeout: dependencyTimeout},
	})
	pids := p.cfg.Limits.Components[dep.Name].PIDs
	return p.add(container{
		name: dep.Name, image: dep.Image, trusted: true,
		limit: core.Limit{Reserve: memory, Memory: memory, CPUs: p.cfg.Limit(dep.Name).CPUs}, pids: cmp.Or(pids, dependencyPIDs),
		capabilities: dep.Capabilities, writable: writable, writableRoot: dep.WritableRoot, fields: fields, values: values,
	})
}

// PostgresCommand adds how many connections the server has. The driver limits
// each environment to a small part of them, and the last ones are for the admin.
// What the catalog says comes later on the command line, so it wins.
func PostgresCommand(command []string) []string {
	own := []string{"postgres", "-c", "max_connections=1000", "-c", "superuser_reserved_connections=10"}
	switch {
	case len(command) > 0 && command[0] == own[0]:
		command = command[1:]
	case len(command) > 0 && !strings.HasPrefix(command[0], "-"):
		return command // a program of its own
	}
	return append(own, command...)
}

// ClickHouseCommand adds what keeps tenants inside the server to the command of
// its container: a table engine needs a grant, and the driver grants only those
// that store data here.
func ClickHouseCommand(command []string) []string {
	command = slices.Clone(command)
	if !slices.Contains(command, "--") {
		command = append(command, "--")
	}
	return append(command, "--access_control_improvements.table_engines_require_grant=true")
}

func serverMemory(cfg *config.Config, dep core.Dependency) (int64, error) {
	if own := cfg.Limits.Components[dep.Name].Memory; own != 0 {
		return int64(own), nil
	}
	b, err := config.ParseBytes(cmp.Or(dep.Memory, "1g"))
	if err != nil {
		return 0, invalid(dep.Name, "memory: %v", err)
	}
	return int64(b), nil
}

// ---- components -------------------------------------------------------------

func (r *renderer) addComponents() error {
	for _, kind := range []core.Kind{core.KindService, core.KindJob} {
		for _, name := range r.names() {
			d := r.components[name]
			if d.Kind != kind {
				continue
			}
			values, err := r.values(name, d)
			if err != nil {
				return err
			}
			if err := r.p.component(name, d, r.in.Revision.Components[name].Commit, r.in.Digests[name], m{insideNetwork: m{}}, values); err != nil {
				return err
			}
			// A link gives the name to this container alone. As an alias of the gate it
			// would also hide the real host from the gate, which has to reach it.
			var links []string
			for _, e := range d.Egress {
				if link := core.GateService + ":" + strings.ToLower(e.Host); e.TCP && r.in.Local == nil && !slices.Contains(links, link) {
					links = append(links, link)
				}
			}
			if len(links) > 0 {
				r.p.services[name].(m)["links"] = links
			}
			r.publish(name, d)
			r.describe(name, d)
		}
	}
	return nil
}

func (r *renderer) describe(name string, d core.Descriptor) {
	if d.WritableRoot {
		r.note("%s: the root file system is writable", name)
	}
	if len(d.Writable) > 0 {
		r.note("%s: writable paths %s", name, strings.Join(d.Writable, ", "))
	}
	if len(d.Capabilities) > 0 {
		r.note("%s: Linux capabilities %s", name, strings.Join(d.Capabilities, ", "))
	}
	if d.Expose != nil && len(d.Expose.PublicPaths) > 0 {
		r.note("%s: public without sign-in %s", name, strings.Join(d.Expose.PublicPaths, ", "))
	}
}

// values computes the environment of one component.
func (r *renderer) values(name string, d core.Descriptor) (map[string]core.Value, error) {
	out, err := fill(name, d, func(key string) (core.Value, error) { return r.lookup(name, d, key) }, r.note)
	if err != nil || r.in.Local != nil {
		return out, err
	}
	proxy := "http://" + core.GateService + ":" + strconv.Itoa(gate.ProxyPort)
	direct := append(r.dependencyNames(), r.shared...)
	for n, c := range r.components {
		if c.Kind == core.KindService {
			direct = append(direct, n)
		}
	}
	slices.Sort(direct)
	direct = append(direct, "localhost", "127.0.0.1")
	for key, v := range map[string]string{"HTTP_PROXY": proxy, "HTTPS_PROXY": proxy, "NO_PROXY": strings.Join(direct, ",")} {
		out[key] = core.Value{V: v}
		out[strings.ToLower(key)] = core.Value{V: v}
	}
	return out, nil
}

// fill resolves the static settings, the config templates and the defaults of
// the schema. A schema limits what the component receives and marks what is
// sensitive.
func fill(name string, d core.Descriptor, lookup func(string) (core.Value, error), note func(string, ...any)) (map[string]core.Value, error) {
	out := map[string]core.Value{}
	for key, v := range d.Compose.Environment {
		out[key] = core.Value{V: v}
	}
	for _, key := range slices.Sorted(maps.Keys(d.Config)) {
		v, err := catalog.ExpandTemplate(d.Config[key], lookup)
		if err != nil {
			e := core.Wrap(core.ReasonOf(err), err, "%s: config.%s", name, key)
			if core.ReasonOf(err) == core.ReasonInternal {
				e.Reason = core.ReasonCatalogInvalid
			}
			e.Component = name
			return nil, e
		}
		out[key] = v
	}
	if len(d.SchemaVars) == 0 {
		return out, nil
	}
	declared := map[string]bool{}
	for _, s := range d.SchemaVars {
		declared[s.Name] = true
		v, set := out[s.Name]
		if !set && s.Default != "" && !slices.Contains(catalog.ReservedVariables, s.Name) {
			v, set = core.Value{V: s.Default}, true
		}
		if set {
			v.Sensitive = v.Sensitive || s.Sensitive
			out[s.Name] = v
		}
	}
	for _, key := range slices.Sorted(maps.Keys(out)) {
		if !declared[key] {
			delete(out, key)
			note("%s: %s is not passed on, because .env.schema does not declare it", name, key)
		}
	}
	return out, nil
}

func (r *renderer) lookup(name string, d core.Descriptor, key string) (core.Value, error) {
	plain := func(s string) (core.Value, error) { return core.Value{V: s}, nil }
	unknown := invalid(name, "unknown key {{ %s }}", key)
	root, rest, _ := strings.Cut(key, ".")
	switch root {
	case "seed":
		return plain(cmp.Or(r.in.Revision.Policy.SeedSet, "none"))
	case "env":
		switch rest {
		case "name":
			return plain(r.in.Env.Name)
		case "id":
			return plain(string(r.in.Env.ID))
		case "base_domain":
			return plain(r.cfg.BaseDomain)
		}
	case "bootstrap":
		if r.in.AdminLogin == nil {
			return core.Value{}, invalid(name, "{{ %s }}: this platform signs people in through a shared service, so there is no admin login", key)
		}
		if rest == "username" {
			return plain(r.in.AdminLogin.Username)
		}
		return core.Value{V: r.in.AdminLogin.Password, Sensitive: true}, nil
	case "secret":
		return secretValue(r.in.Secrets, rest, name)
	case "generated":
		n, key, ok := catalog.Generated(rest)
		if !ok || r.in.Generated == nil {
			return core.Value{}, unknown
		}
		v, err := r.in.Generated(n)
		if key {
			sum := sha256.Sum256([]byte("bento generated key\x00" + v))
			v = base64.StdEncoding.EncodeToString(sum[:])
		}
		return core.Value{V: v, Sensitive: true}, err
	case "shared":
		n := strings.TrimSuffix(rest, ".url")
		if s := r.in.Catalog.Components[n].Shared; s != nil {
			return plain(httpURL(n, sharedPort(s)))
		}
	case "services":
		return plain(strings.TrimSuffix(rest, ".host"))
	case "expose":
		return plain(urls.Environment(r.cfg, strings.TrimSuffix(rest, ".url"), r.in.Env.Name))
	default:
		if err := catalog.CheckDependencyKey(d, key); err != nil {
			return core.Value{}, invalid(name, "%v", err)
		}
		if v, ok := r.in.DriverOutputs[root][rest]; ok {
			return v, nil
		}
		unknown = invalid(name, "unknown key {{ %s }}; %s offers %s", key, root, strings.Join(slices.Sorted(maps.Keys(r.in.DriverOutputs[root])), ", "))
	}
	return core.Value{}, unknown
}

func secretValue(source func(name, component string) (string, error), name, component string) (core.Value, error) {
	if source == nil {
		return core.Value{}, core.Errorf(core.ReasonSecretMissing, "secret %s is not available", name)
	}
	v, err := source(name, component)
	return core.Value{V: v, Sensitive: true}, err
}

func httpURL(host string, port int) string {
	if port == 80 {
		return "http://" + host
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(port))
}

// size is the memory of everything that runs at once: services, servers and
// the gate, plus the largest job.
func (r *renderer) size() (reserve, limit int64) {
	g := r.cfg.Limit(core.GateService)
	if r.in.Local != nil {
		g = core.Limit{}
	}
	reserve, limit = g.Reserve, g.Memory
	var job core.Limit
	for name, d := range r.components {
		l := r.cfg.Limit(name)
		if d.Kind == core.KindJob {
			job.Reserve, job.Memory = max(job.Reserve, l.Reserve), max(job.Memory, l.Memory)
			continue
		}
		reserve, limit = reserve+l.Reserve, limit+l.Memory
	}
	for name, mode := range r.dependencies {
		if mode == core.ModeDedicated {
			memory, _ := serverMemory(r.cfg, r.in.Catalog.Dependencies[name]) // checked when it was rendered
			reserve, limit = reserve+memory, limit+memory
		}
	}
	return reserve + job.Reserve, limit + job.Memory
}

package catalog

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"

	"bento/internal/core"
	"bento/internal/gate"
)

// PermittedCapabilities is everything a descriptor or dependency may ask for.
var PermittedCapabilities = []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "KILL", "NET_BIND_SERVICE", "SETGID", "SETUID"}

const (
	maxDatabaseName = 40 // with prefix and ID it stays below the 63 bytes of PostgreSQL
)

var (
	databaseRE = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	variableRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	secretRE   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)
	// Paths that only the control service calls; the gate compares requests with them.
	controlPathRE = regexp.MustCompile(`^(/[A-Za-z0-9._~-]+)+/?$`)
	mountPathRE   = regexp.MustCompile(`^(/[A-Za-z0-9._@+-]+)+$`)
	hostRE        = regexp.MustCompile(`^(\*\.)?([A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?\.)*[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?$`)
)

// ReservedVariables belong to the renderer; a descriptor may not set them.
var ReservedVariables = []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy", NginxConfVar}

// NginxConfVar carries the config of a component that is only an nginx config.
const NginxConfVar = "BENTO_NGINX_CONF"

// Validate checks a set of components against each other and the central
// catalog. It returns every problem it finds, in a stable order.
func Validate(components map[string]core.Descriptor, cat core.Catalog, registry, baseDomain string) []*core.Error {
	v := &validator{components: map[string]core.Descriptor{}, cat: cat, registry: strings.TrimSuffix(registry, "/"), shared: cat.Shared()}
	for n, d := range components {
		d = WithDefaults(d)
		v.components[n] = d
		if d.Scope == core.ScopeShared {
			v.shared[n] = d
		}
	}
	v.names(baseDomain)
	for _, name := range sortedKeys(cat.Dependencies) {
		v.dependency(name, cat.Dependencies[name])
	}
	for _, name := range sortedKeys(v.components) {
		v.component(name, v.components[name])
	}
	v.databases()
	return v.errs
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

type validator struct {
	components map[string]core.Descriptor
	shared     map[string]core.Descriptor
	cat        core.Catalog
	registry   string
	errs       []*core.Error
}

func (v *validator) invalid(component, format string, a ...any) {
	v.errs = append(v.errs, invalid(component, format, a...))
}

func (v *validator) violation(component, format string, a ...any) {
	v.errs = append(v.errs, violation(component, format, a...))
}

func (v *validator) names(baseDomain string) {
	variablePrefix, exposed := map[string]string{}, map[string]string{}
	claim := func(name string) {
		p := core.ComposeVar(name, "")
		if other, taken := variablePrefix[p]; taken {
			v.invalid(name, "the name is too close to %q; they may not differ in - and _ alone", other)
		}
		variablePrefix[p] = name
	}
	for _, name := range sortedKeys(v.cat.Dependencies) {
		if !core.ValidComponentName(name) {
			v.invalid(name, "a dependency name needs lowercase letters, digits, - and _, starts with a letter and is not %q", core.GateService)
		}
		claim(name)
	}
	for _, name := range sortedKeys(v.components) {
		d := v.components[name]
		if !core.ValidComponentName(name) {
			v.invalid(name, "a component name needs lowercase letters, digits, - and _, starts with a letter and is not %q", core.GateService)
		}
		if _, ok := v.cat.Dependencies[name]; ok {
			v.invalid(name, "a dependency has the same name")
			continue
		}
		claim(name)
		if d.Sleep != nil {
			claim(core.Sleeper(name))
			claim(core.Door(name))
		}
		if d.Expose == nil {
			continue
		}
		e := d.Expose.Name
		if other, taken := exposed[e]; taken {
			v.invalid(name, "expose.name %q is already used by %s", e, other)
		}
		exposed[e] = name
		host := core.Hostname(e, strings.Repeat("x", core.MaxNameLen), baseDomain)
		if !core.ValidExposeName(e) {
			v.invalid(name, "expose.name %q needs 1-21 lowercase letters and digits and starts with a letter; hyphens are not allowed", e)
		} else if len(host) > 253 {
			v.invalid(name, "expose.name %q makes a hostname longer than 253 characters", e)
		}
	}
}

func (v *validator) dependency(name string, d core.Dependency) {
	info, ok := engines[d.Engine]
	if !ok {
		v.errs = append(v.errs, unknownEngine(name, d.Engine))
		return
	}
	if d.Image == "" && (d.Server == nil || slices.Contains(d.Modes, core.ModeDedicated)) {
		v.invalid(name, "image is missing; managed and dedicated servers need one")
	}
	for _, m := range d.Modes {
		if m != core.ModeShared && m != core.ModeDedicated {
			v.invalid(name, "mode %q: use shared or dedicated", m)
		}
	}
	if len(d.Ports) == 0 {
		v.invalid(name, "ports is empty")
	}
	for _, p := range d.Ports {
		v.port(name, "ports", p)
	}
	if d.Engine == core.EngineClickHouse && len(d.Ports) == 1 {
		v.invalid(name, "ports needs the HTTP and the native port, such as [8123, 9000]")
	}
	if len(d.Extensions) > 0 && d.Engine != core.EnginePostgres {
		v.invalid(name, "extensions exist for postgres only")
	}
	if d.FullAccess && (d.Engine != core.EngineClickHouse || !slices.Equal(d.Modes, []core.Mode{core.ModeDedicated})) {
		v.invalid(name, "full_access is for clickhouse with modes: [dedicated] only; on a shared server it would open the data of every environment")
	}
	if d.Server != nil && d.Server.Host == "" {
		v.invalid(name, "server.host is missing")
	}
	if !mountPathRE.MatchString(d.DataPath) || path.Clean(d.DataPath) != d.DataPath {
		v.invalid(name, "data_path %q must be an absolute path, for example %s", d.DataPath, info.dataPath)
	}
	v.capabilities(name, d.Capabilities)
}

func (v *validator) component(name string, d core.Descriptor) {
	central, isCentral := v.cat.Components[name]
	fromFolder := FromRepository(d)
	if fromFolder && isCentral && d.Repository != "" && central.Repository != d.Repository {
		if central.Repository == "" {
			v.invalid(name, "the central catalog lists this name without a repository; use another name, or set repository: %s there", d.Repository)
		} else {
			v.invalid(name, "the central catalog gives this name to repository %s, not %s", central.Repository, d.Repository)
		}
	}
	if fromFolder && d.Scope == core.ScopeShared && central.Scope != core.ScopeShared {
		v.invalid(name, "scope: shared can only be set in the central catalog")
	}
	if fromFolder && central.Scope == core.ScopeShared && d.Scope != core.ScopeShared {
		v.invalid(name, "the central catalog runs this component as a shared service; keep scope: shared")
	}

	v.image(name, d)
	switch d.Kind {
	case core.KindService:
		if d.Stage != "" || d.Rerun != "" || d.Timeout != 0 || len(d.Migrations) > 0 || d.Verify != nil {
			v.invalid(name, "stage, rerun, timeout, migrations and verify are for jobs; set kind: job or remove them")
		}
	case core.KindJob:
		v.job(name, d)
	default:
		v.invalid(name, "kind %q: use service or job", d.Kind)
	}
	v.sharedSpec(name, d)
	v.sandbox(name, d)
	v.needs(name, d)
	v.values(name, d)

	if e := d.Expose; e != nil {
		v.port(name, "expose.port", e.Port)
		if e.Auth != core.AuthEdge && e.Auth != core.AuthSelf {
			v.invalid(name, "expose.auth %q: use edge or self", e.Auth)
		}
		for _, p := range e.PublicPaths {
			if !strings.HasPrefix(p, "/") {
				v.invalid(name, "expose.public_paths: %q must start with /", p)
			}
		}
		if ports := NginxPorts(d.NginxConf); len(ports) > 0 && !slices.Contains(ports, e.Port) {
			v.invalid(name, "expose.port is %d, but %s listens on %v", e.Port, d.Nginx, ports)
		}
	}
	if h := d.Health; h != nil {
		v.port(name, "health.port", h.Port)
		if h.HTTP != "" && !strings.HasPrefix(h.HTTP, "/") {
			v.invalid(name, "health.http %q must start with /", h.HTTP)
		}
		if h.Timeout < 0 {
			v.invalid(name, "health.timeout must be positive")
		}
	}
	v.sleep(name, d)
	for _, e := range d.Egress {
		switch {
		case !hostRE.MatchString(e.Host):
			v.invalid(name, "egress host %q is not a host name; leave out the scheme and the path", e.Host)
		case strings.HasPrefix(e.Host, "*.") && !strings.Contains(e.Host[2:], "."):
			v.invalid(name, "egress %s covers a whole top-level domain; name at least two labels after the star, such as *.example%s", e.Host, e.Host[1:])
		case e.TCP && e.Port == 0:
			v.invalid(name, "egress %s: protocol tcp needs a port", e.Host)
		case e.TCP && strings.HasPrefix(e.Host, "*."):
			v.invalid(name, "egress %s: protocol tcp needs one exact host", e.Host)
		}
		if e.Port != 0 {
			v.port(name, "egress port", e.Port)
		}
		if service := v.sharedAt(e.Host); service != "" && FromRepository(d) {
			v.invalid(name, "egress %s leads to the shared service %s; list it under needs.shared instead, or ask an admin to allow the host", e.Host, service)
		}
	}
}

func (v *validator) sleep(name string, d core.Descriptor) {
	switch {
	case d.Sleep == nil:
		return
	case d.Kind != core.KindService || d.Scope == core.ScopeShared:
		v.invalid(name, "sleep is for services of the environment; a job and a shared service cannot sleep")
	case d.Nginx != "":
		v.invalid(name, "sleep needs a component with an image; one that is only an nginx config cannot sleep")
	case d.Health == nil || d.Health.HTTP == "":
		v.invalid(name, "sleep needs health.http, because requests wait until the service is healthy again")
	}
	if d.Sleep.After < core.MinSleepAfter {
		v.invalid(name, "sleep.after must be at least %s", core.MinSleepAfter.D())
	}
	for _, p := range d.Sleep.Ports {
		v.port(name, "sleep.ports", p)
	}
	if slices.Contains(d.SleepPorts(), gate.DoorPort) {
		v.invalid(name, "a service that sleeps cannot listen on port %d, which Bento uses itself", gate.DoorPort)
	}
}

// Brokers lists the message brokers that a component needs. It misses their
// messages while it sleeps, because only a request wakes it.
func Brokers(d core.Descriptor, cat core.Catalog) []string {
	var out []string
	for _, name := range sortedKeys(d.Needs.Dependencies) {
		if cat.Dependencies[name].Engine == core.EngineRabbitMQ {
			out = append(out, name)
		}
	}
	return out
}

// UnknownCovers lists what verify.covers of a job names and nobody described.
// The job runs all the same, so this is worth a warning only.
func UnknownCovers(d core.Descriptor, components map[string]core.Descriptor) []string {
	if d.Verify == nil {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(d.Verify.Covers), func(name string) bool {
		_, known := components[name]
		return known
	})
}

// FromRepository tells whether a branch could have written the descriptor.
func FromRepository(d core.Descriptor) bool {
	return d.Origin == core.OriginBranch || d.Origin == core.OriginMain
}

// Covers tells whether an egress entry for allowed, which may begin with "*.",
// lets through calls to host.
func Covers(allowed, host string) bool {
	allowed, host = strings.ToLower(allowed), strings.ToLower(strings.TrimSuffix(host, "."))
	if below, wild := strings.CutPrefix(allowed, "*"); wild {
		return strings.HasSuffix(host, below)
	}
	return allowed == host
}

// sharedAt names a shared service with an address that the egress entry covers.
// It trusts X-Bento-Environment, which only the gate sets, and only on the way
// over needs.shared.
func (v *validator) sharedAt(allowed string) string {
	for _, name := range sortedKeys(v.shared) {
		s := v.shared[name].Shared
		if s == nil {
			continue
		}
		for _, address := range []string{s.URL, s.SignIn} {
			if u, err := url.Parse(address); err == nil && u.Host != "" && Covers(allowed, u.Hostname()) {
				return name
			}
		}
	}
	return ""
}

func (v *validator) image(name string, d core.Descriptor) {
	external := d.Scope == core.ScopeShared && d.Shared != nil && d.Shared.URL != ""
	switch {
	case d.Nginx != "" && d.Image != "":
		v.invalid(name, "set image or nginx, not both")
	case d.Nginx != "":
		if d.Kind != core.KindService {
			v.invalid(name, "an nginx component must be a service")
		}
		if !repoPath(d.Nginx) {
			v.invalid(name, "nginx %q must be a path from the root of the repository", d.Nginx)
		}
		if _, err := ParseNginx(d.NginxConf); errors.Is(err, errNginxDepth) { // nginx judges the rest itself
			v.invalid(name, "%s: %v", d.Nginx, err)
		}
	case d.Image == "":
		if !external {
			v.invalid(name, "image is missing; name the image without a tag, or an nginx config")
		}
	case v.registry != "" && !strings.HasPrefix(d.Image, v.registry+"/"):
		v.violation(name, "image %q is not in the registry %s", d.Image, v.registry)
	case strings.Contains(path.Base(d.Image), ":") || strings.Contains(d.Image, "@"):
		v.invalid(name, "image %q must not carry a tag or digest; bento adds the commit's", d.Image)
	case strings.ContainsAny(d.Image, " \t\n$"):
		v.invalid(name, "image %q is not an image name", d.Image)
	}
}

func repoPath(p string) bool {
	return p != "." && fs.ValidPath(p)
}

func (v *validator) job(name string, d core.Descriptor) {
	switch d.Stage {
	case core.StageMigrate, core.StageBootstrap, core.StageSeed, core.StageOnDemand:
	case "":
		v.invalid(name, "a job needs a stage: migrate, bootstrap, seed or on-demand")
	default:
		v.invalid(name, "stage %q: use migrate, bootstrap, seed or on-demand", d.Stage)
	}
	if d.Rerun != core.RerunOnImageChange && d.Rerun != core.RerunAlways {
		v.invalid(name, "rerun %q: use %s or %s", d.Rerun, core.RerunOnImageChange, core.RerunAlways)
	}
	if d.Timeout <= 0 {
		v.invalid(name, "timeout must be positive")
	}
	if len(d.Migrations) > 0 && d.Stage != core.StageMigrate {
		v.invalid(name, "migrations belongs to a job with stage: migrate")
	}
	for _, m := range d.Migrations {
		if !repoPath(m) {
			v.invalid(name, "migrations: %q must be a path from the root of the repository", m)
		}
	}
	if d.Verify != nil && d.Stage != core.StageOnDemand {
		v.invalid(name, "verify belongs to a job with stage: on-demand")
	}
	if d.Verify != nil && d.Verify.When != core.VerifyReady {
		v.invalid(name, "verify.when %q: use %s", d.Verify.When, core.VerifyReady)
	}
	if d.Expose != nil || d.Health != nil {
		v.invalid(name, "a job has no expose or health; its exit code is the result")
	}
	if d.Scope == core.ScopeShared {
		v.invalid(name, "a job cannot be shared")
	}
}

func (v *validator) sharedSpec(name string, d core.Descriptor) {
	switch d.Scope {
	case core.ScopeEnvironment:
		if d.Shared != nil {
			v.invalid(name, "shared is for components with scope: shared")
		}
		return
	case core.ScopeShared:
	default:
		v.invalid(name, "scope %q: use environment or shared", d.Scope)
		return
	}
	s := d.Shared
	if s == nil || (s.URL == "" && s.Port == 0) {
		v.invalid(name, "a shared service needs shared.port, or shared.url when it runs outside bento")
		return
	}
	if s.Port != 0 {
		v.port(name, "shared.port", s.Port)
	}
	if u, err := url.Parse(s.URL); s.URL != "" && (err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https")) {
		v.invalid(name, "shared.url %q must be an http or https address", s.URL)
	}
	if s.URL == "" && len(d.Needs.Dependencies) > 0 {
		v.invalid(name, "a shared service has no databases of its own environment; pass it connection details as a secret")
	}
	for _, f := range []struct{ name, path string }{{"authorize", s.Authorize}, {"redeem", s.Redeem}, {"test_token", s.TestToken}, {"env_hook", s.EnvHook}} {
		field, p := f.name, f.path
		if p != "" && !strings.HasPrefix(p, "/") {
			v.invalid(name, "shared.%s %q must be a path on the shared service", field, p)
		} else if p != "" && (field == "redeem" || field == "env_hook") && (!controlPathRE.MatchString(p) || path.Clean(p) != strings.TrimSuffix(p, "/")) {
			v.invalid(name, "shared.%s %q must be a plain path without parameters, because environments are refused there", field, p)
		}
	}
}

// CheckSignIn reports why the shared service named by auth.service cannot sign
// people in to Bento itself.
func CheckSignIn(service string, cat core.Catalog) error {
	d, ok := cat.Components[service]
	if !ok || d.Shared == nil {
		return core.Errorf(core.ReasonCatalogInvalid, "auth.service %q must be a shared service in the central catalog", service)
	}
	missing := func(field, why string) error {
		return invalid(service, "shared.%s is missing; %s", field, why)
	}
	if d.Shared.Authorize == "" {
		return missing("authorize", "Bento asks it who opens an environment")
	}
	if u, err := url.Parse(d.Shared.SignIn); err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
		return invalid(service, "shared.sign_in %q must be the full http or https address where people sign in", d.Shared.SignIn)
	}
	if d.Shared.Redeem == "" {
		return missing("redeem", "Bento exchanges the one-time ticket of a sign-in there, see the shared authentication service in docs/ARCHITECTURE.md")
	}
	return nil
}

func (v *validator) sandbox(name string, d core.Descriptor) {
	v.capabilities(name, d.Capabilities)
	for _, p := range d.Writable {
		switch {
		case !mountPathRE.MatchString(p) || path.Clean(p) != p:
			v.invalid(name, "writable: %q must be an absolute path of plain characters; use writable_root for the whole file system", p)
		case slices.ContainsFunc([]string{"/proc", "/sys", "/dev", "/bento"}, func(root string) bool { return p == root || strings.HasPrefix(p, root+"/") }):
			v.violation(name, "writable: %s is not available to a component", p)
		}
	}
	if w := d.Compose.WorkingDir; w != "" && !path.IsAbs(w) {
		v.invalid(name, "compose.working_dir %q must be an absolute path", w)
	}
	if d.Nginx != "" && (d.Compose.Command != nil || d.Compose.Entrypoint != nil) {
		v.invalid(name, "an nginx component has no command or entrypoint of its own; use image for that")
	}
}

func (v *validator) capabilities(name string, caps []string) {
	for _, c := range caps {
		if !slices.Contains(PermittedCapabilities, c) {
			v.violation(name, "capability %q is not allowed; the permitted ones are %s", c, strings.Join(PermittedCapabilities, ", "))
		}
	}
}

func (v *validator) needs(name string, d core.Descriptor) {
	for _, dep := range sortedKeys(d.Needs.Dependencies) {
		entry, ok := v.cat.Dependencies[dep]
		if !ok {
			v.invalid(name, "needs.%s is not a dependency of the central catalog; it has %s", dep, listOrNone(sortedKeys(v.cat.Dependencies)))
			continue
		}
		dbs := d.Needs.Dependencies[dep].Databases
		if len(dbs) > 0 && !engines[entry.Engine].databases {
			v.invalid(name, "needs.%s: %s has no databases to declare; use {}", dep, entry.Engine)
		}
		for _, db := range dbs {
			if !databaseRE.MatchString(db) {
				v.invalid(name, "needs.%s: database %q needs lowercase letters, digits and _, and starts with a letter", dep, db)
			} else if len(db) > maxDatabaseName {
				v.invalid(name, "needs.%s: database %q is longer than %d characters", dep, db, maxDatabaseName)
			}
		}
	}
	for _, s := range d.Needs.Services {
		if other, ok := v.components[s]; !ok || other.Kind != core.KindService || other.Scope == core.ScopeShared {
			v.invalid(name, "needs.services: %q is not a service of this environment", s)
		}
	}
	for _, s := range d.Needs.Shared {
		if _, ok := v.shared[s]; !ok {
			v.invalid(name, "needs.shared: %q is not a shared service; the catalog has %s", s, listOrNone(sortedKeys(v.shared)))
		}
	}
}

// databases reports a dependency that is needed without anyone naming a database.
func (v *validator) databases() {
	users, named := map[string][]string{}, map[string]bool{}
	for _, name := range sortedKeys(v.components) {
		for dep, need := range v.components[name].Needs.Dependencies {
			users[dep] = append(users[dep], name)
			named[dep] = named[dep] || len(need.Databases) > 0
		}
	}
	for _, dep := range sortedKeys(users) {
		if entry, ok := v.cat.Dependencies[dep]; ok && engines[entry.Engine].databases && !named[dep] {
			v.invalid(users[dep][0], "needs.%s names no database; write { databases: [app] }", dep)
		}
	}
}

func (v *validator) values(name string, d core.Descriptor) {
	static := d.Compose.Environment
	for _, key := range sortedKeys(static) {
		v.variable(name, key)
		if _, twice := d.Config[key]; twice {
			v.invalid(name, "%s is set in both compose.environment and config", key)
		}
		if templateRE.MatchString(static[key]) {
			v.invalid(name, "compose.environment.%s holds a template; move it to config", key)
		}
	}
	for _, key := range sortedKeys(d.Config) {
		v.variable(name, key)
		_, err := ExpandTemplate(d.Config[key], func(tpl string) (core.Value, error) { return core.Value{}, v.template(d, tpl) })
		if err != nil {
			v.invalid(name, "config.%s: %s", key, message(err))
		}
	}
}

func message(err error) string {
	if e, ok := err.(*core.Error); ok {
		return e.Message
	}
	return err.Error()
}

func (v *validator) variable(name, key string) {
	if !variableRE.MatchString(key) {
		v.invalid(name, "%q is not a variable name", key)
	} else if slices.Contains(ReservedVariables, key) {
		v.invalid(name, "%s is set by bento and cannot be changed; name hosts under egress instead", key)
	}
}

// template checks what can be known without the drivers: whether the key's
// subject exists and the component declared it.
func (v *validator) template(d core.Descriptor, key string) error {
	unknown := fmt.Errorf("unknown key {{ %s }}", key)
	root, rest, _ := strings.Cut(key, ".")
	switch root {
	case "seed":
		if rest == "" {
			return nil
		}
	case "env":
		if rest == "name" || rest == "id" || rest == "base_domain" {
			return nil
		}
	case "bootstrap":
		if rest == "username" || rest == "password" {
			return nil
		}
	case "secret":
		if secretRE.MatchString(rest) {
			return nil
		}
	case "generated":
		if _, _, ok := Generated(rest); ok {
			return nil
		}
		return fmt.Errorf("{{ %s }} is not generated.NAME or generated.NAME.base64", key)
	case "shared":
		if n, ok := strings.CutSuffix(rest, ".url"); ok {
			if !slices.Contains(d.Needs.Shared, n) {
				return fmt.Errorf("{{ %s }} needs %q under needs.shared", key, n)
			}
			return nil
		}
	case "services":
		if n, ok := strings.CutSuffix(rest, ".host"); ok {
			if other, exists := v.components[n]; !exists || other.Kind != core.KindService {
				return fmt.Errorf("{{ %s }}: %q is not a service of this environment", key, n)
			}
			return nil
		}
	case "expose":
		if n, ok := strings.CutSuffix(rest, ".url"); ok {
			for _, other := range v.components {
				if other.Expose != nil && other.Expose.Name == n {
					return nil
				}
			}
			return fmt.Errorf("{{ %s }}: no component exposes %q", key, n)
		}
	default:
		return checkDependencyKey(d, key)
	}
	return unknown
}

// checkDependencyKey reports whether d declared the dependency, and the
// database, that a template key such as "postgres.app.url" refers to.
func checkDependencyKey(d core.Descriptor, key string) error {
	dep, rest, dotted := strings.Cut(key, ".")
	need, declared := d.Needs.Dependencies[dep]
	if !dotted || rest == "" {
		return fmt.Errorf("unknown key {{ %s }}", key)
	}
	if !declared {
		return fmt.Errorf("{{ %s }}: unknown key, or %q is missing under needs", key, dep)
	}
	if db, _, ok := strings.Cut(rest, "."); ok && !slices.Contains(need.Databases, db) {
		return fmt.Errorf("{{ %s }} needs database %q under needs.%s.databases", key, db, dep)
	}
	return nil
}

func (v *validator) port(name, field string, p int) {
	if p < 1 || p > 65535 {
		v.invalid(name, "%s must be between 1 and 65535, not %d", field, p)
	}
}

func listOrNone(names []string) string {
	return cmp.Or(strings.Join(names, ", "), "none")
}

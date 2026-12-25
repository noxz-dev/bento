package importer

import (
	"cmp"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"bento/internal/catalog"
	"bento/internal/config"
	"bento/internal/core"
)

// server is a database or broker of the Compose file.
type server struct {
	engine                   core.Engine
	user, password, database string // as the Compose file sets them
}

var engineImages = map[string]core.Engine{
	"postgres": core.EnginePostgres, "postgresql": core.EnginePostgres, "postgis": core.EnginePostgres,
	"pgvector": core.EnginePostgres, "timescaledb": core.EnginePostgres,
	"mongo": core.EngineMongoDB, "mongodb": core.EngineMongoDB, "mongodb-community-server": core.EngineMongoDB,
	"clickhouse": core.EngineClickHouse, "clickhouse-server": core.EngineClickHouse,
	"rabbitmq": core.EngineRabbitMQ,
}

// serverVariables create logins and databases, which bento does itself.
var serverVariables = fieldSet(`POSTGRES_USER POSTGRES_PASSWORD POSTGRES_DB PGDATA POSTGRESQL_USERNAME POSTGRESQL_PASSWORD POSTGRESQL_DATABASE
	MONGO_INITDB_ROOT_USERNAME MONGO_INITDB_ROOT_PASSWORD MONGO_INITDB_DATABASE MONGODB_INITDB_ROOT_USERNAME MONGODB_INITDB_ROOT_PASSWORD
	CLICKHOUSE_USER CLICKHOUSE_PASSWORD CLICKHOUSE_DB CLICKHOUSE_DEFAULT_ACCESS_MANAGEMENT RABBITMQ_DEFAULT_USER RABBITMQ_DEFAULT_PASS TZ`)

func knownEngine(image string) (core.Engine, bool) {
	e, ok := engineImages[path.Base(core.ImageRepository(image))]
	return e, ok
}

// How a Compose field is treated when no code below reads it.
var (
	harmless = fieldSet(`attach container_name domainname expose hostname init platform pull_policy read_only restart
		stdin_open stop_signal tty networks annotations logging`)
	forbidden = fieldSet(`cap_drop cgroup cgroup_parent device_cgroup_rules devices dns dns_opt dns_search external_links
		extra_hosts gpus group_add ipc links network_mode oom_kill_disable pid post_start pre_stop privileged runtime
		security_opt shm_size sysctls ulimits use_api_socket userns_mode uts volumes_from`)
	read = fieldSet(`image build command entrypoint working_dir user stop_grace_period environment env_file healthcheck ports
		depends_on mem_limit mem_reservation cpus pids_limit deploy scale volumes tmpfs cap_add profiles`)
	readForServer = fieldSet(`image command environment env_file healthcheck ports depends_on mem_limit cpus pids_limit deploy
		scale volumes`)
)

func fieldSet(s string) map[string]bool {
	out := map[string]bool{}
	for _, f := range strings.Fields(s) {
		out[f] = true
	}
	return out
}

func (im *importer) dependency(name string, engine core.Engine) {
	svc := im.services[name]
	env := im.environment(svc)
	value := func(keys ...string) string {
		for _, k := range keys {
			if v := im.mark(env[k]); v != "" {
				return v
			}
		}
		return ""
	}
	s := &server{engine: engine}
	image := im.image(name)
	dep := catalog.NewDependency(name, engine, image)
	switch engine {
	case core.EnginePostgres:
		s.user = cmp.Or(value("POSTGRES_USER", "POSTGRESQL_USERNAME"), "postgres")
		s.password = value("POSTGRES_PASSWORD", "POSTGRESQL_PASSWORD")
		s.database = cmp.Or(value("POSTGRES_DB", "POSTGRESQL_DATABASE"), s.user)
	case core.EngineMongoDB:
		s.user = value("MONGO_INITDB_ROOT_USERNAME", "MONGODB_INITDB_ROOT_USERNAME")
		s.password = value("MONGO_INITDB_ROOT_PASSWORD", "MONGODB_INITDB_ROOT_PASSWORD")
		s.database = value("MONGO_INITDB_DATABASE")
	case core.EngineClickHouse:
		s.user, s.password, s.database = cmp.Or(value("CLICKHOUSE_USER"), "default"), value("CLICKHOUSE_PASSWORD"), value("CLICKHOUSE_DB")
	case core.EngineRabbitMQ:
		s.user, s.password = cmp.Or(value("RABBITMQ_DEFAULT_USER"), "guest"), cmp.Or(value("RABBITMQ_DEFAULT_PASS"), "guest")
	}
	im.servers[name] = s
	for _, key := range slices.Sorted(maps.Keys(env)) {
		if !serverVariables[key] {
			im.ask(name, "The server is started with %s, which is not carried over. Does the platform depend on it?", key)
		}
	}

	if image != core.ImageRepository(image) {
		if _, unresolved := im.expand(svc["image"].Value); len(unresolved) > 0 {
			im.ask(name, "The image %q has a version from a variable. Which version should run?", svc["image"].Value)
		}
	} else {
		im.ask(name, "The image %s has no version. Which one should run?", image)
	}
	if base := path.Base(core.ImageRepository(image)); engine == core.EnginePostgres && base != "postgres" && base != "postgresql" {
		im.ask(name, "%s comes with extensions. List the ones the platform uses under extensions; bento creates them, because an environment's login may not.", image)
	}
	dep.Command = im.words(name, "command", svc["command"])
	if engine == core.EngineMongoDB && slices.ContainsFunc(dep.Command, func(w string) bool { return strings.HasPrefix(w, "--replSet") }) {
		im.ask(name, "The server runs as a replica set, which somebody has to initiate. Does the platform need one, for example for transactions?")
	}
	for _, v := range im.mounts(svc["volumes"]) {
		if strings.HasPrefix(v.target, "/docker-entrypoint-initdb.d") {
			im.ask(name, "%s prepares the database when it is created. Move it to the migrate or bootstrap job; bento starts with empty databases.", v.source)
		} else if v.bind {
			im.ask(name, "%s is mounted at %s. Mounts are not carried over; which settings of it matter?", v.source, v.target)
		}
	}
	l := im.limits(name, svc)
	if l.Memory != 0 {
		size, _ := l.Memory.MarshalYAML()
		dep.Memory = fmt.Sprint(size)
	}
	if l.CPUs != 0 || l.PIDs != 0 {
		im.draft.Limits[name] = config.LimitEntry{CPUs: l.CPUs, PIDs: l.PIDs}
	}
	im.leftovers(name, svc, readForServer)
	im.draft.Catalog.Dependencies[name] = dep
}

// findJobs marks the services others wait for until they have finished.
func (im *importer) findJobs() {
	for _, name := range im.names() {
		for on, condition := range im.dependsOn(im.services[name]) {
			if condition == "service_completed_successfully" {
				im.jobs[on] = true
			}
		}
	}
}

func (im *importer) dependsOn(svc fields) map[string]string {
	out := map[string]string{}
	n := svc["depends_on"]
	for _, name := range list(n) {
		out[im.resolveName(name)] = "service_started"
	}
	for name, v := range mapping(n) {
		c := mapping(v)["condition"]
		out[im.resolveName(name)] = c.Value
	}
	return out
}

func (im *importer) component(name string) {
	svc := im.services[name]
	d := core.Descriptor{Component: name, Kind: core.KindService, Origin: core.OriginCentral}
	im.setImage(&d, svc)
	im.setKind(&d, svc)
	d.Compose.Command = im.words(name, "command", svc["command"])
	d.Compose.Entrypoint = im.words(name, "entrypoint", svc["entrypoint"])
	for key, target := range map[string]*string{"working_dir": &d.Compose.WorkingDir, "user": &d.Compose.User} {
		v, unresolved := im.expand(svc[key].Value)
		if len(unresolved) > 0 {
			im.ask(name, "%s comes from the variable %s of the machine. Which value should it have?", key, strings.Join(unresolved, ", "))
			continue
		}
		*target = v
	}
	if v := svc["stop_grace_period"].Value; v != "" {
		if grace, err := time.ParseDuration(v); err == nil {
			d.Compose.StopGrace = core.Duration(grace)
		} else {
			im.ask(name, "stop_grace_period %q is not a duration.", v)
		}
	}

	im.setEnvironment(&d, svc)
	im.setHealth(&d, svc)
	im.setMounts(&d, svc)
	for _, c := range list(svc["cap_add"]) {
		c = strings.TrimPrefix(strings.ToUpper(c), "CAP_")
		if slices.Contains(catalog.PermittedCapabilities, c) {
			d.Capabilities = append(d.Capabilities, c)
		} else {
			im.ask(name, "The service asks for the Linux capability %s, which the sandbox does not allow. Can it run without?", c)
		}
	}
	if l := im.limits(name, svc); l != (config.LimitEntry{}) {
		im.draft.Limits[name] = l
	}
	if p := list(svc["profiles"]); len(p) > 0 {
		im.ask(name, "The service only starts with the Compose profile %s. Does every environment need it? Remove the entry if not.", strings.Join(p, ", "))
	}
	im.leftovers(name, svc, read)
	im.draft.Catalog.Components[name] = catalog.WithDefaults(d)
}

func (im *importer) setImage(d *core.Descriptor, svc fields) {
	raw := svc["image"].Value
	image, _ := im.expand(raw)
	image = core.ImageRepository(image)
	registry := strings.TrimSuffix(im.in.Registry, "/")
	switch {
	case raw == "":
		d.Image = path.Join(registry, d.Component)
		im.ask(d.Component, "The service is built from source and names no image. The draft assumes %s. What does the pipeline push?", d.Image)
	case strings.HasPrefix(image, registry+"/"):
		d.Image = image
	default:
		d.Image = path.Join(registry, path.Base(image))
		im.ask(d.Component, "The image %s is not in the registry %s. The draft assumes a copy at %s, tagged with the commit like every other image. Is that where the pipeline pushes it? If this is a server with data of its own, such as a cache or a search index, each environment gets an empty one and loses it with the container.", image, registry, d.Image)
	}
}

func (im *importer) setKind(d *core.Descriptor, svc fields) {
	name := strings.ToLower(d.Component)
	if !im.jobs[d.Component] {
		if r := svc["restart"].Value; r == "no" || strings.HasPrefix(r, "on-failure") {
			im.ask(d.Component, "The service has restart: %s. Is it a job that ends by itself? Then set kind: job and a stage.", r)
		} else if strings.Contains(name, "migrat") || strings.Contains(name, "seed") {
			im.ask(d.Component, "The name suggests a job. If it ends by itself, set kind: job and a stage.")
		}
		return
	}
	d.Kind = core.KindJob
	switch {
	case strings.Contains(name, "migrat"):
		d.Stage = core.StageMigrate
		im.ask(d.Component, "Which folders of the repository hold the migrations? List them under migrations, so bento can compare schemas.")
	case strings.Contains(name, "seed"):
		d.Stage = core.StageSeed
	default:
		d.Stage = core.StageBootstrap
		im.ask(d.Component, "Other services wait until this one has finished, so it is a job. The draft runs it in the bootstrap stage. Is it migrate, bootstrap, seed or on-demand?")
	}
}

func (im *importer) words(name, field string, n yaml.Node) []string {
	n = deref(n)
	var words []string
	if n.Kind == yaml.ScalarNode && n.Tag != "!!null" {
		split, err := catalog.SplitCommand(n.Value)
		if err != nil {
			im.ask(name, "%s cannot be read: %v.", field, err)
			return nil
		}
		words = split
	}
	words = append(words, list(n)...)
	for i, w := range words {
		v, unresolved := im.expand(w)
		if len(unresolved) > 0 {
			im.ask(name, "%s uses the variable %s of the machine, which is empty in the draft. Which value should it have?", field, strings.Join(unresolved, ", "))
		}
		words[i] = v
		if strings.HasPrefix(w, "-") && secretWord.MatchString(w) {
			im.ask(name, "%s passes %s, which may be a secret, and the draft holds it as written. Can the service read it from a variable?", field, strings.SplitN(w, "=", 2)[0])
		}
	}
	return words
}

func (im *importer) setPorts(name string, svc fields) {
	for _, item := range deref(svc["ports"]).Content {
		var host, container string
		if item.Kind == yaml.ScalarNode {
			v, _ := im.expand(item.Value)
			v, _, _ = strings.Cut(v, "/")
			parts := strings.Split(v, ":")
			container = parts[len(parts)-1]
			if len(parts) > 1 {
				host = parts[len(parts)-2]
			}
		} else {
			f := mapping(*item)
			target, published := f["target"], f["published"]
			container, _ = im.expand(target.Value)
			host, _ = im.expand(published.Value)
		}
		c, err := strconv.Atoi(container)
		if err != nil {
			im.ask(name, "The published port on line %d cannot be read. Which port does the service listen on?", item.Line)
			continue
		}
		h, _ := strconv.Atoi(host)
		im.ports = append(im.ports, published{name, h, c})
	}
}

// listensOn is the one port the Compose file names for a service, or 0.
func (im *importer) listensOn(name string, svc fields) int {
	found := map[int]bool{}
	for _, p := range im.ports {
		if p.component == name {
			found[p.container] = true
		}
	}
	for _, p := range list(svc["expose"]) {
		if n, err := strconv.Atoi(strings.TrimSuffix(p, "/tcp")); err == nil {
			found[n] = true
		}
	}
	if len(found) != 1 {
		return 0
	}
	return slices.Collect(maps.Keys(found))[0]
}

var secretWord = regexp.MustCompile(`(?i)pass|secret|token|key`)

// scheme, port, path
var localURLRE = regexp.MustCompile(`(https?)://(?:[a-z0-9.-]*\.?localhost|127\.0\.0\.1|0\.0\.0\.0|\[::1\])(?::([^\s"'|;&)/?]*))?(/[^\s"'|;&)]*)?`)

func (im *importer) setHealth(d *core.Descriptor, svc fields) {
	if d.Kind == core.KindJob {
		return
	}
	port := im.listensOn(d.Component, svc)
	check := mapping(svc["healthcheck"])
	testNode := check["test"]
	test := strings.Join(append(list(testNode), testNode.Value), " ")
	test = im.mark(test)
	// A variable or a command in the path cannot be known, one for the port can.
	if m := localURLRE.FindStringSubmatch(test); m != nil && !strings.Contains(m[2], "(") && !strings.ContainsAny(m[3], "$\x00") {
		h := &core.Health{HTTP: cmp.Or(m[3], "/"), Port: 80, Timeout: core.Duration(max(time.Minute, patience(check)))}
		if m[1] == "https" {
			h.Port = 443
			im.ask(d.Component, "The health check uses HTTPS, but bento asks over HTTP. Which port answers HTTP?")
		}
		if m[2] != "" {
			var err error
			if h.Port, err = strconv.Atoi(m[2]); err != nil {
				h.Port = port
			}
		}
		if h.Port == 0 {
			im.ask(d.Component, "The health check asks for %s on a port that comes from a variable. Which port is it?", h.HTTP)
			return
		}
		d.Health = h
		return
	}
	if port != 0 {
		d.Health = &core.Health{Port: port}
	}
	switch {
	case strings.TrimSpace(test) != "" && !strings.HasPrefix(strings.TrimSpace(test), "NONE"):
		im.ask(d.Component, "The health check runs a command inside the container, which bento does not do. Which HTTP path or port shows that the service is ready?")
	case port == 0:
		im.ask(d.Component, "The Compose file names neither a health check nor one port. Without health the service counts as ready as soon as it runs. Which path or port should be checked?")
	}
}

// patience is how long Compose would wait before it calls a service unhealthy.
func patience(check fields) time.Duration {
	get := func(key string, def time.Duration) time.Duration {
		n := check[key]
		if v, err := time.ParseDuration(n.Value); err == nil {
			return v
		}
		return def
	}
	retriesNode := check["retries"]
	retries, err := strconv.Atoi(retriesNode.Value)
	if err != nil {
		retries = 3
	}
	return get("start_period", 0) + time.Duration(retries)*get("interval", 30*time.Second)
}

type mount struct {
	source, target string
	bind, tmpfs    bool
}

func (im *importer) mounts(n yaml.Node) []mount {
	var out []mount
	for _, item := range deref(n).Content {
		if item.Kind != yaml.ScalarNode {
			f := mapping(*item)
			kind, source, target := f["type"], f["source"], f["target"]
			out = append(out, mount{source.Value, target.Value, kind.Value == "bind", kind.Value == "tmpfs"})
			continue
		}
		v, _ := im.expand(item.Value)
		parts := strings.Split(v, ":")
		if len(parts) == 1 {
			out = append(out, mount{target: parts[0]})
			continue
		}
		out = append(out, mount{source: parts[0], target: parts[1], bind: strings.HasPrefix(parts[0], ".") || strings.HasPrefix(parts[0], "/") || strings.HasPrefix(parts[0], "~")})
	}
	return out
}

func (im *importer) setMounts(d *core.Descriptor, svc fields) {
	tmpfs := svc["tmpfs"]
	paths := list(tmpfs)
	if tmpfs.Kind == yaml.ScalarNode {
		paths = append(paths, tmpfs.Value)
	}
	for _, m := range im.mounts(svc["volumes"]) {
		switch {
		case m.tmpfs:
			paths = append(paths, m.target)
		case im.isNginxConf(d.Component, m):
			// gateway reads it
		case m.bind:
			im.ask(d.Component, "%s is mounted at %s. An environment has no access to files of the host; they have to be part of the image.", m.source, m.target)
		default:
			im.ask(d.Component, "The volume at %s is not carried over. If the service only needs a place to write, add it under writable; it is empty after each start.", m.target)
		}
	}
	for _, p := range paths {
		p, _, _ = strings.Cut(p, ":")
		if p != "/tmp" && !slices.Contains(d.Writable, p) {
			d.Writable = append(d.Writable, p)
		}
	}
}

func (im *importer) limits(name string, svc fields) config.LimitEntry {
	var l config.LimitEntry
	resources := mapping(mapping(svc["deploy"])["resources"])
	limits, reservations := mapping(resources["limits"]), mapping(resources["reservations"])
	size := func(target *config.Bytes, nodes ...yaml.Node) {
		for _, n := range nodes {
			v, unresolved := im.expand(n.Value)
			if v == "" && len(unresolved) == 0 {
				continue
			}
			b, err := config.ParseBytes(v)
			if err != nil {
				im.ask(name, "The memory limit %q cannot be read. How much memory should the service get?", n.Value)
				continue
			}
			*target = b
			return
		}
	}
	size(&l.Memory, limits["memory"], svc["mem_limit"])
	size(&l.Reserve, reservations["memory"], svc["mem_reservation"])
	number := func(what string, nodes ...yaml.Node) float64 {
		for _, n := range nodes {
			v, unresolved := im.expand(n.Value)
			if v == "" && len(unresolved) == 0 {
				continue
			}
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				im.ask(name, "The %s limit %q cannot be read. How much should the service get?", what, n.Value)
				continue
			}
			return f
		}
		return 0
	}
	l.CPUs = number("CPU", limits["cpus"], svc["cpus"])
	l.PIDs = max(0, int(number("process", limits["pids"], svc["pids_limit"]))) // -1 is no limit
	for _, n := range []yaml.Node{mapping(svc["deploy"])["replicas"], svc["scale"]} {
		if n.Value != "" && n.Value != "1" {
			im.ask(name, "The service runs %s times. An environment starts it once; is that enough?", n.Value)
		}
	}
	return l
}

// leftovers asks about every field that was not used.
func (im *importer) leftovers(name string, svc fields, used map[string]bool) {
	for _, key := range slices.Sorted(maps.Keys(svc)) {
		switch {
		case used[key] || strings.HasPrefix(key, "x-"):
		case forbidden[key]:
			im.ask(name, "The service sets %s, which the sandbox does not allow. Can it run without?", key)
		case !harmless[key]:
			im.ask(name, "The import does not carry over %s. Does the service depend on it?", key)
		}
	}
	for network, n := range mapping(svc["networks"]) {
		if aliases := list(mapping(n)["aliases"]); len(aliases) > 0 {
			im.ask(name, "The service is also reached as %s on the network %s. In an environment it only has the name %s.", strings.Join(aliases, ", "), network, name)
		}
	}
	files := svc["env_file"]
	if files.Kind != 0 {
		names := list(files)
		if files.Kind == yaml.ScalarNode {
			names = []string{files.Value}
		}
		im.ask(name, "Variables from %s are not in the draft, because such files often hold secrets. Add the ones the service needs.", cmp.Or(strings.Join(names, ", "), "env_file"))
	}
}

// mapping reads a mapping and applies its merge keys. Anything else is empty.
func mapping(n yaml.Node) fields {
	var f fields
	if n.Kind == yaml.MappingNode || n.Kind == yaml.AliasNode {
		if n.Decode(&f) != nil {
			return nil
		}
	}
	return f
}

// deref returns what an alias points at, or n itself.
func deref(n yaml.Node) yaml.Node {
	if n.Kind == yaml.AliasNode {
		return *n.Alias
	}
	return n
}

// list reads the scalars of a sequence. Anything else is empty.
func list(n yaml.Node) []string {
	n = deref(n)
	var out []string
	if n.Kind == yaml.SequenceNode {
		for _, item := range n.Content {
			if item.Kind == yaml.ScalarNode {
				out = append(out, item.Value)
			}
		}
	}
	return out
}

func (im *importer) environment(svc fields) map[string]string {
	out := map[string]string{}
	n := svc["environment"]
	for _, item := range list(n) {
		k, v, ok := strings.Cut(item, "=")
		if !ok {
			v = "${" + k + "}"
		}
		out[k] = v
	}
	for k, v := range mapping(n) {
		if v.Tag == "!!null" {
			v.Value = "${" + k + "}"
		}
		out[k] = v.Value
	}
	return out
}

var interpolationRE = regexp.MustCompile(`\$(?:([A-Za-z_][A-Za-z0-9_]*)|\{([A-Za-z_][A-Za-z0-9_]*)(?:(:?[-?+])([^{}]*))?\})`)

// expand applies the defaults of ${NAME:-default}. unresolved names the
// variables that only the machine knows; they are empty in the result.
func (im *importer) expand(s string) (out string, unresolved []string) {
	out = im.mark(s)
	unresolved = marked(out)
	return markRE.ReplaceAllString(out, ""), unresolved
}

var markRE = regexp.MustCompile("\x00([^\x00]*)\x00")

// marked lists the variables of the machine that a value still depends on.
func marked(s string) []string {
	var names []string
	for _, m := range markRE.FindAllStringSubmatch(s, -1) {
		names = append(names, m[1])
	}
	return names
}

// mark is expand, but keeps an unresolved variable recognisable. Two settings
// that take the same variable therefore still have the same value.
func (im *importer) mark(s string) string {
	const dollar = "\x01"
	s = strings.ReplaceAll(s, "$$", dollar)
	for interpolationRE.MatchString(s) { // a default may hold another variable
		s = interpolationRE.ReplaceAllStringFunc(s, interpolate)
	}
	return strings.ReplaceAll(s, dollar, "$")
}

func interpolate(m string) string {
	g := interpolationRE.FindStringSubmatch(m)
	if strings.HasSuffix(g[3], "-") {
		return g[4]
	}
	if strings.HasSuffix(g[3], "+") {
		return ""
	}
	return "\x00" + cmp.Or(g[1], g[2]) + "\x00"
}

package importer

import (
	"cmp"
	"maps"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"bento/internal/catalog"
	"bento/internal/core"
)

var (
	// scheme, user info, host, port, path, query
	urlRE       = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*)://(?:([^/@\s"',]*)@)?([A-Za-z0-9._-]+)(?::(\d+))?(/[^?\s"',]*)?(\?[^\s"',]*)?`)
	hostPortRE  = regexp.MustCompile(`(^|[,\s])([A-Za-z0-9._-]+):(\d+)`)
	secretKey   = regexp.MustCompile(`(?i)(SECRET|PASSWORD|PASSWD|PASSPHRASE|CREDENTIAL)|(^|_)(PASS|PWD|TOKEN|KEY|APIKEY|DSN)$`)
	hostKey     = regexp.MustCompile(`(?i)(^|_)(HOST|HOSTS|HOSTNAME|ADDR|ADDRESS|SERVER|SERVERS|ENDPOINT|UPSTREAM|BROKER|BROKERS|NODES)$`)
	userKey     = regexp.MustCompile(`(?i)(USER|USERNAME|LOGIN)$`)
	nameKey     = regexp.MustCompile(`(?i)(DB|DATABASE|DBNAME|DB_NAME|DATABASE_NAME)$`)
	plainName   = regexp.MustCompile(`(?i)^(DB|DATABASE)_?(NAME|DATABASE)?$`) // names no engine and no other service
	dsnHostRE   = regexp.MustCompile(`(?i)(?:^|[;\s])(?:host|server|data source)\s*=\s*([A-Za-z0-9._-]+)`)
	loginRE     = regexp.MustCompile(`([?&](user|username|password|database)=)([^&]*)`)
	passwordRE  = regexp.MustCompile(`(?i)(?:^|[?&;,\s])[\w.-]*(?:passw(?:or)?d|pwd|secret|token|(?:api|access|account)[_-]?key)\s*=\s*([^&;,\s]+)`)
	databaseRE  = regexp.MustCompile(`[^a-z0-9_]+`)
	plainScheme = map[core.Engine][]string{
		core.EnginePostgres: {"postgres", "postgresql"}, core.EngineMongoDB: {"mongodb"},
		core.EngineClickHouse: {"clickhouse"}, core.EngineRabbitMQ: {"amqp"},
	}
	engineHints = map[core.Engine]*regexp.Regexp{
		core.EnginePostgres: regexp.MustCompile(`(?i)PG|POSTGRES|(^|_)P?SQL_`), core.EngineMongoDB: regexp.MustCompile(`(?i)MONGO`),
		core.EngineClickHouse: regexp.MustCompile(`(?i)CLICKHOUSE|(^|_)CH_`), core.EngineRabbitMQ: regexp.MustCompile(`(?i)RABBIT|AMQP|MQ|BROKER`),
	}
)

// values rewrites the environment of one component.
type values struct {
	im  *importer
	d   *core.Descriptor
	dbs map[string]map[string]bool // dependency -> databases
}

func (im *importer) setEnvironment(d *core.Descriptor, svc fields) {
	v := &values{im: im, d: d, dbs: map[string]map[string]bool{}}
	d.Compose.Environment, d.Config = map[string]string{}, map[string]string{}
	env := im.environment(svc)
	keys := slices.Sorted(maps.Keys(env))
	resolved := map[string]string{}
	for _, key := range keys {
		if slices.Contains(catalog.ReservedVariables, key) {
			im.ask(d.Component, "%s is left out, because bento sets it. Which outside hosts does the service call? List them under egress.", key)
			continue
		}
		resolved[key] = im.mark(env[key])
		v.findHosts(key, resolved[key])
	}
	for _, key := range keys {
		value, ok := resolved[key]
		if !ok {
			continue
		}
		out := v.rewrite(key, value)
		missing := marked(out)
		switch {
		case hasPassword(out), secretKey.MatchString(key) && value != "" && !strings.Contains(out, "{{"):
			v.secret(key, value)
		case len(missing) > 0:
			im.ask(d.Component, "%s comes from the variable %s of the machine and is left out. Which value should it have?", key, strings.Join(missing, ", "))
		case strings.Contains(out, "{{"):
			d.Config[key] = out
		default:
			d.Compose.Environment[key] = out
		}
	}
	v.needs(svc)
}

func hasPassword(value string) bool {
	for _, m := range urlRE.FindAllStringSubmatch(value, -1) {
		if _, password, ok := strings.Cut(m[2], ":"); ok && password != "" {
			return true
		}
	}
	return slices.ContainsFunc(passwordRE.FindAllStringSubmatch(value, -1), func(m []string) bool { return !strings.HasPrefix(m[1], "{{") })
}

// secret replaces a value with a reference to a named secret.
func (v *values) secret(key, value string) {
	name := strings.ToLower(strings.ReplaceAll(key, "_", "-"))
	if old, taken := v.im.secrets[name]; taken && old != value {
		name = v.d.Component + "-" + name
	}
	v.im.secrets[name] = value
	v.d.Config[key] = "{{ secret." + name + " }}"
	v.im.ask(v.d.Component, "%s looks like a secret, so its value is not in the draft. Set it with: bento secret set %s, and grant it to %s.", key, name, v.d.Component)
}

func (v *values) isServer(host string) bool { return v.im.servers[host] != nil }

func (v *values) isComponent(host string) bool {
	_, ok := v.im.services[host]
	return ok && !v.isServer(host) && !v.im.jobs[host]
}

// need records that the component uses a server, and returns the name of the
// database in the draft, or "" when it is not known.
func (v *values) need(dep, database string) string {
	if v.dbs[dep] == nil {
		v.dbs[dep] = map[string]bool{}
	}
	if database == "" || len(marked(database)) > 0 || v.im.servers[dep].engine == core.EngineRabbitMQ {
		return ""
	}
	name := strings.Trim(databaseRE.ReplaceAllString(strings.ToLower(database), "_"), "_")
	if name == "" || name[0] < 'a' {
		name = "db_" + name
	}
	if name != database {
		v.im.ask(v.d.Component, "The database %q of %s is called %q in the draft; the real name is generated per environment anyway. Does the service use the old name anywhere outside its settings?", database, dep, name)
	}
	v.dbs[dep][name] = true
	return name
}

// findHosts records the servers a value names, before other values are matched
// against those servers' logins.
func (v *values) findHosts(key, value string) {
	for _, m := range urlRE.FindAllStringSubmatch(value, -1) {
		if h := v.im.resolveName(m[3]); v.isServer(h) {
			v.need(h, "")
		}
	}
	for _, m := range hostPortRE.FindAllStringSubmatch(value, -1) {
		if h := v.im.resolveName(m[2]); v.isServer(h) {
			v.need(h, "")
		}
	}
	for _, m := range dsnHostRE.FindAllStringSubmatch(value, -1) {
		if h := v.im.resolveName(m[1]); v.isServer(h) {
			v.need(h, "")
			v.im.ask(v.d.Component, "%s is a connection string for %s, whose login and databases differ per environment. Can it be written with {{ %s.user }}, {{ %s.password }} and {{ %s.<database>.name }}?", key, h, h, h, h)
		}
	}
	if h := v.im.resolveName(value); hostKey.MatchString(key) && v.isServer(h) {
		v.need(h, "")
	}
}

func (v *values) rewrite(key, value string) string {
	if urlRE.MatchString(value) {
		return urlRE.ReplaceAllStringFunc(value, func(u string) string { return v.url(key, value, u) })
	}
	if out := hostPortRE.ReplaceAllStringFunc(value, func(s string) string {
		m := hostPortRE.FindStringSubmatch(s)
		if h := v.im.resolveName(m[2]); v.isComponent(h) {
			return m[1] + v.serviceHost(h) + ":" + m[3]
		} else if h != m[2] {
			return m[1] + h + ":" + m[3]
		}
		return s
	}); out != value {
		return out
	}
	if h := v.im.resolveName(value); hostKey.MatchString(key) && v.isComponent(h) {
		return v.serviceHost(h)
	} else if hostKey.MatchString(key) && v.isServer(h) {
		return h
	}
	return v.login(key, value)
}

func (v *values) serviceHost(name string) string {
	if name != v.d.Component && !slices.Contains(v.d.Needs.Services, name) {
		v.d.Needs.Services = append(v.d.Needs.Services, name)
	}
	return "{{ services." + name + ".host }}"
}

func (v *values) url(key, value, u string) string {
	m := urlRE.FindStringSubmatch(u)
	scheme, user, host, port, dbPath, query := m[1], m[2], v.im.resolveName(m[3]), m[4], m[5], m[6]
	switch {
	case v.isServer(host):
		return v.serverURL(key, value, u, scheme, user, host, port, dbPath, query)
	case v.isComponent(host):
		out := scheme + "://"
		if user != "" {
			out += user + "@"
			if strings.Contains(user, ":") {
				return u // the value becomes a secret as a whole
			}
		}
		out += v.serviceHost(host)
		if port != "" {
			out += ":" + port
		}
		return out + dbPath + query
	case host == "localhost" || strings.HasSuffix(host, ".localhost") || host == "127.0.0.1" || host == "0.0.0.0" || host == "host.docker.internal":
		n, _ := strconv.Atoi(port)
		if i := slices.IndexFunc(v.im.ports, func(p published) bool { return p.host == n && n != 0 }); i >= 0 {
			v.im.ask(v.d.Component, "%s points at port %d of the machine, where %s is published. Does it mean the public address ({{ expose.<name>.url }}) or the service itself ({{ services.%s.host }})?", key, n, v.im.ports[i].component, v.im.ports[i].component)
		} else {
			v.im.ask(v.d.Component, "%s points at %s, which inside an environment is the container itself. What should it be?", key, net.JoinHostPort(host, cmp.Or(port, "80")))
		}
	default:
		if strings.Contains(host, ".") {
			v.im.ask(v.d.Component, "%s names the outside host %s. If the service calls it, add it under egress; everything else is refused.", key, host)
		} else {
			v.im.ask(v.d.Component, "%s names the host %s, which is not in the Compose file. What is it?", key, host)
		}
	}
	return u
}

// serverURL uses the generated URL where the original is a plain one, and
// otherwise keeps the original's form and replaces only login and database.
func (v *values) serverURL(key, whole, u, scheme, user, host, port, dbPath, query string) string {
	s := v.im.servers[host]
	database, rest, _ := strings.Cut(strings.TrimPrefix(dbPath, "/"), "/")
	plain := slices.Contains(plainScheme[s.engine], scheme) && u == whole && user != ""
	if s.engine == core.EngineRabbitMQ {
		if plain {
			if query != "" {
				v.im.ask(v.d.Component, "%s has the options %s, which the generated URL does not carry. Does the service need them?", key, options(query))
			}
			return "{{ " + host + ".url }}"
		}
		if user == "" {
			return scheme + "://" + hostPort(host, port) + dbPath + query
		}
		v.im.ask(v.d.Component, "%s is not a plain amqp URL. The draft keeps its form with a generated login; the virtual host differs per environment. Is that enough?", key)
		return scheme + "://{{ " + host + ".user }}:{{ " + host + ".password }}@" + hostPort(host, port) + dbPath + query
	}
	query, named := v.query(host, query)
	if database = cmp.Or(database, named); database == "" {
		if database = s.database; database != "" && len(marked(database)) == 0 && plain {
			v.im.ask(v.d.Component, "%s names no database. The draft uses %q, the one %s creates. Is that right?", key, database, host)
		}
	}
	name := v.need(host, database)
	if name == "" {
		v.im.ask(v.d.Component, "%s points at %s without a database the draft could name. Which one is it?", key, host)
		if user != "" {
			user += "@"
		}
		return scheme + "://" + user + hostPort(host, port) + dbPath + query
	}
	if plain && (query == "" || s.engine == core.EngineMongoDB) {
		if query != "" {
			v.im.ask(v.d.Component, "%s has the options %s, which the generated URL does not carry. Does the service need them?", key, options(query))
		}
		return "{{ " + host + "." + name + ".url }}"
	}
	out := scheme + "://"
	if user != "" {
		out += "{{ " + host + ".user }}:{{ " + host + ".password }}@"
	}
	out += hostPort(host, port)
	if strings.Trim(dbPath, "/") != "" {
		out += "/{{ " + host + "." + name + ".name }}"
		if rest != "" {
			out += "/" + rest
		}
	} else {
		out += dbPath
	}
	return out + query
}

// query replaces the login in a query string, and the database of ClickHouse,
// which it also returns as the original has it.
func (v *values) query(host, query string) (out, database string) {
	s := v.im.servers[host]
	out = loginRE.ReplaceAllStringFunc(query, func(p string) string {
		m := loginRE.FindStringSubmatch(p)
		switch name, value := m[2], m[3]; {
		case value == "":
		case name == "password" && value == s.password:
			return m[1] + "{{ " + host + ".password }}"
		case strings.HasPrefix(name, "user") && value == s.user:
			return m[1] + "{{ " + host + ".user }}"
		case name == "database" && s.engine == core.EngineClickHouse:
			if db := v.need(host, value); db != "" {
				database = value
				return m[1] + "{{ " + host + "." + db + ".name }}"
			}
		}
		return p
	})
	return out, database
}

// options lists the names in a query string; a value could be a secret.
func options(query string) string {
	var names []string
	for _, pair := range strings.Split(strings.TrimPrefix(query, "?"), "&") {
		name, _, _ := strings.Cut(pair, "=")
		names = append(names, name)
	}
	return strings.Join(names, ", ")
}

func hostPort(host, port string) string {
	if port == "" {
		return host
	}
	return host + ":" + port
}

// login recognises a user, password or database name that belongs to a server
// this component talks to.
func (v *values) login(key, value string) string {
	if value == "" {
		return value
	}
	var match []string
	kind := func(s *server) string {
		switch {
		case s.password != "" && value == s.password && secretKey.MatchString(key):
			return "password"
		case s.user != "" && value == s.user && userKey.MatchString(key):
			return "user"
		case s.engine != core.EngineRabbitMQ && nameKey.MatchString(key) &&
			(value == s.database || plainName.MatchString(key) || engineHints[s.engine].MatchString(key)):
			return "database"
		}
		return ""
	}
	for _, dep := range slices.Sorted(maps.Keys(v.dbs)) {
		if kind(v.im.servers[dep]) != "" {
			match = append(match, dep)
		}
	}
	if len(match) > 1 {
		if same := slices.DeleteFunc(slices.Clone(match), func(dep string) bool { return v.im.servers[dep].database != value }); len(same) == 1 {
			match = same
		}
	}
	if len(match) > 1 {
		hinted := slices.DeleteFunc(slices.Clone(match), func(dep string) bool { return !engineHints[v.im.servers[dep].engine].MatchString(key) })
		if len(hinted) != 1 {
			v.im.ask(v.d.Component, "%s could belong to %s. Which one?", key, strings.Join(match, " or "))
			return value
		}
		match = hinted
	}
	if len(match) == 0 {
		for _, dep := range slices.Sorted(maps.Keys(v.dbs)) {
			if nameKey.MatchString(key) && v.im.servers[dep].engine != core.EngineRabbitMQ {
				v.im.ask(v.d.Component, "%s looks like the name of a database. If it is one of %s, move it to config as {{ %s.<database>.name }}.", key, dep, dep)
			}
		}
		return value
	}
	dep := match[0]
	switch k := kind(v.im.servers[dep]); k {
	case "database":
		name := v.need(dep, value)
		if name == "" {
			return value
		}
		return "{{ " + dep + "." + name + ".name }}"
	default:
		return "{{ " + dep + "." + k + " }}"
	}
}

// needs writes down the servers and asks where the database is unknown.
func (v *values) needs(svc fields) {
	name := v.d.Component
	for on := range v.im.dependsOn(svc) {
		if v.isServer(on) && v.dbs[on] == nil {
			v.need(on, "")
			v.im.ask(name, "The service depends on %s, but no setting names it. How does the service find it? If it has the address in a file or in its code, move it to config.", on)
		}
	}
	for _, dep := range slices.Sorted(maps.Keys(v.dbs)) {
		s := v.im.servers[dep]
		if len(v.dbs[dep]) == 0 && s.engine != core.EngineRabbitMQ {
			if s.database == "" || len(marked(s.database)) > 0 {
				v.im.ask(name, "Which database of %s does the service use? List it under needs.%s.databases.", dep, dep)
			} else if db := v.need(dep, s.database); db != "" {
				v.im.ask(name, "The draft gives the service the database %q of %s, the one the server creates. Is that right?", db, dep)
			}
		}
		if v.d.Needs.Dependencies == nil {
			v.d.Needs.Dependencies = map[string]core.DependencyNeed{}
		}
		v.d.Needs.Dependencies[dep] = core.DependencyNeed{Databases: slices.Sorted(maps.Keys(v.dbs[dep]))}
	}
	slices.Sort(v.d.Needs.Services)
}

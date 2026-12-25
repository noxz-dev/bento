package render

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"bento/internal/catalog"
	"bento/internal/config"
	"bento/internal/core"
)

type (
	m = map[string]any
	// variable is written as ${name}. Every other string of the file is escaped,
	// so no text from a descriptor can refer to a variable.
	variable string
)

// project collects the parts of one Compose file.
type project struct {
	cfg      *config.Config
	labels   map[string]string // on every container
	services m
	volumes  m
	networks m
	values   core.Values
	owner    map[string]string // compose variable -> "service NAME"
	entries  []core.ProjectEntry
	running  map[string]bool // components that are services of this project
	// The rest is empty on a server.
	built   map[string]bool   // components with an image that no registry has
	carrier map[string]string // name -> the service that answers in its place
}

func newProject(cfg *config.Config, env core.EnvID, envName string) *project {
	return &project{
		cfg:      cfg,
		labels:   map[string]string{"bento.prefix": prefix(cfg), "bento.env": string(env), "bento.name": envName},
		services: m{}, volumes: m{}, networks: m{}, values: core.Values{}, owner: map[string]string{}, running: map[string]bool{},
		carrier: map[string]string{},
	}
}

func prefix(cfg *config.Config) string {
	if cfg.Prefix == "" {
		return core.DefaultEnvPrefix
	}
	return cfg.Prefix
}

func invalid(component, format string, a ...any) *core.Error {
	e := core.Errorf(core.ReasonCatalogInvalid, format, a...)
	e.Component = component
	if component != "" {
		e.Message = component + ": " + e.Message
	}
	return e
}

type container struct {
	name         string
	commit       core.Commit
	image        string
	limit        core.Limit
	pids         int
	capabilities []string
	writable     []string
	writableRoot bool
	trusted      bool // not run in the optional sandbox runtime
	job          bool
	fields       m // added as they are
	values       map[string]core.Value
}

// unusedLabels are the labels only the runner sets, on some containers. An image
// can bring labels of its own, and those of the file win over them, so the file
// names every one. Empty means absent.
var unusedLabels = []string{"bento.host", "bento.run", "bento.helper", "bento.timeout", "bento.revision"}

// add writes one hardened container. Every container goes through here.
func (p *project) add(c container) error {
	labels := m{"bento.component": c.name, "bento.commit": string(c.commit)}
	for _, k := range unusedLabels {
		labels[k] = ""
	}
	for k, v := range p.labels {
		labels[k] = v
	}
	tmpfs := []string{"/tmp:mode=1777"}
	for _, w := range c.writable {
		if mount := w + ":mode=1777"; !slices.Contains(tmpfs, mount) {
			tmpfs = append(tmpfs, mount)
		}
	}
	s := m{
		"image":           c.image,
		"init":            true,
		"restart":         "unless-stopped",
		"labels":          labels,
		"cap_drop":        []string{"ALL"},
		"security_opt":    []string{"no-new-privileges:true"},
		"read_only":       !c.writableRoot,
		"tmpfs":           tmpfs,
		"mem_limit":       c.limit.Memory,
		"mem_reservation": c.limit.Reserve,
		"cpus":            c.limit.CPUs,
		"pids_limit":      c.pids,
		"logging":         m{"driver": "json-file", "options": m{"max-size": "10m", "max-file": "3"}},
		"oom_score_adj":   500,
	}
	if caps := slices.Sorted(slices.Values(c.capabilities)); len(caps) > 0 {
		if slices.Contains(caps, "SETUID") && !slices.Contains(caps, "KILL") {
			// The init process stays root. Without this it cannot pass a stop on to a
			// program that switched its user, and a database would be cut off.
			caps = append(caps, "KILL")
			slices.Sort(caps)
		}
		s["cap_add"] = caps
	}
	if p.cfg.SandboxRuntime != "" && !c.trusted {
		s["runtime"] = p.cfg.SandboxRuntime
	}
	if c.job {
		s["profiles"] = []string{"job"}
		s["restart"] = "no"
	}
	maps.Copy(s, c.fields)

	environment := m{}
	for _, name := range slices.Sorted(maps.Keys(c.values)) {
		v := core.ComposeVar(c.name, name)
		if other, taken := p.owner[v]; taken {
			return invalid(c.name, "the variable %s collides with %s; rename one", name, other)
		}
		p.owner[v] = c.name + " " + name
		environment[name] = variable(v)
	}
	if len(environment) > 0 {
		s["environment"] = environment
	}
	p.services[c.name] = s
	p.values[c.name] = c.values
	return nil
}

func (p *project) marshal(name string) ([]byte, error) {
	doc := &yaml.Node{Kind: yaml.MappingNode}
	for _, part := range []struct {
		key   string
		value any
	}{{"name", name}, {"services", p.services}, {"networks", p.networks}, {"volumes", p.volumes}} {
		if section, ok := part.value.(m); ok && len(section) == 0 {
			continue
		}
		var n yaml.Node
		if err := n.Encode(part.value); err != nil {
			return nil, core.Wrap(core.ReasonInternal, err, "cannot write the Compose file")
		}
		doc.Content = append(doc.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: part.key}, &n)
	}
	escape(doc)
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, core.Wrap(core.ReasonInternal, err, "cannot write the Compose file")
	}
	return buf.Bytes(), nil
}

const variableTag = "!variable"

// MarshalYAML marks the node, so escape can tell a reference from text.
func (v variable) MarshalYAML() (any, error) {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: variableTag, Value: string(v)}, nil
}

func escape(n *yaml.Node) {
	if n.Kind == yaml.ScalarNode {
		if n.Tag == variableTag {
			n.Tag, n.Value = "", "${"+n.Value+"}"
		} else {
			n.Value = strings.ReplaceAll(n.Value, "$", "$$")
		}
	}
	for _, c := range n.Content {
		escape(c)
	}
}

func valueHash(values map[string]core.Value) string {
	h := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(values)) {
		// The lengths keep "a"+"bc" apart from "ab"+"c".
		for _, s := range []string{name, values[name].V} {
			h.Write([]byte(strconv.Itoa(len(s)) + ":" + s))
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// componentFields are the fields a descriptor's compose block may set.
func componentFields(d core.Descriptor) m {
	f := m{}
	if d.Compose.Command != nil {
		f["command"] = d.Compose.Command
	}
	if d.Compose.Entrypoint != nil {
		f["entrypoint"] = d.Compose.Entrypoint
	}
	if d.Compose.WorkingDir != "" {
		f["working_dir"] = d.Compose.WorkingDir
	}
	if d.Compose.User != "" {
		f["user"] = d.Compose.User
	}
	if d.Compose.StopGrace != 0 {
		f["stop_grace_period"] = d.Compose.StopGrace.D().String()
	}
	return f
}

// component adds a service or job of the catalog. values are its final values.
func (p *project) component(name string, d core.Descriptor, commit core.Commit, digest core.Digest, network any, values map[string]core.Value) error {
	c := container{
		name: name, commit: commit, limit: p.cfg.Limit(name), pids: p.cfg.PIDs(name),
		capabilities: d.Capabilities, writable: d.Writable, writableRoot: d.WritableRoot,
		job: d.Kind == core.KindJob, fields: componentFields(d), values: values,
	}
	entry := core.ProjectEntry{Service: name, Kind: d.Kind, Commit: commit, Health: d.Health}
	image := d.Image
	if d.Nginx != "" {
		image = withoutTag(p.cfg.Nginx)
		p.nginx(&c, &entry, d)
	}
	if !strings.HasPrefix(string(digest), "sha256:") {
		return &core.Error{Reason: core.ReasonImageTimeout, Component: name, Message: name + ": the image has not been resolved to a digest"}
	}
	c.image = image + "@" + string(digest)
	if p.built[name] {
		c.image = string(digest)
	}
	c.fields["networks"] = network
	if c.job {
		volume := "report_" + name
		p.volumes[volume] = m{}
		c.fields["volumes"] = []any{m{"type": "volume", "source": volume, "target": ReportDir}}
	}
	p.entries = append(p.entries, entry)
	return p.add(c)
}

func withoutTag(image string) string {
	if at := strings.IndexByte(image, '@'); at >= 0 {
		image = image[:at]
	}
	if i := strings.LastIndexByte(image, ':'); i > strings.LastIndexByte(image, '/') {
		return image[:i]
	}
	return image
}

const (
	nginxDir = "/run/bento-nginx"
	nginxUID = "101:101" // the nginx user of the official images
)

// nginx turns a component that is only a config file into a running nginx. It
// runs without root, so it needs no capability to switch users.
func (p *project) nginx(c *container, entry *core.ProjectEntry, d core.Descriptor) {
	conf, daemon := nginxConf(d.NginxConf)
	c.values[catalog.NginxConfVar] = core.Value{V: conf}
	c.writable = append([]string{"/run", "/var/cache/nginx"}, c.writable...)
	if _, set := c.fields["user"]; !set {
		c.fields["user"] = nginxUID
	}
	prepare := "set -e; mkdir -p " + nginxDir + "; cp -r /etc/nginx/. " + nginxDir + "/; " +
		`printf '%s\n' "$` + catalog.NginxConfVar + `" > ` + nginxDir + "/nginx.conf; "
	run := "exec nginx -c " + nginxDir + "/nginx.conf"
	if !daemon {
		run += " -g 'daemon off;'"
	}
	// An empty entrypoint clears the image's own, so command is complete in itself.
	c.fields["entrypoint"] = []string{}
	c.fields["command"] = []string{"/bin/sh", "-c", prepare + run}

	behind := p.behindNginx(d)
	entry.Precheck = []string{"/bin/sh", "-c", prepare + precheck(behind)}
	entry.Reload = []string{"nginx", "-c", nginxDir + "/nginx.conf", "-s", "reload"}
	for _, name := range behind {
		if to := cmp.Or(p.carrier[name], name); !slices.Contains(entry.ReloadAfter, to) {
			entry.ReloadAfter = append(entry.ReloadAfter, to)
		}
	}
}

// precheck tests the config. nginx looks up every upstream while it reads the
// config, so a service that has not started yet is not held against it.
func precheck(services []string) string {
	test := "out=$(nginx -t -c " + nginxDir + "/nginx.conf 2>&1) && exit 0; printf '%s\\n' \"$out\" >&2; "
	var known []string
	for _, s := range services {
		known = append(known, `*'host not found in upstream "`+s+`'['":/']*`)
	}
	if len(known) > 0 {
		test += "case \"$out\" in " + strings.Join(known, "|") + ") exit 0;; esac; "
	}
	return test + "exit 1"
}

// behindNginx lists the services whose addresses nginx looks up when it starts.
func (p *project) behindNginx(d core.Descriptor) []string {
	names := map[string]bool{}
	for _, s := range d.Needs.Services {
		names[s] = true
	}
	ds, _ := catalog.ParseNginx(d.NginxConf)
	for _, u := range catalog.NginxUpstreams(ds) {
		names[u.Host] = true
	}
	maps.DeleteFunc(names, func(n string, _ bool) bool { return !p.running[n] && p.carrier[n] == "" })
	return slices.Sorted(maps.Keys(names))
}

// nginxConf wraps a config that holds only server blocks. daemon reports
// whether it already says how to run, which nginx accepts only once.
func nginxConf(conf string) (full string, daemon bool) {
	ds, _ := catalog.ParseNginx(conf)
	for _, d := range ds {
		switch d.Name {
		case "daemon":
			daemon = true
		case "http", "events", "stream", "mail":
			full = conf
		}
	}
	if full == "" {
		full = "events {}\nhttp {\ninclude mime.types;\ndefault_type application/octet-stream;\n" + conf + "\n}\n"
	}
	return full, daemon
}

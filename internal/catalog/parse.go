// Package catalog reads component descriptors and the platform's central
// catalog, checks them, and finds the descriptor that applies at a commit.
package catalog

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"bento/internal/core"
)

const (
	defaultHealthTimeout = core.Duration(60 * time.Second)
	defaultJobTimeout    = core.Duration(10 * time.Minute)
	defaultNginxPort     = 8080

	RerunOnImageChange = "on-image-change"
	RerunAlways        = "always"
)

// weakening lists the Compose fields that would open the sandbox. They get their
// own reason code, so an attempt is not mistaken for a typing error.
var weakening = map[string]bool{}

func init() {
	for _, f := range strings.Fields(`
		blkio_config cap_add cap_drop cgroup cgroup_parent configs cpu_count cpu_percent cpu_period cpu_quota
		cpu_rt_period cpu_rt_runtime cpu_shares cpus cpuset credential_spec deploy device_cgroup_rules devices
		dns dns_opt dns_search env_file extends external_links extra_hosts gpus group_add ipc isolation label_file
		labels links logging mem_limit mem_reservation mem_swappiness memswap_limit network_mode networks
		oom_kill_disable oom_score_adj pid pids_limit ports post_start pre_stop privileged provider read_only
		runtime secrets security_opt shm_size storage_opt sysctls tmpfs ulimits use_api_socket userns_mode uts
		volumes volumes_from`) {
		weakening[f] = true
	}
}

// ParseDescriptor reads one descriptor file. name is the file name without its
// extension; it is the component's name.
func ParseDescriptor(name string, raw []byte) (core.Descriptor, error) {
	d, err := parseBare(name, raw)
	if err != nil {
		return d, err
	}
	return WithDefaults(d), nil
}

// parseBare leaves the defaults out, so the loader can derive them from the nginx config.
func parseBare(name string, raw []byte) (core.Descriptor, error) {
	node, err := document(raw)
	if err != nil {
		return core.Descriptor{}, invalid(name, "%v", err)
	}
	return decodeDescriptor(name, node)
}

func document(raw []byte) (*yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("the file is empty")
		}
		return nil, err
	}
	var more yaml.Node
	if err := dec.Decode(&more); !errors.Is(err, io.EOF) {
		return nil, errors.New("the file holds more than one YAML document")
	}
	return doc.Content[0], nil
}

func invalid(component, format string, a ...any) *core.Error {
	e := core.Errorf(core.ReasonCatalogInvalid, format, a...)
	e.Component = component
	if component != "" {
		e.Message = component + ": " + e.Message
	}
	return e
}

func violation(component, format string, a ...any) *core.Error {
	e := invalid(component, format, a...)
	e.Reason = core.ReasonSandboxViolation
	return e
}

func decodeDescriptor(name string, node *yaml.Node) (core.Descriptor, error) {
	var d core.Descriptor
	if err := resolveAliases(node); err != nil {
		return d, invalid(name, "%v", err)
	}
	if err := normalizeDescriptor(name, node); err != nil {
		return d, err
	}
	if err := checkFields(node, reflect.TypeFor[core.Descriptor](), ""); err != nil {
		return d, invalid(name, "%v", err)
	}
	if err := node.Decode(&d); err != nil {
		return d, invalid(name, "%v", err)
	}
	if d.Component == "" {
		d.Component = name
	}
	if d.Component != name {
		return d, invalid(name, "component is %q, but the file is named %q; use one name", d.Component, name)
	}
	return d, nil
}

// normalizeDescriptor rewrites the short forms people write into the shape of
// core.Descriptor.
func normalizeDescriptor(name string, node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return invalid(name, "line %d: want a mapping of descriptor fields", node.Line)
	}
	var err error
	if c := child(node, "compose"); c != nil {
		err = normalizeCompose(name, c)
	}
	if n := child(node, "needs"); err == nil && n != nil {
		err = normalizeNeeds(name, n)
	}
	if n := child(node, "egress"); err == nil && n != nil {
		err = normalizeEgress(name, n)
	}
	if n := child(node, "config"); err == nil && n != nil {
		err = noNulls(name, "config", n)
	}
	return err
}

func normalizeCompose(name string, c *yaml.Node) error {
	if c.Kind != yaml.MappingNode {
		return invalid(name, "line %d: compose must be a mapping", c.Line)
	}
	for i := 0; i+1 < len(c.Content); i += 2 {
		key, val := c.Content[i], c.Content[i+1]
		switch key.Value {
		case "command", "entrypoint":
			if val.Kind == yaml.ScalarNode {
				words, err := SplitCommand(val.Value)
				if err != nil {
					return invalid(name, "line %d: compose.%s: %v", val.Line, key.Value, err)
				}
				c.Content[i+1] = stringSeq(words, val.Line)
			}
		case "environment":
			if val.Kind == yaml.SequenceNode {
				m := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Line: val.Line}
				for _, item := range val.Content {
					k, v, ok := strings.Cut(item.Value, "=")
					if !ok {
						return invalid(name, "line %d: compose.environment: %s has no value", item.Line, item.Value)
					}
					m.Content = append(m.Content, stringNode(k, item.Line), stringNode(v, item.Line))
				}
				c.Content[i+1], val = m, m
			}
			if err := noNulls(name, "compose.environment", val); err != nil {
				return err
			}
		case "working_dir", "user", "stop_grace_period":
		default:
			if weakening[key.Value] {
				return violation(name, "line %d: compose.%s is not allowed in the sandbox", key.Line, key.Value)
			}
			return invalid(name, "line %d: compose.%s is not a supported field; use command, entrypoint, working_dir, user, stop_grace_period or environment", key.Line, key.Value)
		}
	}
	return nil
}

func noNulls(name, field string, m *yaml.Node) error {
	for i := 0; m.Kind == yaml.MappingNode && i+1 < len(m.Content); i += 2 {
		if v := m.Content[i+1]; v.Kind != yaml.ScalarNode || v.Tag == "!!null" {
			return invalid(name, "line %d: %s.%s needs a plain value; use \"\" for an empty one", v.Line, field, m.Content[i].Value)
		}
	}
	return nil
}

func normalizeNeeds(name string, n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return invalid(name, "line %d: needs must be a mapping", n.Line)
	}
	deps := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Line: n.Line}
	var rest []*yaml.Node
	for i := 0; i+1 < len(n.Content); i += 2 {
		key, val := n.Content[i], n.Content[i+1]
		if key.Value == "services" || key.Value == "shared" {
			if val.Kind != yaml.SequenceNode {
				return invalid(name, "line %d: needs.%s must be a list", val.Line, key.Value)
			}
			rest = append(rest, key, val)
			continue
		}
		if val.Tag == "!!null" {
			val = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Line: val.Line}
		}
		if val.Kind != yaml.MappingNode {
			return invalid(name, "line %d: needs.%s must be a mapping such as { databases: [app] }", val.Line, key.Value)
		}
		deps.Content = append(deps.Content, key, val)
	}
	if len(deps.Content) > 0 {
		rest = append(rest, stringNode("dependencies", n.Line), deps)
	}
	n.Content = rest
	return nil
}

// normalizeEgress accepts "host", "host:port" and { host, port, protocol: tcp }.
func normalizeEgress(name string, n *yaml.Node) error {
	if n.Kind != yaml.SequenceNode {
		return invalid(name, "line %d: egress must be a list", n.Line)
	}
	for i, item := range n.Content {
		switch item.Kind {
		case yaml.ScalarNode:
			host, port, hasPort := strings.Cut(item.Value, ":")
			m := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Line: item.Line}
			m.Content = append(m.Content, stringNode("host", item.Line), stringNode(host, item.Line))
			if hasPort {
				m.Content = append(m.Content, stringNode("port", item.Line),
					&yaml.Node{Kind: yaml.ScalarNode, Value: port, Line: item.Line})
			}
			n.Content[i] = m
		case yaml.MappingNode:
			for j := 0; j+1 < len(item.Content); j += 2 {
				key, val := item.Content[j], item.Content[j+1]
				if key.Value != "protocol" {
					if key.Value != "host" && key.Value != "port" {
						return invalid(name, "line %d: egress: unknown field %q; use host, port and protocol", key.Line, key.Value)
					}
					continue
				}
				if val.Value != "tcp" && val.Value != "http" {
					return invalid(name, "line %d: egress protocol %q: use tcp, or leave it out for HTTP and HTTPS", val.Line, val.Value)
				}
				item.Content[j] = stringNode("tcp", key.Line)
				item.Content[j+1] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: fmt.Sprint(val.Value == "tcp"), Line: val.Line}
			}
		default:
			return invalid(name, "line %d: egress entries are \"host\", \"host:port\" or { host, port, protocol: tcp }", item.Line)
		}
	}
	return nil
}

// resolveAliases replaces YAML aliases with what they point at and applies
// merge keys, so every later check sees the fields that will take effect.
func resolveAliases(n *yaml.Node) error {
	budget := 20000
	var walk func(n *yaml.Node, depth int) (*yaml.Node, error)
	walk = func(n *yaml.Node, depth int) (*yaml.Node, error) {
		if budget--; budget < 0 || depth > 100 {
			return nil, errors.New("the file is nested too deeply or expands too far")
		}
		if n.Kind == yaml.AliasNode {
			return walk(n.Alias, depth+1)
		}
		out := *n
		out.Anchor, out.Content = "", nil
		for i, c := range n.Content {
			w, err := walk(c, depth+1)
			if err != nil {
				return nil, err
			}
			if n.Kind == yaml.MappingNode && i%2 == 0 && w.Tag == "!!merge" {
				return nil, fmt.Errorf("line %d: merge keys are not supported; repeat the fields", w.Line)
			}
			out.Content = append(out.Content, w)
		}
		return &out, nil
	}
	w, err := walk(n, 0)
	if err != nil {
		return err
	}
	*n = *w
	return nil
}

// checkFields reports mapping keys that t does not have. yaml.Node.Decode has no
// strict mode of its own.
func checkFields(n *yaml.Node, t reflect.Type, path string) error {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch {
	case t.Kind() == reflect.Slice && n.Kind == yaml.SequenceNode:
		for i, c := range n.Content {
			if err := checkFields(c, t.Elem(), fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case t.Kind() == reflect.Map && n.Kind == yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			if err := checkFields(n.Content[i+1], t.Elem(), join(path, n.Content[i].Value)); err != nil {
				return err
			}
		}
	case t.Kind() == reflect.Struct && n.Kind == yaml.MappingNode:
		fields := map[string]reflect.Type{}
		for f := range t.Fields() {
			tag, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
			if tag == "" {
				tag = strings.ToLower(f.Name)
			}
			if tag != "-" {
				fields[tag] = f.Type
			}
		}
		for i := 0; i+1 < len(n.Content); i += 2 {
			key := n.Content[i]
			ft, ok := fields[key.Value]
			if !ok {
				return fmt.Errorf("line %d: unknown field %q", key.Line, join(path, key.Value))
			}
			if err := checkFields(n.Content[i+1], ft, join(path, key.Value)); err != nil {
				return err
			}
		}
	}
	return nil
}

func join(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

func child(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func stringNode(s string, line int) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s, Line: line}
}

func stringSeq(items []string, line int) *yaml.Node {
	n := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Line: line, Style: yaml.FlowStyle}
	for _, s := range items {
		n.Content = append(n.Content, stringNode(s, line))
	}
	return n
}

// SplitCommand splits a command string into words the way Compose does: quotes
// and backslashes work, variables and operators do not.
func SplitCommand(s string) ([]string, error) {
	var words []string
	var cur strings.Builder
	var quote rune
	inWord, escaped := false, false
	for _, r := range s {
		switch {
		case escaped:
			if quote == '"' && r != '"' && r != '\\' {
				cur.WriteRune('\\')
			}
			cur.WriteRune(r)
			escaped = false
		case r == '\\' && quote != '\'':
			escaped, inWord = true, true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, inWord = r, true
		case r == ' ' || r == '\t' || r == '\n':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 || escaped {
		return nil, fmt.Errorf("command %q has an unfinished quote", s)
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words, nil
}

func setDefault[T comparable](p *T, v T) {
	var zero T
	if *p == zero {
		*p = v
	}
}

// WithDefaults fills in what a descriptor leaves out. It does not change the
// argument, and a second call changes nothing.
func WithDefaults(d core.Descriptor) core.Descriptor {
	if d.Expose != nil {
		e := *d.Expose
		d.Expose = &e
	}
	if d.Health != nil {
		h := *d.Health
		d.Health = &h
	}
	setDefault(&d.Kind, core.KindService)
	setDefault(&d.Scope, core.ScopeEnvironment)
	if d.Kind == core.KindJob {
		setDefault(&d.Rerun, RerunOnImageChange)
		setDefault(&d.Timeout, defaultJobTimeout)
	}
	if d.Expose != nil {
		setDefault(&d.Expose.Auth, core.AuthEdge)
		if d.Nginx != "" {
			listens := NginxPorts(d.NginxConf)
			// 8080 is also what a default looks like, so it gives way to the config.
			if (d.Expose.Port == 0 || d.Expose.Port == defaultNginxPort) && len(listens) > 0 && !slices.Contains(listens, defaultNginxPort) {
				d.Expose.Port = listens[0]
				if d.Health != nil && d.Health.Port == defaultNginxPort {
					d.Health.Port = listens[0]
				}
			}
			setDefault(&d.Expose.Port, defaultNginxPort)
		}
		if d.Health == nil && d.Expose.Port != 0 && d.Kind == core.KindService {
			d.Health = &core.Health{}
		}
	}
	if d.Health == nil && d.Shared != nil && d.Shared.URL == "" && d.Shared.Port != 0 {
		d.Health = &core.Health{Port: d.Shared.Port}
	}
	if d.Health != nil {
		setDefault(&d.Health.Timeout, defaultHealthTimeout)
		if d.Expose != nil {
			setDefault(&d.Health.Port, d.Expose.Port)
		}
	}
	return d
}

// ParseCentral reads the content of a central catalog file.
func ParseCentral(raw []byte) (core.Catalog, error) {
	cat := core.Catalog{Components: map[string]core.Descriptor{}, Dependencies: map[string]core.Dependency{}}
	root, err := document(raw)
	if err != nil {
		return cat, invalid("", "central catalog: %v", err)
	}
	if err := resolveAliases(root); err != nil {
		return cat, invalid("", "central catalog: %v", err)
	}
	if root.Kind != yaml.MappingNode {
		return cat, invalid("", "central catalog: want the keys components and dependencies")
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(root.Content); i += 2 {
		section, entries := root.Content[i], root.Content[i+1]
		if section.Value != "components" && section.Value != "dependencies" {
			return cat, invalid("", "central catalog: line %d: unknown field %q; use components and dependencies", section.Line, section.Value)
		}
		if entries.Tag == "!!null" {
			continue
		}
		if entries.Kind != yaml.MappingNode {
			return cat, invalid("", "central catalog: line %d: %s must be a mapping by name", entries.Line, section.Value)
		}
		for j := 0; j+1 < len(entries.Content); j += 2 {
			name, body := entries.Content[j].Value, entries.Content[j+1]
			if seen[name] {
				return cat, invalid(name, "line %d: the name is used twice in the central catalog", entries.Content[j].Line)
			}
			seen[name] = true
			if section.Value == "components" {
				d, err := decodeDescriptor(name, body)
				if err != nil {
					return cat, err
				}
				d.Origin = core.OriginCentral
				cat.Components[name] = WithDefaults(d)
				continue
			}
			dep, err := decodeDependency(name, body)
			if err != nil {
				return cat, err
			}
			cat.Dependencies[name] = dep
		}
	}
	return cat, nil
}

// LoadCentral reads the central catalog file.
func LoadCentral(path string) (core.Catalog, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return core.Catalog{}, core.Wrap(core.ReasonCatalogInvalid, err, "cannot read the central catalog %s", path)
	}
	return ParseCentral(raw)
}

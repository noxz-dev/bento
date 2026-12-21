package catalog

import (
	"bytes"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"bento/internal/core"
)

// MarshalCentral writes a catalog in the form LoadCentral reads.
func MarshalCentral(cat core.Catalog) ([]byte, error) {
	components, dependencies := mapping(), mapping()
	for _, name := range slices.Sorted(maps.Keys(cat.Components)) {
		n, err := descriptorNode(cat.Components[name])
		if err != nil {
			return nil, err
		}
		put(components, name, dropKeys(n, "component"))
	}
	for _, name := range slices.Sorted(maps.Keys(cat.Dependencies)) {
		n, err := dependencyNode(cat.Dependencies[name])
		if err != nil {
			return nil, err
		}
		put(dependencies, name, n)
	}
	root := mapping()
	put(root, "components", components)
	put(root, "dependencies", dependencies)
	return encode(root)
}

// MarshalDescriptor writes one descriptor as a file of a .bento folder. The
// folder's repository is implied, so the field is left out.
func MarshalDescriptor(d core.Descriptor) ([]byte, error) {
	n, err := descriptorNode(d)
	if err != nil {
		return nil, err
	}
	return encode(dropKeys(n, "repository"))
}

func descriptorNode(d core.Descriptor) (*yaml.Node, error) {
	needs, egress, compose := d.Needs, d.Egress, d.Compose
	d.Needs, d.Egress = core.Needs{}, nil
	if d.Scope == core.ScopeEnvironment {
		d.Scope = ""
	}
	if d.Rerun == RerunOnImageChange {
		d.Rerun = ""
	}
	n := &yaml.Node{}
	if err := n.Encode(d); err != nil {
		return nil, invalid(d.Component, "%v", err)
	}
	if h := child(n, "health"); h != nil {
		shortDuration(h, "timeout")
	}
	shortDuration(n, "timeout")
	if c := child(n, "compose"); c != nil {
		shortDuration(c, "stop_grace_period")
		for key, words := range map[string][]string{"command": compose.Command, "entrypoint": compose.Entrypoint} {
			if v := child(c, key); v != nil {
				*v = *stringSeq(words, 0)
			}
		}
	}
	if nn := needsNode(needs); len(nn.Content) > 0 {
		put(n, "needs", nn)
	}
	if len(egress) > 0 {
		put(n, "egress", egressNode(egress))
	}
	return n, nil
}

func needsNode(needs core.Needs) *yaml.Node {
	n := mapping()
	for _, name := range slices.Sorted(maps.Keys(needs.Dependencies)) {
		v := mapping()
		v.Style = yaml.FlowStyle
		if dbs := needs.Dependencies[name].Databases; len(dbs) > 0 {
			put(v, "databases", stringSeq(dbs, 0))
		}
		put(n, name, v)
	}
	if len(needs.Services) > 0 {
		put(n, "services", stringSeq(needs.Services, 0))
	}
	if len(needs.Shared) > 0 {
		put(n, "shared", stringSeq(needs.Shared, 0))
	}
	return n
}

func egressNode(egress []core.Egress) *yaml.Node {
	seq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	for _, e := range egress {
		if !e.TCP {
			s := e.Host
			if e.Port != 0 {
				s = net.JoinHostPort(e.Host, strconv.Itoa(e.Port))
			}
			seq.Content = append(seq.Content, stringNode(s, 0))
			continue
		}
		m := mapping()
		m.Style = yaml.FlowStyle
		put(m, "host", stringNode(e.Host, 0))
		put(m, "port", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(e.Port)})
		put(m, "protocol", stringNode("tcp", 0))
		seq.Content = append(seq.Content, m)
	}
	return seq
}

func dependencyNode(d core.Dependency) (*yaml.Node, error) {
	n := &yaml.Node{}
	if err := n.Encode(d); err != nil {
		return nil, invalid(d.Name, "%v", err)
	}
	dropKeys(n, "name")
	def := NewDependency(d.Name, d.Engine, d.Image)
	for key, same := range map[string]bool{
		"modes": slices.Equal(d.Modes, def.Modes), "ports": slices.Equal(d.Ports, def.Ports), "memory": d.Memory == def.Memory,
		"data_path": d.DataPath == def.DataPath, "capabilities": slices.Equal(d.Capabilities, def.Capabilities),
		"writable_root": d.WritableRoot == def.WritableRoot,
	} {
		if same {
			dropKeys(n, key)
		}
	}
	// An empty value is left out by the encoder, but here it differs from the default.
	if !d.WritableRoot && def.WritableRoot {
		put(n, "writable_root", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "false"})
	}
	if len(d.Capabilities) == 0 {
		put(n, "capabilities", stringSeq(nil, 0))
	}
	return n, nil
}

// shortDuration turns "1m0s" into "1m".
func shortDuration(m *yaml.Node, key string) {
	if v := child(m, key); v != nil && v.Kind == yaml.ScalarNode {
		if strings.HasSuffix(v.Value, "m0s") {
			v.Value = strings.TrimSuffix(v.Value, "0s")
		}
		if strings.HasSuffix(v.Value, "h0m") {
			v.Value = strings.TrimSuffix(v.Value, "0m")
		}
	}
}

func mapping() *yaml.Node { return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"} }

func put(m *yaml.Node, key string, v *yaml.Node) {
	m.Content = append(m.Content, stringNode(key, 0), v)
}

func dropKeys(m *yaml.Node, keys ...string) *yaml.Node {
	var kept []*yaml.Node
	for i := 0; i+1 < len(m.Content); i += 2 {
		if !slices.Contains(keys, m.Content[i].Value) {
			kept = append(kept, m.Content[i], m.Content[i+1])
		}
	}
	m.Content = kept
	return m
}

func encode(n *yaml.Node) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(n); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

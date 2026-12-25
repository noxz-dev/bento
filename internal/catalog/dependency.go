package catalog

import (
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"bento/internal/core"
)

type engineInfo struct {
	ports        []int
	tlsPorts     []int // of an external server with TLS, where they differ
	dataPath     string
	writableRoot bool // the image's entrypoint writes below /etc
	databases    bool // tenants declare databases
}

var engines = map[core.Engine]engineInfo{
	core.EnginePostgres:   {ports: []int{5432}, dataPath: "/var/lib/postgresql/data", databases: true},
	core.EngineMongoDB:    {ports: []int{27017}, dataPath: "/data/db", databases: true},
	core.EngineClickHouse: {ports: []int{8123, 9000}, tlsPorts: []int{8443, 9440}, dataPath: "/var/lib/clickhouse", writableRoot: true, databases: true},
	core.EngineRabbitMQ:   {ports: []int{5672}, tlsPorts: []int{5671}, dataPath: "/var/lib/rabbitmq"},
}

func unknownEngine(name string, e core.Engine) *core.Error {
	return invalid(name, "engine %q is not supported; use postgres, mongodb, clickhouse or rabbitmq", e)
}

// entrypointCapabilities is what the official images need to hand their data
// directory to an unprivileged user and switch to it.
var entrypointCapabilities = []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "SETGID", "SETUID"}

const defaultDependencyMemory = "1g"

// NewDependency returns an entry with everything the engine's official image
// needs. PostgreSQL 18 moved its volume one level up, so the image matters.
func NewDependency(name string, engine core.Engine, image string) core.Dependency {
	info := engines[engine]
	d := core.Dependency{
		Name: name, Engine: engine, Image: image, Modes: []core.Mode{core.ModeShared, core.ModeDedicated},
		Ports: slices.Clone(info.ports), Memory: defaultDependencyMemory, DataPath: info.dataPath,
		Capabilities: slices.Clone(entrypointCapabilities), WritableRoot: info.writableRoot,
	}
	if engine == core.EnginePostgres && imageMajor(image) >= 18 {
		d.DataPath = "/var/lib/postgresql"
	}
	return d
}

// defaults is what an entry has when the file names only its engine, image and server.
func defaults(d core.Dependency) core.Dependency {
	def := NewDependency(d.Name, d.Engine, d.Image)
	if hasTLSPorts(d) {
		def.Ports = slices.Clone(engines[d.Engine].tlsPorts)
	}
	return def
}

func hasTLSPorts(d core.Dependency) bool {
	return d.Server != nil && d.Server.TLS && engines[d.Engine].tlsPorts != nil
}

func decodeDependency(name string, node *yaml.Node) (core.Dependency, error) {
	var d core.Dependency
	if node.Kind != yaml.MappingNode {
		return d, invalid(name, "line %d: want a mapping of dependency fields", node.Line)
	}
	if c := child(node, "command"); c != nil && c.Kind == yaml.ScalarNode && c.Tag != "!!null" {
		words, err := SplitCommand(c.Value)
		if err != nil {
			return d, invalid(name, "line %d: command: %v", c.Line, err)
		}
		*c = *stringSeq(words, c.Line)
	}
	if err := checkFields(node, reflect.TypeFor[core.Dependency](), ""); err != nil {
		return d, invalid(name, "%v", err)
	}
	if err := node.Decode(&d); err != nil {
		return d, invalid(name, "%v", err)
	}
	if d.Name != "" && d.Name != name {
		return d, invalid(name, "name is %q, but the entry is called %q; use one name", d.Name, name)
	}
	if _, ok := engines[d.Engine]; !ok {
		return d, unknownEngine(name, d.Engine)
	}
	// Decoding over the engine's defaults keeps those the file does not mention.
	d.Name = name
	def := defaults(d)
	d = def
	if err := node.Decode(&d); err != nil {
		return d, invalid(name, "%v", err)
	}
	if len(d.Modes) == 0 {
		d.Modes = def.Modes
	}
	d.Name = name // the file may say name: ""
	return d, nil
}

// Dedicated is the entry as a server that bento starts for one environment. Such
// a container has no TLS, so the ports an engine uses only for TLS do not apply.
func Dedicated(d core.Dependency) core.Dependency {
	if hasTLSPorts(d) {
		d.Ports = slices.Clone(engines[d.Engine].ports)
	}
	d.Server = nil
	return d
}

func imageMajor(image string) int {
	_, tag, _ := strings.Cut(path.Base(image), ":")
	digits := tag
	if i := strings.IndexFunc(tag, func(r rune) bool { return r < '0' || r > '9' }); i >= 0 {
		digits = tag[:i]
	}
	n, _ := strconv.Atoi(digits)
	return n
}

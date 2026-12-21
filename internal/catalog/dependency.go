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
	dataPath     string
	writableRoot bool // the image's entrypoint writes below /etc
	databases    bool // tenants declare databases
}

var engines = map[core.Engine]engineInfo{
	core.EnginePostgres:   {ports: []int{5432}, dataPath: "/var/lib/postgresql/data", databases: true},
	core.EngineMongoDB:    {ports: []int{27017}, dataPath: "/data/db", databases: true},
	core.EngineClickHouse: {ports: []int{8123, 9000}, dataPath: "/var/lib/clickhouse", writableRoot: true, databases: true},
	core.EngineRabbitMQ:   {ports: []int{5672}, dataPath: "/var/lib/rabbitmq"},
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

func decodeDependency(name string, node *yaml.Node) (core.Dependency, error) {
	var d core.Dependency
	if node.Kind != yaml.MappingNode {
		return d, invalid(name, "line %d: want a mapping of dependency fields", node.Line)
	}
	if c := child(node, "command"); c != nil && c.Kind == yaml.ScalarNode {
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
		return d, invalid(name, "engine %q is not supported; use postgres, mongodb, clickhouse or rabbitmq", d.Engine)
	}
	// Decoding over the engine's defaults keeps those the file does not mention.
	d = NewDependency(name, d.Engine, d.Image)
	if err := node.Decode(&d); err != nil {
		return d, invalid(name, "%v", err)
	}
	return d, nil
}

func imageMajor(image string) int {
	_, tag, ok := strings.Cut(path.Base(image), ":")
	if !ok {
		return 0
	}
	digits := tag
	if i := strings.IndexFunc(tag, func(r rune) bool { return r < '0' || r > '9' }); i >= 0 {
		digits = tag[:i]
	}
	n, _ := strconv.Atoi(digits)
	return n
}

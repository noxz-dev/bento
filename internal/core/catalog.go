package core

import (
	"slices"
	"strings"
	"time"
)

type Kind string

const (
	KindService Kind = "service"
	KindJob     Kind = "job"
)

type Stage string

const (
	StageMigrate   Stage = "migrate"
	StageBootstrap Stage = "bootstrap"
	StageSeed      Stage = "seed"
	StageOnDemand  Stage = "on-demand"
)

// When a job runs again.
const (
	RerunOnImageChange = "on-image-change" // default
	RerunAlways        = "always"
)

type Scope string

const (
	ScopeEnvironment Scope = "environment" // default
	ScopeShared      Scope = "shared"
)

type Engine string

const (
	EnginePostgres   Engine = "postgres"
	EngineMongoDB    Engine = "mongodb"
	EngineClickHouse Engine = "clickhouse"
	EngineRabbitMQ   Engine = "rabbitmq"
)

// RabbitManagement is the port on which RabbitMQ is managed.
const RabbitManagement = 15672

// Copies reports whether bento can copy data on a server of the engine.
func (e Engine) Copies() bool { return e == EnginePostgres }

type Mode string

const (
	ModeShared    Mode = "shared" // default
	ModeDedicated Mode = "dedicated"
)

// Duration reads and writes "60s" in both YAML and JSON.
type Duration time.Duration

func (d Duration) D() time.Duration             { return time.Duration(d) }
func (d Duration) MarshalText() ([]byte, error) { return []byte(time.Duration(d).String()), nil }
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// Descriptor tells bento how to run one component. It comes from a .bento
// folder or the central catalog; the winner is used whole, never merged.
type Descriptor struct {
	Component  string   `yaml:"component" json:"component"`
	Kind       Kind     `yaml:"kind" json:"kind"`
	Repository RepoName `yaml:"repository,omitempty" json:"repository"` // set from the folder's repository when absent
	Image      string   `yaml:"image,omitempty" json:"image,omitempty"` // without tag
	Nginx      string   `yaml:"nginx,omitempty" json:"nginx,omitempty"` // repo path of an nginx config; replaces Image

	Compose      ComposeFields     `yaml:"compose,omitempty" json:"compose"`
	Needs        Needs             `yaml:"needs,omitempty" json:"needs"`
	Config       map[string]string `yaml:"config,omitempty" json:"config,omitempty"` // {{ template }} values
	Health       *Health           `yaml:"health,omitempty" json:"health,omitempty"`
	Expose       *Expose           `yaml:"expose,omitempty" json:"expose,omitempty"`
	Sleep        *Sleep            `yaml:"sleep,omitempty" json:"sleep,omitempty"`
	Egress       []Egress          `yaml:"egress,omitempty" json:"egress,omitempty"`
	Scope        Scope             `yaml:"scope,omitempty" json:"scope,omitempty"`
	Writable     []string          `yaml:"writable,omitempty" json:"writable,omitempty"`
	WritableRoot bool              `yaml:"writable_root,omitempty" json:"writable_root,omitempty"` // last-resort opt-out, shown in plans
	Capabilities []string          `yaml:"capabilities,omitempty" json:"capabilities,omitempty"`

	Build *Build `yaml:"build,omitempty" json:"build,omitempty"` // local mode only; the server ignores it

	// Jobs only.
	Stage      Stage    `yaml:"stage,omitempty" json:"stage,omitempty"`
	Rerun      string   `yaml:"rerun,omitempty" json:"rerun,omitempty"`
	Timeout    Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	Migrations []string `yaml:"migrations,omitempty" json:"migrations,omitempty"`
	Verify     *Verify  `yaml:"verify,omitempty" json:"verify,omitempty"`

	// Shared services only.
	Shared *SharedSpec `yaml:"shared,omitempty" json:"shared,omitempty"`

	// Resolved by the loader, never read from YAML.
	Origin     DescriptorOrigin `yaml:"-" json:"origin,omitempty"`
	NginxConf  string           `yaml:"-" json:"nginx_conf,omitempty"`  // content of Nginx at the commit
	SchemaVars []SchemaVar      `yaml:"-" json:"schema_vars,omitempty"` // from .env.schema, when present
}

// Build says how local mode builds the component from a checkout. Paths are
// given from the root of the repository. In YAML a plain string is the Dockerfile.
type Build struct {
	Dockerfile string            `yaml:"dockerfile" json:"dockerfile"`
	Context    string            `yaml:"context,omitempty" json:"context,omitempty"` // default the repository root
	Target     string            `yaml:"target,omitempty" json:"target,omitempty"`
	Args       map[string]string `yaml:"args,omitempty" json:"args,omitempty"`
}

func (b *Build) UnmarshalYAML(unmarshal func(any) error) error {
	if unmarshal(&b.Dockerfile) == nil {
		return nil
	}
	type plain Build // a mapping
	return unmarshal((*plain)(b))
}

type DescriptorOrigin string

const (
	OriginBranch  DescriptorOrigin = "branch"
	OriginMain    DescriptorOrigin = "main"
	OriginCentral DescriptorOrigin = "central"
)

type ComposeFields struct {
	Command     []string          `yaml:"command,omitempty" json:"command,omitempty"`
	Entrypoint  []string          `yaml:"entrypoint,omitempty" json:"entrypoint,omitempty"`
	WorkingDir  string            `yaml:"working_dir,omitempty" json:"working_dir,omitempty"`
	User        string            `yaml:"user,omitempty" json:"user,omitempty"`
	StopGrace   Duration          `yaml:"stop_grace_period,omitempty" json:"stop_grace_period,omitempty"`
	Environment map[string]string `yaml:"environment,omitempty" json:"environment,omitempty"`
}

// Needs is parsed from the mixed map of the descriptor: known keys "services"
// and "shared" are lists, every other key is a dependency name.
type Needs struct {
	Dependencies map[string]DependencyNeed `json:"dependencies,omitempty"`
	Services     []string                  `json:"services,omitempty"`
	Shared       []string                  `json:"shared,omitempty"`
}

type DependencyNeed struct {
	Databases []string `yaml:"databases,omitempty" json:"databases,omitempty"`
}

// Health is probed by the runner through the gate, so images need no curl.
// HTTP empty means a TCP connect to Port.
type Health struct {
	HTTP    string   `yaml:"http,omitempty" json:"http,omitempty"`
	Port    int      `yaml:"port" json:"port"`
	Timeout Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
}

type ExposeAuth string

const (
	AuthEdge ExposeAuth = "edge" // default: the edge proxy authenticates
	AuthSelf ExposeAuth = "self" // the component authenticates
)

type Expose struct {
	Name        string     `yaml:"name" json:"name"`
	Port        int        `yaml:"port,omitempty" json:"port"` // nginx components default to 8080
	Auth        ExposeAuth `yaml:"auth,omitempty" json:"auth"`
	PublicPaths []string   `yaml:"public_paths,omitempty" json:"public_paths,omitempty"`
}

// Sleep lets a service stop while nobody sends it a request. The next request
// waits until it runs again. Only the author of a service can tell whether it
// does something nobody asked for, so nothing sleeps by default.
type Sleep struct {
	After Duration `yaml:"after" json:"after"`                     // without a request
	Ports []int    `yaml:"ports,omitempty" json:"ports,omitempty"` // that others call, beside those of health and expose
}

// MinSleepAfter keeps a service from stopping between two clicks.
const MinSleepAfter = Duration(10 * time.Second)

// Verify makes bento run a test job by itself and judge its report.
type Verify struct {
	When string `yaml:"when" json:"when"`
	// Covers are the components whose branches the job tests; empty means all.
	Covers []string `yaml:"covers,omitempty" json:"covers,omitempty"`
}

// VerifyReady runs the job after each deployment, once the environment is ready.
const VerifyReady = "ready"

// SleepPorts are the ports on which a request wakes the service, sorted.
func (d Descriptor) SleepPorts() []int {
	var ports []int
	if d.Sleep != nil {
		ports = append(ports, d.Sleep.Ports...)
	}
	if d.Health != nil {
		ports = append(ports, d.Health.Port)
	}
	if d.Expose != nil {
		ports = append(ports, d.Expose.Port)
	}
	slices.Sort(ports)
	return slices.Compact(ports)
}

// Egress is "host", "host:port" or {host, port, protocol: tcp} in YAML.
type Egress struct {
	Host string `yaml:"host" json:"host"`
	Port int    `yaml:"port,omitempty" json:"port,omitempty"` // 0: 80 and 443
	TCP  bool   `yaml:"tcp,omitempty" json:"tcp,omitempty"`   // plain TCP forward instead of the HTTP proxy
}

// SharedSpec is the extra part of a component with scope: shared.
type SharedSpec struct {
	URL       string `yaml:"url,omitempty" json:"url,omitempty"`               // set: runs outside bento
	Port      int    `yaml:"port,omitempty" json:"port,omitempty"`             // port under its fixed name
	Authorize string `yaml:"authorize,omitempty" json:"authorize,omitempty"`   // path the edge calls to authenticate a request
	SignIn    string `yaml:"sign_in,omitempty" json:"sign_in,omitempty"`       // fixed public sign-in URL
	Redeem    string `yaml:"redeem,omitempty" json:"redeem,omitempty"`         // path where Bento exchanges the one-time ticket of its own sign-in
	TestToken string `yaml:"test_token,omitempty" json:"test_token,omitempty"` // path returning a token for the test identity
	EnvHook   string `yaml:"env_hook,omitempty" json:"env_hook,omitempty"`     // path called on create and destroy
}

type SchemaVar struct {
	Name      string `json:"name"`
	Required  bool   `json:"required"`
	Sensitive bool   `json:"sensitive"`
	Default   string `json:"default,omitempty"`
}

// Dependency is a stateful server, owned by the platform team's central catalog.
type Dependency struct {
	Name       string        `yaml:"name" json:"name"`
	Engine     Engine        `yaml:"engine" json:"engine"`
	Image      string        `yaml:"image" json:"image"` // full reference incl. tag, for managed and dedicated servers
	Modes      []Mode        `yaml:"modes,omitempty" json:"modes"`
	Ports      []int         `yaml:"ports" json:"ports"` // every port the gate forwards; first is the main one
	Extensions []string      `yaml:"extensions,omitempty" json:"extensions,omitempty"`
	Server     *SharedServer `yaml:"server,omitempty" json:"server,omitempty"` // nil: bento creates and manages it
	Memory     string        `yaml:"memory,omitempty" json:"memory,omitempty"`
	Command    []string      `yaml:"command,omitempty" json:"command,omitempty"`
	DataPath   string        `yaml:"data_path,omitempty" json:"data_path,omitempty"`
	// Compose rights the official image needs in dedicated mode.
	Capabilities []string `yaml:"capabilities,omitempty" json:"capabilities,omitempty"`
	WritableRoot bool     `yaml:"writable_root,omitempty" json:"writable_root,omitempty"`
	// FullAccess gives an environment's login every right on its server, for
	// migrations that create replicated tables or work on a cluster. Only for
	// ClickHouse that is always dedicated: nobody else's data is there.
	FullAccess bool `yaml:"full_access,omitempty" json:"full_access,omitempty"`
}

// SharedServer points at an existing server instead of a managed one.
type SharedServer struct {
	Host      string `yaml:"host" json:"host"`
	AdminUser string `yaml:"admin_user" json:"-"`
	AdminFile string `yaml:"admin_password_file" json:"-"`
	AdminPort int    `yaml:"admin_port,omitempty" json:"-"` // RabbitMQ management
	TLS       bool   `yaml:"tls,omitempty" json:"tls,omitempty"`
	CAFile    string `yaml:"ca_file,omitempty" json:"-"`
}

// Catalog is the central file: a complete description of a platform.
type Catalog struct {
	Components   map[string]Descriptor `yaml:"components" json:"components"`
	Dependencies map[string]Dependency `yaml:"dependencies" json:"dependencies"`
}

// Shared returns the shared services among the components.
func (c Catalog) Shared() map[string]Descriptor {
	out := map[string]Descriptor{}
	for n, d := range c.Components {
		if d.Scope == ScopeShared {
			out[n] = d
		}
	}
	return out
}

// Repositories lists each repository once, sorted by the caller if order matters.
func (c Catalog) Repositories() map[RepoName][]string {
	out := map[RepoName][]string{}
	for n, d := range c.Components {
		if d.Repository != "" {
			out[d.Repository] = append(out[d.Repository], n)
		}
	}
	return out
}

// Repository finds the catalog's spelling of a repository; Git hosts ignore case.
func (c Catalog) Repository(name RepoName) (RepoName, bool) {
	for _, d := range c.Components {
		if d.Repository != "" && strings.EqualFold(string(d.Repository), string(name)) {
			return d.Repository, true
		}
	}
	return "", false
}

// Foreign reports whether the central catalog lists a component, but not for
// repo. A file about it on the main branch of repo then counts for nothing.
func (c Catalog) Foreign(name string, repo RepoName) bool {
	owner, listed := c.Components[name]
	return listed && owner.Repository != repo
}

// Package config is the one config file of an installation. Four groups are
// required; everything else has a working default.
package config

import (
	"bytes"
	"cmp"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"bento/internal/core"
)

type Config struct {
	BaseDomain  string      `yaml:"base_domain"`
	Certificate Certificate `yaml:"certificate"`
	Git         Git         `yaml:"git"`
	Registry    Registry    `yaml:"registry"`

	// ControlHost is the dashboard and API hostname. Default bento.<base_domain>.
	// The design wants it outside the environments' cookie domain; cookies are host-only either way.
	ControlHost string        `yaml:"control_host,omitempty"`
	Listen      string        `yaml:"listen,omitempty"`        // default :443
	DataDir     string        `yaml:"data_dir,omitempty"`      // default /var/lib/bento
	Catalog     string        `yaml:"catalog,omitempty"`       // default catalog.yaml beside this file
	KeyFile     string        `yaml:"key_file,omitempty"`      // default secret.key beside this file
	Prefix      string        `yaml:"prefix,omitempty"`        // default env
	InsecureTLS bool          `yaml:"insecure_http,omitempty"` // plain HTTP; development only
	Blob        Blob          `yaml:"blob,omitempty"`
	Auth        Auth          `yaml:"auth,omitempty"`
	Limits      Limits        `yaml:"limits,omitempty"`
	Capacity    Capacity      `yaml:"capacity,omitempty"`
	Quotas      Quotas        `yaml:"quotas,omitempty"`
	Intake      Intake        `yaml:"intake,omitempty"`
	Baseline    BaselineCheck `yaml:"baseline,omitempty"`
	Lifetime    Lifetime      `yaml:"lifetime,omitempty"`
	Alerts      Alerts        `yaml:"alerts,omitempty"`
	Shared      SharedServers `yaml:"shared_servers,omitempty"`
	// NetworkPool is the address range the runners take project networks from, one
	// /26 each. Docker's own pools hold about 30 networks and need a restart to grow.
	NetworkPool string            `yaml:"network_pool,omitempty"` // default 10.231.0.0/16
	Egress      []AdminEgress     `yaml:"egress,omitempty"`
	Nginx       string            `yaml:"nginx_image,omitempty"` // image for nginx: components, without tag check; default <registry>/nginx:stable
	Identities  map[string]string `yaml:"identities,omitempty"`  // Git host account -> e-mail
	// PreviewBar puts the bar for reviewers into the pages of environments. Default true.
	PreviewBar     *bool  `yaml:"preview_bar,omitempty"`
	SandboxRuntime string `yaml:"sandbox_runtime,omitempty"` // e.g. runsc
	// MetricsListen is an address for a monitoring system. Whoever reaches it reads
	// /metrics, without a token and without encryption. Default none; admins read
	// /metrics on the control host.
	MetricsListen string `yaml:"metrics_listen,omitempty"` // e.g. 127.0.0.1:9090
}

// DefaultNetworkPool is where project networks get their addresses when no
// other range is configured.
const DefaultNetworkPool = "10.231.0.0/16"

// CertificateWarning is how long before its end a certificate has to be renewed.
const CertificateWarning = 14 * 24 * time.Hour

type Certificate struct {
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
}

// DefaultGitAPIVersion is the REST API version of Azure DevOps Server 2022.
const DefaultGitAPIVersion = "7.0"

type Git struct {
	Kind              string `yaml:"kind"` // azuredevops
	URL               string `yaml:"url"`  // collection/project
	TokenFile         string `yaml:"token_file,omitempty"`
	TokenEnv          string `yaml:"token_env,omitempty"`
	TokenExpires      string `yaml:"token_expires,omitempty"` // 2027-01-31
	APIVersion        string `yaml:"api_version,omitempty"`   // default 7.0
	WebhookSecretFile string `yaml:"webhook_secret_file,omitempty"`
}

type Registry struct {
	URL       string `yaml:"url"` // registry.internal/platform
	User      string `yaml:"user,omitempty"`
	TokenFile string `yaml:"token_file,omitempty"`
	TokenEnv  string `yaml:"token_env,omitempty"`
	Insecure  bool   `yaml:"insecure,omitempty"` // plain HTTP registry
	// Runners is the read-only login the runner hosts get when they join. Without
	// it they get the login above.
	Runners *RegistryLogin `yaml:"runners,omitempty"`
}

type RegistryLogin struct {
	User      string `yaml:"user,omitempty"`
	TokenFile string `yaml:"token_file,omitempty"`
	TokenEnv  string `yaml:"token_env,omitempty"`
}

// ForRunners is the registry with the login of the runner hosts.
func (r Registry) ForRunners() Registry {
	if l := r.Runners; l != nil {
		r.User, r.TokenFile, r.TokenEnv, r.Runners = l.User, l.TokenFile, l.TokenEnv, nil
	}
	return r
}

type Blob struct {
	Dir           string `yaml:"dir,omitempty"` // default <data_dir>/blobs, used when bucket is empty
	Endpoint      string `yaml:"endpoint,omitempty"`
	Bucket        string `yaml:"bucket,omitempty"`
	Prefix        string `yaml:"prefix,omitempty"`
	Region        string `yaml:"region,omitempty"`
	AccessKey     string `yaml:"access_key,omitempty"`
	SecretKeyFile string `yaml:"secret_key_file,omitempty"`
	SecretKeyEnv  string `yaml:"secret_key_env,omitempty"`
	Insecure      bool   `yaml:"insecure,omitempty"` // plain HTTP, also when endpoint says https://
}

// LostWith says whether the snapshots are on the disk they are to replace. A
// directory outside dataDir is taken for a mount from somewhere else.
func (b Blob) LostWith(dataDir string) bool {
	if b.Bucket != "" {
		return false
	}
	rel, err := filepath.Rel(dataDir, b.Dir)
	return err == nil && filepath.IsLocal(rel)
}

type Auth struct {
	// Kind: "admin-link" (default), "oidc", or "shared" (the catalog's shared service named in Service).
	Kind             string   `yaml:"kind,omitempty"`
	Issuer           string   `yaml:"issuer,omitempty"`
	ClientID         string   `yaml:"client_id,omitempty"`
	ClientSecretFile string   `yaml:"client_secret_file,omitempty"`
	Service          string   `yaml:"service,omitempty"`
	AdminRole        string   `yaml:"admin_role,omitempty"` // role/group claim value; default bento-admin
	Admins           []string `yaml:"admins,omitempty"`     // e-mail addresses
}

// Provided reports whether a sign-in provider signs people in. Otherwise Bento
// does, with passwords.
func (a Auth) Provided() bool { return a.Kind == "oidc" || a.Kind == "shared" }

type LimitEntry struct {
	Reserve Bytes   `yaml:"reserve,omitempty"`
	Memory  Bytes   `yaml:"memory,omitempty"`
	CPUs    float64 `yaml:"cpus,omitempty"`
	PIDs    int     `yaml:"pids,omitempty"`
}

type Limits struct {
	Defaults   LimitEntry            `yaml:"defaults,omitempty"`
	Components map[string]LimitEntry `yaml:"components,omitempty"`
	Gate       LimitEntry            `yaml:"gate,omitempty"`
	// Learn: a component without a reserve of its own counts with what it was seen to use.
	Learn *bool `yaml:"learn,omitempty"`
}

// Learns reports whether placement uses measured memory.
func (l Limits) Learns() bool { return l.Learn == nil || *l.Learn }

type Capacity struct {
	SystemReserve Bytes   `yaml:"system_reserve,omitempty"`
	SharedServers Bytes   `yaml:"shared_servers,omitempty"`
	Max           string  `yaml:"max_environments,omitempty"` // auto or a number
	Overcommit    float64 `yaml:"overcommit,omitempty"`
	// MaxVolume is the largest data of a dedicated server that is copied, to
	// another host or as saved data.
	MaxVolume Bytes `yaml:"max_volume,omitempty"`
	// Balance: environments move away from a host that is short of memory or CPU.
	Balance *bool `yaml:"balance,omitempty"`
}

// Balances reports whether Bento moves environments without being asked.
func (c Capacity) Balances() bool { return c.Balance == nil || *c.Balance }

type Quota struct {
	Lifetime         core.Duration `yaml:"lifetime,omitempty"`
	MaxLifetime      core.Duration `yaml:"max_lifetime,omitempty"`
	IdleStop         core.Duration `yaml:"idle_stop,omitempty"`
	ChangesPerMinute int           `yaml:"changes_per_minute,omitempty"`
}

type Quotas struct {
	People Quota `yaml:"people,omitempty"`
	Agents Quota `yaml:"agents,omitempty"`
}

type Intake struct {
	PollEvery     core.Duration `yaml:"poll_every,omitempty"`
	CommentsEvery core.Duration `yaml:"comments_every,omitempty"`
	ImageEvery    core.Duration `yaml:"image_every,omitempty"`
	ImageTimeout  core.Duration `yaml:"image_timeout,omitempty"`
	Suggest       *bool         `yaml:"suggest_joins,omitempty"`
}

type BaselineCheck struct {
	Verify  *bool  `yaml:"verify,omitempty"`   // default true
	At      string `yaml:"at,omitempty"`       // local time, default 02:00; refresh follows at success
	TestJob string `yaml:"test_job,omitempty"` // on-demand component
}

type Lifetime struct {
	Grace          core.Duration `yaml:"grace,omitempty"`
	StoppedDestroy core.Duration `yaml:"stopped_destroy,omitempty"`
	History        core.Duration `yaml:"history,omitempty"`
}

type Alerts struct {
	Webhook     string   `yaml:"webhook,omitempty"`
	WebhookFile string   `yaml:"webhook_file,omitempty"`
	SMTP        string   `yaml:"smtp,omitempty"` // host:port
	From        string   `yaml:"from,omitempty"`
	Operators   []string `yaml:"operators,omitempty"`
	Heartbeat   string   `yaml:"heartbeat_url,omitempty"`
}

// ReachOperators says whether an alert for the operators has a way out of this
// server. Without one it is only in the log and on the System page.
func (a Alerts) ReachOperators() bool {
	return a.Chat() || a.SMTP != "" && len(a.Operators) > 0
}

func (a Alerts) Chat() bool { return a.Webhook != "" || a.WebhookFile != "" }

// SharedServers says how managed servers are reached.
type SharedServers struct {
	Bind    string                 `yaml:"bind,omitempty"`    // host address the platform project publishes on; default 127.0.0.1 on macOS, 172.17.0.1 on Linux
	Address string                 `yaml:"address,omitempty"` // address gates use; default host.docker.internal
	Ports   map[string]map[int]int `yaml:"ports,omitempty"`   // dependency -> container port -> host port, to avoid clashes
}

// HostAlias is how a container reaches the machine it runs on.
const HostAlias = "host.docker.internal"

// BindAddress is where the platform project publishes the managed servers, and
// where the control service, on the same machine, reaches them.
func (s SharedServers) BindAddress() string {
	switch {
	case s.Bind != "":
		return s.Bind
	case runtime.GOOS == "darwin":
		return "127.0.0.1"
	}
	return "172.17.0.1"
}

// Published is the port on that address for a port of a managed server.
func (s SharedServers) Published(name string, port int) int {
	return cmp.Or(s.Ports[name][port], port)
}

// ServerAddress is the host and port where the control service reaches a port of a
// managed server.
func (s SharedServers) ServerAddress(name string, port int) string {
	return net.JoinHostPort(s.BindAddress(), strconv.Itoa(s.Published(name, port)))
}

// ServiceURL is where the control service reaches a shared service: its own URL,
// else the address the platform project publishes it on.
func (s SharedServers) ServiceURL(name string, d core.Descriptor) string {
	return cmp.Or(d.Shared.URL, "http://"+s.ServerAddress(name, d.Shared.Port))
}

type AdminEgress struct {
	Component string `yaml:"component"`
	Host      string `yaml:"host"`
	Port      int    `yaml:"port,omitempty"`
	Private   bool   `yaml:"private,omitempty"`
}

// Bytes reads "512m", "1g" or a plain number.
type Bytes int64

var bytesRE = regexp.MustCompile(`^(\d+(?:\.\d+)?)\s*([kmgt]?)(?:i?b)?$`)

func ParseBytes(s string) (Bytes, error) {
	m := bytesRE.FindStringSubmatch(strings.ToLower(strings.TrimSpace(s)))
	if m == nil {
		return 0, fmt.Errorf("size %q: want a number with k, m, g or t", s)
	}
	f, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, err
	}
	shift := map[string]uint{"": 0, "k": 10, "m": 20, "g": 30, "t": 40}[m[2]]
	return Bytes(f * float64(int64(1)<<shift)), nil
}

func (b *Bytes) UnmarshalYAML(n *yaml.Node) error {
	v, err := ParseBytes(n.Value)
	if err != nil {
		return err
	}
	*b = v
	return nil
}

func (b Bytes) MarshalYAML() (any, error) {
	for _, u := range []struct {
		s string
		n int64
	}{{"g", 1 << 30}, {"m", 1 << 20}, {"k", 1 << 10}} {
		if b != 0 && int64(b)%u.n == 0 {
			return strconv.FormatInt(int64(b)/u.n, 10) + u.s, nil
		}
	}
	return int64(b), nil
}

const DefaultPath = "/etc/bento/bento.yaml"

// Load reads, defaults and validates the file. Relative paths are relative to it.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w (run bento init to create one)", err)
	}
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	c.ApplyDefaults(filepath.Dir(path))
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return &c, nil
}

func def[T comparable](p *T, v T) { *p = cmp.Or(*p, v) }

func (c *Config) ApplyDefaults(dir string) {
	def(&c.ControlHost, "bento."+c.BaseDomain)
	def(&c.Listen, ":443")
	def(&c.DataDir, "/var/lib/bento")
	def(&c.Catalog, "catalog.yaml")
	def(&c.KeyFile, "secret.key")
	def(&c.Prefix, core.DefaultEnvPrefix)
	def(&c.NetworkPool, DefaultNetworkPool)
	def(&c.Git.APIVersion, DefaultGitAPIVersion)
	paths := []*string{&c.DataDir, &c.Catalog, &c.KeyFile, &c.Certificate.Cert, &c.Certificate.Key,
		&c.Git.TokenFile, &c.Git.WebhookSecretFile, &c.Registry.TokenFile, &c.Blob.Dir, &c.Blob.SecretKeyFile,
		&c.Auth.ClientSecretFile, &c.Alerts.WebhookFile}
	if c.Registry.Runners != nil {
		paths = append(paths, &c.Registry.Runners.TokenFile)
	}
	for _, p := range paths {
		if *p != "" && !filepath.IsAbs(*p) {
			*p = filepath.Join(dir, *p)
		}
	}
	def(&c.Blob.Dir, filepath.Join(c.DataDir, "blobs"))
	def(&c.Auth.Kind, "admin-link")
	def(&c.Auth.AdminRole, "bento-admin")
	def(&c.Limits.Defaults.Reserve, 256<<20)
	def(&c.Limits.Defaults.Memory, 512<<20)
	def(&c.Limits.Defaults.CPUs, 1)
	def(&c.Limits.Defaults.PIDs, 512)
	def(&c.Limits.Gate.Reserve, 32<<20)
	def(&c.Limits.Gate.Memory, 64<<20)
	def(&c.Limits.Gate.CPUs, 1)
	def(&c.Limits.Gate.PIDs, 256)
	def(&c.Limits.Learn, new(true))
	def(&c.Capacity.SystemReserve, 2<<30)
	def(&c.Capacity.SharedServers, 4<<30)
	def(&c.Capacity.Max, "auto")
	def(&c.Capacity.Overcommit, 1.5)
	def(&c.Capacity.MaxVolume, 50<<30)
	def(&c.Capacity.Balance, new(true))
	h := func(n int) core.Duration { return core.Duration(time.Duration(n) * time.Hour) }
	p, a := &c.Quotas.People, &c.Quotas.Agents
	def(&p.Lifetime, h(72))
	def(&p.MaxLifetime, h(14*24))
	def(&p.IdleStop, h(4))
	def(&p.ChangesPerMinute, 30)
	def(&a.Lifetime, h(8))
	def(&a.MaxLifetime, h(24))
	def(&a.IdleStop, h(1))
	def(&a.ChangesPerMinute, 10)
	s := func(n int) core.Duration { return core.Duration(time.Duration(n) * time.Second) }
	def(&c.Intake.PollEvery, s(60))
	def(&c.Intake.CommentsEvery, s(180))
	def(&c.Intake.ImageEvery, s(30))
	def(&c.Intake.ImageTimeout, s(1800))
	def(&c.Intake.Suggest, new(true))
	def(&c.Baseline.Verify, new(true))
	def(&c.Baseline.At, "02:00")
	def(&c.Lifetime.Grace, s(1800))
	def(&c.Lifetime.StoppedDestroy, h(14*24))
	def(&c.Lifetime.History, h(30*24))
	def(&c.Shared.Address, HostAlias)
	def(&c.Nginx, c.Registry.URL+"/nginx:stable")
}

func (c *Config) Validate() error {
	var missing []string
	need := func(ok bool, name string) {
		if !ok {
			missing = append(missing, name)
		}
	}
	need(c.BaseDomain != "", "base_domain")
	need(c.InsecureTLS || (c.Certificate.Cert != "" && c.Certificate.Key != ""), "certificate.cert and certificate.key")
	need(c.Git.URL != "", "git.url")
	need(c.Git.TokenFile != "" || c.Git.TokenEnv != "", "git.token_file")
	need(c.Registry.URL != "", "registry.url")
	if l := c.Registry.Runners; l != nil {
		need(l.TokenFile != "" || l.TokenEnv != "", "registry.runners.token_file")
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required settings: %s", strings.Join(missing, ", "))
	}
	if c.Git.Kind != "azuredevops" {
		return fmt.Errorf("git.kind %q is not supported; use azuredevops", c.Git.Kind)
	}
	if err := CheckPrefix(c.Prefix); err != nil {
		return err
	}
	if c.Capacity.Max != "auto" {
		if n, err := strconv.Atoi(c.Capacity.Max); err != nil || n < 1 {
			return fmt.Errorf("capacity.max_environments must be auto or a positive number")
		}
	}
	switch c.Auth.Kind {
	case "admin-link":
	case "oidc":
		if c.Auth.Issuer == "" || c.Auth.ClientID == "" {
			return fmt.Errorf("auth.kind oidc needs issuer and client_id")
		}
	case "shared":
		if c.Auth.Service == "" {
			return fmt.Errorf("auth.kind shared needs service")
		}
	default:
		return fmt.Errorf("auth.kind %q: use admin-link, oidc or shared", c.Auth.Kind)
	}
	return nil
}

var prefixRE = regexp.MustCompile(`^[a-z][a-z0-9]{0,9}$`)

// CheckPrefix refuses what cannot begin the names of an installation's projects.
func CheckPrefix(prefix string) error {
	if !prefixRE.MatchString(prefix) {
		return fmt.Errorf("prefix %q must be 1-10 lowercase letters and digits", prefix)
	}
	return nil
}

// Misread says which settings have no effect because of their format, because
// another one overrides them, or because they name a variable that is not set.
// Bento starts without them.
func (c *Config) Misread() []string {
	var out []string
	if v := c.Git.TokenExpires; v != "" {
		if _, err := time.Parse(time.DateOnly, v); err != nil {
			out = append(out, fmt.Sprintf("git.token_expires %q is not a date like 2027-01-31, so nobody is warned before the token ends.", v))
		}
	}
	if _, err := time.Parse("15:04", c.Baseline.At); err != nil {
		out = append(out, fmt.Sprintf("baseline.at %q is not a time like 02:00, so the nightly check runs at 02:00.", c.Baseline.At))
	}
	unset := func(setting, file, env string) {
		if token, err := Secret(file, env); env != "" && token == "" && err == nil {
			out = append(out, fmt.Sprintf("%s names the variable %s, which is not set or empty here, so no token is sent.", setting, env))
		}
	}
	unset("git.token_env", c.Git.TokenFile, c.Git.TokenEnv)
	unset("registry.token_env", c.Registry.TokenFile, c.Registry.TokenEnv)
	if l := c.Registry.Runners; l != nil {
		unset("registry.runners.token_env", l.TokenFile, l.TokenEnv)
	}
	if b := c.Blob; b.Bucket != "" && b.Insecure && strings.HasPrefix(b.Endpoint, "https://") {
		out = append(out, fmt.Sprintf("blob.endpoint %s says https, but blob.insecure is set, so snapshots and logs travel without encryption. Remove blob.insecure to use https.", b.Endpoint))
	}
	return out
}

// Database is the path of the control service's database.
func (c *Config) Database() string { return filepath.Join(c.DataDir, "bento.db") }

func (c *Config) Naming() core.Naming { return core.Naming{Prefix: c.Prefix} }

// Limit is the effective limit of a component.
func (c *Config) Limit(component string) core.Limit {
	d := c.Limits.Defaults
	e := c.Limits.Components[component]
	if component == core.GateService {
		d = c.Limits.Gate
	}
	if e.Memory != 0 {
		d.Memory = e.Memory
	}
	if e.Reserve != 0 {
		d.Reserve = e.Reserve
	}
	if e.CPUs != 0 {
		d.CPUs = e.CPUs
	}
	// Docker refuses a container that reserves more than its limit.
	return core.Limit{Reserve: int64(min(d.Reserve, d.Memory)), Memory: int64(d.Memory), CPUs: d.CPUs}
}

// OwnReserve reports whether the reserve of a component was chosen for it. The
// gate has an entry of its own, also when the config leaves it out.
func (c *Config) OwnReserve(component string) bool {
	return component == core.GateService || c.Limits.Components[component].Reserve != 0
}

func (c *Config) PIDs(component string) int {
	if n := c.Limits.Components[component].PIDs; n != 0 {
		return n
	}
	if component == core.GateService {
		return c.Limits.Gate.PIDs
	}
	return c.Limits.Defaults.PIDs
}

func (c *Config) Quota(k core.IdentityKind) Quota {
	if k == core.IdentityAgent {
		return c.Quotas.Agents
	}
	return c.Quotas.People
}

// Secret reads a credential from a file or an environment variable.
func Secret(file, env string) (string, error) {
	if env != "" {
		if v := os.Getenv(env); v != "" {
			return v, nil
		}
	}
	if file == "" {
		return "", nil
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

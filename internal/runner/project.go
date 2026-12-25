package runner

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"bento/internal/atomicfile"
	"bento/internal/core"
	"bento/internal/secret"
)

var projectRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,100}$`)

// record is what the runner remembers about a project beside its Compose file.
type record struct {
	Name     string                       `json:"name"`
	Env      core.EnvID                   `json:"env"`
	Revision int                          `json:"revision"` // of the last apply
	Services map[string]core.ProjectEntry `json:"services"`
	Subnets  map[string]netip.Prefix      `json:"subnets,omitempty"` // by network
	// Reload names the services that still have to be told about a replaced one.
	Reload []string `json:"reload,omitempty"`
	// Asleep has the run that was ended because nobody used it, by service. See sleep.go.
	Asleep map[string]string `json:"asleep,omitempty"`
	// Sensitive names the variables whose values are redacted, never the values.
	Sensitive map[string][]string `json:"sensitive"`
	// Pieces says where the secrets are inside a composed value, by service and variable.
	Pieces map[string]map[string][]layout `json:"pieces,omitempty"`
}

// layout holds for the values of one length: a container that still has an
// older value is not cut at the wrong places.
type layout struct {
	Length int      `json:"length"`
	Pieces [][2]int `json:"pieces"` // start and end
}

// layouts are enough for the containers of an update that is under way.
const maxLayouts = 8

func layoutOf(v core.Value) layout {
	l := layout{Length: len(v.V)}
	for _, p := range v.Pieces {
		if at := strings.Index(v.V, p); at >= 0 && p != "" {
			l.Pieces = append(l.Pieces, [2]int{at, at + len(p)})
		}
	}
	return l
}

func (l layout) cut(value string) (pieces []string) {
	for _, p := range l.Pieces {
		if len(value) == l.Length && 0 <= p[0] && p[0] <= p[1] && p[1] <= len(value) {
			pieces = append(pieces, value[p[0]:p[1]])
		}
	}
	return pieces
}

// composeFile is a parsed Compose project, as far as the runner cares.
type composeFile struct {
	raw      []byte
	services map[string]composeService
	networks []string
	volumes  []string
}

type composeService struct {
	image    string
	job      bool
	labels   map[string]string
	vars     []string // host-side variables it refers to
	report   string   // name of the volume at core.ReportDir
	networks []string
}

// variableRE also matches $$, which Compose turns into a plain $.
var variableRE = regexp.MustCompile(`\$\$|\$\{(BENTO_[A-Za-z0-9_]+)`)

func parseCompose(raw []byte) (composeFile, error) {
	invalid := func(err error) (composeFile, error) {
		return composeFile{}, core.Wrap(core.ReasonApplyFailed, err, "the compose file is not readable")
	}
	var doc struct {
		Services map[string]yaml.Node `yaml:"services"`
		Networks map[string]yaml.Node `yaml:"networks"`
		Volumes  map[string]yaml.Node `yaml:"volumes"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return invalid(err)
	}
	f := composeFile{
		raw: raw, services: map[string]composeService{},
		networks: slices.Sorted(maps.Keys(doc.Networks)), volumes: slices.Sorted(maps.Keys(doc.Volumes)),
	}
	for name, node := range doc.Services {
		var s struct {
			Image    string            `yaml:"image"`
			Profiles []string          `yaml:"profiles"`
			Labels   map[string]string `yaml:"labels"`
			Volumes  []yaml.Node       `yaml:"volumes"`
			Networks yaml.Node         `yaml:"networks"`
		}
		if err := node.Decode(&s); err != nil {
			return invalid(fmt.Errorf("service %s: %w", name, err))
		}
		text, err := yaml.Marshal(&node)
		if err != nil {
			return invalid(err)
		}
		cs := composeService{image: s.Image, job: len(s.Profiles) > 0, labels: s.Labels}
		// A list of names, or names with settings.
		if s.Networks.Kind == yaml.MappingNode {
			var named map[string]yaml.Node
			err = s.Networks.Decode(&named)
			cs.networks = slices.Sorted(maps.Keys(named))
		} else if s.Networks.Kind != 0 {
			err = s.Networks.Decode(&cs.networks)
		}
		if err != nil {
			return invalid(fmt.Errorf("networks of service %s: %w", name, err))
		}
		for _, node := range s.Volumes {
			var v struct{ Type, Source, Target string }
			if node.Kind == yaml.MappingNode && node.Decode(&v) == nil && v.Type == "volume" && v.Target == core.ReportDir {
				cs.report = v.Source
			}
		}
		for _, m := range variableRE.FindAllStringSubmatch(string(text), -1) {
			if m[1] != "" && !slices.Contains(cs.vars, m[1]) {
				cs.vars = append(cs.vars, m[1])
			}
		}
		f.services[name] = cs
	}
	return f, nil
}

// running are the services that `up` starts: every one that is not a job.
func (f composeFile) running() []string {
	var out []string
	for name, s := range f.services {
		if !s.job {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// check refuses what the runner could not manage after it was started.
func (f composeFile) check(prefix string, services []string, values core.Values) error {
	env := map[string]bool{}
	for service, vars := range values {
		for name := range vars {
			env[core.ComposeVar(service, name)] = true
		}
	}
	for _, name := range services {
		s, ok := f.services[name]
		if !ok {
			return core.Errorf(core.ReasonInvalidRequest, "the project has no service %q", name)
		}
		fail := func(format string, a ...any) error {
			e := core.Errorf(core.ReasonApplyFailed, format, a...)
			e.Component = name
			return e
		}
		if s.labels[labelPrefix] != prefix {
			return fail("service %s has label %s=%q, this host manages %q", name, labelPrefix, s.labels[labelPrefix], prefix)
		}
		for _, v := range s.vars {
			if !env[v] {
				return fail("no value was delivered for %s", v)
			}
		}
	}
	return nil
}

// environ is what the compose process gets.
func environ(values core.Values) []string {
	var out []string
	for service, vars := range values {
		for name, v := range vars {
			out = append(out, core.ComposeVar(service, name)+"="+v.V)
		}
	}
	return append(out, "COMPOSE_DISABLE_ENV_FILE=1")
}

// projects keeps the records and directories of all projects on the host.
type projects struct {
	dir     string
	host    core.HostID
	prefix  string
	runtime string // sandbox runtime for the containers built from a repository

	mu      sync.Mutex
	records map[string]record
}

func (p *projects) open() error {
	p.records = map[string]record{}
	if err := os.MkdirAll(p.dir, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(p.dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(p.dir, e.Name(), "project.json"))
		var r record
		if err == nil {
			err = json.Unmarshal(raw, &r)
		}
		if err != nil {
			slog.Warn("a project directory has no readable record", "project", e.Name(), "error", err)
			continue
		}
		p.records[r.Name] = r
	}
	return nil
}

func (p *projects) get(name string) (record, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r, ok := p.records[name]
	return r, ok
}

func (p *projects) all() []record {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.SortedFunc(maps.Values(p.records), func(a, b record) int { return strings.Compare(a.Name, b.Name) })
}

func (p *projects) path(name string, file string) string { return filepath.Join(p.dir, name, file) }

// save stores the project before anything is started from it. An apply raises
// the revision; a job of a later revision does not, because the services it
// belongs to are not running yet.
//
// only names the services that are about to change; empty means all. The others
// keep their entries, which describe the containers that still run.
func (p *projects) save(project core.Project, file composeFile, fileName string, values core.Values, only []string, applied bool) (record, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	old := p.records[project.Name]
	if project.Revision < old.Revision {
		return old, core.Errorf(core.ReasonConflict, "revision %d of %s is older than revision %d on this host", project.Revision, project.Name, old.Revision)
	}
	r := record{
		Name: project.Name, Env: project.Env, Revision: project.Revision,
		Services: map[string]core.ProjectEntry{}, Subnets: old.Subnets, Reload: old.Reload, Asleep: old.Asleep, Sensitive: map[string][]string{},
	}
	if !applied {
		r.Revision = old.Revision
	}
	if len(only) > 0 {
		maps.Copy(r.Services, old.Services)
	}
	for _, s := range project.Services {
		if _, have := r.Services[s.Service]; !have || slices.Contains(only, s.Service) {
			r.Services[s.Service] = s
		}
	}
	// Names are only added: a container from before may still hold a value under an older name.
	maps.Copy(r.Sensitive, old.Sensitive)
	r.Pieces = maps.Clone(old.Pieces)
	for service, vars := range values {
		names := slices.Clone(r.Sensitive[service])
		pieces := maps.Clone(r.Pieces[service])
		for name, v := range vars {
			if v.Sensitive && !slices.Contains(names, name) {
				names = append(names, name)
			}
			if l := layoutOf(v); v.Sensitive && len(l.Pieces) > 0 {
				same := func(o layout) bool { return o.Length == l.Length && slices.Equal(o.Pieces, l.Pieces) }
				list := append(slices.DeleteFunc(slices.Clone(pieces[name]), same), l)
				if pieces == nil {
					pieces = map[string][]layout{}
				}
				pieces[name] = list[max(0, len(list)-maxLayouts):]
			}
		}
		if len(pieces) > 0 {
			if r.Pieces == nil {
				r.Pieces = map[string]map[string][]layout{}
			}
			r.Pieces[service] = pieces
		}
		slices.Sort(names)
		r.Sensitive[service] = names
	}
	if err := os.MkdirAll(filepath.Join(p.dir, r.Name), 0o700); err != nil {
		return r, err
	}
	if err := atomicfile.Write(p.path(r.Name, fileName), file.raw, 0o600); err != nil {
		return r, err
	}
	if err := atomicfile.Write(p.path(r.Name, hostName(fileName)), p.hostPart(file), 0o600); err != nil {
		return r, err
	}
	return r, p.store(r)
}

// store needs p.mu.
func (p *projects) store(r record) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := atomicfile.Write(p.path(r.Name, "project.json"), raw, 0o600); err != nil {
		return err
	}
	p.records[r.Name] = r
	return nil
}

type object = map[string]any

// setSubnets fixes the addresses of the project's networks in a Compose file
// that is passed after the project's own.
func (p *projects) setSubnets(name string, subnets map[string]netip.Prefix) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	r, ok := p.records[name]
	if !ok {
		return fmt.Errorf("project %s is not stored", name)
	}
	list := object{}
	for network, subnet := range subnets {
		list[network] = object{
			"labels": object{labelHost: string(p.host)},
			"ipam":   object{"config": []object{{"subnet": subnet.String()}}},
		}
	}
	raw, err := yaml.Marshal(object{"networks": list})
	if err != nil {
		return err
	}
	if err := atomicfile.Write(p.path(name, networksName), raw, 0o600); err != nil {
		return err
	}
	r.Subnets = subnets
	return p.store(r)
}

func (p *projects) setReload(name string, services []string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.records[name]
	if len(r.Reload) == 0 && len(services) == 0 {
		return nil
	}
	r.Reload = slices.Compact(slices.Sorted(slices.Values(services)))
	return p.store(r)
}

// mark is the run of a service that was ended for sleep; empty for none.
func (p *projects) mark(name, service string) string {
	r, _ := p.get(name)
	return r.Asleep[service]
}

func (p *projects) markAsleep(name, service, run string) error {
	return p.setMark(name, func(marks map[string]string) { marks[service] = run })
}

// markAwake takes a mark away, unless another one has taken its place.
func (p *projects) markAwake(name, service, mark string) error {
	return p.setMark(name, func(marks map[string]string) {
		if marks[service] == mark {
			delete(marks, service)
		}
	})
}

func (p *projects) setMark(name string, change func(marks map[string]string)) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	r, ok := p.records[name]
	marks := maps.Clone(r.Asleep)
	if marks == nil {
		marks = map[string]string{}
	}
	change(marks)
	if maps.Equal(marks, r.Asleep) {
		return nil
	}
	if !ok {
		return fmt.Errorf("project %s is not stored", name)
	}
	r.Asleep = marks
	return p.store(r)
}

const networksName = "networks.yaml"

func hostName(file string) string { return strings.TrimSuffix(file, ".yaml") + ".host.yaml" }

// hostPart is the Compose file with what this host adds to the services: its
// mark, by which it finds them again, and the sandbox runtime.
func (p *projects) hostPart(file composeFile) []byte {
	services, volumes := object{}, object{}
	for name := range file.services {
		s := object{"labels": object{labelHost: string(p.host)}}
		// Without a commit it is the gate or a database server: an official image, which no branch controls.
		if p.runtime != "" && file.services[name].labels[labelCommit] != "" {
			s["runtime"] = p.runtime
		}
		services[name] = s
	}
	for _, name := range file.volumes {
		// Without the host: Compose offers to replace a volume whose labels changed.
		volumes[name] = object{"labels": object{labelPrefix: p.prefix}}
	}
	raw, _ := yaml.Marshal(object{"services": services, "volumes": volumes})
	return raw
}

// compose builds a docker compose command for a stored file.
func (p *projects) compose(name, file string, args ...string) []string {
	base := []string{"compose", "--project-name", name, "--progress", "plain", "--file", p.path(name, file), "--file", p.path(name, hostName(file))}
	if r, _ := p.get(name); len(r.Subnets) > 0 {
		base = append(base, "--file", p.path(name, networksName))
	}
	return append(base, args...)
}

func (p *projects) remove(name string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := os.RemoveAll(filepath.Join(p.dir, name)); err != nil {
		return err
	}
	delete(p.records, name)
	return nil
}

// images lists what the stored Compose files refer to.
func (p *projects) images() map[string]bool {
	out := map[string]bool{}
	files, _ := filepath.Glob(filepath.Join(p.dir, "*", "*.yaml"))
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if f, err := parseCompose(raw); err == nil {
			for _, s := range f.services {
				out[s.image] = true
			}
		}
	}
	return out
}

// secrets knows the sensitive values of each project. They stay for the life
// of the process, because a container may still print a value that was rotated.
type secrets struct {
	mu       sync.Mutex
	projects map[string]*projectSecrets
}

type projectSecrets struct {
	values   map[string]bool
	redactor *secret.Redactor
}

func (s *secrets) add(project string, values ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.projects[project]
	if p == nil {
		p = &projectSecrets{values: map[string]bool{}}
		s.projects[project] = p
	}
	before := len(p.values)
	for _, v := range values {
		if v != "" {
			p.values[v] = true
		}
	}
	if len(p.values) > before {
		p.redactor = secret.NewRedactor(slices.Sorted(maps.Keys(p.values)))
	}
}

func (s *secrets) addValues(project string, values core.Values) {
	var list []string
	for _, vars := range values {
		for _, v := range vars {
			if v.Sensitive {
				list = append(append(list, v.V), v.Pieces...)
			}
		}
	}
	s.add(project, list...)
}

func (s *secrets) redact(project, text string) string {
	s.mu.Lock()
	var r *secret.Redactor
	if p := s.projects[project]; p != nil {
		r = p.redactor
	}
	s.mu.Unlock()
	if r == nil {
		return text
	}
	return r.Redact(text)
}

// notSecret are variables that every container has or that bento sets itself.
var notSecret = regexp.MustCompile(`(?i)^(PATH|HOME|HOSTNAME|TERM|LANG|LC_.*|.*_PROXY|BENTO_GATE_CONFIG|BENTO_DOOR_CONFIG|BENTO_NGINX_CONF)$`)

// recover rebuilds a project's values from its containers after a restart.
// Without a record it is not known which are sensitive, so all are.
func (s *secrets) recover(r record, known bool, list []container) {
	for _, c := range list {
		names, pieces := r.Sensitive[c.label(labelService)], r.Pieces[c.label(labelService)]
		var values []string
		for _, kv := range c.Config.Env {
			name, value, _ := strings.Cut(kv, "=")
			if slices.Contains(names, name) || (!known && !notSecret.MatchString(name)) {
				values = append(values, value)
			}
			for _, l := range pieces[name] {
				values = append(values, l.cut(value)...)
			}
		}
		s.add(c.label(labelProject), values...)
	}
}

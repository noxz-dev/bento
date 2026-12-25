// Package lab stands in for everything outside Bento, on one machine: a Git host
// with the repositories of /examples/shop, a container registry, and a pipeline
// for each repository that builds and pushes an image on every push. It also
// writes a config file that Bento starts with.
//
// Everything here is made up: people, tokens and passwords.
package lab

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"bento/internal/catalog"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/provider/azuredevops"
	"bento/internal/provider/fakehost"
)

const (
	// The addresses the example files use. The lab replaces them with its own.
	exampleRegistry = "registry.shop.example"
	exampleAuth     = "auth.shop.example"

	registryPath = "platform" // below the registry's address
	projectPath  = "/ShopCollection/Shop"
	gitToken     = "lab-git-token-not-a-secret"

	registryImage = "registry:2"
	nginxImage    = "nginx:stable-alpine"
	label         = "bento.lab"
)

// DefaultDir is the folder of a lab whose command names none.
func DefaultDir() string { return filepath.Join(os.TempDir(), "bento-lab") }

type Options struct {
	Dir     string // for the config and Bento's data; default a temporary one that Close removes
	GitPort int    // 0 picks a free port, also for the next one
	Listen  int    // the port Bento will listen on
	// RegistryPort stays the same over restarts for a Bento that outlives the lab.
	RegistryPort int
	// SharedSignIn makes Bento's own dashboard use the shop's auth service.
	SharedSignIn bool
	Edit         func(*config.Config) // last change to the config before it is written
	Log          *slog.Logger
}

type Lab struct {
	ID        string // part of every name the lab gives a container
	Prefix    string // of everything Bento creates with this lab's config
	Dir       string
	Config    string // path of bento.yaml
	GitURL    string // git.url
	Registry  string // host:port
	BentoAddr string // host:port Bento should listen on
	Host      *fakehost.Host

	opts     Options
	examples string
	log      *slog.Logger
	server   *http.Server
	git      *azuredevops.Provider
	rewrite  *strings.Replacer
	arch     string
	ownDir   bool // Dir is a temporary one
	claimed  bool // Dir held nothing of labFiles, so all of them are this lab's
	repos    []core.RepoName
	cfg      *config.Config

	ctx     context.Context // of the pipelines
	stop    context.CancelFunc
	running sync.WaitGroup
	slots   chan struct{}

	mu        sync.Mutex
	branches  map[core.RepoName]map[string]bool
	pipelines map[core.RepoName]*pipeline
	builds    []*build
	tokens    map[core.RepoName]string // for the image hint
}

// New starts the Git host and the registry, loads the example repositories, and
// queues a build of each. It needs Docker and a Go toolchain. Call Close.
func New(ctx context.Context, o Options) (_ *Lab, err error) {
	id := strings.ToLower(rand.Text()[:6])
	l := &Lab{
		ID: id, Prefix: "lab" + id, Dir: o.Dir, opts: o, log: o.Log, slots: make(chan struct{}, 3), Host: fakehost.New(gitToken),
		branches: map[core.RepoName]map[string]bool{}, pipelines: map[core.RepoName]*pipeline{}, tokens: map[core.RepoName]string{},
	}
	if l.log == nil {
		l.log = slog.New(slog.DiscardHandler)
	}
	l.Host.SetTokenOwner(fakehost.User{Name: `SHOP\svc-bento`, Display: "Bento service account"})
	l.ctx, l.stop = context.WithCancel(context.WithoutCancel(ctx))
	defer func() {
		if err != nil {
			err = errors.Join(err, l.Close())
		}
	}()
	if l.examples, err = findExamples(); err != nil {
		return nil, err
	}
	if l.Dir == "" {
		if l.Dir, err = os.MkdirTemp("", "bento-lab-"); err != nil {
			return nil, err
		}
		l.ownDir = true
	}
	if l.Dir, err = filepath.Abs(l.Dir); err != nil {
		return nil, err
	}
	if err = os.MkdirAll(l.Dir, 0o700); err != nil {
		return nil, err
	}
	for _, name := range labFiles {
		if _, err := os.Lstat(filepath.Join(l.Dir, name)); err == nil {
			return nil, fmt.Errorf("%s holds %s already, and a lab replaces and removes it; move it away or name another folder", l.Dir, name)
		}
	}
	l.claimed = true
	if l.arch, err = docker(ctx, "version", "--format", "{{.Server.Arch}}"); err != nil {
		return nil, fmt.Errorf("the lab needs Docker: %w", err)
	}

	ports, err := FreePorts(1 + len(serverPorts))
	if err != nil {
		return nil, err
	}
	l.BentoAddr = "127.0.0.1:" + strconv.Itoa(cmp.Or(o.Listen, ports[0]))
	shared := map[string]map[int]int{}
	for i, s := range serverPorts {
		if shared[s.name] == nil {
			shared[s.name] = map[int]int{}
		}
		shared[s.name][s.port] = ports[1+i]
	}
	if err = l.startRegistry(ctx); err != nil {
		return nil, err
	}
	l.rewrite = strings.NewReplacer(exampleRegistry, l.Registry, exampleAuth, sharedHost()+":"+strconv.Itoa(shared["auth"][8090]))

	listener, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(o.GitPort))
	if err != nil {
		return nil, err
	}
	l.GitURL = "http://" + listener.Addr().String() + projectPath
	l.server = &http.Server{Handler: l.handler(), ReadHeaderTimeout: 10 * time.Second}
	l.running.Go(func() { _ = l.server.Serve(listener) })
	if l.git, err = azuredevops.New(config.Git{URL: l.GitURL}, func() (string, error) { return gitToken, nil }); err != nil {
		return nil, err
	}

	if err = l.writeConfig(shared); err != nil {
		return nil, err
	}
	for _, repo := range l.repos {
		files, err := l.exampleFiles(repo)
		if err != nil {
			return nil, err
		}
		l.Host.CreateRepository(repo)
		if _, err := l.Push(repo, "main", files); err != nil {
			return nil, err
		}
	}
	return l, l.writeState()
}

// serverPorts are the ports the shared servers of the shop publish.
var serverPorts = []struct {
	name string
	port int
}{{"postgres", 5432}, {"mongodb", 27017}, {"clickhouse", 8123}, {"clickhouse", 9000}, {"rabbitmq", 5672}, {"rabbitmq", 15672}, {"auth", 8090}}

// sharedHost is where a browser on this machine finds what Bento's platform
// project publishes; see config.SharedServers.Bind.
func sharedHost() string {
	if runtime.GOOS == "darwin" {
		return "localhost"
	}
	return "172.17.0.1"
}

func findExamples() (string, error) {
	_, source, _, _ := runtime.Caller(0)
	candidates := []string{filepath.Join(filepath.Dir(source), "..", "..", "examples"), "examples"}
	for _, c := range candidates {
		if _, err := os.Stat(filepath.Join(c, "shop", "catalog.yaml")); err == nil {
			return filepath.Abs(c)
		}
	}
	return "", fmt.Errorf("no example repositories in %s", strings.Join(candidates, " or "))
}

// FreePorts chooses below the ranges from which macOS and Linux take the ports of
// outgoing connections and Docker its random ones. One of those could take a
// port before its server starts.
func FreePorts(n int) ([]int, error) {
	var out []int
	for range 1000 {
		port := 20000 + mathrand.IntN(12000)
		ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			continue
		}
		defer ln.Close() // all stay open until every port is chosen
		if out = append(out, port); len(out) == n {
			return out, nil
		}
	}
	return nil, errors.New("no free ports between 20000 and 32000")
}

const configHead = `# Written by the lab for the example shop. Every name, token and password is made up.
# Start Bento with: bento serve --config %s
`

func (l *Lab) writeConfig(shared map[string]map[int]int) error {
	raw, err := os.ReadFile(filepath.Join(l.examples, "shop", "catalog.yaml"))
	if err != nil {
		return err
	}
	text := l.rewrite.Replace(string(raw))
	cat, err := catalog.ParseCentral([]byte(text))
	if err != nil {
		return err
	}
	l.repos = slices.Sorted(maps.Keys(cat.Repositories()))

	seconds := func(n int) core.Duration { return core.Duration(time.Duration(n) * time.Second) }
	identities, people := map[string]string{}, []string{}
	for name, p := range People {
		identities[p.Name] = Email(name)
		people = append(people, Email(name))
	}
	slices.Sort(people)
	c := config.Config{
		BaseDomain: "envs.localhost", ControlHost: "bento.localhost", InsecureTLS: true, Listen: l.BentoAddr,
		DataDir: "data", Prefix: l.Prefix,
		Git:      config.Git{Kind: "azuredevops", URL: l.GitURL, TokenFile: "git-token"},
		Registry: config.Registry{URL: l.Registry + "/" + registryPath, User: "lab", TokenFile: "registry-token", Insecure: true},
		Nginx:    l.Registry + "/" + registryPath + "/" + nginxImage,
		Auth:     config.Auth{Admins: people[:1]},
		// The shop's processes need about 20 MB each. One environment reserves about
		// 250 MB, so several fit beside the shared servers in 6 GB.
		Limits: config.Limits{
			Defaults: config.LimitEntry{Reserve: 32 << 20, Memory: 160 << 20, CPUs: 1, PIDs: 256},
			Gate:     config.LimitEntry{Reserve: 24 << 20, Memory: 64 << 20},
		},
		Capacity: config.Capacity{SystemReserve: 512 << 20, SharedServers: 3 << 30},
		Quotas: config.Quotas{
			People: config.Quota{ChangesPerMinute: 120},
			Agents: config.Quota{ChangesPerMinute: 120},
		},
		Intake:     config.Intake{PollEvery: seconds(2), CommentsEvery: seconds(2), ImageEvery: seconds(2), ImageTimeout: seconds(300)},
		Baseline:   config.BaselineCheck{TestJob: "e2e"},
		Lifetime:   config.Lifetime{Grace: seconds(30)},
		Shared:     config.SharedServers{Ports: shared},
		Identities: identities,
	}
	if l.opts.SharedSignIn {
		c.Auth = config.Auth{Kind: "shared", Service: "auth"}
	}
	if l.opts.Edit != nil {
		l.opts.Edit(&c)
	}
	l.Config = filepath.Join(l.Dir, "bento.yaml")
	body, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	for name, content := range map[string]string{
		"bento.yaml": fmt.Sprintf(configHead, l.Config) + string(body), "catalog.yaml": text,
		"git-token": gitToken + "\n", "registry-token": "lab-registry-token-not-a-secret\n",
	} {
		if err := os.WriteFile(filepath.Join(l.Dir, name), []byte(content), 0o600); err != nil {
			return err
		}
	}
	l.cfg, err = config.Load(l.Config)
	return err
}

// Loaded is the config Bento will see, with its defaults.
func (l *Lab) Loaded() *config.Config { return l.cfg }

const stateFile = "lab.json"

// state lets a later command find a running lab, or clean up after a dead one.
type state struct {
	ID       string `json:"id"`
	Prefix   string `json:"prefix"`
	Registry string `json:"registry"`
	Git      string `json:"git"` // http://host:port
}

func (l *Lab) writeState() error {
	raw, err := json.MarshalIndent(state{l.ID, l.Prefix, l.Registry, strings.TrimSuffix(l.GitURL, projectPath)}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(l.Dir, stateFile), raw, 0o600)
}

func readState(dir string) (state, error) {
	var s state
	raw, err := os.ReadFile(filepath.Join(dir, stateFile))
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(raw, &s)
}

// Close stops the pipelines and removes every container, volume, network and
// image that belongs to this lab, also what Bento created with its config. Stop
// Bento first, or it creates them again.
func (l *Lab) Close() error {
	l.mu.Lock() // no push may start a build after this
	l.stop()
	l.mu.Unlock()
	if l.server != nil {
		_ = l.server.Close()
	}
	l.running.Wait()
	var err error
	if l.arch != "" { // else Docker never answered
		err = remove(state{ID: l.ID, Prefix: l.Prefix, Registry: l.Registry})
	}
	switch {
	case l.ownDir:
		err = errors.Join(err, os.RemoveAll(l.Dir))
	case l.claimed:
		err = errors.Join(err, removeFiles(l.Dir))
	}
	return err
}

// labFiles are what a lab and its Bento write into the folder.
var labFiles = []string{"bento.yaml", "catalog.yaml", "git-token", "registry-token", "secret.key", "data", stateFile}

// removeFiles empties a lab's folder. The folder itself may be one a person
// chose, so only what belongs to a lab goes. Bento's data goes too, because the
// Git host it describes is gone.
func removeFiles(dir string) error {
	var errs []error
	for _, name := range labFiles {
		errs = append(errs, os.RemoveAll(filepath.Join(dir, name)))
	}
	return errors.Join(errs...)
}

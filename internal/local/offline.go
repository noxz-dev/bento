package local

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"bento/internal/catalog"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/local/bundle"
	"bento/internal/provider/checkout"
	"bento/internal/registry"
	"bento/internal/resolver"
)

// fromCatalog makes the bundle on this machine: the catalog and the settings
// come from files, the newest main versions from the Git host and the registry,
// both with the logins that git and docker have here.
func (m *machine) fromCatalog(ctx context.Context, file, remote string) (bundle.Bundle, error) {
	cat, err := catalog.LoadCentral(file)
	if err != nil {
		return bundle.Bundle{}, core.Wrap(core.ReasonCatalogInvalid, err, "read the catalog %s", file)
	}
	cfg, err := settingsBeside(file, cat)
	if err != nil {
		return bundle.Bundle{}, err
	}
	if errs := catalog.Validate(cat.Components, cat, cfg.Registry.URL, cfg.BaseDomain); len(errs) > 0 {
		return bundle.Bundle{}, errs[0]
	}
	st, _, err := vault(m.home.file("catalog"))
	if err != nil {
		return bundle.Bundle{}, err
	}
	defer st.Close()
	user, password, err := registryLogin(ctx, cfg.Registry.URL)
	if err != nil {
		return bundle.Bundle{}, err
	}
	cfg.Registry.User = cmp.Or(user, cfg.Registry.User)
	reg := registry.New(cfg.Registry, func() (string, error) {
		if password != "" {
			return password, nil
		}
		return config.Secret(cfg.Registry.TokenFile, cfg.Registry.TokenEnv)
	})
	central := func() core.Catalog { return cat }
	git := &mirrors{Provider: checkout.New(), dir: m.home.file("git"), sibling: remote, fetched: map[core.RepoName]error{}}
	loader := &catalog.Loader{Provider: git, Store: st, Central: central}
	res := resolver.New(resolver.Deps{Provider: git, Registry: reg, Store: st, Loader: loader, Central: central, Config: cfg})
	nginx, err := bundle.Pin(ctx, reg, cfg.Nginx)
	if err != nil {
		return bundle.Bundle{}, err
	}
	base, configs, err := newestImages(ctx, git, reg, loader, cat)
	if err != nil {
		return bundle.Bundle{}, err
	}
	if nginx == "" && len(configs) > 0 {
		for _, name := range configs {
			delete(base.Commits, name)
		}
		fmt.Fprintf(m.progress, "Left out: %s. The registry has no image %s; name one that it has as nginx_image in %s\n", list(configs), cfg.Nginx, beside(file))
	}
	src := &bundle.Source{Store: st, Provider: git, Registry: reg, Resolver: fixedMain{res, base}, Central: central, Config: func() *config.Config { return cfg }}
	return src.Bundle(ctx, "")
}

// fixedMain is a resolver for which main is already known.
type fixedMain struct {
	*resolver.Resolver
	base core.Baseline
}

func (f fixedMain) NewestMain(context.Context) (core.Baseline, error) { return f.base, nil }

func beside(file string) string { return filepath.Join(filepath.Dir(file), "bento.yaml") }

// settingsBeside takes the registry, the limits and the nginx image from a
// bento.yaml next to the catalog. Without one the registry is what the images
// have in common, and the limits are the defaults.
func settingsBeside(file string, cat core.Catalog) (*config.Config, error) {
	var c config.Config
	beside := beside(file)
	raw, err := os.ReadFile(beside)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err := yaml.Unmarshal(raw, &c); err != nil {
		return nil, core.Wrap(core.ReasonInvalidRequest, err, "read %s", beside)
	}
	if c.Registry.URL == "" {
		common := ""
		for _, d := range cat.Components {
			dir := path.Dir(d.Image)
			if d.Image == "" || dir == "." {
				continue
			}
			for common != "" && dir != common && !strings.HasPrefix(dir, common+"/") {
				if common = path.Dir(common); common == "." {
					return nil, core.Errorf(core.ReasonCatalogInvalid, "the images of the catalog have no registry in common; name it in %s", beside)
				}
			}
			common = cmp.Or(common, dir)
		}
		c.Registry.URL = common
	}
	host, _, _ := strings.Cut(c.Registry.URL, "/")
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	if ip := net.ParseIP(host); host == "localhost" || ip.IsLoopback() {
		c.Registry.Insecure = true // as Docker sees it
	}
	c.ApplyDefaults(filepath.Dir(file))
	return &c, nil
}

// registryLogin reads the login that docker has for the registry, the way
// docker does.
func registryLogin(ctx context.Context, url string) (user, password string, err error) {
	host, _, _ := strings.Cut(url, "/")
	dir := os.Getenv("DOCKER_CONFIG")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", "", err
		}
		dir = filepath.Join(home, ".docker")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", "", nil
	}
	var c struct {
		Auths       map[string]struct{ Auth string }
		CredHelpers map[string]string
		CredsStore  string
	}
	if err == nil {
		err = json.Unmarshal(raw, &c)
	}
	if err != nil {
		return "", "", fmt.Errorf("read the settings of docker: %w", err)
	}
	login, listed := c.Auths[host]
	if login.Auth != "" {
		plain, err := base64.StdEncoding.DecodeString(login.Auth)
		user, password, _ := strings.Cut(string(plain), ":")
		return user, strings.TrimRight(password, "\x00"), err
	}
	helper := c.CredHelpers[host]
	if helper == "" && listed {
		helper = c.CredsStore
	}
	if helper == "" {
		return "", "", nil
	}
	cmd := exec.CommandContext(ctx, "docker-credential-"+helper, "get")
	cmd.Stdin = strings.NewReader(host)
	out, err := cmd.Output()
	if err != nil {
		return "", "", core.Wrap(core.ReasonRegistryUnavailable, err, "docker has no usable login for %s; run docker login %s", host, host)
	}
	var got struct{ Username, Secret string }
	err = json.Unmarshal(out, &got)
	return got.Username, got.Secret, err
}

// ---- the Git host, through git -------------------------------------------------------

const history = 20 // commits of main in which an image is looked for

// mirrors reads the main branch of the repositories next to a checkout's origin.
type mirrors struct {
	*checkout.Provider // answers what git alone cannot
	dir                string
	sibling            string // the address of one of them
	fetched            map[core.RepoName]error
}

const mainRef = "refs/heads/bento-main"

func (g *mirrors) git(ctx context.Context, repo core.RepoName, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--git-dir", g.path(repo)}, args...)...)
	cmd.Env = append(cmd.Environ(), "LC_ALL=C", "GIT_TERMINAL_PROMPT=0")
	var out, problem bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &problem
	if err := cmd.Run(); err != nil {
		return nil, core.Wrap(core.ReasonGitUnavailable, errors.New(cmp.Or(strings.TrimSpace(problem.String()), err.Error())), "git cannot read the repository %s", repo)
	}
	return out.Bytes(), nil
}

func (g *mirrors) path(repo core.RepoName) string {
	return filepath.Join(g.dir, hash(g.sibling)[:8]+"-"+strings.ReplaceAll(string(repo), "/", "_")+".git")
}

// remote is the address of another repository on the same host.
func (g *mirrors) remote(repo core.RepoName) string {
	name, suffix := strings.CutSuffix(strings.TrimSuffix(g.sibling, "/"), ".git")
	i := strings.LastIndexAny(name, "/:")
	address := name[:i+1] + strings.ReplaceAll(string(repo), " ", "%20")
	if suffix {
		address += ".git"
	}
	return address
}

// main fetches the newest commits of main once and lists them, newest first.
func (g *mirrors) main(ctx context.Context, repo core.RepoName) ([]core.Commit, error) {
	err, done := g.fetched[repo]
	if !done {
		if err = os.MkdirAll(g.dir, 0o700); err == nil {
			_, err = g.git(ctx, repo, "init", "--quiet", "--bare")
		}
		if err == nil {
			_, err = g.git(ctx, repo, "fetch", "--quiet", "--no-tags", fmt.Sprintf("--depth=%d", history), g.remote(repo), "+HEAD:"+mainRef)
		}
		g.fetched[repo] = err
	}
	if err != nil {
		return nil, err
	}
	out, err := g.git(ctx, repo, "rev-list", "--first-parent", fmt.Sprintf("--max-count=%d", history), mainRef)
	var commits []core.Commit
	for hash := range strings.FieldsSeq(string(out)) {
		commits = append(commits, core.Commit(hash))
	}
	return commits, err
}

func (g *mirrors) tree(ctx context.Context, repo core.RepoName, at core.Commit, dir string) ([]core.FileHash, error) {
	out, err := g.git(ctx, repo, "ls-tree", "-r", "-z", string(at), "--", dir)
	if err != nil {
		return nil, err
	}
	var files []core.FileHash
	for entry := range strings.SplitSeq(string(out), "\x00") {
		// 100644 blob <hash>\t<path>
		if about, name, ok := strings.Cut(entry, "\t"); ok {
			if f := strings.Fields(about); len(f) == 3 && f[1] == "blob" {
				files = append(files, core.FileHash{Path: name, Hash: f[2]})
			}
		}
	}
	return files, nil
}

func (g *mirrors) ReadFiles(ctx context.Context, repo core.RepoName, at core.Commit, dir string) (map[string][]byte, error) {
	files, err := g.tree(ctx, repo, at, dir)
	if err != nil {
		return nil, err
	}
	out := map[string][]byte{}
	for _, f := range files {
		if out[f.Path], err = g.git(ctx, repo, "cat-file", "blob", f.Hash); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (g *mirrors) ListHashes(ctx context.Context, repo core.RepoName, at core.Commit, dir string) ([]core.FileHash, error) {
	return g.tree(ctx, repo, at, strings.TrimSuffix(dir, "/")+"/")
}

// newestImages finds, for each component, the newest commit of main that has
// its image. A component without one is left out. configs are the components
// that are only a config for nginx.
func newestImages(ctx context.Context, git *mirrors, reg core.Registry, loader *catalog.Loader, cat core.Catalog) (base core.Baseline, configs []string, err error) {
	base = core.Baseline{Ref: "main", PinnedAt: time.Now().UTC(), Commits: map[string]core.Commit{}}
	repos := []core.RepoName{}
	for repo := range cat.Repositories() {
		repos = append(repos, repo)
	}
	slices.Sort(repos)
	for _, repo := range repos {
		commits, err := git.main(ctx, repo)
		if err != nil {
			return base, nil, err
		}
		if len(commits) == 0 {
			continue
		}
		ds, err := loader.Load(ctx, repo, commits[0], commits[0])
		if err != nil {
			return base, nil, err
		}
		for name, d := range ds {
			if d.Image == "" {
				if d.Nginx != "" {
					base.Commits[name] = commits[0]
					configs = append(configs, name)
				}
				continue
			}
			for _, at := range commits {
				_, found, err := reg.Resolve(ctx, d.Image, string(at))
				if err != nil {
					return base, nil, err
				}
				if found {
					base.Commits[name] = at
					break
				}
			}
		}
	}
	slices.Sort(configs)
	return base, configs, nil
}

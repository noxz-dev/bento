package catalog_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"bento/internal/catalog"
	"bento/internal/core"
)

type fakeProvider struct {
	core.Provider
	files map[core.Commit]map[string]string // by path from the root
	down  bool
	reads int
}

func (p *fakeProvider) ReadFiles(_ context.Context, _ core.RepoName, at core.Commit, path string) (map[string][]byte, error) {
	if p.down {
		return nil, core.Errorf(core.ReasonGitUnavailable, "down")
	}
	p.reads++
	out := map[string][]byte{}
	for name, content := range p.files[at] {
		if name == path || strings.HasPrefix(name, path+"/") {
			out[name] = []byte(content)
		}
	}
	return out, nil
}

type fakeStore struct {
	core.Store
	cache map[string][]byte
}

func (s *fakeStore) GitCache(_ context.Context, repo core.RepoName, c core.Commit, key string) ([]byte, bool, error) {
	v, ok := s.cache[string(repo)+string(c)+key]
	return v, ok, nil
}

func (s *fakeStore) SaveGitCache(_ context.Context, repo core.RepoName, c core.Commit, key string, v []byte) error {
	s.cache[string(repo)+string(c)+key] = v
	return nil
}

func newLoader(t *testing.T, files map[core.Commit]map[string]string) (*catalog.Loader, *fakeProvider) {
	cat, err := catalog.ParseCentral([]byte(`
components:
  api: { repository: shop, image: central/api }
  worker: { repository: shop, image: central/worker, compose: { command: [work] } }
  gateway: { repository: shop, nginx: conf/nginx.conf, expose: { name: app } }
  other: { repository: elsewhere, image: central/other }
`))
	if err != nil {
		t.Fatal(err)
	}
	p := &fakeProvider{files: files}
	return &catalog.Loader{Provider: p, Store: &fakeStore{cache: map[string][]byte{}}, Central: func() core.Catalog { return cat }}, p
}

func TestLoaderPrecedence(t *testing.T) {
	l, _ := newLoader(t, map[core.Commit]map[string]string{
		"branch": {
			".bento/api.yaml":        "image: branch/api",
			".bento/new.yml":         "image: branch/new",
			".bento/notes/deep.yaml": "not a descriptor",
			"conf/nginx.conf":        "server { listen 81; }",
			".env.schema":            "KEY=",
		},
		"main": {
			".bento/api.yaml":    "broken: [",
			".bento/worker.yaml": "image: main/worker",
			"conf/nginx.conf":    "server { listen 82; }",
			".env.schema":        "OLD=",
		},
	})
	got, err := l.Load(t.Context(), "shop", "branch", "main")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]struct {
		image  string
		origin core.DescriptorOrigin
	}{
		"api":     {"branch/api", core.OriginBranch},
		"new":     {"branch/new", core.OriginBranch},
		"worker":  {"main/worker", core.OriginMain},
		"gateway": {"", core.OriginCentral},
	}
	if len(got) != len(want) {
		t.Errorf("got %d components, want %d", len(got), len(want))
	}
	for name, w := range want {
		d := got[name]
		if d.Image != w.image || d.Origin != w.origin || d.Repository != "shop" || d.Component != name {
			t.Errorf("%s: got %+v", name, d)
		}
		if len(d.SchemaVars) != 1 || d.SchemaVars[0].Name != "KEY" {
			t.Errorf("%s: schema %v is not the branch's", name, d.SchemaVars)
		}
	}
	if got["worker"].Compose.Command != nil {
		t.Error("the central entry's command leaked into the one from main")
	}
	if gw := got["gateway"]; gw.NginxConf != "server { listen 81; }" || gw.Expose.Port != 81 || gw.Health.Port != 81 {
		t.Errorf("gateway: %+v", gw)
	}
	if l.Central().Components["gateway"].Expose.Port != 8080 {
		t.Error("loading changed the central catalog")
	}
}

func TestLoaderFallsBackToMainForFiles(t *testing.T) {
	l, _ := newLoader(t, map[core.Commit]map[string]string{"main": {"conf/nginx.conf": "server { listen 8080; }"}, "old": {}})
	got, err := l.Load(t.Context(), "shop", "old", "main")
	if err != nil || got["gateway"].NginxConf == "" {
		t.Errorf("got %+v, %v", got["gateway"], err)
	}
}

func TestLoaderReadsEachCommitOnce(t *testing.T) {
	l, p := newLoader(t, map[core.Commit]map[string]string{"main": {"conf/nginx.conf": "x;"}, "b": {}})
	first, err := l.Load(t.Context(), "shop", "b", "main")
	if err != nil {
		t.Fatal(err)
	}
	reads := p.reads
	p.down = true
	again, err := l.Load(t.Context(), "shop", "b", "main")
	if err != nil || len(again) != len(first) || p.reads != reads {
		t.Errorf("second load: %v, %d reads after %d", err, p.reads, reads)
	}
}

func TestLoaderErrors(t *testing.T) {
	l, p := newLoader(t, map[core.Commit]map[string]string{
		"broken":  {".bento/api.yaml": "imag: x", "conf/nginx.conf": ""},
		"foreign": {".bento/api.yaml": "image: x\nrepository: elsewhere", "conf/nginx.conf": ""},
		"twice":   {".bento/api.yaml": "image: x", ".bento/api.yml": "image: x"},
		"noconf":  {},
		"schema":  {".env.schema": "???", "conf/nginx.conf": ""},
		"folder":  {"conf/nginx.conf/a.conf": "a;", "conf/nginx.conf/b.conf": "b;"},
	})
	for commit, mentions := range map[core.Commit]string{"folder": "does not exist", "broken": "imag", "foreign": "elsewhere", "twice": ".yml", "noconf": "conf/nginx.conf", "schema": ".env.schema"} {
		if _, err := l.Load(t.Context(), "shop", commit, commit); !core.IsReason(err, core.ReasonCatalogInvalid) || !strings.Contains(err.Error(), mentions) {
			t.Errorf("%s: got %v", commit, err)
		}
	}
	p.down = true
	if _, err := l.Load(t.Context(), "shop", "unseen", "unseen"); !core.IsReason(err, core.ReasonGitUnavailable) {
		t.Errorf("host down: %v", err)
	}
}

// The files of a branch are untrusted: none may stop the control process or fill
// its database.
func TestLoaderRefusesHugeFiles(t *testing.T) {
	const size = 2 << 20
	for name, files := range map[string]map[string]string{
		"the nginx config conf/nginx.conf": {"conf/nginx.conf": strings.Repeat("a{", size/2)},
		".bento/api.yaml":                  {".bento/api.yaml": "image: x\nconfig: { A: " + strings.Repeat("a", size) + " }"},
		".env.schema":                      {".env.schema": "A=\"" + strings.Repeat("x\n", size/2)},
	} {
		l, p := newLoader(t, map[core.Commit]map[string]string{"branch": files})
		for range 2 {
			if _, err := l.Load(t.Context(), "shop", "branch", ""); !core.IsReason(err, core.ReasonCatalogInvalid) || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "96 KiB") {
				t.Errorf("%s: %v", name, err)
			}
		}
		if p.reads > 4 {
			t.Errorf("%s: read %d times", name, p.reads)
		}
		for key, raw := range l.Store.(*fakeStore).cache {
			if len(raw) > 200<<10 {
				t.Errorf("%s: %s stores %d bytes", name, key, len(raw))
			}
		}
	}
}

// Each file is as large as the loader permits and as hard to read as possible.
func TestHardFilesAreReadQuickly(t *testing.T) {
	const size = 96 << 10
	bomb := "a0: &a0 [x, x, x, x, x, x, x, x, x, x]\n"
	for i := range 9 {
		bomb += fmt.Sprintf("a%d: &a%d [%s]\n", i+1, i+1, strings.TrimSuffix(strings.Repeat(fmt.Sprintf("*a%d, ", i), 10), ", "))
	}
	start := time.Now()
	for name, raw := range map[string]string{
		"bomb": bomb, "flow": strings.Repeat("[", size), "maps": strings.Repeat("{a: ", size/4), "dashes": strings.Repeat("- ", size/2),
		"anchors": strings.Repeat("&a [", size/4), "comments": strings.Repeat("#\n", size/2), "itself": "a: &a [*a]",
	} {
		if _, err := catalog.ParseDescriptor("api", []byte(raw)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	for name, raw := range map[string]string{
		"open quote": "A=\"" + strings.Repeat("\n", size), "open call": "A=f(" + strings.Repeat("\n", size), "decorators": "# " + strings.Repeat("@a ", size/3),
	} {
		_, err := catalog.ParseEnvSchema([]byte(raw))
		if strings.HasPrefix(name, "open") != (err != nil) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("reading took %v", took)
	}
}

func TestLoadDir(t *testing.T) {
	root := t.TempDir()
	if got, err := catalog.LoadDir(root, "shop"); err != nil || len(got) != 0 {
		t.Errorf("no folder: %v, %v", got, err)
	}
	if err := os.Mkdir(filepath.Join(root, ".bento"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{".bento/api.yaml": "nginx: site.conf", "site.conf": "a;", ".env.schema": "K="} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := catalog.LoadDir(root, "shop")
	if d := got["api"]; err != nil || d.NginxConf != "a;" || len(d.SchemaVars) != 1 || d.Repository != "shop" {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestExpandTemplate(t *testing.T) {
	lookup := func(key string) (core.Value, error) {
		switch key {
		case "a.url":
			return core.Value{V: "x{{y}}"}, nil
		case "dsn":
			return core.Value{V: "u=s", Sensitive: true, Pieces: []string{"s"}}, nil
		case "secret.k":
			return core.Value{V: "s", Sensitive: true}, nil
		}
		return core.Value{}, errors.New("unknown " + key)
	}
	for in, want := range map[string]core.Value{
		"":                         {},
		`{"a":{"b":1}}`:            {V: `{"a":{"b":1}}`},
		"{{a.url}}/{{ secret.k }}": {V: "x{{y}}/s", Sensitive: true, Pieces: []string{"s"}},
		"{{ secret.k }}":           {V: "s", Sensitive: true},
		"{{ dsn }}":                {V: "u=s", Sensitive: true, Pieces: []string{"s"}},
		"{{ dsn }}&{{ secret.k }}": {V: "u=s&s", Sensitive: true, Pieces: []string{"s", "u=s"}},
		"{{  a.url  }}":            {V: "x{{y}}"},
	} {
		if got, err := catalog.ExpandTemplate(in, lookup); err != nil || got.V != want.V || got.Sensitive != want.Sensitive || !slices.Equal(got.Pieces, want.Pieces) {
			t.Errorf("%q: got %q %v %q, %v", in, got.V, got.Sensitive, got.Pieces, err)
		}
	}
	for _, bad := range []string{"{{ a.url", "{{ b }}", "{{{ a.url"} {
		if _, err := catalog.ExpandTemplate(bad, lookup); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

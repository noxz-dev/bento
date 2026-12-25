package lab_test

import (
	"encoding/xml"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"bento/internal/catalog"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/importer"
	"bento/internal/lab"
	"bento/internal/render"
)

const (
	shopDir      = "../../examples/shop"
	shopRegistry = "registry.shop.example/platform"
	digest       = core.Digest("sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
)

func shopCatalog(t *testing.T) core.Catalog {
	t.Helper()
	cat, err := catalog.LoadCentral(filepath.Join(shopDir, "catalog.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return cat
}

// descriptors are the shop's components as Bento sees them on main.
func descriptors(t *testing.T, cat core.Catalog) map[string]core.Descriptor {
	t.Helper()
	out := map[string]core.Descriptor{}
	for repo, names := range cat.Repositories() {
		folder, err := catalog.LoadDir(filepath.Join(shopDir, string(repo)), repo)
		if err != nil {
			t.Fatal(err)
		}
		maps.Copy(out, folder)
		for _, name := range names {
			if _, ok := out[name]; !ok {
				out[name] = cat.Components[name]
			}
		}
	}
	return out
}

func TestDescriptors(t *testing.T) {
	cat := shopCatalog(t)
	ds := descriptors(t, cat)
	for _, err := range catalog.Validate(ds, cat, shopRegistry, "envs.localhost") {
		t.Error(err)
	}
	for _, err := range catalog.Lint(ds) {
		t.Error(err)
	}
	for name, d := range ds {
		central := cat.Components[name]
		if d.Origin == core.OriginCentral {
			if name != "worker" && name != "auth" {
				t.Errorf("%s has no .bento folder", name)
			}
		} else {
			d.Origin, d.NginxConf, d.SchemaVars = central.Origin, "", nil
			if !reflect.DeepEqual(d, central) {
				t.Errorf("%s: the folder and the central catalog differ:\n%+v\n%+v", name, d, central)
			}
		}
		if d.Image == "" {
			continue
		}
		if d.Build == nil {
			t.Errorf("%s has no build field", name)
		} else if _, err := os.Stat(filepath.Join(shopDir, string(d.Repository), d.Build.Dockerfile)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// sampleRevision is main with one override, as the reconciler would render it.
func sampleRevision(t *testing.T, cat core.Catalog) render.Input {
	cfg := &config.Config{
		BaseDomain: "envs.localhost", InsecureTLS: true, Listen: "127.0.0.1:8480",
		Registry: config.Registry{URL: shopRegistry}, Shared: config.SharedServers{Bind: "127.0.0.1"},
	}
	cfg.ApplyDefaults(t.TempDir())
	in := render.Input{
		Config: cfg, Env: core.Environment{ID: "k3f9q2", Name: "gift-wrap"}, Catalog: cat, GateImage: core.GateImage + ":test",
		Revision:      core.Revision{Number: 1, Components: map[string]core.Pin{}, Descriptors: descriptors(t, cat), Policy: core.Policy{SeedSet: core.NoSeed}},
		Digests:       map[string]core.Digest{},
		DriverOutputs: map[string]map[string]core.Value{},
	}
	delete(in.Revision.Descriptors, "auth") // runs once, outside
	for name := range in.Revision.Descriptors {
		in.Revision.Components[name] = core.Pin{Commit: core.Commit(strings.Repeat("a", 40))}
		in.Digests[name] = digest
	}
	for dep, keys := range map[string][]string{
		"postgres": {"app.url"}, "mongodb": {"app.url"}, "clickhouse": {"analytics.url"}, "rabbitmq": {"url"},
	} {
		in.DriverOutputs[dep] = map[string]core.Value{}
		for _, key := range keys {
			in.DriverOutputs[dep][key] = core.Value{V: dep + "://generated", Sensitive: true}
		}
	}
	return in
}

func TestRender(t *testing.T) {
	cat := shopCatalog(t)
	in := sampleRevision(t, cat)
	out, err := render.Render(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct{ service, variable, value string }{
		{"frontend", "API_URL", "http://app-gift-wrap.envs.localhost:8480/api"},
		{"api", "DATABASE_URL", "postgres://generated"},
		{"api", "AUTH_URL", "http://auth:8090"},
		{"api", "WORKER_URL", "http://worker:8080"},
		{"api", "LOG_LEVEL", "info"},
		{"worker", "CLICKHOUSE_URL", "clickhouse://generated"},
		{"seed", "SEED", "none"},
		{"e2e", "APP_URL", "http://gateway:8080"},
	} {
		if got := out.Values[want.service][want.variable].V; got != want.value {
			t.Errorf("%s %s = %q, want %q", want.service, want.variable, got, want.value)
		}
	}
	for _, note := range out.Notes {
		t.Errorf("the shop should fit the sandbox without exceptions: %s", note)
	}
	admin := map[string]string{"postgres": "x", "mongodb": "x", "clickhouse": "x", "rabbitmq": "x"}
	platform, values, err := render.Platform(in.Config, cat, map[string]core.Digest{"auth": digest}, admin, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := values["auth"]["BASE_DOMAIN"].V; got != "envs.localhost" {
		t.Errorf("auth serves %q", got)
	}
	for name, p := range map[string]core.Project{"environment": out.Project, "platform": platform} {
		file := filepath.Join(t.TempDir(), "compose.yaml")
		if err := os.WriteFile(file, p.Compose, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := exec.LookPath("docker"); err != nil {
			continue
		}
		if msg, err := exec.CommandContext(t.Context(), "docker", "compose", "-f", file, "--profile", "job", "config", "-q").CombinedOutput(); err != nil {
			t.Errorf("%s: Compose refuses the project: %s", name, msg)
		}
	}
}

func TestImport(t *testing.T) {
	read := func(name string) []byte {
		raw, err := os.ReadFile(filepath.Join(shopDir, name))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	draft, err := importer.Import(importer.Input{Compose: read("compose.yaml"), Nginx: read("nginx.conf"), NginxPath: "nginx.conf", Registry: shopRegistry})
	if err != nil {
		t.Fatal(err)
	}
	reviewed := shopCatalog(t)
	for name, d := range reviewed.Components {
		got, ok := draft.Catalog.Components[name]
		if name == "seed" { // new with bento
			continue
		}
		if !ok {
			t.Errorf("the draft lacks %s", name)
			continue
		}
		if got.Image != d.Image || got.Nginx != d.Nginx {
			t.Errorf("%s: image %q nginx %q, reviewed %q %q", name, got.Image, got.Nginx, d.Image, d.Nginx)
		}
		if name != "e2e" && got.Kind != d.Kind {
			t.Errorf("%s: kind %s, reviewed %s", name, got.Kind, d.Kind)
		}
		if !reflect.DeepEqual(got.Needs.Dependencies, d.Needs.Dependencies) {
			t.Errorf("%s: needs %v, reviewed %v", name, got.Needs.Dependencies, d.Needs.Dependencies)
		}
	}
	for name, dep := range reviewed.Dependencies {
		if got := draft.Catalog.Dependencies[name]; !reflect.DeepEqual(got, dep) {
			t.Errorf("%s: %+v, reviewed %+v", name, got, dep)
		}
	}
	if g := draft.Catalog.Components["gateway"]; g.Expose == nil || g.Expose.Auth != core.AuthSelf || !slices.Equal(g.Needs.Services, []string{"api", "auth", "frontend"}) {
		t.Errorf("gateway: %+v", g)
	}
	raw, err := draft.CatalogYAML()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "not-a-real-password") {
		t.Error("the draft holds a password")
	}
	if !strings.Contains(string(raw), "Then give it scope: shared") {
		t.Error("the draft does not ask whether auth is shared")
	}
}

// sandbox puts the restrictions of Bento's renderer on the shop's own containers.
const sandbox = `
x-hard: &hard
  read_only: true
  init: true
  cap_drop: [ALL]
  security_opt: ["no-new-privileges:true"]
  pids_limit: 256
  tmpfs: ["/tmp:mode=1777"]
services:
  frontend: *hard
  api: *hard
  worker: *hard
  auth: *hard
  migrator: *hard
  bootstrap: *hard
  e2e:
    <<: *hard
    volumes: ["report:/bento/report"]
volumes: { report: {} }
`

// The platform has to work as it is before Bento runs it.
func TestShopWithoutBento(t *testing.T) {
	l := newLab(t, lab.Options{})
	ctx := t.Context()
	if err := l.WaitBuilds(ctx); err != nil {
		t.Fatal(err)
	}
	override := filepath.Join(t.TempDir(), "sandbox.yaml")
	if err := os.WriteFile(override, []byte(sandbox), 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	shop, err := l.StartShop(ctx, override)
	if shop != nil {
		defer func() {
			if t.Failed() {
				t.Log(shop.Logs(t.Context()))
			}
			if err := shop.Stop(); err != nil {
				t.Error(err)
			}
		}()
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("started after %s", time.Since(start).Round(time.Second))
	report, log, err := shop.RunE2E(ctx)
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	var suite struct {
		Tests    int `xml:"tests,attr"`
		Failures int `xml:"failures,attr"`
	}
	if err := xml.Unmarshal(report, &suite); err != nil || suite.Tests < 9 || suite.Failures != 0 {
		t.Errorf("report: %+v %v\n%s", suite, err, report)
	}
}

package importer_test

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"bento/internal/catalog"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/importer"
)

const registry = "registry.internal/platform"

func example(t *testing.T) importer.Draft {
	t.Helper()
	compose, err := os.ReadFile("testdata/compose.yaml")
	if err != nil {
		t.Fatal(err)
	}
	nginx, err := os.ReadFile("testdata/site.conf")
	if err != nil {
		t.Fatal(err)
	}
	return draft(t, importer.Input{Compose: compose, Nginx: nginx, NginxPath: "./deploy/site.conf", Registry: registry})
}

func draft(t *testing.T, in importer.Input) importer.Draft {
	t.Helper()
	d, err := importer.Import(in)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func asked(d importer.Draft, component, text string) bool {
	return slices.ContainsFunc(d.Questions, func(q importer.Question) bool {
		return q.Component == component && strings.Contains(q.Text, text)
	})
}

func TestServersBecomeDependencies(t *testing.T) {
	d := example(t)
	for name, engine := range map[string]core.Engine{"db": core.EnginePostgres, "mongo": core.EngineMongoDB, "mq": core.EngineRabbitMQ, "clickhouse": core.EngineClickHouse} {
		if got := d.Catalog.Dependencies[name]; got.Engine != engine || got.Name != name {
			t.Errorf("%s: %+v", name, got)
		}
		if _, ok := d.Catalog.Components[name]; ok {
			t.Errorf("%s is a component as well", name)
		}
	}
	if m := d.Catalog.Dependencies["db"].Memory; m != "2g" {
		t.Errorf("db memory %q", m)
	}
}

func TestValuesBecomeTemplates(t *testing.T) {
	d := example(t)
	want := map[string]map[string]string{
		"api": {
			"DATABASE_URL":   "{{ db.shop.url }}",
			"ASYNC_URL":      "postgresql+asyncpg://{{ db.user }}:{{ db.password }}@db:5432/{{ db.shop.name }}?ssl=disable",
			"MONGO_URL":      "{{ mongo.orders.url }}",
			"AMQP_URL":       "{{ mq.url }}",
			"WORKER_URL":     "http://{{ services.worker_two.host }}:9000/jobs",
			"PEERS":          "{{ services.worker_two.host }}:9000,mq:5672",
			"STRIPE_API_KEY": "{{ secret.stripe-api-key }}",
			"SMTP_URL":       "{{ secret.smtp-url }}",
		},
		"worker_two": {
			"DB_USER": "{{ db.user }}", "DB_PASSWORD": "{{ db.password }}", "DB_NAME": "{{ db.shop.name }}",
			"AUTH_HOST": "{{ services.auth.host }}",
		},
		"migrator": {"JDBC": "jdbc:postgresql://db:5432/{{ db.shop.name }}"},
	}
	for name, config := range want {
		if got := d.Catalog.Components[name].Config; !reflect.DeepEqual(got, config) {
			t.Errorf("%s:\ngot  %v\nwant %v", name, got, config)
		}
	}
	static := d.Catalog.Components["api"].Compose.Environment
	if static["LOG_LEVEL"] != "info" || static["SERVICE_NAME"] != "api" || static["OWN_PORT"] != "8080" {
		t.Errorf("api: static values %v", static)
	}
	needs := d.Catalog.Components["api"].Needs
	if !reflect.DeepEqual(needs, core.Needs{Services: []string{"worker_two"}, Dependencies: map[string]core.DependencyNeed{
		"db": {Databases: []string{"shop"}}, "mongo": {Databases: []string{"orders"}}, "mq": {}}}) {
		t.Errorf("api: needs %+v", needs)
	}
}

func TestComponents(t *testing.T) {
	d := example(t)
	api := d.Catalog.Components["api"]
	if api.Image != registry+"/api" || api.Health == nil || api.Health.HTTP != "/healthz" || api.Health.Port != 8080 || api.Health.Timeout.D().Seconds() != 120 {
		t.Errorf("api: %+v, health %+v", api, api.Health)
	}
	if got := api.Compose.Command; !reflect.DeepEqual(got, []string{"node", "server.js", "--max-old-space-size=512", "$HOME"}) {
		t.Errorf("api: command %q", got)
	}
	if m := d.Catalog.Components["migrator"]; m.Kind != core.KindJob || m.Stage != core.StageMigrate {
		t.Errorf("migrator: %+v", m)
	}
	if w := d.Catalog.Components["worker_two"]; !reflect.DeepEqual(w.Writable, []string{"/var/run"}) || !reflect.DeepEqual(w.Capabilities, []string{"SETUID"}) {
		t.Errorf("worker_two: %+v", w)
	}
	if want := (config.LimitEntry{Memory: 768 << 20, CPUs: 0.5}); d.Limits["api"] != want {
		t.Errorf("limits: %+v", d.Limits)
	}
}

func TestNginxBecomesTheGateway(t *testing.T) {
	d := example(t)
	gw := d.Catalog.Components["nginx"]
	if gw.Nginx != "deploy/site.conf" || gw.Image != "" || !reflect.DeepEqual(gw.Expose, &core.Expose{Name: "app", Port: 8080, Auth: core.AuthSelf}) {
		t.Errorf("gateway: %+v, expose %+v", gw, gw.Expose)
	}
	if got := gw.Needs.Services; !reflect.DeepEqual(got, []string{"api", "auth", "worker_two"}) {
		t.Errorf("routes to %v", got)
	}
	if asked(d, "nginx", "authenticated by api") {
		t.Error("a service that only receives requests is taken for the authentication")
	}

	alone := draft(t, importer.Input{Registry: registry, Nginx: []byte("server { listen 80; listen 81; location / { proxy_pass http://web:3000; } }"),
		Compose: []byte("services: { web: { image: registry.internal/platform/web, ports: ['3000:3000'] } }")})
	gw = alone.Catalog.Components["gateway"]
	if gw.Expose == nil || gw.Expose.Port != 80 || gw.Expose.Auth != core.AuthEdge || !asked(alone, "gateway", "adds one") || !asked(alone, "gateway", "81") || !asked(alone, "gateway", "auth: self") {
		t.Errorf("gateway without a service: %+v, %v", gw, alone.Questions)
	}

	unread := draft(t, importer.Input{Registry: registry, Compose: []byte("services: { proxy: { image: 'nginx:1', volumes: ['./a.conf:/etc/nginx/nginx.conf'] } }")})
	if gw := unread.Catalog.Components["proxy"]; gw.Nginx != "a.conf" || !asked(unread, "proxy", "was not read") {
		t.Errorf("config that was not given: %+v, %v", gw, unread.Questions)
	}
}

func TestExposeWithoutNginx(t *testing.T) {
	one := draft(t, importer.Input{Registry: registry, Compose: []byte("services: { web: { image: registry.internal/platform/web, ports: ['127.0.0.1:80:3000/tcp'] }, w: { image: registry.internal/platform/w } }")})
	if e := one.Catalog.Components["web"].Expose; e == nil || e.Port != 3000 || !asked(one, "web", "only service") {
		t.Errorf("expose %+v, %v", e, one.Questions)
	}
	two := draft(t, importer.Input{Registry: registry, Compose: []byte("services: { a: { image: registry.internal/platform/a, ports: [{ target: 80, published: 1 }] }, b: { image: registry.internal/platform/b, ports: ['81'] } }")})
	if two.Catalog.Components["a"].Expose != nil || two.Catalog.Components["b"].Expose != nil || !asked(two, "", "a, b") {
		t.Errorf("a choice was made silently: %v", two.Questions)
	}
}

func TestUndecidableThingsBecomeQuestions(t *testing.T) {
	d := example(t)
	for _, q := range []struct{ component, text string }{
		{"", "Which repository"},
		{"", "publish a port as well: auth"},
		{"db", "init.sql"},
		{"db", "POSTGRES_INITDB_ARGS"},
		{"api", "AWS_REGION"},
		{"api", "SHELL_ONLY"},
		{"api", "HTTPS_PROXY"},
		{"api", "authSource"},
		{"api", "docs.example.com"},
		{"api", "where nginx is published"},
		{"worker_two", `"Worker_Two"`},
		{"worker_two", "built from source"},
		{"worker_two", "privileged"},
		{"worker_two", "SYS_ADMIN"},
		{"worker_two", "labels"},
		{"worker_two", ".env"},
		{"worker_two", "./data"},
		{"worker_two", "/cache"},
		{"worker_two", "neither a health check"},
		{"auth", "health check runs a command"},
		{"redis", "not in the registry"},
		{"redis", "--requirepass"},
		{"migrator", "List them under migrations"},
		{"migrator", "depends on clickhouse"},
		{"migrator", `"analytics"`},
		{"nginx", "js_content"},
		{"nginx", "authenticated by auth"},
		{"nginx", "old.example.com"},
	} {
		if !asked(d, q.component, q.text) {
			t.Errorf("no question for %q about %q", q.component, q.text)
		}
	}
}

func TestSecretsStayOutOfTheDraft(t *testing.T) {
	raw, err := example(t).CatalogYAML()
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"sk_live_in_clear", "smtp-pw-in-clear", "mongo-pw-in-clear", "ch-pw-in-clear", "secretish"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Errorf("%s is in the draft", secret)
		}
	}
	two := draft(t, importer.Input{Registry: registry, Compose: []byte(`services:
  a: { image: registry.internal/platform/a, environment: { API_KEY: one } }
  b: { image: registry.internal/platform/b, environment: { API_KEY: two } }
  c: { image: registry.internal/platform/c, environment: { API_KEY: one, PEER: "http://u:pw-in-url@a:1" } }`)})
	got := map[string]string{}
	for n, c := range two.Catalog.Components {
		got[n] = c.Config["API_KEY"]
	}
	if want := map[string]string{"a": "{{ secret.api-key }}", "b": "{{ secret.b-api-key }}", "c": "{{ secret.api-key }}"}; !reflect.DeepEqual(got, want) {
		t.Errorf("different secrets share a name: %v", got)
	}
	if got := two.Catalog.Components["c"].Config["PEER"]; got != "{{ secret.peer }}" {
		t.Errorf("a password in a URL became %q", got)
	}
}

func TestAmbiguousDatabase(t *testing.T) {
	d := draft(t, importer.Input{Registry: registry, Compose: []byte(`services:
  one: { image: "postgres:16", environment: { POSTGRES_USER: u, POSTGRES_DB: a } }
  two: { image: "postgres:16", environment: { POSTGRES_USER: u, POSTGRES_DB: b } }
  api: { image: registry.internal/platform/api, environment: { A: "one:5432", B: "two:5432", DB_USER: u } }`)})
	api := d.Catalog.Components["api"]
	if api.Config["DB_USER"] != "" || !asked(d, "api", "DB_USER could belong to one or two") {
		t.Errorf("a server was chosen silently: %v, %v", api.Config, d.Questions)
	}
}

func TestDraftIsAValidCatalog(t *testing.T) {
	d := example(t)
	raw, err := d.CatalogYAML()
	if err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.ParseCentral(raw)
	if err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	if !reflect.DeepEqual(cat, d.Catalog) {
		t.Error("the file does not say what the draft says")
	}
	if errs := catalog.Validate(cat.Components, cat, registry, "envs.example.internal"); len(errs) > 0 {
		t.Errorf("%v", errs)
	}
	if got := bytes.Count(raw, []byte("# QUESTION: ")); got != len(d.Questions) {
		t.Errorf("the file holds %d of %d questions", got, len(d.Questions))
	}
	limits, err := d.LimitsYAML()
	if err != nil || !bytes.Contains(limits, []byte("memory: 768m")) {
		t.Errorf("limits: %s, %v", limits, err)
	}
}

func TestInvalidDraftSaysSo(t *testing.T) {
	d := draft(t, importer.Input{Registry: registry, Compose: []byte("services: { a: { image: registry.internal/platform/a, tmpfs: ['relative'] } }")})
	if !asked(d, "a", "not valid yet") {
		t.Errorf("%v", d.Questions)
	}
}

func TestImportRefuses(t *testing.T) {
	for _, raw := range []string{"", "a: [", "services: {}", "services: [a]"} {
		if _, err := importer.Import(importer.Input{Compose: []byte(raw)}); !core.IsReason(err, core.ReasonInvalidRequest) {
			t.Errorf("%q: got %v", raw, err)
		}
	}
}

func TestWriteFolder(t *testing.T) {
	cat, err := catalog.ParseCentral([]byte(`
components:
  api: { repository: shop, image: r/api, needs: { postgres: { databases: [app] } }, egress: [a.example.com] }
  auth: { repository: shop, scope: shared, image: r/auth, shared: { port: 80 } }
  other: { repository: elsewhere, image: r/other }
dependencies: { postgres: { engine: postgres, image: "postgres:16" } }`))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	files, err := importer.WriteFolder(root, cat, "shop")
	if err != nil || !reflect.DeepEqual(files, []string{filepath.Join(root, ".bento", "api.yaml")}) {
		t.Fatalf("wrote %v, %v", files, err)
	}
	got, err := catalog.LoadDir(root, "shop")
	if err != nil {
		t.Fatal(err)
	}
	want := cat.Components["api"]
	want.Origin = core.OriginBranch
	if !reflect.DeepEqual(got["api"], want) {
		t.Errorf("got  %+v\nwant %+v", got["api"], want)
	}
	if _, err := importer.WriteFolder(root, cat, "shop"); !core.IsReason(err, core.ReasonConflict) {
		t.Errorf("overwriting: %v", err)
	}
	if _, err := importer.WriteFolder(root, cat, "nobody"); !core.IsReason(err, core.ReasonNotFound) {
		t.Errorf("unknown repository: %v", err)
	}
}

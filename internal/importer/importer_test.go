package importer_test

import (
	"bytes"
	"encoding/json"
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

// services drafts a platform from the services of a Compose file alone.
func services(t *testing.T, yaml string) importer.Draft {
	t.Helper()
	return draft(t, importer.Input{Registry: registry, Compose: []byte("services:\n" + yaml)})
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

func TestGatewayBesideOtherServices(t *testing.T) {
	d := draft(t, importer.Input{Registry: registry, Nginx: []byte("server { listen 80; location / { proxy_pass http://mq:15672; } }"), Compose: []byte(`services:
  gateway: { image: registry.internal/platform/gateway }
  nginx: { build: ./nginx }
  mq: { image: "rabbitmq:4" }`)})
	if c := d.Catalog.Components; len(c) != 3 || c["nginx"].Image != registry+"/nginx" || c["gateway"].Image != registry+"/gateway" || c["gateway-2"].Nginx == "" {
		t.Errorf("a service was replaced: %+v", c)
	}
	if asked(d, "gateway-2", "is not a service of the Compose file") || !asked(d, "gateway-2", "mq on line 1, a database or broker") {
		t.Errorf("a route to a broker: %v", d.Questions)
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
	unread := services(t, "  proxy: { image: 'nginx:1', ports: ['80:80'], volumes: ['./a.conf:/etc/nginx/nginx.conf'] }")
	if asked(unread, "", "No service publishes") || !asked(unread, "", "publish a port: proxy") {
		t.Errorf("only an unread nginx publishes a port: %v", unread.Questions)
	}
}

func TestHealthCheckURL(t *testing.T) {
	for _, tt := range []struct {
		url, expose string
		want        *core.Health
		question    string
	}{
		{"http://localhost:$${PORT}/healthz", "'3000'", &core.Health{HTTP: "/healthz", Port: 3000}, ""},
		{"http://localhost:$$PORT/healthz", "'3000'", &core.Health{HTTP: "/healthz", Port: 3000}, ""},
		{"http://localhost:${PORT}/healthz", "'3000'", &core.Health{HTTP: "/healthz", Port: 3000}, ""},
		{"http://localhost:${PORT:-4000}/healthz", "'3000'", &core.Health{HTTP: "/healthz", Port: 4000}, ""},
		{"http://localhost:${PORT}/healthz", "", nil, "asks for /healthz on a port"},
		{"http://localhost/${CHECK}", "'3000'", &core.Health{Port: 3000}, "Which HTTP path or port"},
		{"http://localhost", "'3000'", &core.Health{HTTP: "/", Port: 80}, ""},
		{"https://localhost/healthz", "'3000'", &core.Health{HTTP: "/healthz", Port: 443}, "uses HTTPS"},
	} {
		d := services(t, "  api: { image: "+registry+"/api, expose: ["+tt.expose+"], healthcheck: { test: ['CMD', 'curl', '-f', '"+tt.url+"'] } }")
		got := d.Catalog.Components["api"].Health
		if got != nil {
			got = &core.Health{HTTP: got.HTTP, Port: got.Port}
		}
		if !reflect.DeepEqual(got, tt.want) || asked(d, "api", "health check") != (tt.question != "") || !asked(d, "api", tt.question) && tt.question != "" {
			t.Errorf("%s: %+v, %v", tt.url, got, d.Questions)
		}
	}
}

func TestLimitsFromVariables(t *testing.T) {
	d := services(t, `
  api: { image: registry.internal/platform/api, cpus: "${CPUS:-2}", pids_limit: "${PIDS:-99}", scale: 3 }
  web: { image: registry.internal/platform/web, cpus: "${CPUS}", pids_limit: many }
  all: { image: registry.internal/platform/all, pids_limit: -1 }
  db: { image: "postgres:16", cpus: 2 }`)
	if want := map[string]config.LimitEntry{"api": {CPUs: 2, PIDs: 99}, "db": {CPUs: 2}}; !reflect.DeepEqual(d.Limits, want) {
		t.Errorf("limits %+v", d.Limits)
	}
	if !asked(d, "api", "runs 3 times") || !asked(d, "web", `CPU limit "${CPUS}"`) || !asked(d, "web", `process limit "many"`) || asked(d, "all", "limit") {
		t.Errorf("%v", d.Questions)
	}
}

func TestWhatAServerLosesIsAsked(t *testing.T) {
	d := services(t, "  db: { image: 'postgres:16', build: ./x, entrypoint: [/my.sh], user: '999', profiles: [x], tmpfs: /run, cap_add: [CHOWN], mem_reservation: 1g, healthcheck: { test: x }, ports: ['1:1'] }")
	for _, field := range []string{"build", "entrypoint", "user", "profiles", "tmpfs", "cap_add", "mem_reservation"} {
		if !asked(d, "db", "not carry over "+field) {
			t.Errorf("no question about %s", field)
		}
	}
	if asked(d, "db", "healthcheck") || asked(d, "db", "ports") {
		t.Errorf("bento does this itself: %v", d.Questions)
	}
}

func TestInterpolation(t *testing.T) {
	d := services(t, `  api: { image: registry.internal/platform/api, environment: { A: "${X:-${Y:-dflt}}", B: "${X:-$Y}", C: "$${X:-$$Y}" } }`)
	if got, want := d.Catalog.Components["api"].Compose.Environment, (map[string]string{"A": "dflt", "C": "${X:-$Y}"}); !reflect.DeepEqual(got, want) || !asked(d, "api", "B comes from the variable Y") {
		t.Errorf("%q, %v", got, d.Questions)
	}
}

func TestNamesThatAreAlike(t *testing.T) {
	d := services(t, "  A-b: { image: "+registry+"/one }\n  A.b: { image: "+registry+"/two }\n  a-b: { image: "+registry+"/three }\n")
	images := map[string]string{}
	for name, c := range d.Catalog.Components {
		images[name] = c.Image
	}
	if want := map[string]string{"a-b": registry + "/three", "a-b-2": registry + "/one", "a-b-3": registry + "/two"}; !reflect.DeepEqual(images, want) {
		t.Errorf("%v", images)
	}
}

func TestRenamedServer(t *testing.T) {
	d := services(t, `
  postgres.main: { image: "postgres:16", environment: { POSTGRES_DB: shop } }
  MQ: { image: "rabbitmq:4" }
  api: { image: registry.internal/platform/api, environment: { ADDR: "postgres.main:5432", DB_HOST: postgres.main, BROKER: "amqp://MQ:5672" } }`)
	if got, want := d.Catalog.Components["api"].Compose.Environment, (map[string]string{"ADDR": "postgres-main:5432", "DB_HOST": "postgres-main", "BROKER": "amqp://mq:5672"}); !reflect.DeepEqual(got, want) {
		t.Errorf("%q", got)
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

func TestPasswordsInParameters(t *testing.T) {
	d := services(t, `
  db: { image: "postgres:16", environment: { POSTGRES_USER: u, POSTGRES_PASSWORD: ppp, POSTGRES_DB: shop } }
  api:
    image: registry.internal/platform/api
    environment:
      JDBC_URL: jdbc:postgresql://db:5432/shop?user=u&password=ppp
      OTHER_JDBC_URL: jdbc:postgresql://db:5432/shop?user=v&password=in-clear
      REPORTS_URL: https://reports.example.com/x?api_key=in-clear
      OPTIONS: --port=1 --auth-token=in-clear
      PAGE_URL: https://reports.example.com/x?page=1
  libpq: { image: registry.internal/platform/libpq, environment: { DATABASE_URL: host=db user=u password=in-clear dbname=shop } }
  ado: { image: registry.internal/platform/ado, environment: { DATABASE_URL: Host=db;Username=u;Password=in-clear;Database=shop } }`)
	raw, err := d.CatalogYAML()
	if err != nil || bytes.Contains(raw, []byte("in-clear")) || bytes.Contains(raw, []byte("ppp")) {
		t.Errorf("a password is in the draft: %v\n%s", err, raw)
	}
	want := map[string]string{
		"JDBC_URL":       "jdbc:postgresql://db:5432/{{ db.shop.name }}?user={{ db.user }}&password={{ db.password }}",
		"OTHER_JDBC_URL": "{{ secret.other-jdbc-url }}", "REPORTS_URL": "{{ secret.reports-url }}", "OPTIONS": "{{ secret.options }}",
	}
	if got := d.Catalog.Components["api"].Config; !reflect.DeepEqual(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	for _, name := range []string{"libpq", "ado"} {
		if _, needs := d.Catalog.Components[name].Needs.Dependencies["db"]; !needs || !asked(d, name, "{{ db.password }}") {
			t.Errorf("%s: a connection string does not lead to db: %v", name, d.Questions)
		}
	}
}

func TestClickHouseDatabaseAsAParameter(t *testing.T) {
	d := services(t, `
  clickhouse: { image: "clickhouse:25.8", environment: { CLICKHOUSE_DB: shop } }
  api: { image: registry.internal/platform/api, environment: { CH_URL: "http://u:p@clickhouse:8123/?database=shop&x=1", OPEN_URL: "http://clickhouse:8123?database=logs" } }`)
	api := d.Catalog.Components["api"]
	if want := map[string]string{
		"CH_URL":   "http://{{ clickhouse.user }}:{{ clickhouse.password }}@clickhouse:8123/?database={{ clickhouse.shop.name }}&x=1",
		"OPEN_URL": "http://clickhouse:8123?database={{ clickhouse.logs.name }}",
	}; !reflect.DeepEqual(api.Config, want) || !slices.Equal(api.Needs.Dependencies["clickhouse"].Databases, []string{"logs", "shop"}) {
		t.Errorf("%q, needs %+v", api.Config, api.Needs)
	}
}

func TestDatabasesOfOthersStayAsTheyAre(t *testing.T) {
	d := services(t, `
  db: { image: "postgres:16", environment: { POSTGRES_DB: shop } }
  api:
    image: registry.internal/platform/api
    environment: { DB_HOST: db, REDIS_DB: 0, CACHE_DB: /data/cache.sqlite, SQLITE_DB: /data/s.sqlite, DATABASE_NAME: orders, PG_DATABASE: users, MAIN_DB: shop }`)
	api := d.Catalog.Components["api"]
	if want := map[string]string{"DATABASE_NAME": "{{ db.orders.name }}", "PG_DATABASE": "{{ db.users.name }}", "MAIN_DB": "{{ db.shop.name }}"}; !reflect.DeepEqual(api.Config, want) {
		t.Errorf("%q", api.Config)
	}
	if want := map[string]string{"DB_HOST": "db", "REDIS_DB": "0", "CACHE_DB": "/data/cache.sqlite", "SQLITE_DB": "/data/s.sqlite"}; !reflect.DeepEqual(api.Compose.Environment, want) || !asked(d, "api", "REDIS_DB") || !asked(d, "api", "CACHE_DB") {
		t.Errorf("%q, %v", api.Compose.Environment, d.Questions)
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
	got, err := json.Marshal(cat)
	if err != nil {
		t.Fatal(err)
	}
	// As JSON an empty map is the same as none.
	if want, err := json.Marshal(d.Catalog); err != nil || !bytes.Equal(got, want) {
		t.Errorf("the file does not say what the draft says: %v", err)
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

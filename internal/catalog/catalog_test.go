package catalog_test

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"bento/internal/catalog"
	"bento/internal/core"
)

const registry = "registry.internal/platform"

const apiYAML = `
image: registry.internal/platform/api
compose:
  command: serve --name "the api"
  environment: { LOG_LEVEL: info, PORT: 8080, DEBUG: true }
needs:
  postgres: { databases: [app] }
  rabbitmq: {}
  shared: [auth]
  services: [worker]
config:
  DATABASE_URL: "{{ postgres.app.url }}"
egress:
  - api.stripe.com
  - hooks.example.com:8443
  - { host: smtp.example.com, port: 587, protocol: tcp }
health: { http: /healthz, port: 8080 }
expose: { name: app, port: 8080 }
`

func TestParseDescriptor(t *testing.T) {
	d, err := catalog.ParseDescriptor("api", []byte(apiYAML))
	if err != nil {
		t.Fatal(err)
	}
	want := core.Descriptor{
		Component: "api", Kind: core.KindService, Scope: core.ScopeEnvironment, Image: registry + "/api",
		Compose: core.ComposeFields{
			Command:     []string{"serve", "--name", "the api"},
			Environment: map[string]string{"LOG_LEVEL": "info", "PORT": "8080", "DEBUG": "true"},
		},
		Needs: core.Needs{
			Dependencies: map[string]core.DependencyNeed{"postgres": {Databases: []string{"app"}}, "rabbitmq": {}},
			Services:     []string{"worker"}, Shared: []string{"auth"},
		},
		Config: map[string]string{"DATABASE_URL": "{{ postgres.app.url }}"},
		Egress: []core.Egress{{Host: "api.stripe.com"}, {Host: "hooks.example.com", Port: 8443}, {Host: "smtp.example.com", Port: 587, TCP: true}},
		Health: &core.Health{HTTP: "/healthz", Port: 8080, Timeout: core.Duration(time.Minute)},
		Expose: &core.Expose{Name: "app", Port: 8080, Auth: core.AuthEdge},
	}
	if !reflect.DeepEqual(d, want) {
		t.Errorf("got  %+v\nwant %+v", d, want)
	}
}

func TestParseDescriptorDefaults(t *testing.T) {
	job, err := catalog.ParseDescriptor("migrator", []byte("kind: job\nimage: x\nstage: migrate\n"))
	if err != nil || job.Timeout.D() != 10*time.Minute || job.Rerun != "on-image-change" {
		t.Errorf("job: %+v, %v", job, err)
	}
	gw, err := catalog.ParseDescriptor("gateway", []byte("nginx: .bento/nginx.conf\nneeds: { shared: [auth] }\nexpose: { name: app, auth: self }\n"))
	if err != nil || gw.Expose.Port != 8080 || gw.Health == nil || gw.Health.Port != 8080 || gw.Expose.Auth != core.AuthSelf {
		t.Errorf("gateway: %+v, %v", gw, err)
	}
}

func TestNoCommandIsTheImagesOwn(t *testing.T) {
	for _, none := range []string{"null", "~", ""} {
		d, err := catalog.ParseDescriptor("api", []byte("image: x\ncompose:\n  command: "+none+"\n  entrypoint: "+none))
		if err != nil || d.Compose.Command != nil || d.Compose.Entrypoint != nil {
			t.Errorf("descriptor with %q: %q %q, %v", none, d.Compose.Command, d.Compose.Entrypoint, err)
		}
		cat, err := catalog.ParseCentral([]byte("dependencies:\n  db:\n    engine: postgres\n    command: " + none))
		if d := cat.Dependencies["db"]; err != nil || d.Command != nil {
			t.Errorf("dependency with %q: %q, %v", none, d.Command, err)
		}
	}
}

func TestParseDescriptorRefuses(t *testing.T) {
	tests := []struct {
		name, yaml string
		reason     core.Reason
		mentions   string
	}{
		{"typing error", "imagee: x", core.ReasonCatalogInvalid, `line 1: unknown field "imagee"`},
		{"nested typing error", "health: { port: 1, timeot: 3s }", core.ReasonCatalogInvalid, "health.timeot"},
		{"own limits", "image: x\nmemory: 4g", core.ReasonCatalogInvalid, "memory"},
		{"privileged", "compose: { privileged: true }", core.ReasonSandboxViolation, "compose.privileged"},
		{"bind mount", "compose:\n  volumes: [\"/:/host\"]", core.ReasonSandboxViolation, "line 2: compose.volumes"},
		{"host network", "compose: { network_mode: host }", core.ReasonSandboxViolation, "network_mode"},
		{"capability through compose", "compose: { cap_add: [SYS_ADMIN] }", core.ReasonSandboxViolation, "cap_add"},
		{"published port", "compose: { ports: [\"80:80\"] }", core.ReasonSandboxViolation, "ports"},
		{"labels, which the runner trusts", "compose: { labels: { bento.env: other } }", core.ReasonSandboxViolation, "labels"},
		{"merge key hiding a field", "compose:\n  <<: { privileged: true }", core.ReasonCatalogInvalid, "merge"},
		{"harmless unknown compose field", "compose: { restart: always }", core.ReasonCatalogInvalid, "compose.restart"},
		{"variable from the host", "compose: { environment: [HOME] }", core.ReasonCatalogInvalid, "HOME"},
		{"empty variable", "compose: { environment: { A: } }", core.ReasonCatalogInvalid, "compose.environment.A"},
		{"unfinished quote", "compose: { command: 'sh \"x' }", core.ReasonCatalogInvalid, "quote"},
		{"other name", "component: worker", core.ReasonCatalogInvalid, "worker"},
		{"need that is not a mapping", "needs: { postgres: [app] }", core.ReasonCatalogInvalid, "needs.postgres"},
		{"unknown field of a need", "needs: { postgres: { database: app } }", core.ReasonCatalogInvalid, "database"},
		{"egress protocol", "egress: [{ host: a.b, port: 1, protocol: udp }]", core.ReasonCatalogInvalid, "udp"},
		{"egress port", "egress: ['a.b:http']", core.ReasonCatalogInvalid, "http"},
		{"duration", "health: { port: 1, timeout: soon }", core.ReasonCatalogInvalid, "soon"},
		{"repeated field", "image: a\nimage: b", core.ReasonCatalogInvalid, "image"},
		{"empty file", "", core.ReasonCatalogInvalid, "empty"},
		{"two documents", "image: a\n---\nimage: b", core.ReasonCatalogInvalid, "more than one"},
		{"not a mapping", "- a", core.ReasonCatalogInvalid, "mapping"},
		{"alias to itself", "compose: &a\n  environment: *a", core.ReasonCatalogInvalid, "api"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := catalog.ParseDescriptor("api", []byte(tt.yaml))
			if !core.IsReason(err, tt.reason) || !strings.Contains(err.Error(), tt.mentions) {
				t.Errorf("got %v, want %s mentioning %q", err, tt.reason, tt.mentions)
			}
		})
	}
}

const centralYAML = `
components:
  api:
    repository: api
    image: registry.internal/platform/api
    compose:
      command: [serve]
      stop_grace_period: 1m30s
      environment: { PORT: "8080", EMPTY: "" }
    needs: { postgres: { databases: [app] }, shared: [auth], services: [gateway] }
    egress: ["*.stripe.com", "a.example.com:8443", { host: smtp.example.com, port: 587, protocol: tcp }]
    writable: [/var/x]
    capabilities: [CHOWN]
    health: { http: /healthz, port: 8080, timeout: 60s }
    sleep: { after: 10m, ports: [9090] }
  gateway:
    repository: gateway
    nginx: nginx.conf
    expose: { name: app, auth: self, public_paths: [/hook] }
  migrator:
    kind: job
    repository: api
    image: registry.internal/platform/migrator
    stage: migrate
    timeout: 1h
    migrations: [db/postgres]
    needs: { postgres: { databases: [app] }, rabbitmq: {} }
  e2e:
    kind: job
    repository: e2e
    image: registry.internal/platform/e2e
    stage: on-demand
    verify: { when: ready, covers: [api, elsewhere] }
  auth:
    scope: shared
    shared: { url: "https://auth.internal", sign_in: "https://auth.internal/login" }
dependencies:
  postgres: { engine: postgres, image: "postgres:16", extensions: [pgcrypto] }
  newer: { engine: postgres, image: "postgres:18.1-alpine", ports: [5433], modes: [dedicated] }
  cluster: { name: "", engine: clickhouse, image: "clickhouse:25.8", modes: [dedicated], full_access: true }
  rabbitmq: { engine: rabbitmq, image: "rabbitmq:4.1-management", writable_root: false, capabilities: [] }
  encrypted: { engine: clickhouse, image: "clickhouse:25.8", modes: [], server: { host: ch.internal, tls: true } }
  unusual: { engine: rabbitmq, image: "rabbitmq:4", ports: [5672], server: { host: mq.internal, tls: true } }
  pooled: { engine: postgres, image: "postgres:16", ports: [6432], server: { host: pg.internal, tls: true } }
  clickhouse:
    engine: clickhouse
    image: clickhouse/clickhouse-server:26.3
    memory: 2g
    server: { host: ch.internal, admin_user: admin, admin_password_file: /etc/bento/ch }
`

func central(t *testing.T) core.Catalog {
	t.Helper()
	cat, err := catalog.ParseCentral([]byte(centralYAML))
	if err != nil {
		t.Fatal(err)
	}
	return cat
}

func TestCentralRoundTrip(t *testing.T) {
	cat := central(t)
	if errs := catalog.Validate(cat.Components, cat, registry, "envs.example.internal"); len(errs) > 0 {
		t.Fatalf("the fixture is invalid: %v", errs)
	}
	raw, err := catalog.MarshalCentral(cat)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "catalog.yaml")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	again, err := catalog.LoadCentral(path)
	if err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	if !reflect.DeepEqual(cat, again) {
		t.Errorf("the catalog changed on its way through\n%s", raw)
	}
}

func TestCentralDefaults(t *testing.T) {
	deps := central(t).Dependencies
	if d := deps["cluster"]; d.Name != "cluster" {
		t.Errorf("an empty name gave %q", d.Name)
	}
	if d := deps["postgres"]; d.Ports[0] != 5432 || d.DataPath != "/var/lib/postgresql/data" || len(d.Modes) != 2 || d.WritableRoot || len(d.Capabilities) == 0 {
		t.Errorf("postgres: %+v", d)
	}
	if d := deps["newer"]; d.DataPath != "/var/lib/postgresql" || d.Ports[0] != 5433 {
		t.Errorf("postgres 18: %+v", d)
	}
	if d := deps["clickhouse"]; !reflect.DeepEqual(d.Ports, []int{8123, 9000}) || !d.WritableRoot || d.Memory != "2g" {
		t.Errorf("clickhouse: %+v", d)
	}
	if d := deps["encrypted"]; !reflect.DeepEqual(d.Ports, []int{8443, 9440}) || !reflect.DeepEqual(d.Modes, deps["postgres"].Modes) {
		t.Errorf("clickhouse with TLS: %+v", d)
	}
	for name, want := range map[string][]int{"encrypted": {8123, 9000}, "unusual": {5672}, "pooled": {6432}} {
		if d := catalog.Dedicated(deps[name]); !reflect.DeepEqual(d.Ports, want) || d.Server != nil {
			t.Errorf("%s as a container: %+v", name, d)
		}
	}
}

func TestCentralRefuses(t *testing.T) {
	for raw, mentions := range map[string]string{
		"services: {}":                                                                 "services",
		"components: { api: { imag: x } }":                                             "imag",
		"dependencies: { pg: { engine: mysql } }":                                      "mysql",
		"dependencies: { pg: { engin: postgres } }":                                    "engin",
		"dependencies: { pg: { engine: postgres, name: x } }":                          "pg",
		"components: { pg: { image: a } }\ndependencies: { pg: { engine: postgres } }": "twice",
	} {
		if _, err := catalog.ParseCentral([]byte(raw)); !core.IsReason(err, core.ReasonCatalogInvalid) || !strings.Contains(err.Error(), mentions) {
			t.Errorf("%s: got %v", raw, err)
		}
	}
	if _, err := catalog.LoadCentral(filepath.Join(t.TempDir(), "none.yaml")); !core.IsReason(err, core.ReasonCatalogInvalid) {
		t.Errorf("missing file: %v", err)
	}
}

func TestValidate(t *testing.T) {
	base := "image: registry.internal/platform/api\n"
	tests := []struct {
		name, yaml string
		reason     core.Reason
		mentions   string
	}{
		{"unknown dependency", base + "needs: { mysql: {} }", core.ReasonCatalogInvalid, "needs.mysql"},
		{"unknown service", base + "needs: { services: [nobody] }", core.ReasonCatalogInvalid, "nobody"},
		{"unknown shared service", base + "needs: { shared: [nobody] }", core.ReasonCatalogInvalid, "nobody"},
		{"hostname in use", base + "expose: { name: app, port: 80 }", core.ReasonCatalogInvalid, `"app" is already used`},
		{"hyphen in expose name", base + "expose: { name: my-app, port: 80 }", core.ReasonCatalogInvalid, "hyphens"},
		{"expose without port", base + "expose: { name: x }", core.ReasonCatalogInvalid, "expose.port"},
		{"database name too long", base + "needs: { postgres: { databases: [" + strings.Repeat("a", 41) + "] } }", core.ReasonCatalogInvalid, "longer"},
		{"database name", base + "needs: { postgres: { databases: [My-DB] } }", core.ReasonCatalogInvalid, "My-DB"},
		{"databases of a broker", base + "needs: { rabbitmq: { databases: [x] } }", core.ReasonCatalogInvalid, "no databases"},
		{"foreign registry", "image: docker.io/evil/api", core.ReasonSandboxViolation, "registry"},
		{"registry as a prefix of a name", "image: registry.internal/platform-evil/api", core.ReasonSandboxViolation, "registry"},
		{"tag", "image: registry.internal/platform/api:latest", core.ReasonCatalogInvalid, "tag"},
		{"no image", "health: { port: 1 }", core.ReasonCatalogInvalid, "image is missing"},
		{"image and nginx", base + "nginx: a.conf", core.ReasonCatalogInvalid, "not both"},
		{"nginx outside the repository", "nginx: ../a.conf", core.ReasonCatalogInvalid, "root of the repository"},
		{"capability", base + "capabilities: [SYS_ADMIN]", core.ReasonSandboxViolation, "SYS_ADMIN"},
		{"writable root as a path", base + "writable: [/]", core.ReasonCatalogInvalid, "writable_root"},
		{"mount options in a path", base + "writable: ['/x:exec']", core.ReasonCatalogInvalid, "/x:exec"},
		{"writable proc", base + "writable: [/proc/sys]", core.ReasonSandboxViolation, "/proc/sys"},
		{"job without stage", base + "kind: job", core.ReasonCatalogInvalid, "stage"},
		{"service with stage", base + "stage: seed", core.ReasonCatalogInvalid, "for jobs"},
		{"migrations of another stage", base + "kind: job\nstage: seed\nmigrations: [db]", core.ReasonCatalogInvalid, "migrations"},
		{"unknown template", base + "config: { A: '{{ nothing.x }}' }", core.ReasonCatalogInvalid, "nothing.x"},
		{"unclosed template", base + "config: { A: '{{ env.name' }", core.ReasonCatalogInvalid, "not closed"},
		{"undeclared database", base + "needs: { postgres: { databases: [app] } }\nconfig: { A: '{{ postgres.other.url }}' }", core.ReasonCatalogInvalid, `"other"`},
		{"undeclared shared service", base + "config: { A: '{{ shared.auth.url }}' }", core.ReasonCatalogInvalid, "needs.shared"},
		{"unknown expose", base + "config: { A: '{{ expose.zzz.url }}' }", core.ReasonCatalogInvalid, "zzz"},
		{"template in a static value", base + "compose: { environment: { A: '{{ env.name }}' } }", core.ReasonCatalogInvalid, "config"},
		{"value set twice", base + "compose: { environment: { A: x } }\nconfig: { A: y }", core.ReasonCatalogInvalid, "both"},
		{"proxy override", base + "compose: { environment: { HTTPS_PROXY: http://x } }", core.ReasonCatalogInvalid, "HTTPS_PROXY"},
		{"egress with a scheme", base + "egress: [{ host: 'https://x.y' }]", core.ReasonCatalogInvalid, "https://x.y"},
		{"wildcard for a top-level domain", base + "egress: ['*.com']", core.ReasonCatalogInvalid, "two labels"},
		{"wildcard for a top-level domain with a dot", base + "egress: ['*.com.']", core.ReasonCatalogInvalid, "*.com."},
		{"tcp to a wildcard", base + "egress: [{ host: '*.x.y', port: 1, protocol: tcp }]", core.ReasonCatalogInvalid, "exact host"},
		{"tcp without port", base + "egress: [{ host: 'x.y', protocol: tcp }]", core.ReasonCatalogInvalid, "needs a port"},
		{"sleep without a check", base + "sleep: { after: 10m }", core.ReasonCatalogInvalid, "health.http"},
		{"sleep with a check of the port alone", base + "health: { port: 80 }\nsleep: { after: 10m }", core.ReasonCatalogInvalid, "health.http"},
		{"sleep after a moment", base + "health: { http: /, port: 80 }\nsleep: { after: 9s }", core.ReasonCatalogInvalid, "at least 10s"},
		{"sleep after no time", base + "health: { http: /, port: 80 }\nsleep: {}", core.ReasonCatalogInvalid, "at least 10s"},
		{"sleep on a port that is none", base + "health: { http: /, port: 80 }\nsleep: { after: 10m, ports: [0] }", core.ReasonCatalogInvalid, "sleep.ports"},
		{"sleep on the port of the door", base + "health: { http: /, port: 80 }\nsleep: { after: 10m, ports: [19001] }", core.ReasonCatalogInvalid, "19001"},
		{"verify at another time", base + "kind: job\nstage: on-demand\nverify: { when: always }", core.ReasonCatalogInvalid, "use ready"},
		{"verify without a time", base + "kind: job\nstage: on-demand\nverify: { covers: [a] }", core.ReasonCatalogInvalid, "use ready"},
		{"verify of a seed job", base + "kind: job\nstage: seed\nverify: { when: ready }", core.ReasonCatalogInvalid, "stage: on-demand"},
		{"verify of a service", base + "verify: { when: ready }", core.ReasonCatalogInvalid, "are for jobs"},
		{"sleep of a job", base + "kind: job\nstage: seed\nsleep: { after: 10m }", core.ReasonCatalogInvalid, "cannot sleep"},
		{"sleep of an nginx config", "nginx: a.conf\nexpose: { name: x }\nsleep: { after: 10m }", core.ReasonCatalogInvalid, "cannot sleep"},
		{"shared outside the central catalog", base + "scope: shared\nshared: { port: 80 }", core.ReasonCatalogInvalid, "central catalog"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, err := catalog.ParseDescriptor("later", []byte(tt.yaml))
			if err != nil {
				t.Fatal(err)
			}
			d.Origin, d.Repository = core.OriginBranch, "later"
			cat := central(t)
			set := maps.Clone(cat.Components)
			set["later"] = d
			errs := catalog.Validate(set, cat, registry, "envs.example.internal")
			for _, e := range errs {
				if e.Reason == tt.reason && strings.Contains(e.Message, tt.mentions) && e.Component == "later" {
					return
				}
			}
			t.Errorf("got %v, want %s mentioning %q", errs, tt.reason, tt.mentions)
		})
	}
}

// The driver speaks the native protocol, and tenants get an address for both.
func TestClickHouseNeedsBothPorts(t *testing.T) {
	for ports, want := range map[string]string{"[8123]": "native port", "[8123, 9000]": ""} {
		cat, err := catalog.ParseCentral([]byte("dependencies: { ch: { engine: clickhouse, image: 'clickhouse/clickhouse-server:25.8', ports: " + ports + " } }"))
		if err != nil {
			t.Fatal(err)
		}
		errs := catalog.Validate(nil, cat, registry, "envs.example.internal")
		if want == "" && len(errs) > 0 || want != "" && (len(errs) != 1 || !strings.Contains(errs[0].Message, want)) {
			t.Errorf("ports %s: got %v, want %q", ports, errs, want)
		}
	}
}

func TestFullAccessIsForServersOfOneEnvironment(t *testing.T) {
	for entry, ok := range map[string]bool{
		"engine: clickhouse, modes: [dedicated]": true, "engine: clickhouse, modes: [shared, dedicated]": false,
		"engine: clickhouse": false, "engine: postgres, modes: [dedicated]": false,
	} {
		cat, err := catalog.ParseCentral([]byte(`dependencies: { db: { image: "db:1", full_access: true, ` + entry + " } }"))
		if err != nil {
			t.Fatal(err)
		}
		if errs := catalog.Validate(nil, cat, registry, "envs.example.internal"); (len(errs) == 0) != ok {
			t.Errorf("%s: %v", entry, errs)
		}
	}
}

func TestNamesInTemplates(t *testing.T) {
	for key, ok := range map[string]bool{
		"generated.app-secret": true, "generated.app-secret.base64": true,
		"generated": false, "generated.": false, "generated.app.hex": false, "generated.9": false,
		"secret._TOKEN": true, "secret.graph.key": true, "secret.": false, "secret.9lives": false,
	} {
		cat, err := catalog.ParseCentral([]byte(`components: { api: { repository: api, image: ` + registry + `/api, config: { X: "{{ ` + key + ` }}" } } }`))
		if err != nil {
			t.Fatal(err)
		}
		if errs := catalog.Validate(cat.Components, cat, registry, "envs.example.internal"); (len(errs) == 0) != ok {
			t.Errorf("%s: %v", key, errs)
		}
	}
}

func TestCheckSignIn(t *testing.T) {
	whole := core.SharedSpec{Port: 80, Authorize: "/check", SignIn: "https://sso.example.test/start", Redeem: "/redeem"}
	check := func(change func(*core.SharedSpec)) error {
		spec := whole
		change(&spec)
		return catalog.CheckSignIn("auth", core.Catalog{Components: map[string]core.Descriptor{"auth": {Scope: core.ScopeShared, Shared: &spec}, "api": {}}})
	}
	if err := check(func(*core.SharedSpec) {}); err != nil {
		t.Error(err)
	}
	for field, change := range map[string]func(*core.SharedSpec){
		"shared.authorize": func(s *core.SharedSpec) { s.Authorize = "" },
		"shared.sign_in":   func(s *core.SharedSpec) { s.SignIn = "/start" },
		"shared.redeem":    func(s *core.SharedSpec) { s.Redeem = "" },
	} {
		if err := check(change); !core.IsReason(err, core.ReasonCatalogInvalid) || !strings.Contains(err.Error(), field) {
			t.Errorf("%s: %v", field, err)
		}
	}
	for _, name := range []string{"api", "nobody"} {
		if err := catalog.CheckSignIn(name, core.Catalog{Components: map[string]core.Descriptor{"api": {}}}); !core.IsReason(err, core.ReasonCatalogInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The gate names the environment only on the way over needs.shared. On any other
// way a branch could say it itself.
func TestEgressToSharedServices(t *testing.T) {
	shared := func(s core.SharedSpec) core.Descriptor {
		return core.Descriptor{Component: "auth", Image: registry + "/auth", Scope: core.ScopeShared, Shared: &s, Origin: core.OriginCentral}
	}
	cat := core.Catalog{Components: map[string]core.Descriptor{
		"auth": shared(core.SharedSpec{Port: 80, SignIn: "https://Login.example.com:8443/start"}),
		"mail": {Component: "mail", Scope: core.ScopeShared, Shared: &core.SharedSpec{URL: "https://mail.internal.example.com/api"}, Origin: core.OriginCentral},
	}}
	for _, tt := range []struct {
		egress  core.Egress
		service string // "" when it is allowed
	}{
		{core.Egress{Host: "login.example.com"}, "auth"},
		{core.Egress{Host: "LOGIN.example.com", Port: 8443}, "auth"},
		{core.Egress{Host: "login.example.com", Port: 8443, TCP: true}, "auth"},
		{core.Egress{Host: "*.example.com"}, "auth"},
		{core.Egress{Host: "*.internal.example.com"}, "mail"},
		{core.Egress{Host: "mail.internal.example.com"}, "mail"},
		{core.Egress{Host: "*.login.example.com"}, ""},
		{core.Egress{Host: "api.example.com"}, ""},
		{core.Egress{Host: "notlogin.example.com"}, ""},
	} {
		for origin, checked := range map[core.DescriptorOrigin]bool{core.OriginBranch: true, core.OriginMain: true, core.OriginCentral: false} {
			d := core.Descriptor{Component: "web", Image: registry + "/web", Origin: origin, Egress: []core.Egress{tt.egress}}
			components := map[string]core.Descriptor{"web": d}
			errs := catalog.Validate(components, cat, registry, "b.c")
			if tt.service == "" || !checked {
				if len(errs) > 0 {
					t.Errorf("%+v from %s: %v", tt.egress, origin, errs)
				}
			} else if len(errs) != 1 || !strings.Contains(errs[0].Message, "needs.shared") || !strings.Contains(errs[0].Message, tt.service) {
				t.Errorf("%+v from %s: got %v, want one about %s", tt.egress, origin, errs, tt.service)
			}
		}
	}
}

// The gate refuses these paths, so there must be one way to write them.
func TestPathsForControlOnly(t *testing.T) {
	for path, ok := range map[string]bool{
		"/redeem": true, "/bento/env-hook/": true, "/v1.2/hook": true,
		"/": false, "/a/../hook": false, "/a//b": false, "/%68ook": false, "/hook?key=x": false, "/hook;a": false, "/a\\b": false, "/hook$": false,
	} {
		for _, spec := range []core.SharedSpec{{Port: 80, EnvHook: path}, {Port: 80, Redeem: path}} {
			d := core.Descriptor{Component: "auth", Image: registry + "/auth", Scope: core.ScopeShared, Shared: &spec, Origin: core.OriginCentral}
			cat := core.Catalog{Components: map[string]core.Descriptor{"auth": d}}
			if errs := catalog.Validate(cat.Components, cat, registry, "b.c"); (len(errs) == 0) != ok {
				t.Errorf("%q: %v", path, errs)
			}
		}
	}
}

func TestProblemsHaveAStableOrder(t *testing.T) {
	cat := core.Catalog{Components: map[string]core.Descriptor{"auth": {Component: "auth", Image: registry + "/auth", Scope: core.ScopeShared, Origin: core.OriginCentral,
		Shared: &core.SharedSpec{Port: 80, Authorize: "a", Redeem: "b", TestToken: "c", EnvHook: "d"}}}}
	want := catalog.Validate(cat.Components, cat, registry, "b.c")
	for range 50 {
		if got := catalog.Validate(cat.Components, cat, registry, "b.c"); !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, before %v", got, want)
		}
	}
}

func TestValidateNames(t *testing.T) {
	mk := func(names ...string) map[string]core.Descriptor {
		out := map[string]core.Descriptor{}
		for _, n := range names {
			out[n] = core.Descriptor{Component: n, Image: registry + "/x", Origin: core.OriginBranch, Repository: "other"}
		}
		return out
	}
	for _, tt := range []struct {
		names    []string
		mentions string
	}{
		{[]string{"gate"}, "gate"},
		{[]string{"postgres"}, "dependency has the same name"},
		{[]string{"a-b", "a_b"}, "too close"},
		{[]string{"api"}, "gives this name to repository api"},
	} {
		errs := catalog.Validate(mk(tt.names...), central(t), registry, "b.c")
		if len(errs) == 0 || !strings.Contains(errs[0].Message, tt.mentions) {
			t.Errorf("%v: got %v", tt.names, errs)
		}
	}
}

func TestEnvSchema(t *testing.T) {
	tests := []struct {
		name, raw string
		want      []core.SchemaVar
	}{
		{"no root decorators: required and sensitive", "A=\nB=x\n", []core.SchemaVar{
			{Name: "A", Required: true, Sensitive: true}, {Name: "B", Required: true, Sensitive: true, Default: "x"}}},
		{"decorators", `# @defaultRequired=false @defaultSensitive=false
# ---

# The key
# @type=string(startsWith="sk_", minLength=4) @required @sensitive
KEY=
# @optional @public
# @type=enum(a, b)
MODE=a # trailing
PLAIN=plain # @required
# @required=false @sensitive=false
OFF=
`, []core.SchemaVar{
			{Name: "KEY", Required: true, Sensitive: true},
			{Name: "MODE", Default: "a"},
			{Name: "PLAIN", Required: true, Default: "plain"},
			{Name: "OFF"}}},
		{"infer and prefix", "# @defaultRequired=infer\n# @defaultSensitive=inferFromPrefix(PUBLIC_)\n\nPUBLIC_URL=http://x\nTOKEN=\nREF=ref(TOKEN)\n", []core.SchemaVar{
			{Name: "PUBLIC_URL", Required: true, Default: "http://x"}, {Name: "TOKEN", Sensitive: true}, {Name: "REF", Required: true, Sensitive: true}}},
		{"decorators do not cross a blank line", "# @defaultSensitive=false\n\n# @sensitive\n\nA=1\n", []core.SchemaVar{{Name: "A", Required: true, Default: "1"}}},
		{"quotes, computed values and several lines", "# @defaultSensitive=false\nA=\"a b\" # x\nB='$literal'\nC=\"$A/x\"\nD=\"\"\"\none\ntwo\"\"\"\nE=exec(\n  `x`\n)\nF=undefined\n", []core.SchemaVar{
			{Name: "A", Required: true, Default: "a b"}, {Name: "B", Required: true, Default: "$literal"}, {Name: "C", Required: true},
			{Name: "D", Required: true, Default: "\none\ntwo"}, {Name: "E", Required: true}, {Name: "F", Required: true}}},
		{"parentheses that belong to no call", "# @defaultSensitive=false\nA=ref(B) # see (part 1\nC=\nD=concat(\"(\", x) # @optional\nE=f(\n  # an open ( and a quote '\n  '#', ')'\n)\nF=1\n", []core.SchemaVar{
			{Name: "A", Required: true}, {Name: "C", Required: true}, {Name: "D"}, {Name: "E", Required: true}, {Name: "F", Required: true, Default: "1"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := catalog.ParseEnvSchema([]byte(tt.raw))
			if err != nil || !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got  %+v %v\nwant %+v", got, err, tt.want)
			}
		})
	}
	for raw, mentions := range map[string]string{"what is this": "line 1", "A=\"x": "closing quote", "A=1\nA=2": "twice", "A='x' y": "unexpected"} {
		if _, err := catalog.ParseEnvSchema([]byte(raw)); !core.IsReason(err, core.ReasonCatalogInvalid) || !strings.Contains(err.Error(), mentions) {
			t.Errorf("%q: got %v", raw, err)
		}
	}
}

func TestLint(t *testing.T) {
	d := core.Descriptor{
		SchemaVars: []core.SchemaVar{{Name: "STATIC", Required: true}, {Name: "GENERATED", Required: true}, {Name: "SECRET", Required: true},
			{Name: "DEFAULTED", Required: true, Default: "x"}, {Name: "OPTIONAL"}},
		Compose: core.ComposeFields{Environment: map[string]string{"STATIC": ""}},
		Config:  map[string]string{"GENERATED": "{{ env.name }}", "SECRET": "{{ secret.key }}"},
	}
	if errs := catalog.Lint(map[string]core.Descriptor{"api": d, "noschema": {}}); len(errs) != 0 {
		t.Errorf("covered schema: %v", errs)
	}
	d.SchemaVars = append(d.SchemaVars, core.SchemaVar{Name: "MISSING", Required: true})
	d.Config["TYPO"] = "x"
	errs := catalog.Lint(map[string]core.Descriptor{"api": d})
	if len(errs) != 2 || !strings.Contains(errs[0].Message, "MISSING") || !strings.Contains(errs[1].Message, "TYPO") || errs[0].Component != "api" {
		t.Errorf("got %v", errs)
	}
}

func TestNginxDepth(t *testing.T) {
	nested := func(n int) string { return strings.Repeat("a{", n) + "listen 81;" + strings.Repeat("}", n) }
	if ports := catalog.NginxPorts(nested(64)); !reflect.DeepEqual(ports, []int{81}) {
		t.Errorf("64 levels: %v", ports)
	}
	if _, err := catalog.ParseNginx(nested(65)); err == nil || !strings.Contains(err.Error(), "64 levels") {
		t.Errorf("65 levels: %v", err)
	}
	d := core.Descriptor{Component: "web", Nginx: "nginx.conf", NginxConf: nested(65), Origin: core.OriginBranch}
	errs := catalog.Validate(map[string]core.Descriptor{"web": d}, core.Catalog{}, registry, "b.c")
	if len(errs) != 1 || !strings.Contains(errs[0].Message, "64 levels") {
		t.Errorf("validate: %v", errs)
	}
	if ds, err := catalog.ParseNginx(strings.Repeat("a{", 1<<20)); err == nil || len(ds) > 1 {
		t.Errorf("deep and unfinished: %v", err)
	}
}

func TestNginx(t *testing.T) {
	conf := `
# server { listen 1; }
upstream apis { server api:8080 weight=2; server api2; }
server {
  listen 80; listen [::]:80; listen 127.0.0.1:8081 ssl;
  location ~ ^/a{2}$ { proxy_pass http://apis/x; }
  location /b { set $up "http://worker:9000/;"; proxy_pass $up$request_uri; }
  location /c { proxy_pass http://frontend:3000; }
  location /d { proxy_pass http://${name}:1; }
  location /e { proxy_pass http://[::1]:8080/x; }
  location /f { proxy_pass http://[fd00::1]; }
}`
	if got := catalog.NginxPorts(conf); !reflect.DeepEqual(got, []int{80, 8081}) {
		t.Errorf("ports %v", got)
	}
	// The regular expression's brace is a syntax error for nginx as well unless quoted.
	ds, err := catalog.ParseNginx(strings.Replace(conf, "^/a{2}$", `"^/a{2}$"`, 1))
	if err != nil {
		t.Fatal(err)
	}
	var hosts []string
	for _, u := range catalog.NginxUpstreams(ds) {
		hosts = append(hosts, fmt.Sprint(u.Host, " ", u.Port))
	}
	if !reflect.DeepEqual(hosts, []string{"api 8080", "api2 0", "worker 9000", "frontend 3000", "::1 8080", "fd00::1 0"}) {
		t.Errorf("hosts %v", hosts)
	}
	for _, bad := range []string{"server {", "}", "listen 80", `a "b;`} {
		if _, err := catalog.ParseNginx(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

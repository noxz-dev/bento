package render_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"bento/internal/catalog"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/gate"
	"bento/internal/render"
)

const centralYAML = `
components:
  api:
    repository: api
    image: registry.internal/platform/api
    compose:
      command: ["serve", "$HOME", "${BENTO_worker__STRIPE_KEY}"]
      environment: { LOG_LEVEL: a-static-value }
    needs: { postgres: { databases: [app] }, rabbitmq: {}, shared: [auth] }
    config:
      DATABASE_URL: "{{ postgres.app.url }}"
      AMQP_URL: "{{ rabbitmq.url }}"
      AUTH_URL: "{{ shared.auth.url }}/v1"
      PUBLIC_URL: "{{ expose.app.url }}"
      WORKER_URL: "http://{{ services.worker.host }}:9000"
      WHERE: "{{ env.name }} {{ env.id }} {{ env.base_domain }} {{ seed }}"
    egress: ["*.stripe.com", "hooks.example.com:8443", { host: smtp.example.com, port: 587, protocol: tcp }]
    writable: [/var/cache/api]
    health: { http: /healthz, port: 8080 }
  worker:
    repository: api
    image: registry.internal/platform/worker
    compose: { command: [work], user: "1000" }
    config: { STRIPE_KEY: "{{ secret.stripe-key }}" }
    capabilities: [SETUID, CHOWN]
    writable_root: true
  gateway:
    repository: gateway
    nginx: nginx.conf
    expose: { name: app, auth: self, public_paths: [/hook] }
  migrator:
    kind: job
    repository: api
    image: registry.internal/platform/migrator
    stage: migrate
    needs: { postgres: { databases: [app] } }
    config: { DATABASE_URL: "{{ postgres.app.url }}" }
  bootstrap:
    kind: job
    repository: api
    image: registry.internal/platform/bootstrap
    stage: bootstrap
    config: { ADMIN: "{{ bootstrap.username }}:{{ bootstrap.password }}" }
  auth:
    scope: shared
    image: registry.internal/platform/auth
    shared: { port: 8090, authorize: /check, sign_in: "https://auth.example.com/", redeem: /redeem, test_token: /test-token, env_hook: /hooks/env }
    config: { KEY: "{{ secret.auth-key }}" }
dependencies:
  postgres: { engine: postgres, image: "postgres:16" }
  rabbitmq: { engine: rabbitmq, image: "rabbitmq:4.1-management", modes: [shared] }
`

const digest = core.Digest("sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")

func testConfig() *config.Config {
	c := &config.Config{BaseDomain: "envs.example.internal", Registry: config.Registry{URL: "registry.internal/platform"}}
	c.Limits.Components = map[string]config.LimitEntry{"migrator": {Memory: 1 << 30, Reserve: 1 << 30}}
	c.ApplyDefaults("/etc/bento")
	return c
}

func input(t *testing.T, edit ...func(cat *core.Catalog)) render.Input {
	t.Helper()
	cat, err := catalog.ParseCentral([]byte(centralYAML))
	if err != nil {
		t.Fatal(err)
	}
	gw := cat.Components["gateway"]
	gw.NginxConf = "location_does_not_matter on;\nserver { listen 8080; location / { proxy_pass http://api:8080; } location /x { proxy_pass http://elsewhere.example.com; } }"
	cat.Components["gateway"] = gw
	for _, e := range edit {
		e(&cat)
	}
	in := render.Input{
		Config: testConfig(), Catalog: cat, GateImage: core.GateImage + ":1.2.3",
		Env: core.Environment{ID: "k3f9q2", Name: "checkout-v2"},
		Revision: core.Revision{Number: 7, Components: map[string]core.Pin{}, Descriptors: map[string]core.Descriptor{},
			Dependencies: map[string]core.Mode{}, Policy: core.Policy{SeedSet: "demo"}},
		Digests: map[string]core.Digest{},
		DriverOutputs: map[string]map[string]core.Value{
			"postgres": {"app.url": {V: "postgres://env_k3f9q2:pgsecretvalue@postgres:5432/env_k3f9q2_app", Sensitive: true}},
			"rabbitmq": {"url": {V: "amqp://env_k3f9q2:mqsecretvalue@rabbitmq:5672/env-k3f9q2", Sensitive: true}},
		},
		Secrets: func(name, component string) (string, error) {
			if name == "stripe-key" && component == "worker" {
				return "sk_live_$HOME_${x}", nil
			}
			return "", core.Errorf(core.ReasonSecretMissing, "no secret %s for %s", name, component)
		},
		Generated:  func(name string) (string, error) { return "random-" + name, nil },
		AdminLogin: &core.Login{Username: "admin@bento", Password: "bootstrapsecret"},
	}
	for name, d := range cat.Components {
		in.Digests[name] = digest
		if d.Scope != core.ScopeShared {
			in.Revision.Descriptors[name] = d
			in.Revision.Components[name] = core.Pin{Commit: core.Commit("commit-of-" + name)}
		}
	}
	return in
}

func mustRender(t *testing.T, in render.Input) (render.Output, map[string]map[string]any) {
	t.Helper()
	out, err := render.Render(in)
	if err != nil {
		t.Fatal(err)
	}
	return out, services(t, out.Project.Compose)
}

func services(t *testing.T, file []byte) map[string]map[string]any {
	t.Helper()
	var doc struct {
		Services map[string]map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal(file, &doc); err != nil {
		t.Fatalf("%v\n%s", err, file)
	}
	return doc.Services
}

func TestValues(t *testing.T) {
	out, _ := mustRender(t, input(t))
	want := map[string]core.Value{
		"LOG_LEVEL":    {V: "a-static-value"},
		"DATABASE_URL": {V: "postgres://env_k3f9q2:pgsecretvalue@postgres:5432/env_k3f9q2_app", Sensitive: true},
		"AMQP_URL":     {V: "amqp://env_k3f9q2:mqsecretvalue@rabbitmq:5672/env-k3f9q2", Sensitive: true},
		"AUTH_URL":     {V: "http://auth:8090/v1"},
		"PUBLIC_URL":   {V: "https://app-checkout-v2.envs.example.internal"},
		"WORKER_URL":   {V: "http://worker:9000"},
		"WHERE":        {V: "checkout-v2 k3f9q2 envs.example.internal demo"},
		"HTTP_PROXY":   {V: "http://gate:3128"},
		"NO_PROXY":     {V: "api,auth,gateway,postgres,rabbitmq,worker,localhost,127.0.0.1"},
	}
	for name, v := range want {
		if got := out.Values["api"][name]; got.V != v.V || got.Sensitive != v.Sensitive || !slices.Equal(got.Pieces, v.Pieces) {
			t.Errorf("%s = %q (sensitive %v), want %q (%v)", name, got.V, got.Sensitive, v.V, v.Sensitive)
		}
	}
	for _, name := range []string{"https_proxy", "http_proxy", "HTTPS_PROXY", "no_proxy"} {
		if out.Values["migrator"][name].V == "" {
			t.Errorf("the job has no %s", name)
		}
	}
	if v := out.Values["bootstrap"]["ADMIN"]; v.V != "admin@bento:bootstrapsecret" || !v.Sensitive {
		t.Errorf("bootstrap login: %q, sensitive %v", v.V, v.Sensitive)
	} else if !slices.Equal(v.Pieces, []string{"bootstrapsecret"}) {
		t.Errorf("a program that prints the password alone is not redacted; pieces %q", v.Pieces)
	}
}

func TestGeneratedValues(t *testing.T) {
	values := func(env string) map[string]core.Value {
		in := input(t)
		in.Generated = func(name string) (string, error) { return env + "-" + name, nil }
		for _, name := range []string{"api", "worker"} {
			d := in.Revision.Descriptors[name]
			d.Config = maps.Clone(d.Config)
			d.Config["SESSION"], d.Config["KEY"] = "{{ generated.session }}", "{{ generated.key.base64 }}"
			in.Revision.Descriptors[name], in.Catalog.Components[name] = d, d
		}
		out, _ := mustRender(t, in)
		for _, name := range []string{"SESSION", "KEY"} {
			if a, b := out.Values["api"][name], out.Values["worker"][name]; !reflect.DeepEqual(a, b) || !a.Sensitive {
				t.Errorf("%s: %+v and %+v", name, a, b)
			}
		}
		return out.Values["api"]
	}
	one, two := values("one"), values("two")
	if one["SESSION"].V != "one-session" {
		t.Errorf("session %q", one["SESSION"].V)
	}
	if raw, err := base64.StdEncoding.DecodeString(one["KEY"].V); err != nil || len(raw) != 32 || one["KEY"].V == two["KEY"].V {
		t.Errorf("key %q, %v; the other environment has %q", one["KEY"].V, err, two["KEY"].V)
	}
}

func TestPublicURLOfADevelopmentSetup(t *testing.T) {
	in := input(t)
	in.Config.InsecureTLS, in.Config.Listen = true, ":8080"
	out, _ := mustRender(t, in)
	if got := out.Values["api"]["PUBLIC_URL"].V; got != "http://app-checkout-v2.envs.example.internal:8080" {
		t.Error(got)
	}
}

func TestSchemaLimitsWhatAComponentReceives(t *testing.T) {
	out, _ := mustRender(t, input(t, func(cat *core.Catalog) {
		d := cat.Components["worker"]
		d.Compose.Environment = map[string]string{"UNDECLARED": "undeclared-value", "TOKEN": "x"}
		d.Config = nil
		d.SchemaVars = []core.SchemaVar{{Name: "TOKEN", Sensitive: true}, {Name: "MODE", Default: "fast"}, {Name: "UNSET", Required: true}}
		cat.Components["worker"] = d
	}))
	got := out.Values["worker"]
	if _, passed := got["UNDECLARED"]; passed {
		t.Error("an undeclared variable was passed on")
	}
	if _, passed := got["UNSET"]; passed {
		t.Error("a variable without a value was passed on")
	}
	if !got["TOKEN"].Sensitive || got["MODE"].V != "fast" || got["HTTP_PROXY"].V == "" {
		t.Errorf("got %v", got)
	}
	if !slices.ContainsFunc(out.Notes, func(n string) bool { return strings.Contains(n, "UNDECLARED") }) {
		t.Errorf("no note about it: %v", out.Notes)
	}
}

func TestEveryContainerIsHardened(t *testing.T) {
	in := input(t)
	in.Revision.Dependencies["postgres"] = core.ModeDedicated
	in.DependencyAdmin = map[string]string{"postgres": "dedicatedadmin"}
	in.Config.SandboxRuntime = "runsc"
	_, svcs := mustRender(t, in)
	if len(svcs) != 7 {
		t.Fatalf("got %d containers", len(svcs))
	}
	for name, s := range svcs {
		job := name == "migrator" || name == "bootstrap"
		for field, want := range map[string]any{
			"cap_drop": []any{"ALL"}, "security_opt": []any{"no-new-privileges:true"}, "init": true, "oom_score_adj": 500,
			"read_only": name != "worker",
			"restart":   map[bool]string{true: "no", false: "unless-stopped"}[job],
			"logging":   map[string]any{"driver": "json-file", "options": map[string]any{"max-size": "10m", "max-file": "3"}},
		} {
			if !reflect.DeepEqual(s[field], want) {
				t.Errorf("%s: %s is %v, want %v", name, field, s[field], want)
			}
		}
		for _, field := range []string{"mem_limit", "mem_reservation", "cpus", "pids_limit"} {
			if s[field] == nil || s[field] == 0 {
				t.Errorf("%s: no %s", name, field)
			}
		}
		if (s["ports"] != nil) != (name == core.GateService) {
			t.Errorf("%s: ports %v", name, s["ports"])
		}
		networks := s["networks"].(map[string]any)
		if _, outside := networks["outside"]; outside != (name == core.GateService) {
			t.Errorf("%s: networks %v", name, networks)
		}
		if got := s["runtime"] == "runsc"; got != (name != core.GateService && name != "postgres") {
			t.Errorf("%s: runtime %v", name, s["runtime"])
		}
		if (s["profiles"] != nil) != job {
			t.Errorf("%s: profiles %v", name, s["profiles"])
		}
		labels := s["labels"].(map[string]any)
		wantCommit := ""
		if name != core.GateService && name != "postgres" {
			wantCommit = "commit-of-" + name
		}
		if labels["bento.prefix"] != "env" || labels["bento.env"] != "k3f9q2" || labels["bento.name"] != "checkout-v2" ||
			labels["bento.component"] != name || labels["bento.commit"] != wantCommit {
			t.Errorf("%s: labels %v", name, labels)
		}
		// The LABEL lines of an image fill in what the file leaves out.
		for _, key := range []string{"host", "run", "helper", "timeout", "revision"} {
			if v, set := labels["bento."+key]; !set || v != "" {
				t.Errorf("%s: an image can choose the label bento.%s", name, key)
			}
		}
		for _, v := range asList(s["volumes"]) {
			if v.(map[string]any)["type"] != "volume" {
				t.Errorf("%s: mounts %v", name, v)
			}
		}
	}
	if got := svcs["api"]["tmpfs"]; !reflect.DeepEqual(got, []any{"/tmp:mode=1777", "/var/cache/api:mode=1777"}) {
		t.Errorf("api: tmpfs %v", got)
	}
	if got := svcs["worker"]["cap_add"]; !reflect.DeepEqual(got, []any{"CHOWN", "KILL", "SETUID"}) {
		t.Errorf("worker: cap_add %v", got)
	}
	if got := svcs["api"]["image"]; got != "registry.internal/platform/api@"+string(digest) {
		t.Errorf("api: image %v", got)
	}
	if got := svcs["gateway"]["image"]; got != "registry.internal/platform/nginx@"+string(digest) {
		t.Errorf("gateway: image %v", got)
	}
	if got := asList(svcs["migrator"]["volumes"]); len(got) != 1 || got[0].(map[string]any)["target"] != "/bento/report" {
		t.Errorf("migrator: volumes %v", got)
	}
}

func asList(v any) []any { l, _ := v.([]any); return l }

// An external server has TLS on ports of its own; a container of an environment has none.
func TestPortsOfAServerWithTLS(t *testing.T) {
	cat, err := catalog.ParseCentral([]byte("dependencies: { rabbitmq: { engine: rabbitmq, image: 'rabbitmq:4', server: { host: mq.example.com, tls: true } } }"))
	if err != nil {
		t.Fatal(err)
	}
	in := input(t, func(c *core.Catalog) { c.Dependencies["rabbitmq"] = cat.Dependencies["rabbitmq"] })
	out, _ := mustRender(t, in)
	if want := (gate.Forward{Name: "rabbitmq", Port: 5671, Upstream: "mq.example.com:5671", Private: true}); !slices.Contains(gateConfig(t, out).Forwards, want) {
		t.Errorf("shared: %+v", gateConfig(t, out).Forwards)
	}
	in.Revision.Dependencies["rabbitmq"] = core.ModeDedicated
	in.DependencyAdmin = map[string]string{"rabbitmq": "adminpw"}
	out, _ = mustRender(t, in)
	if !slices.Contains(gateConfig(t, out).Ingress, gate.Target{Service: "rabbitmq", Port: 5672}) || slices.Contains(gateConfig(t, out).Ingress, gate.Target{Service: "rabbitmq", Port: 5671}) {
		t.Errorf("dedicated: %+v", gateConfig(t, out).Ingress)
	}
}

// gateConfig is what the gate reads when it starts.
func gateConfig(t *testing.T, out render.Output) (g gate.Config) {
	t.Helper()
	if err := json.Unmarshal([]byte(out.Values[core.GateService][gate.ConfigEnv].V), &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func TestGateConfig(t *testing.T) {
	in := input(t)
	in.Config.Shared.Ports = map[string]map[int]int{"postgres": {5432: 15432}}
	in.ExtraEgress = []config.AdminEgress{
		{Component: "api", Host: "hooks.example.com", Port: 8443, Private: true},
		{Component: "worker", Host: "intranet.example.com", Private: true},
		{Component: "not-here", Host: "other.example.com"},
	}
	out, svcs := mustRender(t, in)
	want := gate.Config{
		Env:     "checkout-v2",
		Ingress: []gate.Target{{Service: "api", Port: 8080}, {Service: "gateway", Port: 8080}},
		Forwards: []gate.Forward{
			{Name: "postgres", Port: 5432, Upstream: "host.docker.internal:15432", Private: true},
			{Name: "rabbitmq", Port: 5672, Upstream: "host.docker.internal:5672", Private: true},
			{Name: "smtp.example.com", Port: 587, Upstream: "smtp.example.com:587"},
		},
		Shared: []gate.Shared{{Name: "auth", Port: 8090, Upstream: "http://host.docker.internal:8090", Refuse: []string{"/hooks/env", "/redeem"}}},
		Egress: []gate.Allow{
			{Host: "*.stripe.com", Port: 80}, {Host: "*.stripe.com", Port: 443},
			{Host: "hooks.example.com", Port: 8443, Private: true},
			{Host: "intranet.example.com", Port: 80, Private: true}, {Host: "intranet.example.com", Port: 443, Private: true},
		},
	}
	if got := gateConfig(t, out); !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	aliases := svcs["gate"]["networks"].(map[string]any)["inside"].(map[string]any)["aliases"]
	if !reflect.DeepEqual(aliases, []any{"postgres", "rabbitmq", "auth"}) {
		t.Errorf("aliases %v", aliases)
	}
	if got := svcs["api"]["links"]; !reflect.DeepEqual(got, []any{"gate:smtp.example.com"}) || svcs["worker"]["links"] != nil {
		t.Errorf("links: api %v, worker %v", got, svcs["worker"]["links"])
	}
}

// On another host than the shared servers the gate goes through the runner.
func TestGateOnAnotherHost(t *testing.T) {
	in := input(t)
	here, _ := mustRender(t, in)
	in.TunnelKey = func() (string, error) { return "tunnelsecret", nil }
	there, _ := mustRender(t, in)
	g := gateConfig(t, there)
	for _, f := range g.Forwards {
		if managed := f.Name != "smtp.example.com"; f.Tunnel != managed {
			t.Errorf("%s: tunnel %v", f.Name, f.Tunnel)
		}
	}
	value := there.Values["gate"][gate.ConfigEnv]
	if !g.Shared[0].Tunnel || g.TunnelKey == "" || !value.Sensitive || !slices.Equal(value.Pieces, []string{g.TunnelKey}) {
		t.Errorf("gate %+v, sensitive %v", g, value.Sensitive)
	}
	if here.ValueHash["gate"] != there.ValueHash["gate"] {
		t.Error("the place of an environment looks like a change of its gate")
	}
	in.Config.Shared.Address = "10.0.0.5"
	direct, _ := mustRender(t, in)
	if g := gateConfig(t, direct); g.TunnelKey != "" || g.Forwards[0].Tunnel || direct.Values["gate"][gate.ConfigEnv].Sensitive {
		t.Errorf("servers with an address of their own: %+v", g)
	}
}

func TestDedicatedMode(t *testing.T) {
	in := input(t)
	in.Revision.Dependencies = map[string]core.Mode{"postgres": core.ModeDedicated, "auth": core.ModeDedicated}
	in.DependencyAdmin = map[string]string{"postgres": "dedicatedadmin"}
	in.Secrets = func(string, string) (string, error) { return "a-long-secret", nil }
	out, svcs := mustRender(t, in)
	g := gateConfig(t, out)
	if len(g.Shared) != 0 || len(g.Forwards) != 2 {
		t.Errorf("the gate still forwards: %+v", g)
	}
	for _, target := range []gate.Target{{Service: "postgres", Port: 5432}, {Service: "auth", Port: 8090}} {
		if !slices.Contains(g.Ingress, target) {
			t.Errorf("the runner cannot reach %v", target)
		}
	}
	if v := out.Values["postgres"]["POSTGRES_PASSWORD"]; v.V != "dedicatedadmin" || !v.Sensitive {
		t.Errorf("admin password %q, sensitive %v", v.V, v.Sensitive)
	}
	// Its data is copied after a stop, so it has to end by itself.
	if s := svcs["postgres"]; s["stop_grace_period"] != "1m0s" || !slices.Contains(asList(s["cap_add"]), any("KILL")) {
		t.Errorf("a stop would cut the server off: %v, %v", s["stop_grace_period"], s["cap_add"])
	}
	if svcs["postgres"]["image"] != "postgres:16" || svcs["auth"] == nil {
		t.Errorf("services %v", svcs)
	}
	if out.Values["api"]["AUTH_URL"].V != "http://auth:8090/v1" {
		t.Error("the address of a shared service changed with its mode")
	}
}

func TestSize(t *testing.T) {
	const mib = 1 << 20
	out, _ := mustRender(t, input(t))
	// Three services, the gate and the larger of the two jobs.
	if want := int64(3*256+32+1024) * mib; out.Reserve != want {
		t.Errorf("reserve %d, want %d", out.Reserve/mib, want/mib)
	}
	if want := int64(3*512+64+1024) * mib; out.Limit != want {
		t.Errorf("limit %d, want %d", out.Limit/mib, want/mib)
	}
	in := input(t)
	in.Revision.Dependencies["postgres"] = core.ModeDedicated
	in.DependencyAdmin = map[string]string{"postgres": "x"}
	dedicated, _ := mustRender(t, in)
	if dedicated.Reserve-out.Reserve != 1024*mib {
		t.Errorf("a dedicated server adds %d MiB", (dedicated.Reserve-out.Reserve)/mib)
	}
}

// Callers use the name of the service, and it leads to the door.
func TestAServiceThatSleepsHasADoor(t *testing.T) {
	const mib = 1 << 20
	in := input(t, func(cat *core.Catalog) {
		d := cat.Components["api"]
		d.Sleep = &core.Sleep{After: core.Duration(10 * time.Minute), Ports: []int{9090}}
		cat.Components["api"] = d
	})
	in.CanSleep = true
	in.Config.SandboxRuntime = "runsc"
	out, svcs := mustRender(t, in)
	plain, _ := mustRender(t, input(t))

	door, sleeper := svcs["api"], svcs["api-sleeper"]
	if door["image"] != "bento-gate:1.2.3" || !reflect.DeepEqual(door["command"], []any{"door"}) || door["runtime"] != nil || door["read_only"] != true || !reflect.DeepEqual(door["cap_drop"], []any{"ALL"}) {
		t.Errorf("the door: %v", door)
	}
	for name, s := range map[string]map[string]any{"api": door, "api-sleeper": sleeper} {
		if n := s["networks"].(map[string]any); len(n) != 1 || n["inside"] == nil || s["ports"] != nil {
			t.Errorf("%s: networks %v, ports %v", name, n, s["ports"])
		}
	}
	if l := sleeper["labels"].(map[string]any); l["bento.component"] != "api" || l["bento.commit"] != "commit-of-api" {
		t.Errorf("labels %v", l)
	}
	if out.Values["api-sleeper"]["DATABASE_URL"].V == "" || len(out.Values["api"]) != 2 {
		t.Errorf("the door gets %v", out.Values["api"])
	}
	var cfg gate.DoorConfig
	if err := json.Unmarshal([]byte(out.Values["api"][gate.DoorEnv].V), &cfg); err != nil || cfg.Behind != "api-sleeper" || !slices.Equal(cfg.Ports, []int{8080, 9090}) {
		t.Errorf("config %+v, %v", cfg, err)
	}
	entry := core.ProjectEntry{Service: "api-sleeper", Health: in.Revision.Descriptors["api"].Health, Door: "api"}
	if !slices.ContainsFunc(out.Project.Services, func(e core.ProjectEntry) bool { return reflect.DeepEqual(e, entry) }) {
		t.Errorf("entries %+v", out.Project.Services)
	}
	if g := gateConfig(t, out); !slices.Contains(g.Ingress, gate.Target{Service: "api-sleeper", Port: 8080}) || !slices.Contains(g.Ingress, gate.Target{Service: "api", Port: gate.DoorPort}) {
		t.Errorf("the gate lets in %v", g.Ingress)
	}
	if out.Reserve-plain.Reserve != 16*mib || out.Limit-plain.Limit != 128*mib || !maps.Equal(out.Sleepers, map[string]int64{"api": 256 * mib}) {
		t.Errorf("%d MiB and %d MiB more, %v while it sleeps", (out.Reserve-plain.Reserve)/mib, (out.Limit-plain.Limit)/mib, out.Sleepers)
	}
	for _, want := range []string{"api: sleeps after 10m0s without a request", "api: messages from rabbitmq do not wake it"} {
		if !slices.Contains(out.Notes, want) {
			t.Errorf("no note %q in %q", want, out.Notes)
		}
	}

	in.CanSleep = false
	if awake, _ := mustRender(t, in); len(awake.Sleepers) > 0 || strings.Contains(string(awake.Project.Compose), "door") {
		t.Error("a runner that knows no doors got one")
	}
}

func TestNginxComponent(t *testing.T) {
	out, svcs := mustRender(t, input(t))
	i := slices.IndexFunc(out.Project.Services, func(e core.ProjectEntry) bool { return e.Service == "gateway" })
	e := out.Project.Services[i]
	if !reflect.DeepEqual(e.ReloadAfter, []string{"api"}) || len(e.Reload) == 0 || e.Health == nil || e.Health.Port != 8080 {
		t.Errorf("entry %+v", e)
	}
	if conf := out.Values["gateway"][catalog.NginxConfVar].V; !strings.Contains(conf, "http {") || !strings.Contains(conf, "events {}") {
		t.Errorf("a bare server block was not wrapped:\n%s", conf)
	}
	if svcs["gateway"]["user"] != "101:101" || svcs["gateway"]["cap_add"] != nil {
		t.Errorf("gateway runs as %v with %v", svcs["gateway"]["user"], svcs["gateway"]["cap_add"])
	}

	full := "daemon off;\nevents {}\nhttp { server { listen 80; } }"
	out, svcs = mustRender(t, input(t, func(cat *core.Catalog) {
		d := cat.Components["gateway"]
		d.NginxConf, d.Expose.Port, d.Health = full, 80, nil
		cat.Components["gateway"] = d
	}))
	if got := out.Values["gateway"][catalog.NginxConfVar].V; got != full {
		t.Errorf("a full config was changed: %s", got)
	}
	if strings.Contains(fmt.Sprint(svcs["gateway"]["command"]), "daemon off") {
		t.Error("daemon off is given twice, which nginx refuses")
	}
}

// The scripts run in the image's shell, so they are checked with a real one and a stand-in for nginx.
func TestNginxScripts(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no shell")
	}
	out, _ := mustRender(t, input(t))
	i := slices.IndexFunc(out.Project.Services, func(e core.ProjectEntry) bool { return e.Service == "gateway" })
	script := out.Project.Services[i].Precheck[2]
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "etc/nginx"), 0o755); err != nil {
		t.Fatal(err)
	}
	script = strings.ReplaceAll(script, "/etc/nginx", root+"/etc/nginx")
	script = strings.ReplaceAll(script, "/run/bento-nginx", root+"/run")
	for name, tt := range map[string]struct {
		says string
		code int
		pass bool
	}{
		"valid":                   {"syntax is ok", 0, true},
		"typing error":            {`unknown directive "lisen"`, 1, false},
		"service not started yet": {`host not found in upstream "api:8080" in x`, 1, true},
		"host nobody knows":       {`host not found in upstream "apis" in x`, 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			bin := t.TempDir()
			fake := fmt.Sprintf("#!/bin/sh\necho '%s' >&2\nexit %d\n", tt.says, tt.code)
			if err := os.WriteFile(filepath.Join(bin, "nginx"), []byte(fake), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(sh, "-c", script)
			cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "BENTO_NGINX_CONF=the config"}
			said, err := cmd.CombinedOutput()
			if (err == nil) != tt.pass {
				t.Errorf("%v: %s", err, said)
			}
			if !tt.pass && !strings.Contains(string(said), tt.says) {
				t.Errorf("the reason is lost: %s", said)
			}
			if conf, _ := os.ReadFile(root + "/run/nginx.conf"); string(conf) != "the config\n" {
				t.Errorf("config %q", conf)
			}
		})
	}
}

func TestNotesAndHashes(t *testing.T) {
	in := input(t)
	first, _ := mustRender(t, in)
	for _, want := range []string{"api: writable paths /var/cache/api", "worker: Linux capabilities SETUID, CHOWN", "worker: the root file system is writable", "gateway: public without sign-in /hook"} {
		if !slices.Contains(first.Notes, want) {
			t.Errorf("no note %q in %q", want, first.Notes)
		}
	}
	again, _ := mustRender(t, in)
	if !bytes.Equal(first.Project.Compose, again.Project.Compose) || !reflect.DeepEqual(first.ValueHash, again.ValueHash) {
		t.Error("the same input gives different output, which would recreate containers")
	}
	in.Secrets = func(string, string) (string, error) { return "a new key", nil }
	changed, _ := mustRender(t, in)
	for service, h := range first.ValueHash {
		if (changed.ValueHash[service] != h) != (service == "worker") {
			t.Errorf("%s: hash changed: %v", service, changed.ValueHash[service] != h)
		}
	}
	if !bytes.Equal(first.Project.Compose, changed.Project.Compose) {
		t.Error("a secret's value reached the Compose file")
	}
}

func TestNoteAboutUnknownCovers(t *testing.T) {
	in := input(t)
	in.Revision.Descriptors["e2e"] = core.Descriptor{
		Component: "e2e", Kind: core.KindJob, Image: "registry.internal/platform/e2e", Stage: core.StageOnDemand,
		Verify: &core.Verify{When: core.VerifyReady, Covers: []string{"api", "gone"}},
	}
	in.Revision.Components["e2e"], in.Digests["e2e"] = core.Pin{Commit: "e2e"}, digest
	out, _ := mustRender(t, in)
	if want := "e2e: verify.covers names gone, which the catalog does not have"; !slices.Contains(out.Notes, want) {
		t.Errorf("no note %q in %q", want, out.Notes)
	}
}

func TestRenderRefuses(t *testing.T) {
	component := func(name string, edit func(d *core.Descriptor)) func(cat *core.Catalog) {
		return func(cat *core.Catalog) {
			d := cat.Components[name]
			edit(&d)
			cat.Components[name] = d
		}
	}
	tests := []struct {
		name     string
		catalog  func(cat *core.Catalog)
		input    func(in *render.Input)
		reason   core.Reason
		mentions string
	}{
		{"unknown driver key", component("api", func(d *core.Descriptor) { d.Config["X"] = "{{ postgres.app.nope }}" }), nil, core.ReasonCatalogInvalid, "postgres.app.nope"},
		{"unknown template", component("api", func(d *core.Descriptor) { d.Config["X"] = "{{ env.nope }}" }), nil, core.ReasonCatalogInvalid, "env.nope"},
		{"capability", component("api", func(d *core.Descriptor) { d.Capabilities = []string{"SYS_ADMIN"} }), nil, core.ReasonSandboxViolation, "SYS_ADMIN"},
		{"way around the gate", component("api", func(d *core.Descriptor) {
			d.Origin, d.Egress = core.OriginBranch, []core.Egress{{Host: "*.platform.example.com", Port: 8090}}
		}), func(in *render.Input) { in.Config.Shared.Address = "shared.platform.example.com" }, core.ReasonCatalogInvalid, "needs.shared"},
		{"foreign image", component("api", func(d *core.Descriptor) { d.Image = "docker.io/library/api" }), nil, core.ReasonSandboxViolation, "registry"},
		{"secret not granted", component("api", func(d *core.Descriptor) { d.Config["X"] = "{{ secret.stripe-key }}" }), nil, core.ReasonSecretMissing, "api"},
		{"secret that cannot be read now", component("worker", func(*core.Descriptor) {}), func(in *render.Input) {
			in.Secrets = func(string, string) (string, error) { return "", core.Errorf(core.ReasonInternal, "disk I/O error") }
		}, core.ReasonInternal, "disk I/O error"},
		{"no login to hand out", nil, func(in *render.Input) { in.AdminLogin = nil }, core.ReasonCatalogInvalid, "bootstrap"},
		{"no digest", nil, func(in *render.Input) { delete(in.Digests, "api") }, core.ReasonImageTimeout, "api"},
		{"mode not offered", nil, func(in *render.Input) { in.Revision.Dependencies["rabbitmq"] = core.ModeDedicated }, core.ReasonCatalogInvalid, "rabbitmq"},
		{"two servers on one port", func(cat *core.Catalog) {
			dep := cat.Dependencies["postgres"]
			dep.Name = "reports"
			cat.Dependencies["reports"] = dep
			cat.Components["api"].Needs.Dependencies["reports"] = core.DependencyNeed{Databases: []string{"r"}}
		}, nil, core.ReasonCatalogInvalid, "5432"},
		{"tcp host on a server's port", component("api", func(d *core.Descriptor) { d.Egress = []core.Egress{{Host: "db.example.com", Port: 5432, TCP: true}} }), nil, core.ReasonCatalogInvalid, "postgres"},
		{"tcp host on a shared service's port", component("api", func(d *core.Descriptor) { d.Egress = []core.Egress{{Host: "x.example.com", Port: 8090, TCP: true}} }), nil, core.ReasonCatalogInvalid, "shared services"},
		{"tcp host on the proxy's port", component("api", func(d *core.Descriptor) { d.Egress = []core.Egress{{Host: "x.example.com", Port: 3128, TCP: true}} }), nil, core.ReasonCatalogInvalid, "gate itself"},
		{"server that the gate would find in itself", func(cat *core.Catalog) {
			dep := cat.Dependencies["postgres"]
			dep.Server = &core.SharedServer{Host: "postgres"}
			cat.Dependencies["postgres"] = dep
		}, nil, core.ReasonCatalogInvalid, "full host name"},
		{"colliding variables", func(cat *core.Catalog) {
			for name, key := range map[string]string{"w": "b__C", "w__b": "C"} {
				cat.Components[name] = core.Descriptor{Component: name, Kind: core.KindService, Image: "registry.internal/platform/w",
					Compose: core.ComposeFields{Environment: map[string]string{key: "x"}}}
			}
		}, nil, core.ReasonCatalogInvalid, "collides"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var in render.Input
			if tt.catalog != nil {
				in = input(t, tt.catalog)
			} else {
				in = input(t)
			}
			if tt.input != nil {
				tt.input(&in)
			}
			_, err := render.Render(in)
			if !core.IsReason(err, tt.reason) || !strings.Contains(err.Error(), tt.mentions) {
				t.Errorf("got %v, want %s mentioning %q", err, tt.reason, tt.mentions)
			}
		})
	}
}

func platform(t *testing.T) (core.Project, core.Values) {
	t.Helper()
	in := input(t, func(cat *core.Catalog) {
		dep := cat.Dependencies["postgres"]
		dep.Name, dep.Server = "elsewhere", &core.SharedServer{Host: "pg.example.com"}
		cat.Dependencies["elsewhere"] = dep
	})
	in.Config.Shared.Bind = "127.0.0.1"
	in.Config.Shared.Ports = map[string]map[int]int{"postgres": {5432: 15432}}
	p, v, err := render.Platform(in.Config, in.Catalog, in.Digests, map[string]string{"postgres": "pgadminsecret", "rabbitmq": "mqadminsecret"}, platformSecrets)
	if err != nil {
		t.Fatal(err)
	}
	return p, v
}

func TestPlatform(t *testing.T) {
	p, v := platform(t)
	svcs := services(t, p.Compose)
	if p.Name != "env-platform" || p.Env != "" || len(svcs) != 3 {
		t.Fatalf("%s has %d services", p.Name, len(svcs))
	}
	for name, ports := range map[string][]any{
		"postgres": {"127.0.0.1:15432:5432"},
		"rabbitmq": {"127.0.0.1:5672:5672", "127.0.0.1:15672:15672"},
		"auth":     {"127.0.0.1:8090:8090"},
	} {
		if !reflect.DeepEqual(svcs[name]["ports"], ports) {
			t.Errorf("%s: ports %v, want %v", name, svcs[name]["ports"], ports)
		}
		if svcs[name]["oom_score_adj"] != nil || !reflect.DeepEqual(svcs[name]["cap_drop"], []any{"ALL"}) {
			t.Errorf("%s: %v", name, svcs[name])
		}
	}
	// Tenants run statements on the servers. The servers must not be their way out.
	var file struct {
		Networks map[string]struct {
			Options map[string]string `yaml:"driver_opts"`
		}
	}
	if err := yaml.Unmarshal(p.Compose, &file); err != nil {
		t.Fatal(err)
	}
	if file.Networks["servers"].Options["com.docker.network.bridge.enable_ip_masquerade"] != "false" || file.Networks["platform"].Options != nil {
		t.Errorf("networks %+v", file.Networks)
	}
	for name, want := range map[string]map[string]any{
		"postgres": {"servers": map[string]any{}}, "rabbitmq": {"servers": map[string]any{}},
		"auth": {"platform": map[string]any{}, "servers": map[string]any{}},
	} {
		if got := svcs[name]["networks"]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s is on %v", name, got)
		}
	}
	if got := fmt.Sprint(svcs["postgres"]["command"]); !strings.Contains(got, "max_connections=1000") || !strings.Contains(got, "superuser_reserved_connections=10") {
		t.Errorf("postgres runs %s", got)
	}
	if svcs["rabbitmq"]["hostname"] != "rabbitmq" {
		t.Error("the broker loses its data with its host name")
	}
	if v["auth"]["KEY"].V != "authkeysecret" || !v["auth"]["KEY"].Sensitive || v["postgres"]["POSTGRES_PASSWORD"].V != "pgadminsecret" {
		t.Error("values are missing")
	}
}

func TestPostgresCommand(t *testing.T) {
	own := []string{"postgres", "-c", "max_connections=1000", "-c", "superuser_reserved_connections=10"}
	for _, tt := range []struct{ catalog, want []string }{
		{nil, own},
		{[]string{"postgres", "-c", "max_connections=500"}, append(slices.Clone(own), "-c", "max_connections=500")}, // the last one counts
		{[]string{"-c", "fsync=off"}, append(slices.Clone(own), "-c", "fsync=off")},
		{[]string{"/start.sh"}, []string{"/start.sh"}},
	} {
		if got := render.PostgresCommand(tt.catalog); !slices.Equal(got, tt.want) {
			t.Errorf("%v: got %v, want %v", tt.catalog, got, tt.want)
		}
	}
}

func TestPlatformRefuses(t *testing.T) {
	in := input(t)
	admin := map[string]string{"postgres": "a", "rabbitmq": "b"}
	in.Config.Shared.Ports = map[string]map[int]int{"auth": {8090: 5432}}
	if _, _, err := render.Platform(in.Config, in.Catalog, in.Digests, admin, platformSecrets); !core.IsReason(err, core.ReasonCatalogInvalid) || !strings.Contains(err.Error(), "shared_servers.ports.auth") {
		t.Errorf("port clash: %v", err)
	}
	in.Config.Shared.Ports = nil
	none := func(name, _ string) (string, error) {
		return "", core.Errorf(core.ReasonSecretMissing, "no secret %s", name)
	}
	if _, _, err := render.Platform(in.Config, in.Catalog, in.Digests, admin, none); !core.IsReason(err, core.ReasonSecretMissing) {
		t.Errorf("missing secret: %v", err)
	}
	// Before the first baseline there is no image of the shared service, but the servers must run.
	p, _, err := render.Platform(in.Config, in.Catalog, nil, admin, platformSecrets)
	if err != nil || len(p.Services) != 2 {
		t.Errorf("without digests: %d services, %v", len(p.Services), err)
	}
}

// No value may reach the file: it is written to disk and shown in plans.
func TestNoValueInTheFile(t *testing.T) {
	in := input(t)
	in.Revision.Dependencies["postgres"] = core.ModeDedicated
	in.DependencyAdmin = map[string]string{"postgres": "dedicatedadmin"}
	out, _ := mustRender(t, in)
	p, v := platform(t)
	for _, c := range []struct {
		file   []byte
		values core.Values
	}{{out.Project.Compose, out.Values}, {p.Compose, v}} {
		checked := 0
		for service, values := range c.values {
			for name, value := range values {
				// Shorter ones, such as the user "bento", are also part of labels and names.
				if len(value.V) < 9 {
					continue
				}
				checked++
				if bytes.Contains(c.file, []byte(value.V)) {
					t.Errorf("the value of %s %s is in the file", service, name)
				}
			}
		}
		if checked == 0 {
			t.Error("nothing was checked")
		}
	}
}

func TestDockerAcceptsTheFile(t *testing.T) {
	if exec.Command("docker", "compose", "version").Run() != nil {
		t.Skip("docker compose is not available")
	}
	in := input(t)
	in.Revision.Dependencies["postgres"] = core.ModeDedicated
	in.DependencyAdmin = map[string]string{"postgres": "dedicatedadmin"}
	out, _ := mustRender(t, in)
	p, v := platform(t)
	for name, c := range map[string]struct {
		file   []byte
		values core.Values
	}{"environment": {out.Project.Compose, out.Values}, "platform": {p.Compose, v}} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "compose.yaml")
			if err := os.WriteFile(file, c.file, 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("docker", "compose", "-f", file, "--profile", "job", "config")
			cmd.Env = os.Environ()
			for service, values := range c.values {
				for key, value := range values {
					cmd.Env = append(cmd.Env, core.ComposeVar(service, key)+"="+value.V)
				}
			}
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("%v: %s\n%s", err, stderr.String(), c.file)
			}
			if stderr.Len() > 0 {
				t.Errorf("compose warns: %s", stderr.String())
			}
			resolved := services(t, bytes.ReplaceAll(stdout.Bytes(), []byte("$$"), []byte("$")))
			for service, values := range c.values {
				got, _ := resolved[service]["environment"].(map[string]any)
				for key, value := range values {
					if got[key] != value.V {
						t.Errorf("%s %s arrives as %q, not %q", service, key, got[key], value.V)
					}
				}
			}
			if name == "environment" {
				want := []any{"serve", "$HOME", "${BENTO_worker__STRIPE_KEY}"}
				if got := resolved["api"]["command"]; !reflect.DeepEqual(got, want) {
					t.Errorf("command arrives as %q, not %q; a descriptor could read another component's secret", got, want)
				}
			}
		})
	}
}

func platformSecrets(name, _ string) (string, error) {
	if name == "auth-key" {
		return "authkeysecret", nil
	}
	return "", core.Errorf(core.ReasonSecretMissing, "no secret %s", name)
}

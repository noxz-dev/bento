package cli

import (
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"bento/internal/config"
	"bento/internal/protocol"
	"bento/internal/runner"
)

// docker answers the questions of runner.Check for a new server with Docker 28.
type docker struct{ version string }

func (d docker) Run(_ context.Context, c runner.Command) error {
	line, out := strings.Join(c.Args, " "), ""
	switch {
	case strings.HasPrefix(line, "version"):
		out = d.version
	case strings.HasPrefix(line, "ps"):
		out = "a\nb\nc"
	}
	if c.Stdout != nil {
		_, _ = io.WriteString(c.Stdout, out)
	}
	return nil
}

// deaf is a Docker that does not list its containers.
type deaf struct{ docker }

func (d deaf) Run(ctx context.Context, c runner.Command) error {
	if c.Args[0] == "ps" {
		return errors.New("exit status 1")
	}
	return d.docker.Run(ctx, c)
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// server writes the files of an installation below Root.
func (f *fixture) server(change func(*config.Config)) *config.Config {
	f.t.Helper()
	etc := f.app.path("/etc/bento")
	cfg := &config.Config{BaseDomain: "envs.test", DataDir: f.app.path("/var/lib/bento"),
		Certificate: config.Certificate{Cert: etc + "/tls.crt", Key: etc + "/tls.key"},
		Git:         config.Git{Kind: "azuredevops", URL: "https://git.test/Platform", TokenFile: etc + "/git-token"},
		Registry:    config.Registry{URL: "registry.test/platform", TokenFile: etc + "/registry-token"}}
	if change != nil {
		change(cfg)
	}
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		f.t.Fatal(err)
	}
	write(f.t, etc+"/bento.yaml", string(raw))
	write(f.t, etc+"/catalog.yaml", "components: {}\n")
	for _, name := range []string{"git-token", "registry-token"} {
		write(f.t, etc+"/"+name, "token\n")
	}
	f.certificate(cfg.Certificate, time.Now().Add(90*24*time.Hour), "*.envs.test")
	f.app.Docker = docker{"28.1.0"}
	return cfg
}

func (f *fixture) certificate(at config.Certificate, end time.Time, names ...string) {
	f.t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		f.t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"}, NotBefore: time.Now().Add(-365 * 24 * time.Hour), NotAfter: end, DNSNames: names}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		f.t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		f.t.Fatal(err)
	}
	write(f.t, at.Cert, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})))
	write(f.t, at.Key, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})))
}

func (f *fixture) ran(prefix string) bool {
	return slices.ContainsFunc(f.commands, func(c string) bool { return strings.HasPrefix(c, prefix) })
}

func TestInstall(t *testing.T) {
	f := setup(t)
	f.server(func(c *config.Config) { c.NetworkPool = "10.90.0.0/16" })
	out := f.run(0, "install", "--yes", "--binary", "/usr/local/bin/bento")
	contains(t, out+f.err.String(), "https://bento.envs.test/auth/admin?token=")

	control := read(t, f.app.path("/etc/systemd/system/bento.service"))
	contains(t, control, "Type=notify", "WatchdogSec=", "User=bento\n", "NoNewPrivileges=yes", "ExecStart=/usr/local/bin/bento serve --config ")
	if strings.Contains(control, "SupplementaryGroups") {
		t.Error("the control service has extra groups")
	}
	contains(t, read(t, f.app.path("/etc/systemd/system/bento-runner.service")), "Type=notify", "WatchdogSec=", "User=bento-runner\n", "SupplementaryGroups=docker")
	for _, c := range f.commands {
		if strings.HasPrefix(c, "usermod") && strings.Contains(c, "docker") && !strings.HasSuffix(c, " bento-runner") {
			t.Errorf("%q", c)
		}
		if strings.Contains(c, "restart docker") {
			t.Errorf("Docker was restarted: %q", c)
		}
	}

	rc, err := LoadRunnerConfig(f.app.path(DefaultRunnerConfig))
	if err != nil {
		t.Fatal(err)
	}
	if rc.Server != "https://bento.envs.test" || !rc.Platform || rc.Host == "" || rc.NetworkPool != "10.90.0.0/16" {
		t.Errorf("%+v", rc)
	}
	token := read(t, f.app.path(rc.TokenFile))
	for _, path := range []string{f.app.path(rc.TokenFile), f.app.path("/etc/bento/secret.key")} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v, %v", path, info, err)
		}
	}

	key := read(t, f.app.path("/etc/bento/secret.key"))
	f.run(0, "install", "--yes") // again, as after an update
	if read(t, f.app.path(rc.TokenFile)) != token || read(t, f.app.path("/etc/bento/secret.key")) != key {
		t.Error("a second install replaced the runner's token or the key")
	}
}

func TestInstallGivesTheRunnerItsRegistryLogin(t *testing.T) {
	f := setup(t)
	login := filepath.Join(t.TempDir(), "pull")
	write(t, login, "pull-secret\n")
	f.server(func(c *config.Config) { c.Registry.Runners = &config.RegistryLogin{User: "puller", TokenFile: login} })
	f.run(0, "install", "--yes")
	rc, err := LoadRunnerConfig(f.app.path(DefaultRunnerConfig))
	if err != nil || rc.Registry.User != "puller" || rc.Registry.TokenFile != login || rc.Registry.Runners != nil {
		t.Errorf("the runner beside the control service: %+v, %v", rc.Registry, err)
	}
	file := f.app.path("/var/lib/bento-runner/registry-token") // as a join leaves it, owned by root
	if f.ran("chown bento-runner:bento-runner " + file) {
		t.Error("a file that does not exist changed its owner")
	}
	write(t, file, "pull-secret\n")
	f.run(0, "install", "--yes", "--role", "runner")
	if !f.ran("chown bento-runner:bento-runner " + file) {
		t.Errorf("the runner cannot read its registry login: %q", f.commands)
	}
}

func TestInstallRefusesAControlUserWithDocker(t *testing.T) {
	f := setup(t)
	f.server(nil)
	f.exec = func(line string) (string, error) {
		if line == "id -nG bento" {
			return "bento docker", nil
		}
		return "", nil
	}
	f.run(1, "install", "--yes")
	contains(t, f.err.String(), "gpasswd -d bento docker")
	if f.ran("systemctl") {
		t.Error("the units were started")
	}
}

func TestInstallNeverReplacesTheKeyOfADatabase(t *testing.T) {
	f := setup(t)
	cfg := f.server(nil)
	write(t, cfg.DataDir+"/bento.db", "data")
	f.run(1, "install", "--yes")
	if _, err := os.Stat(f.app.path("/etc/bento/secret.key")); err == nil {
		t.Error("a new key was created next to an old database")
	}
}

func TestInstallChangesDockerOnlyAfterItsOwnConfirmation(t *testing.T) {
	const old = `{"log-driver":"local"}`
	f := setup(t)
	f.server(nil)
	daemon := f.app.path(daemonFile)
	write(t, daemon, old)

	untouched := func(when string) {
		t.Helper()
		if read(t, daemon) != old || len(f.commands) != 0 {
			t.Errorf("%s: daemon.json %s, commands %v", when, read(t, daemon), f.commands)
		}
	}
	contains(t, f.run(0, "install", "--userns-remap", "--dry-run"), "userns-remap", "3 containers", "Nothing was changed")
	untouched("dry run")
	f.app.Docker = deaf{docker{"28.1.0"}}
	f.run(1, "install", "--userns-remap", "--yes", "--change-docker")
	contains(t, f.err.String(), "count the containers")
	untouched("nobody knows what a restart stops")
	f.app.Docker = docker{"28.1.0"}
	f.run(1, "install", "--userns-remap", "--yes")
	contains(t, f.err.String(), "--change-docker")
	untouched("--yes alone")
	f.run(1, "install", "--userns-remap", "--change-docker")
	contains(t, f.err.String(), "Add --yes")
	untouched("--change-docker alone")
	f.app.Interactive, f.app.In = true, strings.NewReader("n\n")
	f.run(1, "install", "--userns-remap", "--yes")
	untouched("answered no")
	f.app.In = strings.NewReader("y\nn\n")
	f.run(1, "install", "--userns-remap")
	untouched("answered no to the second question")

	f.app.In = strings.NewReader("y\ny\n")
	f.run(0, "install", "--userns-remap")
	var got map[string]any
	if err := json.Unmarshal([]byte(read(t, daemon)), &got); err != nil {
		t.Fatal(err)
	}
	if got["log-driver"] != "local" || got["userns-remap"] != "default" {
		t.Errorf("%v", got)
	}
	if read(t, daemon+".before-bento") != old || !f.ran("systemctl restart docker") {
		t.Error("no backup, or Docker was not restarted")
	}

	f.exec = func(line string) (string, error) {
		if line == "systemctl restart docker" {
			return "", errors.New("exit status 1")
		}
		return "", nil
	}
	for before, fix := range map[string]string{old: daemonFile + ".before-bento", "": "Remove " + daemonFile} {
		if err := errors.Join(os.RemoveAll(filepath.Dir(daemon)), os.RemoveAll(daemon+".before-bento")); err != nil {
			t.Fatal(err)
		}
		if before != "" {
			write(t, daemon, before)
		}
		f.run(1, "install", "--userns-remap", "--yes", "--change-docker")
		contains(t, f.err.String(), fix, "restart Docker")
		if strings.Contains(f.err.String(), "redeploy") || before == "" && strings.Contains(f.err.String(), "before-bento") {
			t.Errorf("wrong advice: %s", f.err)
		}
	}
}

func TestInstallKeepsWhatTheRunnerConfigSays(t *testing.T) {
	const custom = "server: https://bento.envs.test\nhost: h1\ntoken_file: /data/bento/token\ndata_dir: /data/bento\nregistry: {url: registry.test/platform}\n"
	for _, role := range []string{"runner", "both"} {
		f := setup(t)
		f.server(nil)
		file := f.app.path(DefaultRunnerConfig)
		write(t, file, custom)
		write(t, f.app.path("/data/bento/token"), "bento_host_x\n")
		write(t, f.app.path("/data/bento/registry-token"), "pull-secret\n")
		f.run(0, "install", "--yes", "--role", role)
		contains(t, read(t, f.app.path("/etc/systemd/system/bento-runner.service")), "ReadWritePaths=/data/bento\n", "HOME=/data/bento\n")
		for _, path := range []string{"/data/bento", "/data/bento/token", "/data/bento/registry-token"} {
			if !f.ran("chown bento-runner:bento-runner " + f.app.path(path)) {
				t.Errorf("%s: the runner does not own %s: %q", role, path, f.commands)
			}
		}
		if f.ran("chown bento-runner:bento-runner " + f.app.path(runnerDataDir)) {
			t.Errorf("%s: %q", role, f.commands)
		}
		if rc, err := LoadRunnerConfig(file); err != nil || rc.Host != "h1" || rc.DataDir != "/data/bento" {
			t.Errorf("%s: %+v, %v", role, rc, err)
		}

		f.commands = nil
		write(t, file, custom+"no_such_setting: 1\n")
		f.run(1, "install", "--yes", "--role", role)
		contains(t, f.err.String(), "no_such_setting")
		if read(t, file) != custom+"no_such_setting: 1\n" || len(f.commands) != 0 {
			t.Errorf("%s: a config with a typo was replaced: %q", role, f.commands)
		}
	}
}

func TestInstallAsJSON(t *testing.T) {
	f := setup(t)
	f.server(nil)
	var out struct {
		Steps     []string
		Changed   bool
		Dashboard string
		Access    access
	}
	if err := json.Unmarshal([]byte(f.run(0, "install", "--dry-run", "--json")), &out); err != nil || len(out.Steps) == 0 || out.Changed {
		t.Errorf("%+v, %v", out, err)
	}
	if err := json.Unmarshal([]byte(f.run(0, "install", "--yes", "--json")), &out); err != nil || !out.Changed || out.Dashboard != "https://bento.envs.test" || !strings.Contains(out.Access.Link, "/auth/admin?token=") {
		t.Errorf("%+v, %v", out, err)
	}
}

func TestInstallNeedsRoot(t *testing.T) {
	f := setup(t)
	f.server(nil)
	f.app.Euid = 501
	f.run(1, "install", "--yes")
	contains(t, f.err.String(), "sudo")
	if len(f.commands) != 0 {
		t.Errorf("%v", f.commands)
	}
}

func TestDoctorNamesAFixForEachFailure(t *testing.T) {
	f := setup(t)
	reject := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	defer reject.Close()
	cfg := f.server(func(c *config.Config) {
		c.Git.URL = reject.URL + "/Platform"
		c.Registry.URL, c.Registry.Insecure = strings.TrimPrefix(reject.URL, "http://")+"/platform", true
		c.ControlHost, c.Listen = "127.0.0.1", "127.0.0.1:1"
		c.Baseline.At = "4am"
	})
	f.certificate(cfg.Certificate, time.Now().Add(-time.Hour), "*.envs.test", "127.0.0.1")
	f.app.Docker = docker{"27.0.0"}
	f.app.Lookup = func(context.Context, string) ([]string, error) { return nil, os.ErrNotExist }

	var checks []check
	if err := json.Unmarshal([]byte(f.run(1, "doctor", "--json")), &checks); err != nil {
		t.Fatal(err)
	}
	results := map[string]check{}
	for _, k := range checks {
		results[k.Name] = k
		if (k.Result == checkOK) != (k.Fix == "") {
			t.Errorf("%s is %s with the fix %q", k.Name, k.Result, k.Fix)
		}
	}
	for _, name := range []string{"docker-version", "dns-dashboard", "dns-environments", "certificate", "git-host", "registry", "control-service"} {
		if results[name].Result != checkFail {
			t.Errorf("%s: %+v", name, results[name])
		}
	}
	contains(t, results["config"].Message, "baseline.at")
	contains(t, results["git-host"].Message, "rejects the token")
	contains(t, results["registry"].Message, "rejects the login")
	contains(t, results["dns-environments"].Fix, "*.envs.test")

	f.server(func(c *config.Config) {
		c.Git.TokenFile, c.Git.TokenEnv = "", "BENTO_TEST_GIT_TOKEN"
		c.Git.URL, c.ControlHost, c.Listen = reject.URL+"/Platform", "127.0.0.1", "127.0.0.1:1"
		c.Registry.URL, c.Registry.Insecure = strings.TrimPrefix(reject.URL, "http://")+"/platform", true
	})
	contains(t, f.run(1, "doctor"), "into the environment variable BENTO_TEST_GIT_TOKEN.")
	t.Setenv("BENTO_TEST_GIT_TOKEN", "old")
	contains(t, f.run(1, "doctor"), "write it into the environment variable BENTO_TEST_GIT_TOKEN.")
}

func TestDoctorSaysWhyATokenCannotBeRead(t *testing.T) {
	f := setup(t)
	cfg := f.server(nil)
	call := &call{App: f.app, ctx: t.Context()}
	write(t, cfg.Git.TokenFile, "\n")
	contains(t, call.checkGit(cfg).Message, "it is empty")
	cfg.Git.TokenFile, cfg.Registry.TokenFile = "/nowhere/git", "/nowhere/registry"
	contains(t, call.checkGit(cfg).Message, "/nowhere/git: no such file")
	contains(t, call.checkRegistry(cfg).Message, "/nowhere/registry: no such file")
}

func TestSharedSignInWithoutRedeemIsReported(t *testing.T) {
	f := setup(t)
	cfg := f.server(func(c *config.Config) {
		c.Auth, c.Listen, c.ControlHost = config.Auth{Kind: "shared", Service: "auth"}, "127.0.0.1:1", "127.0.0.1"
		c.Git.URL, c.Registry.URL, c.Registry.Insecure = "http://127.0.0.1:1/Platform", "127.0.0.1:1/platform", true
	})
	const incomplete = "components:\n  auth:\n    scope: shared\n    image: registry.test/platform/auth\n    shared: { port: 80, authorize: /check, sign_in: 'https://sso.test/start' }\n"
	file := filepath.Join(filepath.Dir(cfg.Certificate.Cert), "catalog.yaml")
	write(t, file, incomplete)
	contains(t, f.run(1, "doctor"), "sign-in", "shared.redeem is missing", "bento admin-link")

	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	contains(t, f.run(0, "admin-link"), "/auth/admin?token=bento_")

	write(t, filepath.Join(f.app.Dir, ".bento", "api.yaml"), "image: registry.test/platform/api\n")
	f.run(0, "lint", "--catalog", file, "--registry", "registry.test/platform", "--repository", "api")
	contains(t, f.err.String(), "auth has sign_in but no redeem")

	write(t, file, strings.Replace(incomplete, "authorize:", "redeem: /redeem, authorize:", 1))
	contains(t, f.run(1, "doctor"), "People sign in through the shared service auth")
}

func TestDoctorPassesOnAHealthyServer(t *testing.T) {
	f := setup(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/Platform/_apis/git/repositories", func(w http.ResponseWriter, r *http.Request) {
		if _, token, _ := r.BasicAuth(); token != "token" {
			w.WriteHeader(http.StatusUnauthorized)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	mux.HandleFunc("/v2/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+srv.URL+`/token",service="registry",scope="pull"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if _, token, _ := r.BasicAuth(); token != "token" || r.FormValue("service") != "registry" || r.FormValue("scope") != "pull" {
			w.WriteHeader(http.StatusUnauthorized)
		}
	})
	mux.HandleFunc("/readyz", func(http.ResponseWriter, *http.Request) {})
	f.server(func(c *config.Config) {
		c.InsecureTLS, c.Listen, c.ControlHost = true, strings.TrimPrefix(srv.URL, "http://"), "127.0.0.1"
		c.Git.URL = srv.URL + "/Platform"
		c.Registry.URL, c.Registry.User, c.Registry.Insecure = strings.TrimPrefix(srv.URL, "http://")+"/platform", "bento", true
	})
	contains(t, f.run(0, "doctor"), "accepts the token", "accepts the login", "is ready")

	catalog := f.app.path("/etc/bento/catalog.yaml")
	const dedicated = "components: {}\ndependencies:\n  events: {engine: clickhouse, image: registry.test/clickhouse:1, modes: [dedicated], full_access: true, ports: [8123, 9000]}\n"
	write(t, catalog, dedicated)
	if out := f.run(0, "doctor"); strings.Contains(out, "server-events") {
		t.Errorf("no shared server runs for it: %s", out)
	}
	write(t, catalog, strings.Replace(dedicated, "[8123, 9000]", "[8123]", 1))
	contains(t, f.run(1, "doctor"), "events: ports needs", "Correct "+catalog)
}

func TestDoctorOnAPersonsMachine(t *testing.T) {
	f := setup(t)
	f.env = map[string]string{}
	contains(t, f.run(1, "doctor"), "bento login")
	contains(t, f.run(1, "doctor", "--config", "nowhere.yaml"), "nowhere.yaml", "Fix: ", "bento init")
	f.app.Docker = docker{"28.1.0"}
	write(t, f.app.path(DefaultRunnerConfig), "server: http://127.0.0.1:1\ntoken_file: /t\ndata_dir: /d\nregistry: {url: r.test}\n")
	contains(t, f.run(1, "doctor", "--config", "nowhere.yaml"), "nowhere.yaml")
}

func TestLint(t *testing.T) {
	f := setup(t)
	f.env = map[string]string{}
	f.exec = func(string) (string, error) { return "https://git.test/P/_git/api", nil }
	f.run(1, "lint")
	contains(t, f.err.String(), "bento init")
	if strings.Contains(f.err.String(), "bento ls") {
		t.Errorf("no environment is missing: %s", f.err)
	}

	file := filepath.Join(f.app.Dir, ".bento", "api.yaml")
	write(t, file, "component: api\nkind: service\nimage: registry.test/platform/api\nneeds:\n  services: [missing]\nhealth: {http: /healthz, port: 8080}\n")
	write(t, filepath.Join(f.app.Dir, "catalog.yaml"), "components: {}\n")
	contains(t, f.run(1, "lint", "--catalog", filepath.Join(f.app.Dir, "catalog.yaml")), "api: ", "missing", "1 component checked, 1 problem.")
	if strings.Contains(f.out.String(), "api: api: ") {
		t.Errorf("the component is named twice: %s", f.out)
	}

	write(t, file, "component: api\nkind: service\nimage: registry.test/platform/api\nneeds: {queue: {}}\nhealth: {http: /healthz, port: 8080}\nsleep: {after: 10m}\n")
	write(t, filepath.Join(f.app.Dir, "catalog.yaml"), "dependencies: {queue: {engine: rabbitmq, image: 'rabbitmq:4'}}\n")
	contains(t, f.run(0, "lint", "--catalog", filepath.Join(f.app.Dir, "catalog.yaml")), "1 component checked")
	contains(t, f.err.String(), "api sleeps and needs queue", "messages do not wake it")

	write(t, file, "component: api\nkind: job\nstage: on-demand\nimage: registry.test/platform/tests\nverify: {when: ready, covers: [api, gone]}\n")
	contains(t, f.run(0, "lint", "--catalog", filepath.Join(f.app.Dir, "catalog.yaml")), "1 component checked, 0 problems.")
	contains(t, f.err.String(), "api: verify.covers names gone, which")
}

func TestInitWritesAServerThatLoads(t *testing.T) {
	f := setup(t)
	f.exec = func(string) (string, error) { return "", os.ErrNotExist } // no Git repository
	write(t, filepath.Join(f.app.Dir, "compose.yml"), "services:\n  api:\n    image: registry.test/platform/api:main\n    ports: ['8080:8080']\n    mem_limit: 512m\n")
	args := []string{"init", "--compose", "compose.yml", "--base-domain", "envs.test", "--git-url", "https://git.test/Platform", "--registry", "registry.test/platform"}
	f.run(0, args...)
	path := f.app.path("/etc/bento/bento.yaml")
	cfg, err := config.Load(path)
	if err != nil || cfg.BaseDomain != "envs.test" {
		t.Fatalf("%v", err)
	}
	contains(t, read(t, f.app.path("/etc/bento/catalog.yaml")), "api")
	before := read(t, path)
	f.run(1, args...)
	if read(t, path) != before {
		t.Error("init overwrote the config")
	}
	f.run(2, "init", "--compose", "compose.yml", "--dir", t.TempDir())
	f.run(2, "init", "--base-domain", "envs.test", "--git-url", "https://git.test/Platform", "--registry", "registry.test/platform", "--dir", t.TempDir(), "--nginx", "nowhere.conf")
	contains(t, f.err.String(), "--nginx needs --compose")
	if cfg.Blob.Bucket != "" {
		t.Errorf("a bucket nobody named: %+v", cfg.Blob)
	}

	dir := t.TempDir()
	bucket := append(slices.Clone(args), "--dir", dir, "--s3-endpoint", "s3.test", "--s3-access-key", "bento")
	f.run(2, bucket...)
	contains(t, f.err.String(), "--s3-bucket is required")
	f.run(0, append(bucket, "--s3-bucket", "snapshots")...)
	cfg, err = config.Load(filepath.Join(dir, "bento.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if b := cfg.Blob; b.Endpoint != "s3.test" || b.Bucket != "snapshots" || b.AccessKey != "bento" || b.SecretKeyFile != "/etc/bento/s3-secret-key" {
		t.Errorf("%+v", b)
	}
}

func TestInitAsksForTheBucket(t *testing.T) {
	for answers, want := range map[string]string{"\n\n": "", "s3.test\nsnapshots\nbento\n\n\n": "snapshots"} {
		f := setup(t)
		f.exec = func(string) (string, error) { return "", os.ErrNotExist }
		f.app.Interactive, f.app.In = true, strings.NewReader(answers)
		f.run(0, "init", "--base-domain", "envs.test", "--git-url", "https://git.test/Platform", "--registry", "registry.test/platform",
			"--cert", "/c", "--key", "/k", "--git-token-file", "/g", "--registry-token-file", "/r")
		cfg, err := config.Load(f.app.path("/etc/bento/bento.yaml"))
		if err != nil || cfg.Blob.Bucket != want {
			t.Errorf("%q: %+v, %v", answers, cfg, err)
		}
	}
}

func TestDoctorChecksSnapshotsAndAlerts(t *testing.T) {
	f := setup(t)
	empty := filepath.Join(t.TempDir(), "hook")
	write(t, empty, "\n")
	key := filepath.Join(t.TempDir(), "s3")
	write(t, key, "secret")
	for name, c := range map[string]struct {
		change            func(*config.Config)
		snapshots, alerts string
	}{
		"nothing set":         {func(*config.Config) {}, checkWarn, checkWarn},
		"directory elsewhere": {func(c *config.Config) { c.Blob.Dir = t.TempDir(); c.Alerts.Webhook = "https://chat.test" }, checkOK, checkOK},
		"directory inside":    {func(c *config.Config) { c.Blob.Dir = c.DataDir + "/copies"; c.Alerts.SMTP = "mail.test:25" }, checkWarn, checkWarn},
		"mail with readers": {func(c *config.Config) {
			c.Alerts.SMTP, c.Alerts.Operators = "mail.test:25", []string{"ops@envs.test"}
			c.Blob = config.Blob{Endpoint: "127.0.0.1:1", Bucket: "b", AccessKey: "a", SecretKeyFile: key, Insecure: true}
		}, checkFail, checkOK},
		"empty hook": {func(c *config.Config) { c.Alerts.WebhookFile = empty }, checkWarn, checkWarn},
	} {
		cfg := f.server(c.change)
		cfg.ApplyDefaults(t.TempDir())
		call := &call{App: f.app, ctx: t.Context()}
		if k := call.checkSnapshots(cfg); k.Result != c.snapshots {
			t.Errorf("%s: %+v", name, k)
		}
		if k := checkAlerts(cfg); k.Result != c.alerts {
			t.Errorf("%s: %+v", name, k)
		}
	}
}

func TestInitWritesTheFolderOfARepository(t *testing.T) {
	f := setup(t)
	f.git(nil)
	f.run(0, "init")
	contains(t, read(t, filepath.Join(f.app.Dir, ".bento", "api.yaml")), "api")
	if _, err := os.Stat(filepath.Join(f.app.Dir, ".bento", "web.yaml")); err == nil {
		t.Error("another repository's component was written")
	}

	f.app.Dir = t.TempDir()
	f.git(map[string]string{"git symbolic-ref --short -q HEAD": "FAIL"}) // as in a pipeline
	f.run(0, "init")
	if _, err := os.Stat(filepath.Join(f.app.Dir, ".bento", "api.yaml")); err != nil {
		t.Error(err)
	}
	f.git(map[string]string{"git remote get-url origin": "FAIL"})
	f.run(1, "init")
	contains(t, f.err.String(), "git remote add origin")
}

func TestRunnerJoinWritesTheConfigItsUnitReads(t *testing.T) {
	f := setup(t)
	var asked []protocol.JoinRequest
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req protocol.JoinRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Token == "used" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"reason":"unauthorized","message":"the join token was used"}}`)
			return
		}
		asked = append(asked, req)
		out := protocol.JoinResponse{Host: cmp.Or(req.Host, "named-by-token"), Token: "bento_host_x", Platform: true, HostSettings: protocol.HostSettings{
			Prefix: "shop", NetworkPool: "10.77.0.0/16", Registry: protocol.JoinRegistry{URL: "registry.test/platform", User: "puller", Password: "pull-secret"}}}
		if req.OwnLogin {
			out.Registry.User, out.Registry.Password = "", ""
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer control.Close()
	f.app.In = strings.NewReader("bento_join\n")
	f.run(0, "runner", "join", control.URL)
	rc, err := LoadRunnerConfig(f.app.path(DefaultRunnerConfig))
	if err != nil || rc.Host != "named-by-token" || rc.Server != control.URL || rc.NetworkPool != "10.77.0.0/16" || !rc.Platform || rc.Prefix != "shop" ||
		rc.Registry != (config.Registry{URL: "registry.test/platform", User: "puller", TokenFile: "/var/lib/bento-runner/registry-token"}) {
		t.Fatalf("%+v, %v", rc, err)
	}
	if info, err := os.Stat(f.app.path(rc.Registry.TokenFile)); err != nil || info.Mode().Perm() != 0o600 || read(t, f.app.path(rc.Registry.TokenFile)) != "pull-secret\n" {
		t.Errorf("registry login: %v, %v", info, err)
	}
	if strings.Contains(read(t, f.app.path(DefaultRunnerConfig)), "pull-secret") {
		t.Error("the config, which everybody can read, holds the registry login")
	}
	if info, err := os.Stat(f.app.path(rc.TokenFile)); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("token file: %v, %v", info, err)
	}

	write(t, filepath.Join(f.app.Dir, "alerts"), "https://chat.test/hook\n")
	write(t, filepath.Join(f.app.Dir, "own-login"), "mine\n")
	// On a developer's machine the settings of the person are the default.
	f.app.GOOS, f.app.In = "darwin", strings.NewReader("bento_join\n")
	if out := f.run(0, "runner", "join", control.URL); !strings.Contains(out, "Run bento runner to") {
		t.Errorf("the next step names a file that is the default: %s", out)
	}
	rc, err = LoadRunnerConfig(filepath.Join(f.app.ConfigDir, "runner.yaml"))
	if err != nil || rc.DataDir != filepath.Join(f.app.ConfigDir, "runner") || read(t, rc.TokenFile) != "bento_host_x\n" || read(t, rc.Registry.TokenFile) != "pull-secret\n" {
		t.Fatalf("%+v, %v", rc, err)
	}
	// On a developer's machine nothing outside the named directories is touched.
	f.app.GOOS, f.app.In = "darwin", strings.NewReader("bento_join\n")
	out := f.run(0, "runner", "join", control.URL, "--insecure-http", "--registry", "localhost:5000", "--registry-insecure", "--platform", "--host", "second", "--prefix", "other",
		"--registry-user", "me", "--registry-token-file", "own-login",
		"--network-pool", "10.90.0.0/16", "--data-dir", "runner", "--config", "runner.yaml", "--alert-webhook-file", "alerts")
	contains(t, out, "bento runner --config")
	rc, err = LoadRunnerConfig(filepath.Join(f.app.Dir, "runner.yaml"))
	if err != nil || !rc.Platform || !rc.Insecure || !rc.Registry.Insecure || rc.NetworkPool != "10.90.0.0/16" || rc.TokenFile != filepath.Join(f.app.Dir, "runner", "token") || rc.Host != "second" || rc.Prefix != "other" ||
		rc.Registry.URL != "localhost:5000" || rc.Registry.User != "me" || rc.Registry.TokenFile != filepath.Join(f.app.Dir, "own-login") || rc.AlertFile != filepath.Join(f.app.Dir, "alerts") {
		t.Fatalf("%+v, %v", rc, err)
	}
	if read(t, rc.TokenFile) != "bento_host_x\n" {
		t.Error("the token is not in the data directory")
	}
	if len(asked) != 3 || asked[0].Platform || asked[0].OwnLogin || asked[0].Host != "" || !asked[2].Platform || !asked[2].OwnLogin {
		t.Errorf("the joins asked %+v", asked)
	}
	f.run(2, "runner", "join", control.URL, "--registry", "r.test", "--network-pool", "10.0.0.0/28")
	f.run(2, "runner", "join", control.URL, "--registry", "r.test", "--alert-webhook-file", "nowhere")
	f.app.In = strings.NewReader("bento_join\n")
	f.run(1, "runner", "join", control.URL, "--data-dir", "runner", "--config", "own-login/runner.yaml")
	contains(t, f.err.String(), "own-login")
	if len(asked) != 3 {
		t.Error("the token was spent for a config that cannot be written")
	}
	f.app.In = strings.NewReader("used\n")
	f.run(1, "runner", "join", control.URL)
	contains(t, f.err.String(), "bento token create runner")
}

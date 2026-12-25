package render_test

import (
	"encoding/pem"
	"fmt"
	"maps"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"bento/internal/core"
	"bento/internal/render"
)

// local is the input of a local project with the api left out.
func local(t *testing.T, edit ...func(*render.Input)) render.Input {
	in := input(t)
	in.Config.NetworkPool = "10.99.0.0/16"
	in.Local = &render.Local{Built: map[string]bool{"worker": true}, LeftOut: map[string]core.Descriptor{}, Shared: map[string]string{"auth": "http://localhost:8090"}}
	in.Local.LeftOut["api"] = in.Revision.Descriptors["api"]
	delete(in.Revision.Descriptors, "api")
	delete(in.Revision.Components, "api")
	for _, e := range edit {
		e(&in)
	}
	return in
}

func TestLocalProject(t *testing.T) {
	out, all := mustRender(t, local(t))
	if _, gate := all[core.GateService]; gate {
		t.Error("a local project has a gate")
	}
	stand := all[render.StandIn]
	if stand == nil {
		t.Fatalf("no stand-in among %v", slices.Sorted(maps.Keys(all)))
	}
	if n := fmt.Sprint(stand["networks"]); !strings.Contains(n, "api") {
		t.Errorf("the stand-in does not answer as api: %s", n)
	}
	if got := all["worker"]["image"]; got != string(digest) {
		t.Errorf("a built component runs %v, want the bare ID", got)
	}
	if got := fmt.Sprint(all["migrator"]["image"]); got != "registry.internal/platform/migrator@"+string(digest) {
		t.Errorf("a component of main runs %s", got)
	}
	for name, s := range all {
		if text := strings.ToLower(fmt.Sprint(s["environment"])); strings.Contains(text, "http_proxy") {
			t.Errorf("%s gets the address of a gate that is not there: %s", name, text)
		}
		for _, p := range asList(s["ports"]) {
			if !strings.HasPrefix(fmt.Sprint(p), "127.0.0.1::") {
				t.Errorf("%s publishes %v to the network", name, p)
			}
		}
		if s["read_only"] != (name != "worker") {
			t.Errorf("%s is not hardened as on the server", name)
		}
	}
	if len(asList(all["gateway"]["ports"])) == 0 {
		t.Error("the gateway cannot be reached")
	}
	if len(asList(all["migrator"]["ports"])) != 0 {
		t.Error("a job publishes a port")
	}
	var doc struct {
		Networks map[string]map[string]any
	}
	if err := yaml.Unmarshal(out.Project.Compose, &doc); err != nil {
		t.Fatal(err)
	}
	for name, n := range doc.Networks {
		if n["internal"] == true {
			t.Errorf("the network %s has no way out, and nothing filters calls here", name)
		}
	}
	for _, e := range out.Project.Services {
		if e.Service == "gateway" && slices.Contains(e.ReloadAfter, "api") {
			t.Errorf("the gateway waits for a service that does not run: %v", e.ReloadAfter)
		}
	}
}

// needsAuth brings the api back, which uses the shared service.
func needsAuth(in *render.Input) {
	in.Revision.Descriptors["api"], in.Revision.Components["api"] = in.Local.LeftOut["api"], core.Pin{Commit: "x"}
	delete(in.Local.LeftOut, "api")
	in.Revision.Dependencies["auth"] = core.ModeShared
}

func TestLocalSharedAddresses(t *testing.T) {
	conf := func(in render.Input) string {
		out, _ := mustRender(t, in)
		return fmt.Sprint(out.Values)
	}
	if c := conf(local(t, needsAuth)); !strings.Contains(c, "http://host.docker.internal:8090") || !strings.Contains(c, "Host localhost:8090") {
		t.Errorf("a service on this machine is not forwarded: %s", c)
	}
	if c := conf(local(t, needsAuth, func(in *render.Input) { in.Local.Shared["auth"] = "http://LOCALHOST:8090" })); !strings.Contains(c, "http://host.docker.internal:8090") {
		t.Errorf("a service on this machine, in capitals, is not forwarded: %s", c)
	}
	far := func(in *render.Input) {
		in.Local.Shared["auth"], in.Local.CA = "https://auth.example.com/base", "-----BEGIN CERTIFICATE-----"
	}
	if c := conf(local(t, needsAuth, far)); !strings.Contains(c, "proxy_ssl_verify on") || !strings.Contains(c, "https://auth.example.com/base") || !strings.Contains(c, "BENTO_CA") {
		t.Errorf("a service with a certificate of the company: %s", c)
	}
	if c := conf(local(t, needsAuth)); !strings.Contains(c, `location ~* "^/redeem([/.;]|$)" { return 403`) || !strings.Contains(c, `"^/hooks/env([/.;]|$)"`) || strings.Contains(c, "test-token") {
		t.Errorf("paths for the control service only: %s", c)
	}
	if c := conf(local(t, needsAuth, func(in *render.Input) { in.Local.Shared = nil })); !strings.Contains(c, "address of the shared service auth is not known") {
		t.Errorf("a service without an address: %s", c)
	}
	both := func(in *render.Input) {
		d := in.Revision.Descriptors["worker"]
		d.Needs.Shared = []string{"auth"}
		in.Revision.Descriptors["worker"], in.Local.Shared = d, nil
		in.Local.LeftOut["other"] = in.Local.LeftOut["api"]
		auth := in.Catalog.Components["auth"]
		auth.Shared = &core.SharedSpec{Port: 8080}
		in.Catalog.Components["auth"] = auth
	}
	if c := conf(local(t, both)); !strings.Contains(c, "The address of the shared service auth is not known. Set shared.url or shared.sign_in in the central catalog. Left out of this local environment: api, other. Start") {
		t.Errorf("a port of left-out services and of a service without an address: %s", c)
	}
	for _, bad := range []string{"auth", "ftp://auth", "http://auth;} evil", "http://a$b"} {
		if _, err := render.Render(local(t, needsAuth, func(in *render.Input) { in.Local.Shared["auth"] = bad })); err == nil {
			t.Errorf("the address %q is accepted", bad)
		}
	}
}

func TestLocalRefuses(t *testing.T) {
	in := local(t, func(in *render.Input) {
		d := in.Revision.Descriptors["worker"]
		in.Revision.Descriptors[render.StandIn], in.Revision.Components[render.StandIn] = d, core.Pin{Commit: "x"}
		in.Digests[render.StandIn] = digest
	})
	if _, err := render.Render(in); err == nil || !strings.Contains(err.Error(), "bento uses this name itself") {
		t.Errorf("a component with the name of the stand-in: %v", err)
	}
}

// certificate is one that nginx can read.
func certificate(t *testing.T) string {
	srv := httptest.NewTLSServer(nil)
	defer srv.Close()
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
}

func TestDockerAcceptsALocalFile(t *testing.T) {
	if testing.Short() {
		t.Skip("runs docker; skipped with -short")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not here")
	}
	out, _ := mustRender(t, local(t))
	file := filepath.Join(t.TempDir(), "compose.yaml")
	if err := os.WriteFile(file, out.Project.Compose, 0o600); err != nil {
		t.Fatal(err)
	}
	if raw, err := exec.CommandContext(t.Context(), "docker", "compose", "-f", file, "config", "--quiet", "--no-interpolate").CombinedOutput(); err != nil {
		t.Errorf("docker compose config: %v\n%s\n%s", err, raw, out.Project.Compose)
	}

	const image = "nginx:stable-alpine"
	if exec.CommandContext(t.Context(), "docker", "image", "inspect", image).Run() != nil {
		t.Skip(image + " is not here")
	}
	for name, edit := range map[string]func(*render.Input){
		"left out":       func(*render.Input) {},
		"on this host":   needsAuth,
		"with a path":    func(in *render.Input) { needsAuth(in); in.Local.Shared["auth"] = "http://localhost:8090/base" },
		"public address": func(in *render.Input) { needsAuth(in); in.Local.Shared["auth"] = "https://auth.example.com" },
		"company certificate": func(in *render.Input) {
			needsAuth(in)
			in.Local.Shared["auth"], in.Local.CA = "https://auth.example.com/base", certificate(t)
		},
		"no address": func(in *render.Input) { needsAuth(in); in.Local.Shared = nil },
	} {
		out, all := mustRender(t, local(t, edit))
		command := all[render.StandIn]["command"].([]any)
		script := strings.NewReplacer("$$", "$", "exec nginx", "exec nginx -t").Replace(fmt.Sprint(command[2]))
		args := []string{"run", "--rm", "--pull", "never", "--network", "none", "--user", "101:101", "--tmpfs", "/run:mode=1777", "--tmpfs", "/var/cache/nginx:mode=1777", "--add-host", "host.docker.internal:127.0.0.1"}
		for key, v := range out.Values[render.StandIn] {
			args = append(args, "-e", key+"="+v.V)
		}
		cmd := exec.CommandContext(t.Context(), "docker", append(args, image, "/bin/sh", "-c", script)...)
		if raw, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s: nginx refuses the config: %v\n%s", name, err, raw)
		}
	}
}

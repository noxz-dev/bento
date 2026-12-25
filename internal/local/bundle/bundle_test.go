package bundle_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/local/bundle"
	"bento/internal/provider/checkout"
	"bento/internal/store"
)

const digest = core.Digest("sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")

func platform() core.Catalog {
	return core.Catalog{
		Components: map[string]core.Descriptor{
			"api": {Component: "api", Kind: core.KindService, Repository: "api", Image: "reg.example/p/api"},
			"auth": {Component: "auth", Kind: core.KindService, Repository: "auth", Image: "reg.example/p/auth", Scope: core.ScopeShared,
				Shared: &core.SharedSpec{Port: 80, SignIn: "https://auth.example.com/sign-in", TestToken: "/test-token", EnvHook: "/hook"}},
			"mail": {Component: "mail", Kind: core.KindService, Repository: "auth", Image: "reg.example/p/mail", Scope: core.ScopeShared,
				Shared: &core.SharedSpec{Port: 80, URL: "https://mail.example.com", SignIn: "https://elsewhere.example.com/x"}},
		},
		Dependencies: map[string]core.Dependency{"postgres": {Name: "postgres", Server: &core.SharedServer{}, Modes: []core.Mode{core.ModeShared}}},
	}
}

type resolver struct{}

func (resolver) NewestMain(context.Context) (core.Baseline, error) {
	return core.Baseline{Ref: "main", Commits: map[string]core.Commit{"api": "newest"}}, nil
}
func (resolver) Compose(_ context.Context, e core.Environment, _ core.Cause) (core.Revision, error) {
	return core.Revision{Baseline: e.Layers.Baseline,
		Components:  map[string]core.Pin{"api": {Commit: e.Layers.Baseline.Commits["api"]}},
		Descriptors: map[string]core.Descriptor{"api": platform().Components["api"]}}, nil
}
func (resolver) Images(context.Context, core.Revision) (map[string]core.Digest, []string, error) {
	return map[string]core.Digest{"api": digest}, nil, nil
}

type registry struct{ has string }

func (r registry) Resolve(_ context.Context, image, tag string) (core.Digest, bool, error) {
	return digest, image+":"+tag == r.has, nil
}

func source(t *testing.T) *bundle.Source {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "bento.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := &config.Config{Registry: config.Registry{URL: "reg.example/p", User: "robot", TokenFile: "/etc/secret"}, Nginx: "reg.example/p/nginx:stable"}
	cfg.Limits.Components = map[string]config.LimitEntry{"api": {Memory: 7 << 20, Reserve: 5 << 20, CPUs: 2, PIDs: 9}}
	cfg.ApplyDefaults("/etc/bento")
	return &bundle.Source{
		Store: st, Registry: registry{"reg.example/p/nginx:stable"}, Resolver: resolver{}, Central: platform, Config: func() *config.Config { return cfg },
		Provider: checkout.New(
			checkout.Snapshot{Repo: "api", Commit: "newest", Files: map[string][]byte{".bento/api.yaml": []byte("kind: service\nimage: reg.example/p/api\n")}},
			checkout.Snapshot{Repo: "api", Commit: "verified", Files: map[string][]byte{}},
		),
		TestLogin: func(_ context.Context, d core.Descriptor, env string) (*core.Login, error) {
			return &core.Login{Token: "for " + d.Component + " in " + env}, nil
		},
	}
}

func TestBundle(t *testing.T) {
	s := source(t)
	central := platform()
	s.Central = func() core.Catalog { return central }
	b, err := s.Bundle(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if b.Baseline.Commits["api"] != "newest" || b.Images.Of("reg.example/p/api", "newest") != digest || len(b.Snapshots) != 1 || len(b.Snapshots[0].Files) != 1 {
		t.Errorf("versions of main: %+v", b)
	}
	if b.Nginx != "reg.example/p/nginx@"+string(digest) {
		t.Errorf("nginx is %q", b.Nginx)
	}
	if b.Shared["auth"] != "https://auth.example.com" || b.Shared["mail"] != "https://mail.example.com" {
		t.Errorf("shared services: %v", b.Shared)
	}
	if l := b.Limits.Config().Components["api"]; l.Memory != 7<<20 || l.Reserve != 5<<20 || l.CPUs != 2 || l.PIDs != 9 {
		t.Errorf("limits: %+v", l)
	}
	auth := b.Catalog.Components["auth"].Shared
	if !b.TestToken || auth.TestToken != "" || auth.EnvHook != "" || central.Components["auth"].Shared.EnvHook == "" {
		t.Errorf("a machine must not call the shared service itself: %+v", auth)
	}
	if d := b.Catalog.Dependencies["postgres"]; d.Server != nil || len(d.Modes) != 1 || d.Modes[0] != core.ModeDedicated {
		t.Errorf("a machine must not use the shared servers: %+v", d)
	}
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"robot", "/etc/secret"} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("the bundle tells %q", secret)
		}
	}
}

func TestBundleTakesVerifiedVersions(t *testing.T) {
	s := source(t)
	if err := s.Store.SaveVerifiedBaseline(t.Context(), core.Baseline{Ref: "main", PinnedAt: time.Now(), Commits: map[string]core.Commit{"api": "verified"}}, nil); err != nil {
		t.Fatal(err)
	}
	b, err := s.Bundle(t.Context(), "")
	if err != nil || b.Baseline.Commits["api"] != "verified" {
		t.Errorf("got %v, %v", b.Baseline.Commits, err)
	}
	if _, err := s.Bundle(t.Context(), "nowhere"); !core.IsReason(err, core.ReasonNotFound) {
		t.Errorf("an unknown environment: %v", err)
	}
}

func TestTestToken(t *testing.T) {
	s := source(t)
	if l, err := s.TestToken(t.Context()); err != nil || l.Token != "for auth in ~local" {
		t.Errorf("got %+v, %v", l, err)
	}
	s.TestLogin = nil
	if _, err := s.TestToken(t.Context()); !core.IsReason(err, core.ReasonNotFound) {
		t.Errorf("without a token service: %v", err)
	}
}

func TestPin(t *testing.T) {
	reg := registry{"host:5000/nginx:latest"}
	for ref, want := range map[string]string{
		"host:5000/nginx": "host:5000/nginx@" + string(digest), "host:5000/nginx:other": "", "": "", "a@sha256:1": "a@sha256:1",
	} {
		if got, err := bundle.Pin(t.Context(), reg, ref); err != nil || got != want {
			t.Errorf("%q: got %q, %v", ref, got, err)
		}
	}
}

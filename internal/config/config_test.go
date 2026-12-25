package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"bento/internal/config"
	"bento/internal/core"
)

func load(t *testing.T, optional string) *config.Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bento.yaml")
	raw := "base_domain: envs.test\ninsecure_http: true\ngit: { kind: azuredevops, url: 'https://git.test/P', token_file: t }\nregistry: { url: registry.test/p }\n" + optional
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestMisreadSettingsAreNamed(t *testing.T) {
	for optional, want := range map[string]string{"": "", "baseline: { at: '3:30' }": "", "baseline: { at: 4am }": "baseline.at",
		"blob: { bucket: b, endpoint: 'https://s3.test', insecure: true }": "blob.insecure", "blob: { bucket: b, endpoint: 'https://s3.test' }": "",
		"blob: { bucket: b, endpoint: 'http://s3.test', insecure: true }": "",
	} {
		if got := strings.Join(load(t, optional).Misread(), " "); (got == "") != (want == "") || !strings.Contains(got, want) {
			t.Errorf("%s: %q", optional, got)
		}
	}
	cfg := load(t, "")
	for expires, ok := range map[string]bool{"2027-01-31": true, "31.01.2027": false, "2027-1-31": false} {
		if cfg.Git.TokenExpires = expires; (len(cfg.Misread()) == 0) != ok {
			t.Errorf("%s: %v", expires, cfg.Misread())
		}
	}
}

func TestReserveStaysWithinTheLimit(t *testing.T) {
	for _, tt := range []struct {
		limits, component string
		reserve, memory   int64 // MiB
	}{
		{"{}", "api", 256, 512},
		{"{ defaults: { memory: 128m } }", "api", 128, 128},
		{"{ gate: { memory: 16m } }", core.GateService, 16, 16},
		{"{ components: { api: { memory: 128m } } }", "api", 128, 128},
		{"{ components: { api: { reserve: 1g } } }", "api", 512, 512},
		{"{ components: { api: { reserve: 1g, memory: 2g } } }", "api", 1024, 2048},
	} {
		if got := load(t, "limits: "+tt.limits).Limit(tt.component); got.Reserve != tt.reserve<<20 || got.Memory != tt.memory<<20 {
			t.Errorf("%s: %s reserves %d of %d MiB, want %d of %d", tt.limits, tt.component, got.Reserve>>20, got.Memory>>20, tt.reserve, tt.memory)
		}
	}
}

func TestUnsetTokenVariablesAreNamed(t *testing.T) {
	const name = "BENTO_TEST_TOKEN"
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("from the file"), 0o600); err != nil {
		t.Fatal(err)
	}
	for setting, set := range map[string]func(c *config.Config, file string){
		"git.token_env":      func(c *config.Config, file string) { c.Git.TokenFile, c.Git.TokenEnv = file, name },
		"registry.token_env": func(c *config.Config, file string) { c.Registry.TokenFile, c.Registry.TokenEnv = file, name },
		"registry.runners.token_env": func(c *config.Config, file string) {
			c.Registry.Runners = &config.RegistryLogin{TokenFile: file, TokenEnv: name}
		},
	} {
		for _, tc := range []struct {
			value, file string
			warns       bool
		}{{"", "", true}, {"secret", "", false}, {"", file, false}} {
			t.Setenv(name, tc.value)
			cfg := load(t, "")
			set(cfg, tc.file)
			got := strings.Join(cfg.Misread(), " ")
			if warns := strings.Contains(got, setting+" names the variable "+name); warns != tc.warns || !warns && got != "" {
				t.Errorf("%s with %+v: %q", setting, tc, got)
			}
		}
	}
}

func TestLearningIsOnUnlessTurnedOff(t *testing.T) {
	for limits, want := range map[string]bool{"{}": true, "{ learn: true }": true, "{ learn: false }": false} {
		if got := load(t, "limits: "+limits).Limits.Learns(); got != want {
			t.Errorf("%s: %v", limits, got)
		}
	}
}

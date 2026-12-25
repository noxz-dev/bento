package runner

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestSandboxRuntimeLeavesOfficialImagesAlone(t *testing.T) {
	file, err := parseCompose([]byte(`
services:
  gate: { image: gate, labels: { bento.commit: "" } }
  postgres: { image: "postgres:17", labels: { bento.commit: "" } }
  api: { image: "reg/api@sha256:1", labels: { bento.commit: 4f9c2e1 } }
`))
	if err != nil {
		t.Fatal(err)
	}
	p := &projects{host: "h1", prefix: "env", runtime: "runsc"}
	var host struct {
		Services map[string]struct{ Runtime string }
	}
	if err := yaml.Unmarshal(p.hostPart(file), &host); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"api": "runsc", "postgres": "", "gate": ""} {
		if got := host.Services[name].Runtime; got != want {
			t.Errorf("%s runs in %q, want %q", name, got, want)
		}
	}
}

func TestParseTicks(t *testing.T) {
	for _, c := range []struct {
		name, stat  string
		busy, total uint64
		ok          bool
	}{
		// Waiting for the disk is idle, and guests are part of user already.
		{"linux", "cpu  100 10 50 800 40 5 5 20 90 9\ncpu0 1 1 1 1 1 1 1 1 1 1\n", 190, 1030, true},
		{"an old kernel", "cpu 1 2 3 4 5\n", 6, 15, true},
		{"one processor", "cpu0 1 2 3 4 5 6 7 8\n", 0, 0, false},
		{"too short", "cpu 1 2 3 4\n", 0, 0, false},
		{"not a number", "cpu 1 2 x 4 5 6 7 8\n", 0, 0, false},
		{"empty", "", 0, 0, false},
	} {
		got, ok := parseTicks(c.stat)
		if ok != c.ok || ok && (got.busy != c.busy || got.total != c.total) {
			t.Errorf("%s: %+v, %v", c.name, got, ok)
		}
	}
}

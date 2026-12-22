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

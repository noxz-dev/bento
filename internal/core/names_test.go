package core_test

import (
	"testing"

	"bento/internal/core"
)

// The sweep removes what ParseID recognises and no environment owns.
func TestThePlatformProjectHasNoID(t *testing.T) {
	for _, prefix := range []string{"env", "a", "a-b"} {
		n := core.Naming{Prefix: prefix}
		if id, ok := n.ParseID(n.Platform()); ok {
			t.Errorf("%s: %s", n.Platform(), id)
		}
		if id, ok := n.ParseID(n.Project("checkout", "k3f9q2")); !ok || id != "k3f9q2" {
			t.Errorf("%s: %s, %v", n.Project("checkout", "k3f9q2"), id, ok)
		}
	}
}

func TestSplitImage(t *testing.T) {
	type parts struct {
		repository, tag string
		digest          core.Digest
	}
	for ref, want := range map[string]parts{
		"nginx":                         {"nginx", "latest", ""},
		"host:5000/nginx":               {"host:5000/nginx", "latest", ""},
		"host:5000/nginx:1.29":          {"host:5000/nginx", "1.29", ""},
		"host:5000/nginx:1.29@sha256:1": {"host:5000/nginx", "1.29", "sha256:1"},
	} {
		var got parts
		if got.repository, got.tag, got.digest = core.SplitImage(ref); got != want {
			t.Errorf("%s: %+v", ref, got)
		}
	}
}

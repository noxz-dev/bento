package plan

import (
	"slices"
	"testing"

	"bento/internal/core"
)

func TestFingerprint(t *testing.T) {
	limited := Tenant{Mode: core.ModeDedicated, Databases: []string{"a", "b"}}
	full := limited
	full.Dependency.FullAccess = true
	if limited.Fingerprint() == full.Fingerprint() {
		t.Error("an environment would not notice that its login has to change")
	}
	for _, fp := range []string{limited.Fingerprint(), full.Fingerprint(), full.Fingerprint() + stale} {
		if ModeOf(fp) != core.ModeDedicated || !slices.Equal(DatabasesOf(fp), limited.Databases) {
			t.Errorf("%s: %s %v", fp, ModeOf(fp), DatabasesOf(fp))
		}
	}
}

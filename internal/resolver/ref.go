package resolver

import (
	"strings"

	"bento/internal/core"
)

// splitRef takes an image reference apart. A reference without tag or digest means latest.
func splitRef(ref string) (image, tag string, digest core.Digest) {
	if name, d, ok := strings.Cut(ref, "@"); ok {
		return name, "", core.Digest(d)
	}
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		return ref[:i], ref[i+1:], ""
	}
	return ref, "latest", ""
}

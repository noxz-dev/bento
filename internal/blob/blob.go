// Package blob keeps snapshots, job reports and logs outside the database, in a
// directory or an S3 bucket, and takes and restores the database snapshots.
package blob

import (
	"fmt"
	"io/fs"
	"strings"

	"bento/internal/core"
)

// checkKey holds both stores to the keys that work in each: slash-separated,
// relative, and without "." or ".." elements.
func checkKey(key string) error {
	if !fs.ValidPath(key) || key == "." || strings.ContainsAny(key, "\\\x00") || strings.HasPrefix(key, tempDir+"/") || key == tempDir {
		return fmt.Errorf("invalid blob key %q", key)
	}
	return nil
}

func notFound(key string) error { return fmt.Errorf("%s: %w", key, core.ErrBlobNotFound) }

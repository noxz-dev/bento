// Package build says which bento this process is.
package build

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
)

// Platform is what the program was built for, such as linux/amd64.
const Platform = runtime.GOOS + "/" + runtime.GOARCH

// Open returns the file of this program. On Linux it is the one this process was
// started from, also after an update has put another one in its place.
func Open() (*os.File, error) {
	if runtime.GOOS == "linux" {
		return os.Open("/proc/self/exe")
	}
	path, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return os.Open(path)
}

// ID is the SHA-256 of the running program. Two builds of one version differ in it.
var ID = sync.OnceValue(func() string {
	f, err := Open()
	if err != nil {
		return ""
	}
	defer f.Close()
	id, err := Sum(f)
	if err != nil {
		return ""
	}
	return id
})

func Sum(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func SumFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return Sum(f)
}

// Tag writes a version so that it can be the tag of an image.
func Tag(version string) string {
	return strings.NewReplacer("+", "_", "/", "_").Replace(version)
}

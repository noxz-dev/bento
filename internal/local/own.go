package local

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// ownDir refuses a directory in /tmp that somebody else has prepared.
func ownDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode()&fs.ModePerm != 0o700 || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%s must be a directory of yours with mode 0700", dir)
	}
	return nil
}

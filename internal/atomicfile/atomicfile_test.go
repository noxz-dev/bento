package atomicfile_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"bento/internal/atomicfile"
)

func TestWrite(t *testing.T) {
	dir := t.TempDir()
	path, other := filepath.Join(dir, "file"), filepath.Join(dir, "other")
	if err := os.WriteFile(other, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, path); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []fs.FileMode{0o644, 0o600} {
		if err := atomicfile.Write(path, []byte("new"), mode); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(path)
		if err != nil || info.Mode() != mode {
			t.Errorf("mode %v, %v; want %v", info.Mode(), err, mode)
		}
		if got, _ := os.ReadFile(path); string(got) != "new" {
			t.Errorf("the file holds %q", got)
		}
	}
	if got, _ := os.ReadFile(other); string(got) != "mine" {
		t.Errorf("the target of the link holds %q", got)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Errorf("left behind: %v", entries)
	}
}

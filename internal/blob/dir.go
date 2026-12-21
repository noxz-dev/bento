package blob

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"bento/internal/core"
)

const (
	tempDir  = ".tmp" // unfinished uploads, on the same file system as the blobs
	tempLife = 24 * time.Hour
)

// dirStore resolves every path through os.Root, so neither a key nor a symbolic
// link in the directory leads out of it.
type dirStore struct {
	dir string
	// tree keeps Delete from removing an emptied folder that Put is about to use.
	tree sync.Mutex
}

// NewDir keeps blobs as files below dir, which is created on first use. Unlike
// in S3, a key cannot also be the folder of another key.
func NewDir(dir string) core.BlobStore { return &dirStore{dir: dir} }

func (d *dirStore) open() (*os.Root, error) {
	if err := os.MkdirAll(d.dir, 0o700); err != nil {
		return nil, err
	}
	return os.OpenRoot(d.dir)
}

// Put accepts size -1 for an unknown size. A Put that fails or is cut off leaves
// the previous blob in place.
func (d *dirStore) Put(ctx context.Context, key string, r io.Reader, size int64) (err error) {
	if err := checkKey(key); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = fmt.Errorf("put blob %s: %w", key, err)
		}
	}()
	root, err := d.open()
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.MkdirAll(tempDir, 0o700); err != nil {
		return err
	}
	d.sweepTemp(root)
	tmp := tempDir + "/" + rand.Text()
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	n, err := io.Copy(f, contextReader{ctx, r})
	if err == nil && size >= 0 && n != size {
		err = fmt.Errorf("got %d bytes, want %d", n, size)
	}
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}

	d.tree.Lock()
	defer d.tree.Unlock()
	if err := root.MkdirAll(path.Dir(key), 0o700); err != nil {
		return err
	}
	if err := root.Rename(tmp, key); err != nil {
		return err
	}
	for dir := path.Dir(key); ; dir = path.Dir(dir) { // new folders are entries of their parents
		if err := syncDir(root, dir); err != nil || dir == "." {
			return err
		}
	}
}

// sweepTemp removes what a crash left behind. A failure only delays that.
func (d *dirStore) sweepTemp(root *os.Root) {
	entries, _ := fs.ReadDir(root.FS(), tempDir)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > tempLife {
			root.Remove(tempDir + "/" + e.Name())
		}
	}
}

func syncDir(root *os.Root, dir string) error {
	f, err := root.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func (d *dirStore) Get(_ context.Context, key string) (io.ReadCloser, error) {
	if err := checkKey(key); err != nil {
		return nil, err
	}
	root, err := d.open()
	if err != nil {
		return nil, fmt.Errorf("get blob %s: %w", key, err)
	}
	defer root.Close()
	f, err := root.Open(key)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, notFound(key)
	}
	if err != nil {
		return nil, fmt.Errorf("get blob %s: %w", key, err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("get blob %s: %w", key, err)
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, notFound(key)
	}
	return f, nil
}

// List matches prefix as text, as S3 does: "logs/a" matches "logs/ab/1".
func (d *dirStore) List(ctx context.Context, prefix string) ([]core.BlobInfo, error) {
	root, err := d.open()
	if err != nil {
		return nil, fmt.Errorf("list blobs: %w", err)
	}
	defer root.Close()
	start := "."
	if i := strings.LastIndexByte(prefix, '/'); i > 0 {
		start = prefix[:i]
	}
	if !fs.ValidPath(start) {
		return nil, fmt.Errorf("invalid blob prefix %q", prefix)
	}
	out := []core.BlobInfo{}
	err = fs.WalkDir(root.FS(), start, func(p string, e fs.DirEntry, err error) error {
		switch {
		case errors.Is(err, fs.ErrNotExist): // never existed, or deleted during the walk
			return nil
		case err != nil:
			return err
		case ctx.Err() != nil:
			return ctx.Err()
		case p == tempDir:
			return fs.SkipDir
		case !e.Type().IsRegular() || !strings.HasPrefix(p, prefix):
			return nil
		}
		info, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		out = append(out, core.BlobInfo{Key: p, Size: info.Size(), ModTime: info.ModTime()})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list blobs: %w", err)
	}
	sortByKey(out)
	return out, nil
}

// Delete succeeds when the blob does not exist.
func (d *dirStore) Delete(_ context.Context, key string) error {
	if err := checkKey(key); err != nil {
		return err
	}
	root, err := d.open()
	if err != nil {
		return fmt.Errorf("delete blob %s: %w", key, err)
	}
	defer root.Close()
	d.tree.Lock()
	defer d.tree.Unlock()
	info, err := root.Lstat(key)
	if errors.Is(err, fs.ErrNotExist) || err == nil && info.IsDir() {
		return nil
	}
	if err == nil {
		err = root.Remove(key)
	}
	if err != nil {
		return fmt.Errorf("delete blob %s: %w", key, err)
	}
	for dir := path.Dir(key); dir != "."; dir = path.Dir(dir) {
		if root.Remove(dir) != nil { // not empty
			break
		}
	}
	return nil
}

func sortByKey(infos []core.BlobInfo) {
	slices.SortFunc(infos, func(a, b core.BlobInfo) int { return cmp.Compare(a.Key, b.Key) })
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

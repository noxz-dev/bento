package secret

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const keySize = 32 // AES-256

// LoadKeys reads the key file: 32 random bytes in Base64 on each line. The first
// key is the present one. Further lines are earlier keys that only read: they are
// there while a change of the key is under way, or because the operator added one
// to restore an older snapshot.
//
// With create it writes a new key when the file is missing, and never replaces
// one. Pass create only when there is no database yet: a new key cannot read an
// old one.
func LoadKeys(path string, create bool) ([][]byte, error) {
	keys, err := readKeys(path)
	if !create || !errors.Is(err, fs.ErrNotExist) {
		return keys, err
	}
	if err := writeKey(path); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, fmt.Errorf("create key file: %w", err)
	}
	return readKeys(path) // also when another process created it first
}

func readKeys(path string) ([][]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read key file: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("read key file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("key file %s is not a regular file", path)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return nil, fmt.Errorf("key file %s has mode %04o, so others can use it; run: chmod 600 %s", path, perm, path)
	}
	raw, err := io.ReadAll(io.LimitReader(f, 1024))
	if err != nil {
		return nil, fmt.Errorf("read key file: %w", err)
	}
	var keys [][]byte
	for _, line := range strings.Fields(string(raw)) {
		key, err := base64.StdEncoding.DecodeString(line)
		if err != nil || len(key) != keySize {
			return nil, fmt.Errorf("key file %s does not hold %d bytes in Base64 on each line", path, keySize)
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("key file %s is empty", path)
	}
	return keys, nil
}

// NewKey draws a key.
func NewKey() ([]byte, error) {
	key := make([]byte, keySize)
	_, err := rand.Read(key)
	return key, err
}

// Fingerprint tells keys apart without giving anything away about them.
func Fingerprint(key []byte) string {
	sum := sha256.Sum256(append([]byte("bento key fingerprint\x00"), key...))
	return hex.EncodeToString(sum[:8])
}

// WriteKeys replaces the key file in one step and keeps its owner.
func WriteKeys(path string, keys ...[]byte) error {
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	tmp, err := keyFile(filepath.Dir(path), keys)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	if st, ok := info.Sys().(*syscall.Stat_t); ok && os.Geteuid() == 0 {
		if err := os.Chown(tmp, int(st.Uid), int(st.Gid)); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// SaveKeys writes keys into a new file and never replaces one.
func SaveKeys(path string, keys ...[]byte) error {
	tmp, err := keyFile(filepath.Dir(path), keys)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	if err := os.Link(tmp, path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func keyFile(dir string, keys [][]byte) (path string, err error) {
	f, err := os.CreateTemp(dir, ".key-*") // mode 0600
	if err != nil {
		return "", err
	}
	for _, key := range keys {
		_, werr := f.WriteString(base64.StdEncoding.EncodeToString(key) + "\n")
		err = errors.Join(err, werr)
	}
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// writeKey fails with fs.ErrExist rather than replace a key.
func writeKey(path string) error {
	key, err := NewKey()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return SaveKeys(path, key)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

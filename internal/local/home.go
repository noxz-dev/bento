// Package local runs environments on a developer's machine. A command builds the
// checkouts and hands a description to a background process, which is a control
// service, a runner and a proxy for each local environment.
package local

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"gopkg.in/yaml.v3"

	"bento/internal/blob"
	"bento/internal/core"
	"bento/internal/secret"
	"bento/internal/store"
)

// home is the directory that holds everything of local mode.
type home string

func (h home) file(parts ...string) string {
	return filepath.Join(append([]string{string(h)}, parts...)...)
}

func (h home) env(name string) string { return h.file("envs", name) }

// settings may be set by hand in config.yaml; everything has a default.
type settings struct {
	Prefix      string `yaml:"prefix"`       // of containers, networks and volumes
	Port        int    `yaml:"port"`         // of all local environments
	NetworkPool string `yaml:"network_pool"` // where project networks get their addresses
}

const (
	defaultPrefix = "local"
	defaultPort   = 7700
	defaultPool   = "10.231.0.0/16"
)

func (h home) settings() (settings, error) {
	s := settings{Prefix: defaultPrefix, NetworkPool: defaultPool}
	raw, err := os.ReadFile(h.file("config.yaml"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return s, err
	}
	bad := func(format string, a ...any) error {
		return core.Errorf(core.ReasonInvalidRequest, "%s: %s", h.file("config.yaml"), fmt.Sprintf(format, a...))
	}
	if err := yaml.Unmarshal(raw, &s); err != nil {
		return s, bad("%v", err)
	}
	if !regexp.MustCompile(`^[a-z][a-z0-9]{0,9}$`).MatchString(s.Prefix) {
		return s, bad("prefix %q must be 1-10 lowercase letters and digits", s.Prefix)
	}
	if s.Port < 0 || s.Port > 65535 {
		return s, bad("port %d does not exist", s.Port)
	}
	if _, err := netip.ParsePrefix(s.NetworkPool); err != nil {
		return s, bad("network_pool %q must be a range such as %s", s.NetworkPool, defaultPool)
	}
	return s, nil
}

// write replaces a file as a whole, readable by this person only.
func write(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".new-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(content)
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// ---- environments on disk ----------------------------------------------------

func (h home) spec(name string) (Spec, error) {
	var s Spec
	raw, err := os.ReadFile(filepath.Join(h.env(name), "spec.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return s, core.Errorf(core.ReasonNotFound, "there is no local environment %s", name)
	}
	if err == nil {
		err = json.Unmarshal(raw, &s)
	}
	if err != nil {
		return s, fmt.Errorf("read the local environment %s: %w", name, err)
	}
	return s, nil
}

func (h home) save(s Spec) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return write(filepath.Join(h.env(s.Name), "spec.json"), raw)
}

// names lists the environments that have a description, sorted.
func (h home) names() ([]string, error) {
	entries, err := os.ReadDir(h.file("envs"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if _, err := os.Stat(filepath.Join(h.env(e.Name()), "spec.json")); err == nil {
			out = append(out, e.Name())
		}
	}
	slices.Sort(out)
	return out, nil
}

func (h home) specs() ([]Spec, error) {
	names, err := h.names()
	if err != nil {
		return nil, err
	}
	var out []Spec
	for _, n := range names {
		s, err := h.spec(n)
		if core.IsReason(err, core.ReasonNotFound) {
			continue // removed meanwhile
		}
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// lock holds a file lock until release is called or the process ends. Without
// wait it fails at once when somebody else holds it.
func (h home) lock(ctx context.Context, name string, wait bool) (release func(), err error) {
	path := h.file(name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	done := make(chan error, 1)
	go func() { done <- syscall.Flock(int(f.Fd()), how) }()
	select {
	case err = <-done:
	case <-ctx.Done():
		go func() { <-done; f.Close() }()
		return nil, ctx.Err()
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

// ---- secrets -----------------------------------------------------------------

// vault opens a database with secrets in it. A lost key is replaced only
// together with the database.
func vault(dir string) (core.Store, core.SecretSource, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, err
	}
	db := filepath.Join(dir, "bento.db")
	_, err := os.Stat(db)
	key, err := secret.LoadKey(filepath.Join(dir, "secret.key"), errors.Is(err, fs.ErrNotExist))
	if err != nil {
		return nil, nil, err
	}
	st, err := store.Open(db)
	if err != nil {
		return nil, nil, err
	}
	return st, secret.New(st, key, rand.Reader), nil
}

func (h home) blobs(name string) core.BlobStore {
	return blob.NewDir(filepath.Join(h.env(name), "blobs"))
}

// ownSecrets are the values the person has set for this machine. Every
// component may use them, because there is nobody else to protect them from.
type ownSecrets struct {
	st  core.Store
	src core.SecretSource
}

func (h home) ownSecrets() (ownSecrets, error) {
	st, src, err := vault(h.file("secrets"))
	return ownSecrets{st, src}, err
}

func (o ownSecrets) Close() error { return o.st.Close() }

const anyComponent = "local"

func (o ownSecrets) set(ctx context.Context, name, value string) error {
	return o.src.SetNamed(ctx, name, value, []string{anyComponent}, "local")
}

func (o ownSecrets) has(ctx context.Context, name string) (bool, error) {
	v, err := o.src.NamedVersion(ctx, name)
	return v != "", err
}

// secrets are the generated values of one environment and the person's own.
type secrets struct {
	core.SecretSource
	own core.SecretSource
}

func setCommand(name string) string { return "bento local secret set " + name }

func (s secrets) Named(ctx context.Context, name, component string) (string, error) {
	v, err := s.own.Named(ctx, name, anyComponent)
	if core.IsReason(err, core.ReasonSecretMissing) {
		err := core.Errorf(core.ReasonSecretMissing, "%s needs the secret %s, which has no value on this machine; set one with: %s", component, name, setCommand(name))
		err.Component = component
		return "", err
	}
	return v, err
}

func (s secrets) NamedVersion(ctx context.Context, name string) (string, error) {
	return s.own.NamedVersion(ctx, name)
}

func (s secrets) ListNamed(ctx context.Context) ([]core.SecretInfo, error) {
	return s.own.ListNamed(ctx)
}

// ---- small things --------------------------------------------------------------

func hash(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(strconv.Itoa(len(p)) + ":" + p))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// randomID is part of the host name of an environment's runner. Two
// environments of the same name, in two config directories, must not take each
// other's containers for their own.
func randomID() string { return strings.ToLower(rand.Text()[:8]) }

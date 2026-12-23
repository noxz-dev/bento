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
	if err == nil {
		err = tmp.Sync() // without it a power cut can leave the new name with nothing in it
	}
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
		return s, core.Wrap(core.ReasonConflict, err, "the description of the local environment %s cannot be read; bento local rm %s removes the environment", name, name)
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

// specs reads all descriptions. damaged are the environments whose description
// cannot be read, which must not keep anybody from the others.
func (h home) specs() (specs []Spec, damaged map[string]error, err error) {
	names, err := h.names()
	if err != nil {
		return nil, nil, err
	}
	damaged = map[string]error{}
	for _, n := range names {
		s, err := h.spec(n)
		switch {
		case err == nil:
			specs = append(specs, s)
		case !core.IsReason(err, core.ReasonNotFound): // that is one removed meanwhile
			damaged[n] = err
		}
	}
	return specs, damaged, nil
}

// images are the IDs of the images built for an environment that may still be in
// Docker. Whoever changes them holds the lock of the environment.
func (h home) images(name string) ([]core.Digest, error) {
	raw, err := os.ReadFile(filepath.Join(h.env(name), "images"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var out []core.Digest
	for id := range strings.FieldsSeq(string(raw)) {
		out = append(out, core.Digest(id))
	}
	return out, nil
}

func (h home) saveImages(name string, ids []core.Digest) error {
	var out strings.Builder
	for _, id := range ids {
		fmt.Fprintln(&out, id)
	}
	return write(filepath.Join(h.env(name), "images"), []byte(out.String()))
}

// lockOf is the name of the lock that everything holds that builds, changes or
// removes an environment.
func lockOf(env string) string { return filepath.Join("locks", env) }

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
	keys, err := secret.LoadKeys(filepath.Join(dir, "secret.key"), errors.Is(err, fs.ErrNotExist))
	if err != nil {
		return nil, nil, err
	}
	st, err := store.Open(db)
	if err != nil {
		return nil, nil, err
	}
	return st, secret.New(st, keys[0], rand.Reader, keys[1:]...), nil
}

// hostOf reads the host name of an environment from its store. One that never got
// as far as having containers gets a new one.
func (h home) hostOf(ctx context.Context, name string) (core.HostID, error) {
	st, _, err := vault(h.env(name))
	if err != nil {
		return "", err
	}
	defer st.Close()
	envs, err := st.Environments(ctx, true)
	if err != nil {
		return "", err
	}
	for _, e := range envs {
		if e.Host != "" {
			return e.Host, nil
		}
	}
	return newHost(name), nil
}

func (h home) blobs(name string) core.BlobStore {
	return blob.NewDir(filepath.Join(h.env(name), "blobs"))
}

// ownSecrets are the values the person has set for this machine. Each has the
// components it is for: a checkout may be somebody else's code, and must not get
// a value only by naming it.
type ownSecrets struct {
	st  core.Store
	src core.SecretSource
}

func (h home) ownSecrets() (ownSecrets, error) {
	st, src, err := vault(h.file("secrets"))
	return ownSecrets{st, src}, err
}

func (o ownSecrets) Close() error { return o.st.Close() }

// grants returns the components that a secret is for. known says that it has a value.
func (o ownSecrets) grants(ctx context.Context, name string) (components []string, known bool, err error) {
	all, err := o.src.ListNamed(ctx)
	for _, s := range all {
		if s.Name == name {
			return s.Grants, true, err
		}
	}
	return nil, false, err
}

// set stores a value for components, beside the ones that had the last value.
func (o ownSecrets) set(ctx context.Context, name, value string, components []string) error {
	before, _, err := o.grants(ctx, name)
	if err != nil {
		return err
	}
	return o.src.SetNamed(ctx, name, value, slices.Concat(before, components), "local")
}

// allow gives the value that a secret has to more components.
func (o ownSecrets) allow(ctx context.Context, name string, components []string) error {
	before, known, err := o.grants(ctx, name)
	if err != nil {
		return err
	}
	if !known || len(before) == 0 {
		return core.Errorf(core.ReasonInvalidRequest, "the secret %s has no value on this machine; set one with: %s", name, setCommand(name, components))
	}
	value, err := o.src.Named(ctx, name, before[0])
	if err != nil {
		return err
	}
	return o.set(ctx, name, value, components)
}

// lacking says what to do when some of the components do not get a secret.
func (o ownSecrets) lacking(ctx context.Context, name string, components []string) (string, error) {
	granted, known, err := o.grants(ctx, name)
	if err != nil {
		return "", err
	}
	without := slices.DeleteFunc(slices.Clone(components), func(c string) bool { return slices.Contains(granted, c) })
	switch {
	case len(without) == 0:
		return "", nil
	case !known:
		return fmt.Sprintf("%s, for %s: %s", name, list(without), setCommand(name, without)), nil
	}
	return fmt.Sprintf("%s has a value, but not for %s: %s", name, list(without), allowCommand(name, without)), nil
}

// secrets are the generated values of one environment and the person's own.
type secrets struct {
	core.SecretSource
	own core.SecretSource
}

func setCommand(name string, components []string) string {
	return "bento local secret set " + name + " " + strings.Join(components, " ")
}

func allowCommand(name string, components []string) string {
	return "bento local secret allow " + name + " " + strings.Join(components, " ")
}

func (s secrets) Named(ctx context.Context, name, component string) (string, error) {
	v, err := s.own.Named(ctx, name, component)
	if core.IsReason(err, core.ReasonSecretMissing) {
		err := core.Errorf(core.ReasonSecretMissing, "%s needs the secret %s, which has no value for it on this machine; set one with: %s", component, name, setCommand(name, []string{component}))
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

func newHost(env string) core.HostID { return core.HostID(env + "-" + randomID()) }

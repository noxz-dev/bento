// Package secret keeps generated and named secrets encrypted in the store, and
// removes secret values from text.
package secret

import (
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"time"
	"unicode/utf8"

	"bento/internal/core"
)

// MinLength is the shortest named secret, in characters. Redacting a shorter one
// would garble ordinary text.
const MinLength = 8

const (
	namedScope    = "named"
	formatVersion = 1  // first byte of every ciphertext
	randomBytes   = 30 // 40 characters of URL-safe Base64
)

var nameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,127}$`)

// Source is the built-in core.SecretSource. One process must use one Source per
// store: it is what makes Generated create a value once.
type Source struct {
	store      core.Store
	aead       cipher.AEAD
	versionKey []byte
	rand       io.Reader
	// lock guards rand and every read-then-write. It is a channel, not a mutex,
	// so that waiting for it ends with the context and counts as blocked in a
	// synctest bubble.
	lock chan struct{}
}

var _ core.SecretSource = (*Source)(nil)

type namedMeta struct {
	Grants    []string  `json:"grants"`
	Version   string    `json:"version"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by"`
}

// New panics unless key has the 32 bytes that LoadKey returns. rand must be
// crypto/rand.Reader outside of tests; it supplies values and nonces.
func New(s core.Store, key []byte, rand io.Reader) *Source {
	if len(key) != keySize {
		panic(fmt.Sprintf("secret: the key has %d bytes, want %d", len(key), keySize))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("bento named secret version"))
	return &Source{store: s, aead: aead, versionKey: mac.Sum(nil), rand: rand, lock: make(chan struct{}, 1)}
}

// Generated returns 40 characters from A-Z, a-z, 0-9, "-" and "_".
func (s *Source) Generated(ctx context.Context, env core.EnvID, name string) (string, error) {
	unlock, err := s.acquire(ctx)
	if err != nil {
		return "", err
	}
	defer unlock()
	scope := envScope(env)
	value, _, err := s.get(ctx, scope, name)
	if !core.IsReason(err, core.ReasonNotFound) {
		return value, err
	}
	b := make([]byte, randomBytes)
	if _, err := io.ReadFull(s.rand, b); err != nil {
		return "", core.Wrap(core.ReasonInternal, err, "draw the generated secret %s", name)
	}
	value = base64.RawURLEncoding.EncodeToString(b)
	if err := s.put(ctx, scope, name, value, nil); err != nil {
		return "", err
	}
	return value, nil
}

func (s *Source) RotateGenerated(ctx context.Context, env core.EnvID) error {
	return s.DeleteGenerated(ctx, env)
}

func (s *Source) DeleteGenerated(ctx context.Context, env core.EnvID) error {
	unlock, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return s.store.DeleteSecrets(ctx, envScope(env), "")
}

func (s *Source) Named(ctx context.Context, name, component string) (string, error) {
	value, rawMeta, err := s.get(ctx, namedScope, name)
	if core.IsReason(err, core.ReasonNotFound) {
		return "", missing(component, "the named secret %s is not set", name)
	}
	if err != nil {
		return "", err
	}
	meta, err := decodeMeta(name, rawMeta)
	if err != nil {
		return "", err
	}
	if !slices.Contains(meta.Grants, component) {
		return "", missing(component, "the named secret %s is not granted to %s", name, component)
	}
	return value, nil
}

func missing(component, format string, args ...any) error {
	e := core.Errorf(core.ReasonSecretMissing, format, args...)
	e.Component = component
	return e
}

// NamedVersion is a keyed hash of the value, so setting the same value again
// does not redeploy its components.
func (s *Source) NamedVersion(ctx context.Context, name string) (string, error) {
	_, rawMeta, err := s.store.GetSecret(ctx, namedScope, name)
	if core.IsReason(err, core.ReasonNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	meta, err := decodeMeta(name, rawMeta)
	return meta.Version, err
}

func (s *Source) SetNamed(ctx context.Context, name, value string, grants []string, actor string) error {
	if !nameRE.MatchString(name) {
		return core.Errorf(core.ReasonInvalidRequest, "secret name %q must start with a letter or underscore and hold only letters, digits, and the characters _ . -", name)
	}
	if utf8.RuneCountInString(value) < MinLength {
		return core.Errorf(core.ReasonInvalidRequest, "the value of %s is shorter than %d characters, so it cannot be removed from logs safely", name, MinLength)
	}
	grants = slices.Compact(slices.Sorted(slices.Values(grants)))
	mac := hmac.New(sha256.New, s.versionKey)
	fmt.Fprintf(mac, "%s\x00%s", name, value)
	meta, err := json.Marshal(namedMeta{
		Grants: grants, Version: hex.EncodeToString(mac.Sum(nil)[:16]), UpdatedAt: time.Now(), UpdatedBy: actor,
	})
	if err != nil {
		return core.Wrap(core.ReasonInternal, err, "encode secret %s", name)
	}
	unlock, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return s.put(ctx, namedScope, name, value, meta)
}

// GrantNamed changes the grants alone, so nobody has to know the value for it.
func (s *Source) GrantNamed(ctx context.Context, name string, grants []string, actor string) error {
	unlock, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	sealed, rawMeta, err := s.store.GetSecret(ctx, namedScope, name)
	if err != nil {
		return err
	}
	meta, err := decodeMeta(name, rawMeta)
	if err != nil {
		return err
	}
	meta.Grants, meta.UpdatedAt, meta.UpdatedBy = slices.Compact(slices.Sorted(slices.Values(grants))), time.Now(), actor
	if rawMeta, err = json.Marshal(meta); err != nil {
		return core.Wrap(core.ReasonInternal, err, "encode secret %s", name)
	}
	return s.store.PutSecret(ctx, namedScope, name, sealed, rawMeta)
}

// ListNamed returns them in order of their names.
func (s *Source) ListNamed(ctx context.Context) ([]core.SecretInfo, error) {
	all, err := s.store.ListSecrets(ctx, namedScope)
	if err != nil {
		return nil, err
	}
	out := []core.SecretInfo{}
	for name, rawMeta := range all {
		meta, err := decodeMeta(name, rawMeta)
		if err != nil {
			return nil, err
		}
		out = append(out, core.SecretInfo{Name: name, Grants: meta.Grants, UpdatedAt: meta.UpdatedAt, UpdatedBy: meta.UpdatedBy})
	}
	slices.SortFunc(out, func(a, b core.SecretInfo) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}

func (s *Source) DeleteNamed(ctx context.Context, name string) error {
	if name == "" { // the store would delete the whole scope
		return core.Errorf(core.ReasonInvalidRequest, "a secret name is required")
	}
	return s.store.DeleteSecrets(ctx, namedScope, name)
}

func (s *Source) acquire(ctx context.Context) (unlock func(), err error) {
	select {
	case s.lock <- struct{}{}:
		return func() { <-s.lock }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func envScope(env core.EnvID) string { return "env/" + string(env) }

// associated binds a ciphertext to its row, so a value moved to another
// environment or name does not decrypt. Neither part can contain a NUL.
func associated(scope, name string) []byte { return []byte(scope + "\x00" + name) }

// put expects the lock, because it draws a nonce.
func (s *Source) put(ctx context.Context, scope, name, value string, meta []byte) error {
	sealed := make([]byte, 1+s.aead.NonceSize(), 1+s.aead.NonceSize()+len(value)+s.aead.Overhead())
	sealed[0] = formatVersion
	nonce := sealed[1:]
	if _, err := io.ReadFull(s.rand, nonce); err != nil {
		return core.Wrap(core.ReasonInternal, err, "draw a nonce for the secret %s", name)
	}
	return s.store.PutSecret(ctx, scope, name, s.aead.Seal(sealed, nonce, []byte(value), associated(scope, name)), meta)
}

func (s *Source) get(ctx context.Context, scope, name string) (value string, meta []byte, err error) {
	sealed, meta, err := s.store.GetSecret(ctx, scope, name)
	if err != nil {
		return "", nil, err
	}
	n := s.aead.NonceSize()
	if len(sealed) < 1+n || sealed[0] != formatVersion {
		return "", nil, core.Errorf(core.ReasonInternal, "the stored secret %s has an unknown format", name)
	}
	plain, err := s.aead.Open(nil, sealed[1:1+n], sealed[1+n:], associated(scope, name))
	if err != nil {
		return "", nil, core.Wrap(core.ReasonInternal, errors.New("authentication failed"),
			"the stored secret %s does not decrypt; the key file does not belong to this database, or the row was changed", name)
	}
	return string(plain), meta, nil
}

func decodeMeta(name string, raw []byte) (m namedMeta, err error) {
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, core.Wrap(core.ReasonInternal, err, "read the grants of secret %s", name)
	}
	return m, nil
}

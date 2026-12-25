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
	"strings"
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
	aeads      []cipher.AEAD // the first one seals, all of them open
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

// New panics unless each key has the 32 bytes that LoadKeys returns. Values are
// written with key and can also be read with the earlier ones. rand must be
// crypto/rand.Reader outside of tests; it supplies values and nonces.
func New(s core.Store, key []byte, rand io.Reader, earlier ...[]byte) *Source {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("bento named secret version"))
	return &Source{store: s, aeads: ciphers(append([][]byte{key}, earlier...)), versionKey: mac.Sum(nil), rand: rand, lock: make(chan struct{}, 1)}
}

func ciphers(keys [][]byte) []cipher.AEAD {
	var out []cipher.AEAD
	for _, key := range keys {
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
		out = append(out, aead)
	}
	return out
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

// below cuts a prefix that ends with a slash. Any other one is a whole name, so
// that login/1 does not take login/10 along.
func below(name, prefix string) (rest string, ok bool) {
	if strings.HasSuffix(prefix, "/") {
		return strings.CutPrefix(name, prefix)
	}
	return "", name == prefix
}

func (s *Source) CopyGenerated(ctx context.Context, from core.EnvID, fromPrefix string, to core.EnvID, toPrefix string) error {
	unlock, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	old, err := s.store.ListSecrets(ctx, envScope(to))
	if err != nil {
		return err
	}
	for name := range old {
		if _, ok := below(name, toPrefix); ok {
			if err := s.store.DeleteSecrets(ctx, envScope(to), name); err != nil {
				return err
			}
		}
	}
	names, err := s.store.ListSecrets(ctx, envScope(from))
	if err != nil {
		return err
	}
	for name := range names {
		rest, ok := below(name, fromPrefix)
		if !ok {
			continue
		}
		value, _, err := s.get(ctx, envScope(from), name)
		if err != nil {
			return err
		}
		if err := s.put(ctx, envScope(to), toPrefix+rest, value, nil); err != nil {
			return err
		}
	}
	return nil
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
	sealed, err := seal(s.aeads[0], s.rand, scope, name, []byte(value))
	if err != nil {
		return err
	}
	return s.store.PutSecret(ctx, scope, name, sealed, meta)
}

func seal(aead cipher.AEAD, rand io.Reader, scope, name string, value []byte) ([]byte, error) {
	sealed := make([]byte, 1+aead.NonceSize(), 1+aead.NonceSize()+len(value)+aead.Overhead())
	sealed[0] = formatVersion
	nonce := sealed[1:]
	if _, err := io.ReadFull(rand, nonce); err != nil {
		return nil, core.Wrap(core.ReasonInternal, err, "draw a nonce for the secret %s", name)
	}
	return aead.Seal(sealed, nonce, value, associated(scope, name)), nil
}

func open(aeads []cipher.AEAD, scope, name string, sealed []byte) ([]byte, error) {
	n := aeads[0].NonceSize()
	if len(sealed) < 1+n || sealed[0] != formatVersion {
		return nil, core.Errorf(core.ReasonInternal, "the stored secret %s has an unknown format", name)
	}
	for _, aead := range aeads {
		if plain, err := aead.Open(nil, sealed[1:1+n], sealed[1+n:], associated(scope, name)); err == nil {
			return plain, nil
		}
	}
	return nil, core.Wrap(core.ReasonInternal, errors.New("authentication failed"),
		"the stored secret %s does not decrypt; the key file does not belong to this database, or the row was changed", name)
}

// Rows is the part of the store that sees every encrypted value. It replaces all
// of them in one transaction, or none when fn fails.
type Rows interface {
	RewriteSecrets(ctx context.Context, fn func(scope, name string, ciphertext []byte) ([]byte, error)) (int, error)
}

// Reseal encrypts every stored value with the first key and returns their number.
// Each of the keys may read them. Nobody else may use the store meanwhile.
func Reseal(ctx context.Context, rows Rows, keys [][]byte, rand io.Reader) (int, error) {
	aeads := ciphers(keys)
	return rows.RewriteSecrets(ctx, func(scope, name string, sealed []byte) ([]byte, error) {
		plain, err := open(aeads, scope, name, sealed)
		if err != nil {
			return nil, err
		}
		return seal(aeads[0], rand, scope, name, plain)
	})
}

var errStop = errors.New("nothing is to be written")

// Fits fails when the store holds secrets and the keys read none of them. A
// single unreadable value is no sign of a wrong key.
func Fits(ctx context.Context, rows Rows, keys [][]byte) error {
	aeads := ciphers(keys)
	var some, readable bool
	_, err := rows.RewriteSecrets(ctx, func(scope, name string, sealed []byte) ([]byte, error) {
		some = true
		if _, err := open(aeads, scope, name, sealed); err == nil {
			readable = true
			return nil, errStop
		}
		return sealed, nil
	})
	if err != nil && !readable {
		return err
	}
	if some && !readable {
		return errors.New("the key file does not belong to this database: its secrets were written with another key. Add that key to the key file as a second line")
	}
	return nil
}

func (s *Source) get(ctx context.Context, scope, name string) (value string, meta []byte, err error) {
	sealed, meta, err := s.store.GetSecret(ctx, scope, name)
	if err != nil {
		return "", nil, err
	}
	plain, err := open(s.aeads, scope, name, sealed)
	if err != nil {
		return "", nil, err
	}
	return string(plain), meta, nil
}

func decodeMeta(name string, raw []byte) (m namedMeta, err error) {
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, core.Wrap(core.ReasonInternal, err, "read the grants of secret %s", name)
	}
	return m, nil
}

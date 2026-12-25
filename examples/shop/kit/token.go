package kit

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// What a token is good for. Services accept internal tokens only.
const (
	UseInternal = "internal" // from the authentication service to services
	UseSession  = "session"  // in the browser's cookie on an environment's hostname, which branch code reads
	UseSignIn   = "sign-in"  // in the browser's cookie on the sign-in page's own hostname, which nobody else sees
	UseTicket   = "ticket"   // carries a sign-in to another host once
	UseTest     = "test"     // for test jobs and agents, in place of a session
)

type Claims struct {
	ID          string   `json:"jti"`
	Issuer      string   `json:"iss"`
	Use         string   `json:"use"`
	Email       string   `json:"sub"`
	Name        string   `json:"name"`
	Roles       []string `json:"roles"`
	Workspace   string   `json:"workspace"`
	Environment string   `json:"env,omitempty"` // which environment the request came from
	Audience    string   `json:"aud,omitempty"` // of a ticket: the address it was issued for
	IssuedAt    int64    `json:"iat"`
	Expires     int64    `json:"exp"`
}

type header struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
	Kid string `json:"kid"`
}

var b64 = base64.RawURLEncoding

// KeyID names a public key by its content.
func KeyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return b64.EncodeToString(sum[:6])
}

// Sign writes a JSON Web Token with an Ed25519 signature.
func Sign(key ed25519.PrivateKey, c Claims) string {
	h, _ := json.Marshal(header{"EdDSA", "JWT", KeyID(key.Public().(ed25519.PublicKey))})
	body, _ := json.Marshal(c)
	text := b64.EncodeToString(h) + "." + b64.EncodeToString(body)
	return text + "." + b64.EncodeToString(ed25519.Sign(key, []byte(text)))
}

// Verify checks signature, expiry and use.
func Verify(token, use string, key func(kid string) (ed25519.PublicKey, error)) (Claims, error) {
	var c Claims
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return c, errors.New("not a token")
	}
	var h header
	if err := decode(parts[0], &h); err != nil || h.Alg != "EdDSA" {
		return c, errors.New("not signed with EdDSA")
	}
	pub, err := key(h.Kid)
	if err != nil {
		return c, err
	}
	sig, err := b64.DecodeString(parts[2])
	if err != nil || !ed25519.Verify(pub, []byte(parts[0]+"."+parts[1]), sig) {
		return c, errors.New("the signature is not valid")
	}
	if err := decode(parts[1], &c); err != nil {
		return c, err
	}
	if time.Now().Unix() >= c.Expires {
		return c, errors.New("the token has expired")
	}
	if c.Use != use {
		return c, fmt.Errorf("the token is for %q, not %q", c.Use, use)
	}
	return c, nil
}

func decode(part string, v any) error {
	raw, err := b64.DecodeString(part)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

// Keys is a JSON Web Key Set.
type Keys struct {
	Keys []Key `json:"keys"`
}

type Key struct {
	Type  string `json:"kty"`
	Curve string `json:"crv"`
	Alg   string `json:"alg"`
	Use   string `json:"use"`
	ID    string `json:"kid"`
	X     string `json:"x"`
}

func PublicKeys(pub ed25519.PublicKey) Keys {
	return Keys{[]Key{{"OKP", "Ed25519", "EdDSA", "sig", KeyID(pub), b64.EncodeToString(pub)}}}
}

// Verifier checks internal tokens against the keys the authentication service
// publishes. An unknown key ID makes it fetch them again, so a new key needs no restart.
type Verifier struct {
	URL string // of the key set

	mu   sync.Mutex
	keys map[string]ed25519.PublicKey
	last time.Time
	err  error // of the last fetch
}

// ErrNoKeys means that nothing can be said about a token.
var ErrNoKeys = errors.New("fetch the signing keys")

func (v *Verifier) Verify(ctx context.Context, token string) (Claims, error) {
	return Verify(token, UseInternal, func(kid string) (ed25519.PublicKey, error) { return v.key(ctx, kid) })
}

func (v *Verifier) key(ctx context.Context, kid string) (ed25519.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if k, ok := v.keys[kid]; ok {
		return k, nil
	}
	if time.Since(v.last) >= time.Second { // tokens with made-up key IDs must not cause a flood
		v.last, v.err = time.Now(), v.fetch(ctx)
	}
	if v.err != nil {
		return nil, v.err
	}
	if k, ok := v.keys[kid]; ok {
		return k, nil
	}
	return nil, errors.New("the signing key is not known")
}

func (v *Verifier) fetch(ctx context.Context) error {
	// Every request of the next second depends on the result, not only this one.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var set Keys
	if err := GetJSON(ctx, v.URL, &set); err != nil {
		return fmt.Errorf("%w: %w", ErrNoKeys, err)
	}
	v.keys = map[string]ed25519.PublicKey{}
	for _, k := range set.Keys {
		if x, err := b64.DecodeString(k.X); err == nil && len(x) == ed25519.PublicKeySize {
			v.keys[k.ID] = x
		}
	}
	return nil
}

// GetJSON fetches a document. Any status but 200 is an error.
func GetJSON(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return &StatusError{url, res.StatusCode}
	}
	return json.NewDecoder(res.Body).Decode(out)
}

type StatusError struct {
	URL    string
	Status int
}

func (e *StatusError) Error() string { return fmt.Sprintf("%s answered %d", e.URL, e.Status) }

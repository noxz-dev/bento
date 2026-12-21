package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"bento/internal/core"
)

// TokenPrefix marks every credential Bento issues. A token without it is never
// accepted, so the edge proxy can recognise and strip Bento's tokens by looking
// at them.
const TokenPrefix = "bento_"

// Purposes of core.Token this package writes. "agent", "pipeline", "runner" and
// "join" tokens are written by the control service.
const (
	PurposeLogin      = "login"
	PurposeSession    = "session"
	purposeEnvSession = "env-session"
	purposeEnvCode    = "env-code"
	purposeLoginCode  = "login-code"
)

// TokenStore is the part of core.Store that holds tokens.
type TokenStore interface {
	SaveToken(ctx context.Context, t core.Token) error
	TokenByHash(ctx context.Context, hash string) (core.Token, error)
	Tokens(ctx context.Context) ([]core.Token, error)
	DeleteToken(ctx context.Context, id string) error
}

// HashToken is the form in which every token is stored: hex SHA-256.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// NewSecret draws a token. The control service uses it for the tokens it creates.
func NewSecret(r io.Reader) (string, error) {
	s, err := randomString(r)
	return TokenPrefix + s, err
}

func randomString(r io.Reader) (string, error) {
	var b [32]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return "", core.Wrap(core.ReasonInternal, err, "draw a random token")
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

const pruneEvery = time.Hour

// Tokens issues and checks opaque tokens.
type Tokens struct {
	store TokenStore
	rand  io.Reader

	mu     sync.Mutex // makes redeeming a one-time token atomic in this process, the only one that does it
	pruned time.Time
}

func NewTokens(store TokenStore, rand io.Reader) *Tokens {
	return &Tokens{store: store, rand: rand}
}

// bound ties a secret to a context, such as one hostname, by making the context
// part of what is hashed. Presented anywhere else, the secret does not exist.
func bound(secret string, bind []string) string {
	return HashToken(strings.Join(append([]string{secret}, bind...), "\x00"))
}

func (t *Tokens) issue(ctx context.Context, id core.Identity, purpose string, ttl time.Duration, oneTime bool, bind ...string) (string, core.Token, error) {
	t.prune(ctx)
	secret, err := NewSecret(t.rand)
	if err != nil {
		return "", core.Token{}, err
	}
	tokenID, err := randomString(t.rand)
	if err != nil {
		return "", core.Token{}, err
	}
	now := time.Now()
	expires := now.Add(ttl)
	tok := core.Token{ID: tokenID[:12], Hash: bound(secret, bind), Identity: id, Purpose: purpose, OneTime: oneTime, CreatedAt: now, ExpiresAt: &expires}
	if err := t.store.SaveToken(ctx, tok); err != nil {
		return "", core.Token{}, err
	}
	return secret, tok, nil
}

func (t *Tokens) find(ctx context.Context, secret string, purposes []string, bind ...string) (core.Token, bool, error) {
	if !strings.HasPrefix(secret, TokenPrefix) {
		return core.Token{}, false, nil
	}
	tok, err := t.store.TokenByHash(ctx, bound(secret, bind))
	if core.IsReason(err, core.ReasonNotFound) {
		return core.Token{}, false, nil
	}
	if err != nil {
		return core.Token{}, false, err
	}
	if !slices.Contains(purposes, tok.Purpose) || expired(tok, time.Now()) {
		return core.Token{}, false, nil
	}
	return tok, true, nil
}

func (t *Tokens) redeem(ctx context.Context, secret, purpose string, bind ...string) (core.Token, bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	tok, ok, err := t.find(ctx, secret, []string{purpose}, bind...)
	if err != nil || !ok {
		return core.Token{}, false, err
	}
	switch err := t.store.DeleteToken(ctx, tok.ID); {
	case core.IsReason(err, core.ReasonNotFound):
		return core.Token{}, false, nil
	case err != nil:
		return core.Token{}, false, err
	}
	return tok, true, nil
}

// Bearer identifies the caller of an API request. Runner, join and session
// tokens are refused here: each works in its own place only.
func (t *Tokens) Bearer(ctx context.Context, token string) (core.Identity, bool, error) {
	tok, ok, err := t.find(ctx, token, []string{PurposeLogin, string(core.IdentityAgent), string(core.IdentityPipeline)})
	if err != nil || !ok {
		return core.Identity{}, false, err
	}
	id := tok.Identity
	if id.Kind != core.IdentityUser {
		id.Admin = false
	}
	return id, true, nil
}

// Runner identifies a host by its token.
func (t *Tokens) Runner(ctx context.Context, token string) (core.Identity, error) {
	tok, ok, err := t.find(ctx, token, []string{string(core.IdentityRunner)})
	if err != nil {
		return core.Identity{}, err
	}
	if !ok || tok.Identity.Kind != core.IdentityRunner {
		return core.Identity{}, core.Errorf(core.ReasonUnauthorized, "the host token is not valid")
	}
	return tok.Identity, nil
}

func expired(t core.Token, now time.Time) bool {
	return t.ExpiresAt != nil && !now.Before(*t.ExpiresAt)
}

// prune deletes expired tokens now and then; a failure only delays it.
func (t *Tokens) prune(ctx context.Context) {
	now := time.Now()
	t.mu.Lock()
	due := now.Sub(t.pruned) >= pruneEvery
	if due {
		t.pruned = now
	}
	t.mu.Unlock()
	if !due {
		return
	}
	_ = t.deleteWhere(ctx, func(tok core.Token) bool { return expired(tok, now) })
}

func (t *Tokens) deleteWhere(ctx context.Context, match func(core.Token) bool) error {
	all, err := t.store.Tokens(ctx)
	if err != nil {
		return err
	}
	for _, tok := range all {
		if !match(tok) {
			continue
		}
		if err := t.store.DeleteToken(ctx, tok.ID); err != nil && !core.IsReason(err, core.ReasonNotFound) {
			return err
		}
	}
	return nil
}

package auth

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"bento/internal/config"
	"bento/internal/core"
)

// PeopleStore is the part of core.Store that knows who may sign in.
type PeopleStore interface {
	User(ctx context.Context, id string) (core.User, error)
	UpdateUser(ctx context.Context, id string, fn func(u *core.User, exists bool) error) (core.User, error)
	TouchUser(ctx context.Context, id string, at time.Time) error
	KV(ctx context.Context, key string) ([]byte, bool, error)
}

type Store interface {
	TokenStore
	PeopleStore
}

const (
	// invitedOnlyKey holds "true" when a sign-in provider's people need an invitation.
	invitedOnlyKey = "invited-only"
	adoptedKey     = "users-adopted"

	seenEvery = 10 * time.Minute // how exact "last seen" is
)

type kv interface {
	KV(ctx context.Context, key string) ([]byte, bool, error)
	SetKV(ctx context.Context, key string, v []byte) error
}

// InvitedOnly says whether people need a record before they can sign in through a
// provider. Without a provider they always do.
func InvitedOnly(ctx context.Context, store interface {
	KV(ctx context.Context, key string) ([]byte, bool, error)
}) (bool, error) {
	raw, ok, err := store.KV(ctx, invitedOnlyKey)
	return ok && string(raw) == "true", err
}

func SetInvitedOnly(ctx context.Context, store kv, on bool) error {
	raw, _ := json.Marshal(on)
	return store.SetKV(ctx, invitedOnlyKey, raw)
}

// FixedAdmin reports whether the config itself names the person as an admin.
func FixedAdmin(cfg *config.Config, id string) bool {
	return slices.ContainsFunc(cfg.Auth.Admins, func(a string) bool { return strings.EqualFold(strings.TrimSpace(a), id) })
}

// AdoptPeople makes a record for everybody who holds a session or login from a
// version of Bento that kept no records. It does so once.
func AdoptPeople(ctx context.Context, cfg *config.Config, store core.Store) error {
	if _, done, err := store.KV(ctx, adoptedKey); err != nil || done {
		return err
	}
	tokens, err := store.Tokens(ctx)
	if err != nil {
		return err
	}
	for _, t := range tokens {
		if t.Identity.Kind != core.IdentityUser || !slices.Contains([]string{PurposeSession, PurposeLogin}, t.Purpose) || expired(t, time.Now()) {
			continue
		}
		_, err := store.UpdateUser(ctx, strings.ToLower(t.Identity.ID), func(u *core.User, exists bool) error {
			if !exists {
				*u = core.User{Name: t.Identity.Name, Role: core.RoleUser, CreatedAt: t.CreatedAt, CreatedBy: "sign-in"}
			}
			if t.Identity.Admin && provided(cfg) {
				u.ProviderAdmin = true
			} else if t.Identity.Admin {
				u.Role = core.RoleAdmin
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return store.SetKV(ctx, adoptedKey, []byte("true"))
}

func provided(cfg *config.Config) bool { return cfg.Auth.Kind == "oidc" || cfg.Auth.Kind == "shared" }

// present turns the identity a token was issued for into what the person may do
// now. ok is false for somebody who was removed or blocked meanwhile, and for the
// agents such a person answers for.
func (s *Service) present(ctx context.Context, id core.Identity) (core.Identity, bool, error) {
	switch id.Kind {
	case core.IdentityAgent:
		person := strings.ToLower(id.Responsible)
		if person == "" || FixedAdmin(s.cfg, person) {
			return id, true, nil
		}
		u, err := s.people.User(ctx, person)
		if core.IsReason(err, core.ReasonNotFound) { // an admin may name somebody who never signed in
			return id, true, nil
		}
		return id, err == nil && !u.Blocked, err
	case core.IdentityUser:
	default:
		return id, true, nil
	}
	u, err := s.people.User(ctx, strings.ToLower(id.ID))
	if core.IsReason(err, core.ReasonNotFound) {
		return core.Identity{}, false, nil
	}
	if err != nil {
		return core.Identity{}, false, err
	}
	fixed := FixedAdmin(s.cfg, id.ID)
	if u.Blocked && !fixed {
		return core.Identity{}, false, nil
	}
	if now := time.Now(); now.Sub(u.LastSeen) > seenEvery {
		if err := s.people.TouchUser(ctx, u.ID, now); err != nil {
			s.log.WarnContext(ctx, "note that a person was here", "error", err)
		}
	}
	id.Name, id.Admin = cmp.Or(u.Name, id.Name), fixed || u.Admin()
	return id, true, nil
}

// find is Tokens.find for the tokens of people and agents, with present rights.
func (s *Service) find(ctx context.Context, secret string, purposes []string, bind ...string) (core.Token, bool, error) {
	tok, ok, err := s.Tokens.find(ctx, secret, purposes, bind...)
	if err != nil || !ok {
		return core.Token{}, false, err
	}
	tok.Identity, ok, err = s.present(ctx, tok.Identity)
	if err != nil || !ok {
		return core.Token{}, false, err
	}
	return tok, true, nil
}

// admit lets in somebody whom a sign-in provider confirmed, and keeps a record.
func (s *Service) admit(ctx context.Context, id core.Identity) (core.Identity, error) {
	invited, err := InvitedOnly(ctx, s.people)
	if err != nil {
		return core.Identity{}, err
	}
	fixed := FixedAdmin(s.cfg, id.ID)
	_, err = s.people.UpdateUser(ctx, id.ID, func(u *core.User, exists bool) error {
		switch {
		case exists && u.Blocked && !fixed:
			return core.Errorf(core.ReasonForbidden, "an admin of Bento has blocked %s", id.ID)
		case !exists && invited && !id.Admin:
			return core.Errorf(core.ReasonForbidden, "%s is not on the list of people who may use Bento; ask an admin for an invitation", id.ID)
		case !exists:
			*u = core.User{Role: core.RoleUser, CreatedAt: time.Now(), CreatedBy: "sign-in"}
		}
		before := *u
		u.Name = cmp.Or(id.Name, u.Name)
		u.ProviderAdmin = id.Admin && !fixed
		if exists && *u == before {
			return core.ErrNoChange
		}
		return nil
	})
	if err != nil {
		return core.Identity{}, err
	}
	now, _, err := s.present(ctx, id)
	return now, err
}

// allowed is the check for somebody the platform's shared service vouches for on
// an environment's hostname. It keeps no record: nobody signed in to Bento.
func (s *Service) allowed(ctx context.Context, id core.Identity) (core.Identity, bool, error) {
	u, err := s.people.User(ctx, id.ID)
	if core.IsReason(err, core.ReasonNotFound) {
		invited, err := InvitedOnly(ctx, s.people)
		return id, err == nil && (id.Admin || !invited), err
	}
	if err != nil {
		return id, false, err
	}
	id.Admin = id.Admin || u.Admin()
	return id, !u.Blocked || FixedAdmin(s.cfg, id.ID), nil
}

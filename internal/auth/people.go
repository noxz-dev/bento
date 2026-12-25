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

	seenEvery = 10 * time.Minute // how exact "last seen" is
)

// InvitedOnly says whether people need a record before they can sign in through a
// provider. Without a provider they always do.
func InvitedOnly(ctx context.Context, store interface {
	KV(ctx context.Context, key string) ([]byte, bool, error)
}) (bool, error) {
	raw, ok, err := store.KV(ctx, invitedOnlyKey)
	return ok && string(raw) == "true", err
}

func SetInvitedOnly(ctx context.Context, store interface {
	SetKV(ctx context.Context, key string, v []byte) error
}, on bool) error {
	raw, _ := json.Marshal(on)
	return store.SetKV(ctx, invitedOnlyKey, raw)
}

// FixedAdmin reports whether the config itself names the person as an admin.
func FixedAdmin(cfg *config.Config, id string) bool {
	return slices.ContainsFunc(cfg.Auth.Admins, func(a string) bool { return strings.EqualFold(strings.TrimSpace(a), id) })
}

// IsAdmin counts the role of the record, the config, and what the provider said
// while one signs people in.
func IsAdmin(cfg *config.Config, u core.User) bool {
	return u.Role == core.RoleAdmin || FixedAdmin(cfg, u.ID) || cfg.Auth.Provided() && u.ProviderAdmin
}

// present turns the identity a token was issued for into what the person may do
// now. ok is false for somebody who was removed or blocked meanwhile, and for the
// agents of a blocked person. Removing a person deletes the tokens of the agents.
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
	if u.Blocked && !FixedAdmin(s.cfg, id.ID) {
		return core.Identity{}, false, nil
	}
	if now := time.Now(); now.Sub(u.LastSeen) > seenEvery {
		if err := s.people.TouchUser(ctx, u.ID, now); err != nil {
			s.log.WarnContext(ctx, "note that a person was here", "error", err)
		}
	}
	id.Name, id.Admin = cmp.Or(u.Name, id.Name), IsAdmin(s.cfg, u)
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
	id.Admin = id.Admin || IsAdmin(s.cfg, u)
	return id, !u.Blocked || FixedAdmin(s.cfg, id.ID), nil
}

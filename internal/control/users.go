package control

import (
	"cmp"
	"context"
	"encoding/hex"
	"io"
	"net/mail"
	"slices"
	"strings"
	"time"

	"bento/internal/auth"
	"bento/internal/core"
	"bento/internal/urls"
)

// passwordSignIn: no provider signs people in, so Bento has to.
func (s *Service) passwordSignIn() bool {
	return !slices.Contains([]string{"oidc", "shared"}, s.Config().Auth.Kind)
}

func (s *Service) Users(ctx context.Context, actor core.Identity) (core.UsersView, error) {
	if err := admin(actor); err != nil {
		return core.UsersView{}, err
	}
	records, err := s.Store.Users(ctx)
	if err != nil {
		return core.UsersView{}, err
	}
	for _, mail := range s.Config().Auth.Admins { // who the config names, and has not been here
		id := strings.ToLower(strings.TrimSpace(mail))
		if id != "" && !slices.ContainsFunc(records, func(u core.User) bool { return u.ID == id }) {
			records = append(records, core.User{ID: id, Role: core.RoleAdmin, CreatedBy: "config"})
		}
	}
	out := core.UsersView{Users: []core.UserInfo{}, SignIn: s.Config().Auth.Kind}
	if s.passwordSignIn() {
		out.SignIn, out.InvitedOnly = "admin-link", true
	} else if out.InvitedOnly, err = auth.InvitedOnly(ctx, s.Store); err != nil {
		return core.UsersView{}, err
	}
	tokens, err := s.Store.Tokens(ctx)
	if err != nil {
		return core.UsersView{}, err
	}
	envs, err := s.Store.Environments(ctx, false)
	if err != nil {
		return core.UsersView{}, err
	}
	for _, u := range records {
		out.Users = append(out.Users, s.userInfo(u, tokens, envs))
	}
	slices.SortFunc(out.Users, func(a, b core.UserInfo) int { return cmp.Compare(a.ID, b.ID) })
	return out, nil
}

func (s *Service) userInfo(u core.User, tokens []core.Token, envs []core.Environment) core.UserInfo {
	fixed := auth.FixedAdmin(s.Config(), u.ID)
	info := core.UserInfo{User: u, Fixed: fixed, Admin: fixed || u.Admin(), HasPassword: u.Password != ""}
	if !u.LastSeen.IsZero() {
		info.LastSeen = &u.LastSeen
	}
	now, id := time.Now(), person(u.ID)
	agents := map[string]bool{}
	for _, t := range tokens {
		if t.ExpiresAt != nil && !t.ExpiresAt.After(now) {
			continue
		}
		switch {
		case t.Purpose == auth.PurposeInvite && t.Identity.Same(id):
			info.InvitedUntil = t.ExpiresAt
		case t.Identity.Kind == core.IdentityAgent && strings.EqualFold(t.Identity.Responsible, u.ID):
			agents[t.Identity.ID] = true
		}
	}
	info.Agents = len(agents)
	for _, e := range envs {
		if alive(e) && slices.ContainsFunc(e.Owners, id.Same) {
			info.Environments++
		}
	}
	return info
}

func person(id string) core.Identity { return core.Identity{Kind: core.IdentityUser, ID: id} }

// describeUser is the view of one person after a change.
func (s *Service) describeUser(ctx context.Context, actor core.Identity, id string) (core.UserInfo, error) {
	all, err := s.Users(ctx, actor)
	if err != nil {
		return core.UserInfo{}, err
	}
	for _, u := range all.Users {
		if u.ID == id {
			return u, nil
		}
	}
	return core.UserInfo{}, core.Errorf(core.ReasonNotFound, "there is no user %s", id)
}

func validRole(r core.UserRole) error {
	if r != core.RoleAdmin && r != core.RoleUser {
		return invalid("the role is %q; use admin or member", r)
	}
	return nil
}

func (s *Service) InviteUser(ctx context.Context, actor core.Identity, req core.InviteRequest) (core.Invitation, error) {
	if err := s.adminWork(actor); err != nil {
		return core.Invitation{}, err
	}
	id := strings.ToLower(strings.TrimSpace(req.Email))
	if at, err := mail.ParseAddress(id); err != nil || at.Address != id || len(id) > 254 {
		return core.Invitation{}, invalid("%q is not an e-mail address", req.Email)
	}
	role := cmp.Or(req.Role, core.RoleUser)
	if err := validRole(role); err != nil {
		return core.Invitation{}, err
	}
	_, err := s.Store.UpdateUser(ctx, id, func(u *core.User, exists bool) error {
		if exists {
			return core.Errorf(core.ReasonConflict, "%s has an account already", id)
		}
		*u = core.User{Name: strings.TrimSpace(req.Name), Role: role, CreatedAt: time.Now(), CreatedBy: actor.String()}
		return nil
	})
	if err != nil {
		return core.Invitation{}, err
	}
	if err := s.note(ctx, actor, "Added %s as %s", id, role); err != nil {
		return core.Invitation{}, err
	}
	return s.invitation(ctx, actor, id)
}

// UserLink makes a new link to choose a password and ends the ones before. The
// present password works until somebody uses the link.
func (s *Service) UserLink(ctx context.Context, actor core.Identity, id string) (core.Invitation, error) {
	if err := s.adminWork(actor); err != nil {
		return core.Invitation{}, err
	}
	if !s.passwordSignIn() {
		return core.Invitation{}, invalid("people sign in through %s here, so Bento has no passwords", s.Config().Auth.Kind)
	}
	id = strings.ToLower(id)
	u, err := s.Store.User(ctx, id)
	if core.IsReason(err, core.ReasonNotFound) && auth.FixedAdmin(s.Config(), id) {
		u, err = s.Store.UpdateUser(ctx, id, func(u *core.User, exists bool) error {
			if !exists {
				*u = core.User{Role: core.RoleAdmin, CreatedAt: time.Now(), CreatedBy: "config"}
			}
			return nil
		})
	}
	if err != nil {
		return core.Invitation{}, err
	}
	if u.Blocked && !auth.FixedAdmin(s.Config(), id) {
		return core.Invitation{}, core.Errorf(core.ReasonConflict, "%s is blocked; unblock the account first", id)
	}
	if err := s.note(ctx, actor, "Made a link for %s to choose a password", id); err != nil {
		return core.Invitation{}, err
	}
	return s.invitation(ctx, actor, id)
}

func (s *Service) invitation(ctx context.Context, actor core.Identity, id string) (core.Invitation, error) {
	var out core.Invitation
	if s.passwordSignIn() {
		if err := s.dropTokens(ctx, func(t core.Token) bool { return t.Purpose == auth.PurposeInvite && t.Identity.Same(person(id)) }); err != nil {
			return out, err
		}
		secret, err := auth.NewSecret(s.Rand)
		if err != nil {
			return out, err
		}
		var key [8]byte
		if _, err := io.ReadFull(s.Rand, key[:]); err != nil {
			return out, core.Wrap(core.ReasonInternal, err, "draw an identifier")
		}
		now := time.Now()
		end := now.Add(auth.InviteTTL)
		err = s.Store.SaveToken(ctx, core.Token{ID: hex.EncodeToString(key[:]), Hash: auth.HashToken(secret), Identity: person(id),
			Purpose: auth.PurposeInvite, OneTime: true, CreatedAt: now, ExpiresAt: &end})
		if err != nil {
			return out, err
		}
		out.Link, out.ExpiresAt = urls.Control(s.Config())+"/auth/invite?token="+secret, &end
	}
	var err error
	out.User, err = s.describeUser(ctx, actor, id)
	return out, err
}

func (s *Service) dropTokens(ctx context.Context, match func(core.Token) bool) error {
	all, err := s.Store.Tokens(ctx)
	if err != nil {
		return err
	}
	for _, t := range all {
		if match(t) {
			if err := s.Store.DeleteToken(ctx, t.ID); err != nil && !core.IsReason(err, core.ReasonNotFound) {
				return err
			}
		}
	}
	return nil
}

// touchable refuses what would lock the caller out, and what the config undoes.
// Because nobody can take the admin role from themselves, one admin always stays.
func (s *Service) touchable(actor core.Identity, id, what string) error {
	if actor.Same(person(id)) {
		return core.Errorf(core.ReasonConflict, "you cannot %s yourself; ask another admin", what)
	}
	if auth.FixedAdmin(s.Config(), id) {
		return core.Errorf(core.ReasonConflict, "auth.admins in bento.yaml names %s; remove the entry there first", id)
	}
	return nil
}

func (s *Service) ChangeUser(ctx context.Context, actor core.Identity, id string, patch core.UserPatch) (core.UserInfo, error) {
	if err := s.adminWork(actor); err != nil {
		return core.UserInfo{}, err
	}
	id = strings.ToLower(id)
	if patch.Role != nil {
		if err := validRole(*patch.Role); err != nil {
			return core.UserInfo{}, err
		}
		if *patch.Role != core.RoleAdmin {
			if err := s.touchable(actor, id, "take the admin role from"); err != nil {
				return core.UserInfo{}, err
			}
		}
	}
	if patch.Blocked != nil && *patch.Blocked {
		if err := s.touchable(actor, id, "block"); err != nil {
			return core.UserInfo{}, err
		}
	}
	var did []string
	_, err := s.Store.UpdateUser(ctx, id, func(u *core.User, exists bool) error {
		if !exists {
			return core.Errorf(core.ReasonNotFound, "there is no user %s", id)
		}
		did = nil
		if patch.Role != nil && *patch.Role != u.Role {
			u.Role = *patch.Role
			did = append(did, "Made "+id+" "+map[core.UserRole]string{core.RoleAdmin: "an admin", core.RoleUser: "a member"}[u.Role])
		}
		if patch.Blocked != nil && *patch.Blocked != u.Blocked {
			u.Blocked = *patch.Blocked
			did = append(did, map[bool]string{true: "Blocked ", false: "Unblocked "}[u.Blocked]+id)
		}
		if patch.Name != nil && strings.TrimSpace(*patch.Name) != u.Name {
			u.Name = strings.TrimSpace(*patch.Name)
			did = append(did, "Renamed "+id)
		}
		if len(did) == 0 {
			return core.ErrNoChange
		}
		return nil
	})
	if err != nil {
		return core.UserInfo{}, err
	}
	if len(did) > 0 {
		if err := s.note(ctx, actor, "%s", strings.Join(did, "; ")); err != nil {
			return core.UserInfo{}, err
		}
	}
	return s.describeUser(ctx, actor, id)
}

// RemoveUser deletes the record, every session and the tokens of the person's
// agents. Environments stay, and other owners or an admin decide about them.
func (s *Service) RemoveUser(ctx context.Context, actor core.Identity, id string) error {
	if err := s.adminWork(actor); err != nil {
		return err
	}
	id = strings.ToLower(id)
	if err := s.touchable(actor, id, "remove"); err != nil {
		return err
	}
	if err := s.Store.DeleteUser(ctx, id); err != nil {
		return err
	}
	if err := s.dropTokens(ctx, func(t core.Token) bool { return auth.SignsIn(t, person(id)) || ownToken(t, person(id)) }); err != nil {
		return err
	}
	return s.note(ctx, actor, "Removed %s", id)
}

// SignOutUser ends the sessions and command line logins of a person. Everybody
// may do it for themselves.
func (s *Service) SignOutUser(ctx context.Context, actor core.Identity, id string) error {
	if err := s.changing(actor, false); err != nil {
		return err
	}
	id = strings.ToLower(id)
	if !actor.Same(person(id)) {
		if err := admin(actor); err != nil {
			return err
		}
	}
	if err := s.dropTokens(ctx, func(t core.Token) bool { return t.Purpose != auth.PurposeInvite && auth.SignsIn(t, person(id)) }); err != nil {
		return err
	}
	return s.note(ctx, actor, "Ended the sessions of %s", id)
}

func (s *Service) SetAccess(ctx context.Context, actor core.Identity, req core.AccessRequest) error {
	if err := s.adminWork(actor); err != nil {
		return err
	}
	if s.passwordSignIn() {
		return invalid("without a sign-in provider, only invited people can sign in")
	}
	if err := auth.SetInvitedOnly(ctx, s.Store, req.InvitedOnly); err != nil {
		return err
	}
	if req.InvitedOnly {
		return s.note(ctx, actor, "Only invited people may sign in")
	}
	return s.note(ctx, actor, "Everybody the sign-in provider accepts may sign in")
}

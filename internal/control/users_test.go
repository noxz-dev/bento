package control_test

import (
	"slices"
	"strings"
	"testing"

	"bento/internal/auth"
	"bento/internal/core"
)

func TestPeopleAreManaged(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		ctx := t.Context()
		if _, err := p.ops.Users(ctx, anna); !core.IsReason(err, core.ReasonForbidden) {
			t.Errorf("a member sees the list: %v", err)
		}
		if _, err := p.ops.InviteUser(ctx, root, core.InviteRequest{Email: "not an address"}); !core.IsReason(err, core.ReasonInvalidRequest) {
			t.Errorf("a bad address: %v", err)
		}
		inv := ok[core.Invitation](t)(p.ops.InviteUser(ctx, root, core.InviteRequest{Email: "New@Example.test", Name: "New"}))
		if !strings.Contains(inv.Link, "/auth/invite?token=bento_") || inv.User.ID != "new@example.test" || inv.User.Admin || inv.User.InvitedUntil == nil {
			t.Errorf("%+v", inv)
		}
		if _, err := p.ops.InviteUser(ctx, root, core.InviteRequest{Email: "new@example.test"}); !core.IsReason(err, core.ReasonConflict) {
			t.Errorf("invited twice: %v", err)
		}
		again := ok[core.Invitation](t)(p.ops.UserLink(ctx, root, "new@example.test"))
		tokens := ok[[]core.Token](t)(p.Store.Tokens(ctx))
		if n := len(slices.DeleteFunc(tokens, func(t core.Token) bool { return t.Purpose != auth.PurposeInvite })); n != 1 || again.Link == inv.Link {
			t.Errorf("%d open links", n)
		}

		admin, yes, member := core.RoleAdmin, true, core.RoleUser
		if u := ok[core.UserInfo](t)(p.ops.ChangeUser(ctx, root, "new@example.test", core.UserPatch{Role: &admin})); !u.Admin {
			t.Errorf("%+v", u)
		}
		if _, err := p.Store.UpdateUser(ctx, root.ID, func(u *core.User, _ bool) error { u.Role = core.RoleAdmin; return nil }); err != nil {
			t.Fatal(err)
		}
		for what, err := range map[string]error{
			"demote": second(p.ops.ChangeUser(ctx, root, root.ID, core.UserPatch{Role: &member})),
			"block":  second(p.ops.ChangeUser(ctx, root, root.ID, core.UserPatch{Blocked: &yes})),
			"remove": p.ops.RemoveUser(ctx, root, root.ID),
		} {
			if !core.IsReason(err, core.ReasonConflict) {
				t.Errorf("%s oneself: %v", what, err)
			}
		}

		someone := core.Identity{Kind: core.IdentityUser, ID: "new@example.test"}
		ok[core.TokenResponse](t)(p.ops.CreateToken(ctx, someone, core.TokenRequest{Kind: core.IdentityAgent, ID: "bot"}))
		if err := p.ops.SignOutUser(ctx, anna, someone.ID); !core.IsReason(err, core.ReasonForbidden) {
			t.Errorf("a member signs somebody else out: %v", err)
		}
		if err := p.ops.RemoveUser(ctx, root, someone.ID); err != nil {
			t.Fatal(err)
		}
		for _, tok := range ok[[]core.Token](t)(p.Store.Tokens(ctx)) {
			if tok.Identity.Same(someone) || tok.Identity.Responsible == someone.ID {
				t.Errorf("left behind: %+v", tok)
			}
		}
		if err := p.ops.SetAccess(ctx, root, core.AccessRequest{InvitedOnly: true}); !core.IsReason(err, core.ReasonInvalidRequest) {
			t.Errorf("without a provider: %v", err)
		}
	})
}

func second[T any](_ T, err error) error { return err }

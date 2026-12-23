package control_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"bento/internal/auth"
	"bento/internal/build"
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

func TestSystemSaysWhatNeedsAnAdmin(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		ctx := t.Context()
		time.Sleep(time.Second) // the host registers
		p.ops.Version = "0.2.0"
		if _, err := p.ops.System(ctx, anna); !core.IsReason(err, core.ReasonForbidden) {
			t.Errorf("a member: %v", err)
		}
		web := p.Cat.Components["web"]
		web.Config = map[string]string{"KEY": "{{ secret.payment-key }}"}
		p.Cat.Components["web"] = web
		p.ops.Files = func() core.FileState {
			return core.FileState{Path: "bento.yaml", Error: "line 3", Restart: []string{"listen"}}
		}
		view := ok[core.SystemView](t)(p.ops.System(ctx, root))
		kinds := map[string]bool{}
		for _, n := range view.Notices {
			kinds[n.Kind] = true
		}
		if !kinds["config"] || !kinds["restart"] || !kinds["secret"] || view.Version != "0.2.0" {
			t.Errorf("%+v", view)
		}

		hosts := ok[[]core.Host](t)(p.Store.Hosts(ctx))
		h := hosts[0]
		for _, c := range []struct {
			left time.Duration
			want string
		}{{80 * 24 * time.Hour, ""}, {5 * 24 * time.Hour, "warning"}, {-time.Hour, "error"}} {
			end, level := time.Now().Add(c.left), ""
			token := core.Token{ID: "h", Hash: "h", Purpose: "runner", Identity: core.Identity{Kind: core.IdentityRunner, ID: string(h.ID)}, ExpiresAt: &end}
			if err := p.Store.SaveToken(ctx, token); err != nil {
				t.Fatal(err)
			}
			for _, n := range ok[core.SystemView](t)(p.ops.System(ctx, root)).Notices {
				if n.Kind == "host-token" {
					level = n.Level
				}
			}
			if level != c.want {
				t.Errorf("a token that ends in %s: %q, want %q", c.left, level, c.want)
			}
		}
		var asked core.HostID
		p.ops.UpdateRunner = func(_ context.Context, id core.HostID) error { asked = id; return nil }
		for _, c := range []struct {
			build, arch string
			self, can   bool
		}{
			{"", "", false, false}, {build.ID(), build.Platform, true, false},
			{"other", build.Platform, true, true}, {"other", build.Platform, false, false}, {"other", "plan9/mips", true, false},
		} {
			h.Build, h.Arch, h.SelfUpdate, asked = c.build, c.arch, c.self, ""
			if err := p.Store.SaveHost(ctx, h); err != nil {
				t.Fatal(err)
			}
			err := p.ops.UpdateHost(ctx, root, h.ID)
			if (err == nil) != c.can || (asked == h.ID) != c.can {
				t.Errorf("%+v: %v, asked %q", c, err, asked)
			}
		}
	})
}

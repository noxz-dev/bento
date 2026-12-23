package cli

import (
	"fmt"
	"strconv"
	"strings"

	"bento/internal/core"
)

func (c *call) userList() error {
	if _, err := c.parse(0, 0); err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	view, err := cl.Users(c.ctx, nobody)
	if err != nil {
		return err
	}
	if c.json {
		c.printJSON(view)
		return nil
	}
	var rows [][]string
	for _, u := range view.Users {
		role := string(core.RoleUser)
		if u.Admin {
			role = string(core.RoleAdmin)
		}
		seen := "never"
		if u.LastSeen != nil {
			seen = since(*u.LastSeen)
		}
		rows = append(rows, []string{u.ID, orDash(u.Name), role, userState(u, view.SignIn), seen, strconv.Itoa(u.Environments)})
	}
	c.table([]string{"PERSON", "NAME", "ROLE", "STATE", "LAST SEEN", "ENVIRONMENTS"}, rows)
	if view.SignIn != "admin-link" {
		who := "Everybody whom the sign-in provider accepts may sign in. bento user access invited limits it to this list."
		if view.InvitedOnly {
			who = "Only the people on this list may sign in."
		}
		fmt.Fprintln(c.Err, who)
	}
	return nil
}

func userState(u core.UserInfo, signIn string) string {
	switch {
	case u.Blocked && !u.Fixed:
		return "blocked"
	case u.InvitedUntil != nil && !u.HasPassword:
		return "invited"
	case signIn == "admin-link" && !u.HasPassword:
		return "no password"
	}
	return "active"
}

func (c *call) userInvite() error {
	name := c.flags.String("name", "", "the person's `name`")
	admin := c.flags.Bool("admin", false, "the person manages Bento, too")
	args, err := c.parse(1, 1)
	if err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	req := core.InviteRequest{Email: args[0], Name: *name}
	if *admin {
		req.Role = core.RoleAdmin
	}
	return c.invitation(cl.InviteUser(c.ctx, nobody, req))
}

func (c *call) userLink() error {
	args, err := c.parse(1, 1)
	if err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	return c.invitation(cl.UserLink(c.ctx, nobody, args[0]))
}

// invitation prints the link alone to the standard output, so it can be piped.
func (c *call) invitation(inv core.Invitation, err error) error {
	if err != nil {
		return err
	}
	if c.json {
		c.printJSON(inv)
		return nil
	}
	if inv.Link == "" {
		c.say("%s can sign in now, through the sign-in provider.", inv.User.ID)
		return nil
	}
	fmt.Fprintf(c.Err, "Send this link to %s. It lets one person choose the password, once, and is valid %s.\n\n", inv.User.ID, validity(inv.ExpiresAt))
	c.say("%s", inv.Link)
	return nil
}

func (c *call) userRole() error {
	args, err := c.parse(2, 2)
	if err != nil {
		return err
	}
	role := core.UserRole(args[1])
	return c.changeUser(args[0], core.UserPatch{Role: &role}, "%s is now: %s.", args[0], role)
}

func (c *call) userBlock() error {
	return c.setBlocked(true, "%s is blocked. Sessions and agents of this person stop working now.")
}
func (c *call) userUnblock() error { return c.setBlocked(false, "%s may use Bento again.") }

func (c *call) setBlocked(blocked bool, say string) error {
	args, err := c.parse(1, 1)
	if err != nil {
		return err
	}
	return c.changeUser(args[0], core.UserPatch{Blocked: &blocked}, say, args[0])
}

func (c *call) changeUser(id string, patch core.UserPatch, say string, a ...any) error {
	cl, err := c.client()
	if err != nil {
		return err
	}
	_, err = cl.ChangeUser(c.ctx, nobody, id, patch)
	return c.done(err, say, a...)
}

func (c *call) userRemove() error {
	c.confirmFlag()
	args, err := c.parse(1, 1)
	if err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	if err := c.confirm("Remove " + args[0] + " with all sessions, logins and agents? The person's environments stay."); err != nil {
		return err
	}
	return c.done(cl.RemoveUser(c.ctx, nobody, args[0]), "%s is removed.", args[0])
}

func (c *call) userSignOut() error {
	args, err := c.parse(1, 1)
	if err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	return c.done(cl.SignOutUser(c.ctx, nobody, args[0]), "The sessions of %s are over.", args[0])
}

func (c *call) userAccess() error {
	args, err := c.parse(1, 1)
	if err != nil {
		return err
	}
	invited := strings.EqualFold(args[0], "invited")
	if !invited && !strings.EqualFold(args[0], "everyone") {
		return core.Errorf(core.ReasonInvalidRequest, "say invited or everyone")
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	say := "Everybody whom the sign-in provider accepts may sign in."
	if invited {
		say = "Only people on the list may sign in. Those who are signed in already stay."
	}
	return c.done(cl.SetAccess(c.ctx, nobody, core.AccessRequest{InvitedOnly: invited}), "%s", say)
}

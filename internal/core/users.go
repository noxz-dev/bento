package core

import "time"

type UserRole string

const (
	RoleAdmin UserRole = "admin"
	RoleUser  UserRole = "member"
)

// User is a person who may sign in. The record decides on every request what the
// person may do, so a change counts at once for sessions that are open already.
type User struct {
	ID   string   `json:"id"` // e-mail address in lower case; "admin" for the first one without an address
	Name string   `json:"name,omitempty"`
	Role UserRole `json:"role"`
	// ProviderAdmin is what the sign-in provider said at the last sign-in: the
	// person has auth.admin_role there.
	ProviderAdmin bool      `json:"provider_admin,omitempty"`
	Blocked       bool      `json:"blocked,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	CreatedBy     string    `json:"created_by,omitempty"`

	Password string    `json:"-"` // a hash with its parameters; empty for none
	LastSeen time.Time `json:"-"`
}

func (u User) Admin() bool { return u.Role == RoleAdmin || u.ProviderAdmin }

// UserInfo is a person as admins see one.
type UserInfo struct {
	User
	Admin bool `json:"admin"` // with everything counted: the role, the provider and the config
	// Fixed: auth.admins in bento.yaml names the person, so nothing here can take
	// the admin role away or lock the person out.
	Fixed        bool       `json:"fixed,omitempty"`
	HasPassword  bool       `json:"has_password,omitempty"`
	InvitedUntil *time.Time `json:"invited_until,omitempty"` // an open link to set a password
	LastSeen     *time.Time `json:"last_seen,omitempty"`
	Environments int        `json:"environments"`
	Agents       int        `json:"agents"`
}

type UsersView struct {
	Users []UserInfo `json:"users"`
	// SignIn is auth.kind of the config: "admin-link", "oidc" or "shared". Only the
	// first one has passwords.
	SignIn string `json:"sign_in"`
	// InvitedOnly: with a sign-in provider, only people on the list may enter.
	InvitedOnly bool `json:"invited_only"`
}

type InviteRequest struct {
	Email string   `json:"email"`
	Name  string   `json:"name,omitempty"`
	Role  UserRole `json:"role,omitempty"` // default member
}

// Invitation carries a link that lets a person choose a password, once. There is
// none when a provider signs people in.
type Invitation struct {
	User      UserInfo   `json:"user"`
	Link      string     `json:"link,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// UserPatch changes what is not nil.
type UserPatch struct {
	Name    *string   `json:"name,omitempty"`
	Role    *UserRole `json:"role,omitempty"`
	Blocked *bool     `json:"blocked,omitempty"`
}

type AccessRequest struct {
	InvitedOnly bool `json:"invited_only"`
}

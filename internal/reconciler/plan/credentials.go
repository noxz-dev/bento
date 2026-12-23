package plan

import (
	"context"
	"strconv"

	"bento/internal/core"
)

// Credentials names the generated secrets of an environment. Tenant passwords
// are replaced when the environment moves away from a lost host. The login that
// bootstrap wrote into the databases and the administrators of dedicated
// servers must survive that, so they live in a scope of their own.
type Credentials struct{ Secrets core.SecretSource }

func fixedScope(env core.EnvID) core.EnvID { return env + ".fixed" }

func (c Credentials) Tenant(ctx context.Context, env core.EnvID, dependency string) (string, error) {
	return c.Secrets.Generated(ctx, env, "tenant/"+dependency)
}

// Login is the administrator that bootstrap creates; a data reset gives a new one.
func (c Credentials) Login(ctx context.Context, e core.Environment) (*core.Login, error) {
	password, err := c.Secrets.Generated(ctx, fixedScope(e.ID), "login/"+strconv.Itoa(e.Applied.DataEpoch))
	if err != nil {
		return nil, err
	}
	return &core.Login{Username: LoginName, Password: password}, nil
}

// Value is a random value that the catalog asks for with {{ generated.NAME }}.
// It may protect stored data, so it lives exactly as long as the data does.
func (c Credentials) Value(ctx context.Context, e core.Environment, name string) (string, error) {
	return c.Secrets.Generated(ctx, fixedScope(e.ID), "value/"+strconv.Itoa(e.Applied.DataEpoch)+"/"+name)
}

// LoginName is the user name of the generated administrator.
const LoginName = "admin"

// Admin is the administrator of a dedicated server. The server stores it in its
// volume when it starts for the first time, so it never changes.
func (c Credentials) Admin(ctx context.Context, env core.EnvID, dependency string) (string, error) {
	return c.Secrets.Generated(ctx, fixedScope(env), "admin/"+dependency)
}

// Tunnel is what the runner shows the gate of an environment, see gate.Park.
func (c Credentials) Tunnel(ctx context.Context, env core.EnvID) (string, error) {
	return c.Secrets.Generated(ctx, fixedScope(env), "tunnel")
}

// PlatformAdmin is the administrator of a managed shared server.
func (c Credentials) PlatformAdmin(ctx context.Context, dependency string) (string, error) {
	return c.Secrets.Generated(ctx, core.PlatformProject, "admin/"+dependency)
}

// Rotate makes the next Tenant call return new passwords.
func (c Credentials) Rotate(ctx context.Context, env core.EnvID) error {
	return c.Secrets.RotateGenerated(ctx, env)
}

func (c Credentials) Delete(ctx context.Context, env core.EnvID) error {
	if err := c.Secrets.DeleteGenerated(ctx, env); err != nil {
		return err
	}
	return c.Secrets.DeleteGenerated(ctx, fixedScope(env))
}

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

// Named is a secret that an admin stored.
func (c Credentials) Named(ctx context.Context, name, component string) (string, error) {
	return c.Secrets.Named(ctx, name, component)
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

// Keep stores with saved data what its rows depend on: the login that bootstrap
// wrote into them, and the values that may protect them.
func (c Credentials) Keep(ctx context.Context, e core.Environment, saved core.EnvID) error {
	return c.carry(ctx, e.ID, e.Applied.DataEpoch, saved, 0)
}

// Adopt gives an environment what belongs to the saved data it loads.
func (c Credentials) Adopt(ctx context.Context, saved, env core.EnvID, epoch int) error {
	return c.carry(ctx, saved, 0, env, epoch)
}

func (c Credentials) carry(ctx context.Context, from core.EnvID, fromEpoch int, to core.EnvID, toEpoch int) error {
	n, m := strconv.Itoa(fromEpoch), strconv.Itoa(toEpoch)
	for _, p := range [][2]string{{"login/" + n, "login/" + m}, {"value/" + n + "/", "value/" + m + "/"}} {
		if err := c.Secrets.CopyGenerated(ctx, fixedScope(from), p[0], fixedScope(to), p[1]); err != nil {
			return err
		}
	}
	return nil
}

// VolumeKey encrypts a saved volume. It goes with the saved data, and what is
// left of the volume anywhere cannot be read after that.
func (c Credentials) VolumeKey(ctx context.Context, saved core.EnvID, dependency string) (string, error) {
	return c.Secrets.Generated(ctx, fixedScope(saved), "volume/"+dependency)
}

// CarryAdmin copies the administrator of a dedicated server, because it is part
// of what the volume holds.
func (c Credentials) CarryAdmin(ctx context.Context, from, to core.EnvID, dependency string) error {
	name := "admin/" + dependency
	return c.Secrets.CopyGenerated(ctx, fixedScope(from), name, fixedScope(to), name)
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

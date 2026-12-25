package reconciler

import (
	"context"
	"net"
	"os"
	"strconv"
	"strings"

	"bento/internal/catalog"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/reconciler/plan"
	"bento/internal/render"
)

// Drivers opens servers with the addresses and administrators of an
// installation. Opening does not connect.
type Drivers struct {
	Factory core.DriverFactory
	Config  func() *config.Config
	Secrets core.SecretSource
}

// Outputs opens a driver without any login: drivers connect on first use only.
func (d *Drivers) Outputs(ctx context.Context, dep core.Dependency, mode core.Mode, t core.Tenant) (map[string]core.Value, error) {
	target := core.ServerTarget{Addr: func(port int) string { return net.JoinHostPort(dep.Name, strconv.Itoa(port)) }}
	if mode == core.ModeDedicated {
		dep = catalog.Dedicated(dep)
	} else if dep.Server != nil {
		target.TLS = dep.Server.TLS
	}
	driver, err := d.Factory.Open(ctx, dep, target)
	if err != nil {
		return nil, err
	}
	defer driver.Close()
	return driver.Outputs(dep.Name, t), nil
}

func (d *Drivers) Shared(ctx context.Context, dep core.Dependency) (core.Driver, error) {
	dialer := &net.Dialer{}
	target := core.ServerTarget{Dial: dialer.DialContext}
	if s := dep.Server; s != nil {
		password, err := os.ReadFile(s.AdminFile)
		if err != nil {
			return nil, core.Wrap(core.ReasonSharedServerDown, err, "read the admin password of %s", dep.Name)
		}
		if s.CAFile != "" {
			if target.CA, err = os.ReadFile(s.CAFile); err != nil {
				return nil, core.Wrap(core.ReasonSharedServerDown, err, "read the CA file of %s", dep.Name)
			}
		}
		target.Addr = func(port int) string { return net.JoinHostPort(s.Host, strconv.Itoa(port)) }
		target.AdminUser, target.AdminPass, target.TLS = s.AdminUser, strings.TrimSpace(string(password)), s.TLS
		return d.Factory.Open(ctx, dep, target)
	}
	password, err := plan.Credentials{Secrets: d.Secrets}.PlatformAdmin(ctx, dep.Name)
	if err != nil {
		return nil, err
	}
	shared := d.Config().Shared
	target.Addr = func(port int) string { return shared.ServerAddress(dep.Name, port) }
	target.AdminUser, target.AdminPass = render.AdminUser, password
	return d.Factory.Open(ctx, dep, target)
}

// Dedicated reaches the server inside an environment through its host's runner.
func (d *Drivers) Dedicated(ctx context.Context, env core.EnvID, dep core.Dependency, r core.Runner) (core.Driver, error) {
	password, err := plan.Credentials{Secrets: d.Secrets}.Admin(ctx, env, dep.Name)
	if err != nil {
		return nil, err
	}
	return d.Factory.Open(ctx, catalog.Dedicated(dep), core.ServerTarget{
		Addr: func(port int) string { return net.JoinHostPort(dep.Name, strconv.Itoa(port)) },
		Dial: func(ctx context.Context, _, addr string) (net.Conn, error) {
			service, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			n, err := strconv.Atoi(port)
			if err != nil {
				return nil, err
			}
			return r.OpenStream(ctx, env, service, n)
		},
		AdminUser: render.AdminUser, AdminPass: password,
	})
}

package fake_test

import (
	"context"
	"testing"

	"bento/internal/core"
	"bento/internal/driver/drivertest"
	"bento/internal/driver/fake"
)

var (
	naming = core.Naming{Prefix: "env"}
	tenant = core.Tenant{Env: "abc123", Databases: []string{"app", "audit"}, Password: "first"}
)

type session struct{ *fake.Session }

func (s session) Put(_ context.Context, key, value string) error { return s.Session.Put(key, value) }

func (s session) Get(_ context.Context, key string) (string, error) {
	value, found, err := s.Session.Get(key)
	if err == nil && !found {
		err = drivertest.ErrNoKey
	}
	return value, err
}

func TestContract(t *testing.T) {
	for _, eng := range []core.Engine{core.EnginePostgres, core.EngineMongoDB, core.EngineClickHouse, core.EngineRabbitMQ} {
		t.Run(string(eng), func(t *testing.T) {
			// Two factories stand for two installations that use one server.
			factories := map[string]*fake.Factory{}
			dep := core.Dependency{Name: "db", Engine: eng}
			server := fake.New(naming).Server("db")
			open := func(t *testing.T, n core.Naming) core.Driver {
				if factories[n.Prefix] == nil {
					factories[n.Prefix] = fake.NewOn(n, map[string]*fake.Server{"db": server})
				}
				d, err := factories[n.Prefix].Open(t.Context(), dep, core.ServerTarget{})
				if err != nil {
					t.Fatal(err)
				}
				return d
			}
			drivertest.Contract(t, drivertest.Subject{
				Open: open,
				OpenBroken: func(t *testing.T, n core.Naming, after int) core.Driver {
					return &failing{Driver: open(t, n), server: server, after: after}
				},
				Login: func(_ context.Context, url string) (drivertest.Session, error) {
					s, err := server.Login(url)
					if err != nil {
						return nil, err
					}
					return session{s}, nil
				},
			})
		})
	}
}

// failing injects one failure into the next call; more steps than any call has mean none.
type failing struct {
	core.Driver
	server *fake.Server
	after  int
}

func (f *failing) inject(op fake.Op) {
	if f.after < 10 {
		f.server.FailNext(op, f.after)
	}
}

func (f *failing) Check(ctx context.Context) error {
	f.server.SetDown(true)
	defer f.server.SetDown(false)
	return f.Driver.Check(ctx)
}

func (f *failing) Create(ctx context.Context, t core.Tenant) error {
	f.inject(fake.OpCreate)
	return f.Driver.Create(ctx, t)
}

func (f *failing) Reset(ctx context.Context, t core.Tenant) error {
	f.inject(fake.OpReset)
	return f.Driver.Reset(ctx, t)
}

func (f *failing) Rotate(ctx context.Context, t core.Tenant) error {
	f.inject(fake.OpRotate)
	return f.Driver.Rotate(ctx, t)
}

func (f *failing) Remove(ctx context.Context, env core.EnvID) error {
	f.inject(fake.OpRemove)
	return f.Driver.Remove(ctx, env)
}

func (f *failing) Copy(ctx context.Context, from core.EnvID, to core.Tenant) error {
	f.inject(fake.OpCopy)
	return f.Driver.(core.Copier).Copy(ctx, from, to)
}

func open(t *testing.T, f *fake.Factory, dep core.Dependency) core.Driver {
	t.Helper()
	d, err := f.Open(t.Context(), dep, core.ServerTarget{})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestInspection(t *testing.T) {
	f := fake.New(naming)
	d := open(t, f, core.Dependency{Name: "db", Engine: core.EnginePostgres})
	server := f.Server("db")
	if err := d.Create(t.Context(), tenant); err != nil {
		t.Fatal(err)
	}
	if !server.Valid(tenant.Env, "first") || server.Valid(tenant.Env, "other") {
		t.Error("Valid does not follow the password")
	}
	s, err := server.Login(d.Outputs("db", tenant)["app.url"].V)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Put("migration", "001"); err != nil {
		t.Fatal(err)
	}
	got, ok := server.Tenant(tenant.Env)
	if !ok || len(got.Stores) != 2 || got.Stores[0].Resource != "env_abc123_app" || got.Stores[0].Incarnation != 1 || got.Stores[0].Data["migration"] != "001" {
		t.Fatalf("state after a write: %+v", got)
	}
	if err := d.Reset(t.Context(), tenant); err != nil {
		t.Fatal(err)
	}
	got, _ = server.Tenant(tenant.Env)
	if got.Stores[0].Incarnation != 2 || len(got.Stores[0].Data) != 0 {
		t.Errorf("state after a reset: %+v", got)
	}
	if err := d.Remove(t.Context(), tenant.Env); err != nil {
		t.Fatal(err)
	}
	if left := server.Tenants(); len(left) != 0 {
		t.Errorf("left after remove: %+v", left)
	}
}

func TestCreateFailsHalfway(t *testing.T) {
	f := fake.New(naming)
	d := open(t, f, core.Dependency{Name: "db", Engine: core.EnginePostgres})
	server := f.Server("db")
	server.FailNext(fake.OpCreate, 2)
	if err := d.Create(t.Context(), tenant); !core.IsReason(err, core.ReasonProvisionFailed) {
		t.Fatalf("got %v", err)
	}
	if got, _ := server.Tenant(tenant.Env); got.User == "" || len(got.Stores) != 1 {
		t.Errorf("want the user and one database, got %+v", got)
	}
	server.FailNext(fake.OpCreate, 99)
	if err := d.Create(t.Context(), tenant); err == nil {
		t.Error("a lost answer was reported as success")
	}
	if got, _ := server.Tenant(tenant.Env); len(got.Stores) != 2 {
		t.Errorf("a lost answer must not undo the work, got %+v", got)
	}
	if err := d.Create(t.Context(), tenant); err != nil {
		t.Errorf("failure was injected once and happened again: %v", err)
	}
}

func TestDownServer(t *testing.T) {
	f := fake.New(naming)
	d := open(t, f, core.Dependency{Name: "db", Engine: core.EnginePostgres})
	server := f.Server("db")
	if err := d.Create(t.Context(), tenant); err != nil {
		t.Fatal(err)
	}
	url := d.Outputs("db", tenant)["app.url"].V
	s, err := server.Login(url)
	if err != nil {
		t.Fatal(err)
	}
	server.SetDown(true)
	if err := d.Create(t.Context(), tenant); !core.IsReason(err, core.ReasonSharedServerDown) {
		t.Errorf("create on a down server: %v", err)
	}
	if _, err := server.Login(url); err == nil {
		t.Error("login on a down server worked")
	}
	server.ClearFaults()
	if err := s.Put("k", "v"); err == nil {
		t.Error("a connection survived the outage")
	}
	if _, err := server.Login(url); err != nil {
		t.Errorf("login after the outage: %v", err)
	}
}

func TestDedicatedServersAreSeparate(t *testing.T) {
	f := fake.New(naming)
	f.ServerName = func(dep core.Dependency, target core.ServerTarget) string { return dep.Name + "/" + target.AdminPass }
	dep := core.Dependency{Name: "db", Engine: core.EnginePostgres}
	for _, name := range []string{"a", "b"} {
		if _, err := f.Open(t.Context(), dep, core.ServerTarget{AdminPass: name}); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.Servers(); len(got) != 2 || got[0] != "db/a" || got[1] != "db/b" {
		t.Fatalf("servers: %v", got)
	}
	f.Delete("db/a")
	if got := f.Servers(); len(got) != 1 {
		t.Errorf("servers after delete: %v", got)
	}
}

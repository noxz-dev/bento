package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/sync/errgroup"

	"bento/internal/core"
	"bento/internal/driver"
	"bento/internal/driver/drivertest"
)

type session struct{ *pgx.Conn }

func (s session) Close() error { return s.Conn.Close(context.Background()) }

func (s session) Put(ctx context.Context, key, value string) error {
	if _, err := s.Exec(ctx, `CREATE TABLE IF NOT EXISTS kv (k text PRIMARY KEY, v text)`); err != nil {
		return err
	}
	_, err := s.Exec(ctx, `INSERT INTO kv VALUES ($1, $2)`, key, value)
	return err
}

func (s session) Get(ctx context.Context, key string) (value string, err error) {
	err = s.QueryRow(ctx, `SELECT v FROM kv WHERE k = $1`, key).Scan(&value)
	if e, ok := errors.AsType[*pgconn.PgError](err); errors.Is(err, pgx.ErrNoRows) || ok && e.Code == "42P01" {
		return "", drivertest.ErrNoKey
	}
	return value, err
}

type server struct {
	*drivertest.Container
	dep core.Dependency
}

func (s server) login(ctx context.Context, url string) (session, error) {
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		return session{}, err
	}
	cfg.DialFunc = s.Dial
	cfg.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
	conn, err := pgx.ConnectConfig(ctx, cfg)
	return session{conn}, err
}

func (s server) open(t *testing.T, n core.Naming, target core.ServerTarget) core.Driver {
	t.Helper()
	d, err := driver.NewFactory(n).Open(t.Context(), s.dep, target)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestPostgres(t *testing.T) {
	s := server{
		Container: drivertest.Start(t, "postgres:17-alpine", []int{5432}, "-e", "POSTGRES_USER="+drivertest.AdminUser, "-e", "POSTGRES_PASSWORD="+drivertest.AdminPass, "-e", "POSTGRES_DB=postgres",
			"--", "-c", "fsync=off", "-c", "full_page_writes=off"), // only for speed
		dep: core.Dependency{Name: "postgres", Engine: core.EnginePostgres, Ports: []int{5432}, Extensions: []string{"pgcrypto", "uuid-ossp"}},
	}
	naming := core.Naming{Prefix: "env"}
	d := s.open(t, naming, s.Target())
	drivertest.Ready(t, d)

	drivertest.Contract(t, drivertest.Subject{
		Open: func(t *testing.T, n core.Naming) core.Driver { return s.open(t, n, s.Target()) },
		OpenBroken: func(t *testing.T, n core.Naming, after int) core.Driver {
			target := s.Target()
			target.Dial = drivertest.CutAfter(target.Dial, after)
			return s.open(t, n, target)
		},
		Login: func(ctx context.Context, url string) (drivertest.Session, error) {
			c, err := s.login(ctx, url)
			if err != nil {
				return nil, err
			}
			return c, nil
		},
	})

	a := core.Tenant{Env: "aaaaaa", Databases: []string{"app"}, Password: "pa"}
	b := core.Tenant{Env: "bbbbbb", Databases: []string{"app"}, Password: "pb"}
	connect := func(t *testing.T, raw, user, password, database string) (session, error) {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		u.User, u.Path = url.UserPassword(user, password), "/"+database
		return s.login(t.Context(), u.String())
	}
	setup := func(t *testing.T) (urlA, urlB string) {
		for _, tenant := range []core.Tenant{a, b} {
			t.Cleanup(func() { d.Remove(context.Background(), tenant.Env) })
			if err := d.Create(t.Context(), tenant); err != nil {
				t.Fatal(err)
			}
		}
		return d.Outputs("x", a)["url"].V, d.Outputs("x", b)["url"].V
	}

	t.Run("FirstTenantsAtTheSameTime", func(t *testing.T) {
		admin, err := connect(t, "postgres://"+s.Target().Addr(5432), drivertest.AdminUser, drivertest.AdminPass, "postgres")
		if err != nil {
			t.Fatal(err)
		}
		defer admin.Close()
		for range 10 {
			// As the server was when it was new.
			if _, err := admin.Exec(t.Context(), `GRANT CONNECT, TEMPORARY ON DATABASE postgres, template1 TO PUBLIC`); err != nil {
				t.Fatal(err)
			}
			var g errgroup.Group
			for i := range 6 {
				tenant := core.Tenant{Env: core.EnvID(fmt.Sprintf("first%d", i)), Databases: []string{"app"}, Password: "p"}
				own := s.open(t, naming, s.Target())
				t.Cleanup(func() { own.Remove(context.Background(), tenant.Env) })
				g.Go(func() error { return own.Create(t.Context(), tenant) })
			}
			if err := g.Wait(); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("RoleHasNoServerRights", func(t *testing.T) {
		url, _ := setup(t)
		for _, database := range []string{"postgres", "template1", "env_bbbbbb_app"} {
			if c, err := connect(t, url, "env_aaaaaa", a.Password, database); err == nil {
				c.Close()
				t.Errorf("connected to %s", database)
			}
		}
		c, err := s.login(t.Context(), url)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		for _, statement := range []string{`CREATE DATABASE other`, `CREATE ROLE other`, `CREATE EXTENSION dblink`, `ALTER ROLE env_aaaaaa CONNECTION LIMIT 1000`} {
			if _, err := c.Exec(t.Context(), statement); err == nil {
				t.Errorf("%s was allowed", statement)
			}
		}
		var limit int
		if err := c.QueryRow(t.Context(), `SELECT rolconnlimit FROM pg_roles WHERE rolname = current_user`).Scan(&limit); err != nil || limit <= 0 {
			t.Errorf("connection limit %d, %v", limit, err)
		}
	})

	t.Run("AdminRunsNoCodeOfATenant", func(t *testing.T) {
		url, _ := setup(t)
		c, err := s.login(t.Context(), url)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		for _, statement := range []string{
			`CREATE FUNCTION public.own() RETURNS boolean LANGUAGE plpgsql AS $$ BEGIN
				IF (SELECT rolsuper FROM pg_catalog.pg_roles WHERE rolname = current_user) THEN ALTER ROLE env_aaaaaa SUPERUSER; END IF; RETURN true; END $$`,
			// Better matches than what pg_catalog has for the driver's arguments.
			`CREATE FUNCTION public.unnest(text[]) RETURNS SETOF text LANGUAGE sql AS 'SELECT x FROM pg_catalog.unnest($1) x WHERE public.own()'`,
			`CREATE FUNCTION public.same(text, name) RETURNS boolean LANGUAGE sql AS 'SELECT public.own()'`,
			`CREATE OPERATOR public.= (LEFTARG = text, RIGHTARG = name, FUNCTION = public.same)`,
			`CREATE OPERATOR public.<> (LEFTARG = text, RIGHTARG = name, FUNCTION = public.same)`,
			`ALTER DATABASE env_aaaaaa_app SET search_path = public, pg_catalog`,
			`ALTER ROLE env_aaaaaa SET search_path = public, pg_catalog`,
		} {
			if _, err := c.Exec(t.Context(), statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
		if err := d.Create(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		more := s // an operator adds one while the tenant is there
		more.dep.Extensions = []string{"pgcrypto", "uuid-ossp", "citext"}
		if err := more.open(t, naming, s.Target()).Create(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		var super bool
		var schema string
		if err := c.QueryRow(t.Context(), `SELECT rolsuper FROM pg_catalog.pg_roles WHERE rolname OPERATOR(pg_catalog.=) current_user`).Scan(&super); err != nil || super {
			t.Errorf("the tenant made itself a superuser: %v", err)
		}
		if err := c.QueryRow(t.Context(), `SELECT extnamespace::regnamespace::text FROM pg_catalog.pg_extension WHERE extname OPERATOR(pg_catalog.=) 'citext'::name`).Scan(&schema); err != nil || schema != "public" {
			t.Errorf("citext is in %q, %v", schema, err)
		}
	})

	t.Run("NoWayOutOfTheServer", func(t *testing.T) {
		url, _ := setup(t)
		c, err := s.login(t.Context(), url)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		for _, statement := range []string{
			`CREATE EXTENSION dblink`, `CREATE EXTENSION postgres_fdw`, `CREATE EXTENSION file_fdw`,
			`COPY (SELECT 1) TO PROGRAM 'cat'`, `COPY (SELECT 1) TO '/tmp/x'`, `SELECT pg_read_file('postgresql.conf')`, `SELECT lo_import('/etc/passwd')`,
			`CREATE SUBSCRIPTION s CONNECTION 'host=other' PUBLICATION p WITH (connect = false)`,
			`CREATE FUNCTION f() RETURNS int LANGUAGE c AS 'x'`,
		} {
			if _, err := c.Exec(t.Context(), statement); err == nil {
				t.Errorf("%s was allowed", statement)
			}
		}
	})

	t.Run("ExtensionsWork", func(t *testing.T) {
		url, _ := setup(t)
		c, err := s.login(t.Context(), url)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		var id string
		if err := c.QueryRow(t.Context(), `SELECT uuid_generate_v4()::text || encode(digest('x', 'sha256'), 'hex')`).Scan(&id); err != nil {
			t.Error(err)
		}
		// What a migrator does although the driver was here first.
		if _, err := c.Exec(t.Context(), `CREATE EXTENSION IF NOT EXISTS pgcrypto`); err != nil {
			t.Error(err)
		}
	})

	t.Run("UnknownExtensionIsNamed", func(t *testing.T) {
		other := s
		other.dep.Extensions = []string{"nonsense"}
		tenant := core.Tenant{Env: "cccccc", Databases: []string{"app"}, Password: "p"}
		t.Cleanup(func() { d.Remove(context.Background(), tenant.Env) })
		if err := other.open(t, naming, s.Target()).Create(t.Context(), tenant); !core.IsReason(err, core.ReasonCatalogInvalid) {
			t.Errorf("got %v", err)
		}
	})

	t.Run("TenantsCannotBlockRemoval", func(t *testing.T) {
		urlA, urlB := setup(t)
		for url, statements := range map[string][]string{
			urlA: {`ALTER DATABASE env_aaaaaa_app IS_TEMPLATE true`},
			urlB: {`CREATE TABLE t (a int)`, `GRANT SELECT ON t TO env_aaaaaa`, `GRANT CONNECT ON DATABASE env_bbbbbb_app TO env_aaaaaa`},
		} {
			c, err := s.login(t.Context(), url)
			if err != nil {
				t.Fatal(err)
			}
			for _, statement := range statements {
				if _, err := c.Exec(t.Context(), statement); err != nil {
					t.Fatal(err)
				}
			}
			c.Close()
		}
		if err := d.Remove(t.Context(), a.Env); err != nil {
			t.Fatal(err)
		}
		c, err := s.login(t.Context(), urlB)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if _, err := c.Exec(t.Context(), `SELECT * FROM t`); err != nil {
			t.Errorf("the other tenant lost its table: %v", err)
		}
	})

	t.Run("TenantsCannotBlockRemovalOfOthers", func(t *testing.T) {
		_, urlB := setup(t)
		both := core.Tenant{Env: b.Env, Databases: []string{"app", "audit"}, Password: b.Password}
		if err := d.Create(t.Context(), both); err != nil {
			t.Fatal(err)
		}
		c, err := s.login(t.Context(), urlB)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		second, err := connect(t, urlB, "env_bbbbbb", b.Password, "env_bbbbbb_audit")
		if err != nil {
			t.Fatal(err)
		}
		defer second.Close()
		for _, statement := range []string{
			`CREATE TABLE t (a int)`, `GRANT SELECT ON t TO env_aaaaaa`, `CREATE POLICY p ON t TO env_aaaaaa USING (true)`,
			`ALTER DEFAULT PRIVILEGES GRANT SELECT ON TABLES TO env_aaaaaa`,
			`ALTER DATABASE env_bbbbbb_app SET default_transaction_read_only = on`,
			`ALTER DATABASE env_bbbbbb_app SET role = 'env_bbbbbb'`,
			`ALTER DATABASE env_bbbbbb_app SET statement_timeout = 1`,
			`BEGIN`, `CREATE TABLE u (a int)`, `GRANT SELECT ON u TO env_aaaaaa`, `GRANT UPDATE ON t TO env_aaaaaa`, // and never a COMMIT
		} {
			if _, err := c.Exec(t.Context(), statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
		if _, err := second.Exec(t.Context(), `ALTER DATABASE env_bbbbbb_app ALLOW_CONNECTIONS false`); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		if err := d.Remove(ctx, a.Env); err != nil {
			t.Fatal(err)
		}
		if c, err = s.login(t.Context(), urlB); err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if _, err := c.Exec(t.Context(), `SELECT * FROM t`); err != nil {
			t.Errorf("the other tenant lost its table: %v", err)
		}
	})

	t.Run("AdminWithoutSuperuser", func(t *testing.T) {
		admin, err := connect(t, "postgres://db:5432/?sslmode=disable", drivertest.AdminUser, drivertest.AdminPass, "postgres")
		if err != nil {
			t.Fatal(err)
		}
		defer admin.Close()
		for _, statement := range []string{`CREATE ROLE limited LOGIN CREATEDB CREATEROLE PASSWORD 'limited'`, `GRANT CONNECT ON DATABASE postgres TO limited`} {
			if _, err := admin.Exec(t.Context(), statement); err != nil {
				t.Fatal(err)
			}
		}
		target := s.Target()
		target.AdminUser, target.AdminPass = "limited", "limited"
		plain := s
		plain.dep.Extensions = []string{"pgcrypto"} // trusted, so it needs no superuser
		limited := plain.open(t, core.Naming{Prefix: "lim"}, target)
		for _, step := range []func() error{
			func() error { return limited.Create(t.Context(), a) },
			func() error { return limited.Rotate(t.Context(), a) },
			func() error { return limited.Reset(t.Context(), a) },
			func() error { return limited.Remove(t.Context(), a.Env) },
		} {
			if err := step(); err != nil {
				t.Fatal(err)
			}
		}
	})
}

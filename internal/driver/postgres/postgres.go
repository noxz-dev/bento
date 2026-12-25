// Package postgres manages one owner role and its databases per environment.
package postgres

import (
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"bento/internal/core"
	"bento/internal/driver/internal/engine"
)

// connectionLimit is enough for about 16 services with small pools. A managed
// server has 1000 connections (render.PostgresCommand), an external one should
// have 50 for each environment that runs at the same time.
const connectionLimit = 50

const (
	codeDependentObjects = "2BP01"
	codeNotSupported     = "0A000"
	codeUndefinedFile    = "58P01"
	codeObjectInUse      = "55006"
)

// serverLock is the advisory lock for changes to the server's own databases.
// PostgreSQL refuses two at once with "tuple concurrently updated".
const serverLock = 0x62656e746f // "bento"

// adminDatabase is where the admin works. No tenant can connect to it.
const adminDatabase = "postgres"

type driver struct{ engine.Server }

func Open(s engine.Server) (core.Driver, error) { return &driver{Server: s}, nil }

func (d *driver) Close() error { return nil }

// connect opens one admin connection. Drivers are used rarely, so there is no pool
// that would keep streams to a runner open.
func (d *driver) connect(ctx context.Context, database string) (*pgx.Conn, error) {
	addr := d.Target.Addr(d.MainPort())
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, d.BadAddress(addr, err)
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil {
		return nil, d.BadAddress(addr, err)
	}
	// PG* variables of the control process fill in what is not set here or below.
	// Only PGSERVICE cannot be overruled: it still has to name a service that exists.
	cfg, err := pgx.ParseConfig("host=unused port=5432 sslmode=disable sslrootcert='' sslcertmode=disable sslnegotiation=postgres connect_timeout=10 " +
		"target_session_attrs=any channel_binding=prefer require_auth='' min_protocol_version=3.0 max_protocol_version=3.0")
	if err != nil {
		return nil, err
	}
	cfg.Host, cfg.Port, cfg.Database = host, uint16(port), database
	cfg.User, cfg.Password = d.Target.AdminUser, d.Target.AdminPass
	// Tenants create functions and operators in public that match better than the
	// ones of the server, and the admin would run them as a superuser. A setting of
	// the connection wins over what the owner of a database set as its default.
	cfg.RuntimeParams = map[string]string{"application_name": "bento", "search_path": "pg_catalog, pg_temp"}
	cfg.DialFunc = d.Target.Dial
	// The dialer decides what a name means; it may exist only on a runner.
	cfg.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
	if cfg.TLSConfig, err = d.TLS(addr); err != nil {
		return nil, err
	}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, d.Down(err)
	}
	return conn, nil
}

func closeConn(conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = conn.Close(ctx)
}

func (d *driver) with(ctx context.Context, database, doing string, f func(*pgx.Conn) error) error {
	conn, err := d.connect(ctx, database)
	if err != nil {
		return err
	}
	defer closeConn(conn)
	return d.Fail(f(conn), doing)
}

func (d *driver) Check(ctx context.Context) error {
	return d.with(ctx, adminDatabase, "check the server", func(c *pgx.Conn) error { return c.Ping(ctx) })
}

func (d *driver) Create(ctx context.Context, t core.Tenant) error {
	return d.with(ctx, adminDatabase, "create the databases", func(c *pgx.Conn) error {
		return d.create(ctx, c, t)
	})
}

func (d *driver) Reset(ctx context.Context, t core.Tenant) error {
	return d.with(ctx, adminDatabase, "reset the databases", func(c *pgx.Conn) error {
		if err := d.remove(ctx, c, t.Env); err != nil {
			return err
		}
		return d.create(ctx, c, t)
	})
}

func (d *driver) Remove(ctx context.Context, env core.EnvID) error {
	return d.with(ctx, adminDatabase, "remove the databases", func(c *pgx.Conn) error {
		return d.remove(ctx, c, env)
	})
}

func (d *driver) Rotate(ctx context.Context, t core.Tenant) error {
	return d.with(ctx, adminDatabase, "rotate the credentials", func(c *pgx.Conn) error {
		if err := d.ensureRole(ctx, c, t); err != nil {
			return err
		}
		return terminate(ctx, c, d.User(t.Env))
	})
}

// Copy uses the source as a template, which copies files and not rows, so it is
// quick for a large database too. Settings from ALTER DATABASE SET stay behind.
func (d *driver) Copy(ctx context.Context, from core.EnvID, to core.Tenant) error {
	names, err := d.Databases(to)
	if err != nil {
		return err
	}
	return d.with(ctx, adminDatabase, "copy the databases", func(c *pgx.Conn) error {
		source := d.User(from)
		var exists bool
		if err := c.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_roles WHERE rolname = $1)`, source).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return core.Errorf(core.ReasonNotFound, "%s: there is no data of %s to copy", d.Dep.Name, from)
		}
		if err := d.remove(ctx, c, to.Env); err != nil {
			return err
		}
		if err := d.ensureRole(ctx, c, to); err != nil {
			return err
		}
		for i, name := range names {
			if err := d.copyDatabase(ctx, c, d.Database(from, to.Databases[i]), name, source, d.User(to.Env)); err != nil {
				return err
			}
		}
		return d.create(ctx, c, to)
	})
}

func (d *driver) copyDatabase(ctx context.Context, c *pgx.Conn, from, to, source, owner string) error {
	var exists bool
	if err := c.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_database WHERE datname = $1)`, from).Scan(&exists); err != nil || !exists {
		return err
	}
	// As in ensureDatabase, the new one belongs to the admin until it is complete.
	for attempt := 1; ; attempt++ {
		if _, err := c.Exec(ctx, `SELECT pg_terminate_backend(pid, 5000) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, from); err != nil {
			return err
		}
		err := exec(ctx, c, `CREATE DATABASE %s TEMPLATE %s ALLOW_CONNECTIONS false`, ident(to), ident(from))
		if err == nil {
			break
		}
		if sqlState(err) != codeObjectInUse || attempt == 5 { // somebody connected again in between
			return err
		}
	}
	for _, statement := range []string{`REVOKE ALL ON DATABASE %s FROM PUBLIC`, `ALTER DATABASE %s ALLOW_CONNECTIONS true`} {
		if err := exec(ctx, c, statement, ident(to)); err != nil {
			return err
		}
	}
	if err := d.with(ctx, to, "hand over the copy", func(c *pgx.Conn) error { return reassign(ctx, c, source, owner) }); err != nil {
		return err
	}
	return exec(ctx, c, `ALTER DATABASE %s OWNER TO %s`, ident(to), ident(owner))
}

// reassign gives everything of one role in this database to another one.
// REASSIGN OWNED also moves the databases that the role owns, on the whole
// server, so those go back before anybody can see it.
func reassign(ctx context.Context, c *pgx.Conn, from, to string) error {
	return pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT datname FROM pg_database WHERE datdba = (SELECT oid FROM pg_roles WHERE rolname = $1)`, from)
		if err != nil {
			return err
		}
		owned, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		if err := exec(ctx, c, `REASSIGN OWNED BY %s TO %s`, ident(from), ident(to)); err != nil {
			return err
		}
		for _, name := range owned {
			if err := exec(ctx, c, `ALTER DATABASE %s OWNER TO %s`, ident(name), ident(from)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (d *driver) create(ctx context.Context, c *pgx.Conn, t core.Tenant) error {
	names, err := d.Databases(t)
	if err != nil {
		return err
	}
	if err := d.closeServerDatabases(ctx, c); err != nil {
		return err
	}
	if err := d.ensureRole(ctx, c, t); err != nil {
		return err
	}
	for _, name := range names {
		if err := d.ensureDatabase(ctx, c, name, d.User(t.Env)); err != nil {
			return err
		}
	}
	return nil
}

func (d *driver) ensureRole(ctx context.Context, c *pgx.Conn, t core.Tenant) error {
	name := d.User(t.Env)
	var exists, admin bool
	err := c.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_roles WHERE rolname = $1),
		(SELECT rolsuper FROM pg_roles WHERE rolname = current_user)`, name).Scan(&exists, &admin)
	if err != nil {
		return err
	}
	if !exists {
		if err := exec(ctx, c, `CREATE ROLE %s`, ident(name)); err != nil {
			return err
		}
	}
	if !admin {
		// An admin with only CREATEROLE must be a member to create databases for the role.
		if err := exec(ctx, c, `GRANT %s TO CURRENT_USER`, ident(name)); err != nil {
			return err
		}
	}
	secret, err := verifier(t.Password)
	if err != nil {
		return err
	}
	return exec(ctx, c, `ALTER ROLE %s LOGIN CONNECTION LIMIT %d PASSWORD '%s'`, ident(name), connectionLimit, secret)
}

// ensureDatabase gives a new database to its tenant as the last step. Until then
// it belongs to the admin and nobody else can connect, so extensions are
// installed where no tenant has put anything. A creation that was interrupted is
// recognised by the owner and continues.
func (d *driver) ensureDatabase(ctx context.Context, c *pgx.Conn, name, owner string) error {
	var actual string
	err := c.QueryRow(ctx, `SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname = $1`, name).Scan(&actual)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// template1 cannot be copied while anybody is connected to it; nobody can connect to template0.
		err = exec(ctx, c, `CREATE DATABASE %s TEMPLATE template0 ALLOW_CONNECTIONS false`, ident(name))
	case err == nil && actual == owner:
		return d.requireExtensions(ctx, name)
	}
	if err != nil {
		return err
	}
	for _, statement := range []string{`REVOKE ALL ON DATABASE %s FROM PUBLIC`, `ALTER DATABASE %s ALLOW_CONNECTIONS true`} {
		if err := exec(ctx, c, statement, ident(name)); err != nil {
			return err
		}
	}
	if err := d.installExtensions(ctx, name); err != nil {
		return err
	}
	return exec(ctx, c, `ALTER DATABASE %s OWNER TO %s`, ident(name), ident(owner))
}

func (d *driver) installExtensions(ctx context.Context, database string) error {
	if len(d.Dep.Extensions) == 0 {
		return nil
	}
	return d.with(ctx, database, "create the extensions", func(c *pgx.Conn) error {
		for _, name := range d.Dep.Extensions {
			err := exec(ctx, c, `CREATE EXTENSION IF NOT EXISTS %s SCHEMA public CASCADE`, ident(name))
			if code := sqlState(err); code == codeNotSupported || code == codeUndefinedFile {
				return core.Wrap(core.ReasonCatalogInvalid, err, "%s: the server has no extension %q", d.Dep.Name, name)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// requireExtensions only looks. The script of an extension runs as the admin, and
// the tenant can have prepared the schema for it.
func (d *driver) requireExtensions(ctx context.Context, database string) error {
	if len(d.Dep.Extensions) == 0 {
		return nil
	}
	return d.with(ctx, database, "check the extensions", func(c *pgx.Conn) error {
		rows, err := c.Query(ctx, `SELECT e FROM pg_catalog.unnest($1::pg_catalog.text[]) e WHERE e NOT IN (SELECT extname FROM pg_catalog.pg_extension)`, d.Dep.Extensions)
		if err != nil {
			return err
		}
		missing, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		if len(missing) > 0 {
			return core.Errorf(core.ReasonDataResetRequired, "%s: the database %s lacks the extension %s, which the catalog asks for; Bento installs extensions into new databases only, so a data reset adds it",
				d.Dep.Name, database, strings.Join(missing, ", "))
		}
		return nil
	})
}

// closeServerDatabases takes away the right every role has by default to
// connect to the databases that come with the server. A tenant that sits in
// one of them could fill it, or meet another tenant there.
func (d *driver) closeServerDatabases(ctx context.Context, c *pgx.Conn) error {
	return pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(serverLock)); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT datname FROM pg_database
			WHERE datname IN ('postgres', 'template1') AND EXISTS (
				SELECT FROM aclexplode(coalesce(datacl, acldefault('d', datdba)))
				WHERE grantee = 0 AND privilege_type IN ('CONNECT', 'TEMPORARY'))`)
		if err != nil {
			return err
		}
		open, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, name := range open {
			if err := exec(ctx, c, `REVOKE ALL ON DATABASE %s FROM PUBLIC`, ident(name)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (d *driver) remove(ctx context.Context, c *pgx.Conn, env core.EnvID) error {
	role := d.User(env)
	var exists bool
	if err := c.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_roles WHERE rolname = $1)`, role).Scan(&exists); err != nil {
		return err
	}
	if exists {
		// A container on a host that was cut off may still reconnect while its databases go away.
		if err := exec(ctx, c, `ALTER ROLE %s NOLOGIN`, ident(role)); err != nil {
			return err
		}
		if err := terminate(ctx, c, role); err != nil {
			return err
		}
	}
	rows, err := c.Query(ctx, `SELECT datname, datistemplate FROM pg_database WHERE starts_with(datname, $1)`, d.Database(env, ""))
	if err != nil {
		return err
	}
	type database struct {
		Name     string
		Template bool
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[database])
	if err != nil {
		return err
	}
	for _, db := range found {
		if !d.Owns(env, db.Name) {
			continue
		}
		if db.Template { // the owner may set this, and it blocks DROP
			if err := exec(ctx, c, `ALTER DATABASE %s IS_TEMPLATE false`, ident(db.Name)); err != nil {
				return err
			}
		}
		if err := exec(ctx, c, `DROP DATABASE IF EXISTS %s WITH (FORCE)`, ident(db.Name)); err != nil {
			return err
		}
	}
	if !exists {
		return nil
	}
	err = dropRole(ctx, c, role)
	if sqlState(err) != codeDependentObjects {
		return err
	}
	if err := d.releaseRole(ctx, c, role); err != nil {
		return err
	}
	return dropRole(ctx, c, role)
}

// dropRole first ends the sessions that hold the role. Any tenant can hold it
// with a GRANT that it never commits, and DROP ROLE would wait for that.
func dropRole(ctx context.Context, c *pgx.Conn, role string) error {
	_, err := c.Exec(ctx, `SELECT pg_terminate_backend(pid, 5000) FROM pg_locks
		WHERE locktype = 'object' AND classid = 'pg_authid'::regclass AND pid <> pg_backend_pid()
		AND objid = (SELECT oid FROM pg_roles WHERE rolname = $1)`, role)
	if err != nil {
		return err
	}
	return exec(ctx, c, `DROP ROLE IF EXISTS %s`, ident(role))
}

// releaseRole drops rights that another tenant granted to the role inside its
// own databases. Without it any tenant could block the removal of another.
func (d *driver) releaseRole(ctx context.Context, c *pgx.Conn, role string) error {
	rows, err := c.Query(ctx, `SELECT DISTINCT coalesce(b.datname, current_database())
		FROM pg_shdepend s LEFT JOIN pg_database b ON b.oid = s.dbid
		WHERE s.refclassid = 'pg_authid'::regclass AND s.refobjid = (SELECT oid FROM pg_roles WHERE rolname = $1)`, role)
	if err != nil {
		return err
	}
	databases, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, name := range databases {
		if name != adminDatabase {
			if err := unlock(ctx, c, name); err != nil {
				return err
			}
		}
		err := d.with(ctx, name, "release the role", func(c *pgx.Conn) error {
			return exec(ctx, c, `DROP OWNED BY %s`, ident(role))
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// unlock opens the database of another tenant to the admin. Its owner can close
// it, make it read-only by default, or keep a transaction open in it. Only a
// tenant that gave rights to the role of another one loses its settings here.
func unlock(ctx context.Context, c *pgx.Conn, database string) error {
	for _, statement := range []string{`ALTER DATABASE %s ALLOW_CONNECTIONS true CONNECTION LIMIT -1`, `ALTER DATABASE %s RESET ALL`} {
		if err := exec(ctx, c, statement, ident(database)); err != nil {
			return err
		}
	}
	_, err := c.Exec(ctx, `SELECT pg_terminate_backend(pid, 5000) FROM pg_stat_activity WHERE datname = $1 AND usename <> current_user`, database)
	return err
}

func (d *driver) List(ctx context.Context) ([]core.Tenancy, error) {
	var out []core.Tenancy
	err := d.with(ctx, adminDatabase, "list the databases", func(c *pgx.Conn) error {
		rows, err := c.Query(ctx, `SELECT datname, coalesce(pg_database_size(oid), 0) FROM pg_database WHERE starts_with(datname, $1)
			UNION ALL SELECT rolname, 0 FROM pg_roles WHERE starts_with(rolname, $1) ORDER BY 1`, d.User(""))
		if err != nil {
			return err
		}
		var name string
		var size int64
		_, err = pgx.ForEachRow(rows, []any{&name, &size}, func() error {
			if t, ok := d.Tenancy(name, size); ok {
				out = append(out, t)
			}
			return nil
		})
		return err
	})
	return out, err
}

func terminate(ctx context.Context, c *pgx.Conn, role string) error {
	_, err := c.Exec(ctx, `SELECT pg_terminate_backend(pid, 5000) FROM pg_stat_activity WHERE usename = $1`, role)
	return err
}

// exec runs a statement whose names cannot be parameters.
func exec(ctx context.Context, c *pgx.Conn, format string, args ...any) error {
	_, err := c.Exec(ctx, fmt.Sprintf(format, args...))
	return err
}

func ident(name string) string { return pgx.Identifier{name}.Sanitize() }

// verifier is what the server stores of a password (RFC 5803). The statement that
// sets it may end up in the server's log. Bento's passwords are plain ASCII, so
// they need no normalization.
func verifier(password string) (string, error) {
	const rounds = 4096
	salt := make([]byte, 16)
	rand.Read(salt)
	salted, err := pbkdf2.Key(sha256.New, password, salt, rounds, sha256.Size)
	if err != nil {
		return "", err
	}
	mac := func(text string) []byte {
		h := hmac.New(sha256.New, salted)
		h.Write([]byte(text))
		return h.Sum(nil)
	}
	stored := sha256.Sum256(mac("Client Key"))
	b64 := base64.StdEncoding.EncodeToString
	return fmt.Sprintf("SCRAM-SHA-256$%d:%s$%s:%s", rounds, b64(salt), b64(stored[:]), b64(mac("Server Key"))), nil
}

func sqlState(err error) string {
	if e, ok := errors.AsType[*pgconn.PgError](err); ok {
		return e.Code
	}
	return ""
}

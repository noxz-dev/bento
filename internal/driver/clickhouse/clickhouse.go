// Package clickhouse manages one user and its databases per environment.
package clickhouse

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"bento/internal/core"
	"bento/internal/driver/internal/engine"
)

const (
	memoryLimit = 2 << 30 // over all running queries of one environment
	queryLimit  = 50
)

// grants cover what migrations and services do inside a database. They leave out
// BACKUP, which can write elsewhere, row policies, which can name other users,
// and dictionaries, which read from any address or as another user.
const grants = "SHOW, SELECT, INSERT, ALTER, CREATE DATABASE, CREATE TABLE, CREATE VIEW, " +
	"DROP DATABASE, DROP TABLE, DROP VIEW, DROP DICTIONARY, TRUNCATE, OPTIMIZE, dictGet"

// engines are those that keep their data in the database itself. Others connect
// to an address, or act on a table of another tenant, as Buffer and Merge do.
// Only a server with table_engines_require_grant refuses every other engine.
var engines = []string{
	"MergeTree", "ReplacingMergeTree", "SummingMergeTree", "AggregatingMergeTree", "CollapsingMergeTree", "VersionedCollapsingMergeTree", "GraphiteMergeTree",
	"Log", "TinyLog", "StripeLog", "Memory", "Null", "Set", "Join",
}

type driver struct {
	engine.Server
	conn chdriver.Conn
}

func Open(s engine.Server) (core.Driver, error) {
	_, native := s.ClickHousePorts()
	addr := s.Target.Addr(native)
	tlsConfig, err := s.TLS(addr)
	if err != nil {
		return nil, err
	}
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr:         []string{addr},
		Auth:         clickhouse.Auth{Username: s.Target.AdminUser, Password: s.Target.AdminPass},
		DialTimeout:  10 * time.Second,
		MaxOpenConns: 10,
		MaxIdleConns: 1,
		DialContext: func(ctx context.Context, addr string) (net.Conn, error) {
			raw, err := s.Target.Dial(ctx, "tcp", addr)
			if err != nil || tlsConfig == nil {
				return raw, err
			}
			// The library leaves TLS to a custom dialer.
			secure := tls.Client(raw, tlsConfig)
			if err := secure.HandshakeContext(ctx); err != nil {
				raw.Close()
				return nil, err
			}
			return secure, nil
		},
	})
	if err != nil {
		return nil, s.BadAddress(addr, err)
	}
	return &driver{Server: s, conn: conn}, nil
}

func (d *driver) Close() error { return d.conn.Close() }

func (d *driver) exec(ctx context.Context, format string, args ...any) error {
	return d.conn.Exec(ctx, fmt.Sprintf(format, args...))
}

func (d *driver) Check(ctx context.Context) error {
	if err := d.exec(ctx, "SELECT 1"); err != nil {
		return d.Down(err)
	}
	return nil
}

func (d *driver) Create(ctx context.Context, t core.Tenant) error {
	names, err := d.Databases(t)
	if err != nil {
		return err
	}
	user := d.User(t.Env)
	// The hash keeps the password out of the server's query log and needs no escaping.
	hash := sha256.Sum256([]byte(t.Password))
	// READONLY stops the tenant from raising its own limits, and from placing a table on a disk behind an address.
	account := fmt.Sprintf("`%s` IDENTIFIED WITH sha256_hash BY '%s' SETTINGS max_memory_usage_for_user = %d READONLY, max_concurrent_queries_for_user = %d READONLY, merge_tree_disk READONLY",
		user, hex.EncodeToString(hash[:]), int64(memoryLimit), queryLimit)
	statements := []string{"CREATE USER IF NOT EXISTS " + account, "ALTER USER " + account}
	var rights []string
	for _, name := range engines {
		rights = append(rights, "TABLE ENGINE ON "+name)
	}
	for _, name := range names {
		statements = append(statements, fmt.Sprintf("CREATE DATABASE IF NOT EXISTS `%s`", name))
		rights = append(rights, fmt.Sprintf("%s ON `%s`.*", grants, name))
	}
	if d.Dep.FullAccess {
		// ClickHouse refuses GRANT ALL when the admin itself lacks a single right.
		rights = []string{"CURRENT GRANTS ON *.*"}
	}
	// One statement, so a service that runs loses no right in between. It also takes
	// back what the user got before full_access was turned off.
	statements = append(statements, fmt.Sprintf("GRANT %s TO `%s` WITH REPLACE OPTION", strings.Join(rights, ", "), user))
	for _, statement := range statements {
		if err := d.conn.Exec(ctx, statement); err != nil {
			return d.Fail(err, "create the databases")
		}
	}
	return nil
}

func (d *driver) Reset(ctx context.Context, t core.Tenant) error {
	if err := d.Remove(ctx, t.Env); err != nil {
		return err
	}
	return d.Create(ctx, t)
}

func (d *driver) Remove(ctx context.Context, env core.EnvID) error {
	if err := d.dropUser(ctx, env); err != nil {
		return d.Fail(err, "remove the user")
	}
	names, err := d.names(ctx, "SELECT name, toUInt64(0) FROM system.databases")
	if err != nil {
		return d.Fail(err, "list the databases")
	}
	// The server refuses to drop large tables and tables that others refer to, unless told otherwise.
	force := clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{
		"max_table_size_to_drop": 0, "max_partition_size_to_drop": 0,
		"check_table_dependencies": 0, "check_referential_table_dependencies": 0,
	}))
	for _, db := range names {
		if db.Env != env {
			continue
		}
		if err := d.exec(force, "DROP DATABASE IF EXISTS `%s` SYNC", db.Resource); err != nil {
			return d.Fail(err, "drop the databases")
		}
	}
	return nil
}

func (d *driver) Rotate(ctx context.Context, t core.Tenant) error {
	// An open connection survives a password change, but not the loss of its
	// user, even if the name comes back.
	if err := d.dropUser(ctx, t.Env); err != nil {
		return d.Fail(err, "rotate the credentials")
	}
	return d.Create(ctx, t)
}

func (d *driver) dropUser(ctx context.Context, env core.EnvID) error {
	user := d.User(env)
	if err := d.exec(ctx, "DROP USER IF EXISTS `%s`", user); err != nil {
		return err
	}
	return d.exec(ctx, "KILL QUERY WHERE user = '%s' ASYNC", user)
}

func (d *driver) List(ctx context.Context) ([]core.Tenancy, error) {
	databases, err := d.names(ctx, `SELECT d.name, sum(p.bytes_on_disk) FROM system.databases d
		LEFT JOIN (SELECT database, bytes_on_disk FROM system.parts) p ON p.database = d.name GROUP BY d.name ORDER BY d.name`)
	if err != nil {
		return nil, d.Fail(err, "list the databases")
	}
	users, err := d.names(ctx, "SELECT name, toUInt64(0) FROM system.users ORDER BY name")
	if err != nil {
		return nil, d.Fail(err, "list the users")
	}
	return append(databases, users...), nil
}

// names runs a query for (name, size) and keeps what belongs to this installation.
func (d *driver) names(ctx context.Context, query string) ([]core.Tenancy, error) {
	rows, err := d.conn.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Tenancy
	for rows.Next() {
		var name string
		var size uint64
		if err := rows.Scan(&name, &size); err != nil {
			return nil, err
		}
		if t, ok := d.Tenancy(name, int64(size)); ok {
			out = append(out, t)
		}
	}
	return out, rows.Err()
}

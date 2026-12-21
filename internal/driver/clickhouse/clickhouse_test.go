package clickhouse_test

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"bento/internal/core"
	"bento/internal/driver"
	"bento/internal/driver/drivertest"
)

const codeUnknownTable = 60

type session struct{ chdriver.Conn }

func (s session) Put(ctx context.Context, key, value string) error {
	if err := s.Exec(ctx, "CREATE TABLE IF NOT EXISTS kv (k String, v String) ENGINE = MergeTree ORDER BY k"); err != nil {
		return err
	}
	return s.Exec(ctx, "INSERT INTO kv VALUES (?, ?)", key, value)
}

func (s session) Get(ctx context.Context, key string) (value string, err error) {
	err = s.QueryRow(ctx, "SELECT v FROM kv WHERE k = ?", key).Scan(&value)
	if e, ok := errors.AsType[*clickhouse.Exception](err); errors.Is(err, sql.ErrNoRows) || ok && e.Code == codeUnknownTable {
		return "", drivertest.ErrNoKey
	}
	return value, err
}

func TestClickHouse(t *testing.T) {
	server := drivertest.Start(t, "clickhouse/clickhouse-server:25.8", []int{8123, 9000},
		"-e", "CLICKHOUSE_USER="+drivertest.AdminUser, "-e", "CLICKHOUSE_PASSWORD="+drivertest.AdminPass, "-e", "CLICKHOUSE_DEFAULT_ACCESS_MANAGEMENT=1")
	open := func(t *testing.T, n core.Naming, target core.ServerTarget) core.Driver {
		t.Helper()
		d, err := driver.NewFactory(n).Open(t.Context(), core.Dependency{Name: "clickhouse", Engine: core.EngineClickHouse, Ports: []int{8123, 9000}}, target)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	login := func(ctx context.Context, url string) (session, error) {
		opts, err := clickhouse.ParseDSN(url)
		if err != nil {
			return session{}, err
		}
		opts.MaxOpenConns = 1
		opts.DialContext = func(ctx context.Context, addr string) (net.Conn, error) { return server.Dial(ctx, "tcp", addr) }
		conn, err := clickhouse.Open(opts)
		return session{conn}, err
	}
	d := open(t, core.Naming{}, server.Target())
	defer d.Close()
	drivertest.Ready(t, d)

	drivertest.Contract(t, drivertest.Subject{
		Open: func(t *testing.T, n core.Naming) core.Driver { return open(t, n, server.Target()) },
		OpenBroken: func(t *testing.T, n core.Naming, after int) core.Driver {
			target := server.Target()
			target.Dial = drivertest.CutAfter(target.Dial, after)
			return open(t, n, target)
		},
		Login: func(ctx context.Context, url string) (drivertest.Session, error) { return login(ctx, url) },
	})

	t.Run("UserIsLimited", func(t *testing.T) {
		tenant := core.Tenant{Env: "aaaaaa", Databases: []string{"app"}, Password: "pa"}
		if err := d.Create(t.Context(), tenant); err != nil {
			t.Fatal(err)
		}
		defer d.Remove(context.WithoutCancel(t.Context()), tenant.Env)
		s, err := login(t.Context(), d.Outputs("clickhouse", tenant)["app.native_url"].V)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		for _, setting := range []string{"max_memory_usage_for_user", "max_concurrent_queries_for_user"} {
			var value uint64
			if err := s.QueryRow(t.Context(), "SELECT toUInt64(getSetting('"+setting+"'))").Scan(&value); err != nil || value == 0 {
				t.Errorf("%s = %d, %v", setting, value, err)
			}
			if err := s.Exec(t.Context(), "SET "+setting+" = 0"); err == nil {
				t.Errorf("a tenant may lift %s", setting)
			}
		}
		for _, statement := range []string{
			"CREATE DATABASE other", "CREATE USER other", "SELECT query FROM system.processes", "SELECT name FROM system.users",
			"SELECT * FROM url('http://127.0.0.1/', 'CSV', 'a Int')", "BACKUP DATABASE env_aaaaaa_app TO File('x')",
		} {
			if err := s.Exec(t.Context(), statement); err == nil {
				t.Errorf("%s was allowed", statement)
			}
		}
		// What migration tools do.
		for _, statement := range []string{
			"CREATE DATABASE IF NOT EXISTS env_aaaaaa_app",
			"CREATE TABLE t (a Int32) ENGINE = MergeTree ORDER BY a",
			"ALTER TABLE t ADD COLUMN b String",
			"CREATE MATERIALIZED VIEW v ENGINE = SummingMergeTree ORDER BY a AS SELECT a, count() AS n FROM t GROUP BY a",
			"INSERT INTO t VALUES (1, 'x')",
			"OPTIMIZE TABLE t FINAL",
			"RENAME TABLE t TO u",
			"DROP TABLE v",
		} {
			if err := s.Exec(t.Context(), statement); err != nil {
				t.Errorf("%s: %v", statement, err)
			}
		}
	})
}

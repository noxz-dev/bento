package clickhouse_test

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"slices"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"bento/internal/core"
	"bento/internal/driver"
	"bento/internal/driver/drivertest"
	"bento/internal/render"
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
		append([]string{"-e", "CLICKHOUSE_USER=" + drivertest.AdminUser, "-e", "CLICKHOUSE_PASSWORD=" + drivertest.AdminPass, "-e", "CLICKHOUSE_DEFAULT_ACCESS_MANAGEMENT=1", "--"},
			render.ClickHouseCommand(nil)...)...)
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
			"CREATE TABLE r (a Int32, v UInt32) ENGINE = ReplacingMergeTree(v) ORDER BY a SETTINGS index_granularity = 1024",
			"CREATE TABLE l (a Int32) ENGINE = Log",
			"CREATE VIEW w AS SELECT a FROM t",
			"CREATE MATERIALIZED VIEW m TO l AS SELECT a FROM t",
			"RENAME TABLE t TO u",
			"DROP TABLE v",
		} {
			if err := s.Exec(t.Context(), statement); err != nil {
				t.Errorf("%s: %v", statement, err)
			}
		}
	})

	t.Run("FullAccess", func(t *testing.T) {
		own, err := driver.NewFactory(core.Naming{}).Open(t.Context(), core.Dependency{Name: "clickhouse", Engine: core.EngineClickHouse, Ports: []int{8123, 9000}, FullAccess: true}, server.Target())
		if err != nil {
			t.Fatal(err)
		}
		defer own.Close()
		tenant := core.Tenant{Env: "dddddd", Databases: []string{"app"}, Password: "pd"}
		defer d.Remove(context.WithoutCancel(t.Context()), tenant.Env)
		// The setting may come to an environment that exists.
		if err := errors.Join(d.Create(t.Context(), tenant), own.Create(t.Context(), tenant)); err != nil {
			t.Fatal(err)
		}
		s, err := login(t.Context(), d.Outputs("clickhouse", tenant)["app.native_url"].V)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		for _, statement := range []string{
			"SELECT * FROM cluster('default', 'system', 'one')", "SELECT count() FROM system.processes", "SYSTEM FLUSH LOGS",
			"CREATE TABLE b (a Int32) ENGINE = Buffer('env_dddddd_app', 'x', 1, 1, 1, 1, 1, 1, 1)",
		} {
			if err := s.Exec(t.Context(), statement); err != nil {
				t.Errorf("%s: %v", statement, err)
			}
		}
		// Without a keeper it cannot succeed, but it may no longer be a missing right.
		err = s.Exec(t.Context(), "CREATE TABLE r (a Int32) ENGINE = ReplicatedMergeTree('/x', 'r') ORDER BY a")
		if e, ok := errors.AsType[*clickhouse.Exception](err); ok && e.Code == 497 {
			t.Error(err)
		}
	})

	// The shared server sits outside every gate, so a statement that makes it
	// connect somewhere is a way out of the environment.
	t.Run("NoWayOutOfTheServer", func(t *testing.T) {
		tenant := core.Tenant{Env: "bbbbbb", Databases: []string{"app"}, Password: "pb"}
		other := core.Tenant{Env: "cccccc", Databases: []string{"app"}, Password: "pc"}
		for _, x := range []core.Tenant{tenant, other} {
			if err := d.Create(t.Context(), x); err != nil {
				t.Fatal(err)
			}
			defer d.Remove(context.WithoutCancel(t.Context()), x.Env)
		}
		admin, err := login(t.Context(), "clickhouse://"+drivertest.AdminUser+":"+drivertest.AdminPass+"@clickhouse:9000/default")
		if err != nil {
			t.Fatal(err)
		}
		defer admin.Close()
		// A user from before this rule.
		for _, statement := range []string{"GRANT CREATE DICTIONARY ON env_bbbbbb_app.* TO env_bbbbbb", "CREATE TABLE env_cccccc_app.secrets (a Int32) ENGINE = MergeTree ORDER BY a"} {
			if err := admin.Exec(t.Context(), statement); err != nil {
				t.Fatal(err)
			}
		}
		if err := d.Create(t.Context(), tenant); err != nil {
			t.Fatal(err)
		}
		s, err := login(t.Context(), d.Outputs("clickhouse", tenant)["app.native_url"].V)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		const at = "127.0.0.1:1"
		refused := func(statement string, codes ...int32) {
			t.Helper()
			err := s.Exec(t.Context(), statement)
			if e, ok := errors.AsType[*clickhouse.Exception](err); !ok || !slices.Contains(codes, e.Code) {
				t.Errorf("%s: %v", statement, err)
			}
		}
		const denied, constraint = 497, 452
		refused("CREATE DICTIONARY x (a UInt64) PRIMARY KEY a SOURCE(HTTP(URL 'http://"+at+"/' FORMAT 'CSV')) LAYOUT(FLAT()) LIFETIME(0)", denied)
		refused("CREATE DICTIONARY x (a UInt64) PRIMARY KEY a SOURCE(CLICKHOUSE(DB 'env_cccccc_app' TABLE 'secrets')) LAYOUT(FLAT()) LIFETIME(0)", denied)
		for _, engine := range []string{
			"URL('http://" + at + "/', 'CSV')", "S3('http://" + at + "/bucket/x', 'CSV')", "MySQL('" + at + "', 'd', 't', 'u', 'p')", "PostgreSQL('" + at + "', 'd', 't', 'u', 'p')",
			"MongoDB('" + at + "', 'd', 'c', 'u', 'p')", "Redis('" + at + "') PRIMARY KEY a", "Kafka('" + at + "', 't', 'g', 'CSV')", "Distributed('default', 'env_cccccc_app', 'secrets')",
			"IcebergS3('http://" + at + "/bucket/x', 'a', 'b')", "DeltaLake('http://" + at + "/bucket/x', 'a', 'b')", "S3Queue('http://" + at + "/bucket/x', 'CSV') SETTINGS mode = 'unordered'", "ArrowFlight('" + at + "', 'x')",
			"File(CSV)", "Executable('x', 'CSV')",
			// These act on the other table with the rights of the server.
			"Buffer('env_cccccc_app', 'secrets', 1, 1, 1, 1, 1, 1, 1)", "Merge('env_cccccc_app', 'secrets')",
		} {
			refused("CREATE TABLE x (a Int32) ENGINE = "+engine, denied)
		}
		refused("CREATE TABLE x (a Int32) ENGINE = MergeTree ORDER BY a SETTINGS disk = disk(type = web, endpoint = 'http://127.0.0.1:8123/')", constraint)
		refused("ALTER USER env_bbbbbb SETTINGS NONE", denied)
		for _, function := range []string{
			"url('http://" + at + "/', 'CSV', 'a Int')", "s3('http://" + at + "/bucket/x', 'CSV', 'a Int')", "remote('" + at + "', 'd', 't')", "cluster('default', 'env_cccccc_app', 'secrets')",
			"mysql('" + at + "', 'd', 't', 'u', 'p')", "postgresql('" + at + "', 'd', 't', 'u', 'p')", "mongodb('" + at + "', 'd', 'c', 'u', 'p', 'a Int')", "redis('" + at + "', 'a', 'a Int')",
			"file('x', 'CSV', 'a Int')", "sqlite('x', 't')", "iceberg('http://" + at + "/bucket/x')", "deltaLake('http://" + at + "/bucket/x')",
			"hdfs('hdfs://" + at + "/x', 'CSV', 'a Int')", "azureBlobStorage('http://" + at + "/a', 'c', 'b', 'a', 'YQ==', 'CSV', 'auto', 'a Int')", "env_cccccc_app.secrets",
		} {
			refused("SELECT * FROM "+function, denied)
		}
		for _, engine := range []string{"PostgreSQL('" + at + "', 'd', 'u', 'p')", "MySQL('" + at + "', 'd', 'u', 'p')", "Filesystem('/')", "S3('http://" + at + "/bucket/')"} {
			refused("CREATE DATABASE env_bbbbbb_app ENGINE = "+engine, denied)
		}
	})
}

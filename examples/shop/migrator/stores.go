package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgx/v5"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// ---- PostgreSQL ---------------------------------------------------------------

type postgres struct{ conn *pgx.Conn }

func (p *postgres) connect(ctx context.Context, url string) (err error) {
	p.conn, err = pgx.Connect(ctx, url)
	return err
}

func (p *postgres) close(ctx context.Context) { _ = p.conn.Close(ctx) }

func (p *postgres) applied(ctx context.Context) (map[string]string, error) {
	// The lock lasts as long as the connection and keeps a second migrator waiting.
	if _, err := p.conn.Exec(ctx, "SELECT pg_advisory_lock(7001)"); err != nil {
		return nil, err
	}
	if _, err := p.conn.Exec(ctx, "CREATE TABLE IF NOT EXISTS schema_migrations (name text PRIMARY KEY, hash text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now())"); err != nil {
		return nil, err
	}
	rows, err := p.conn.Query(ctx, "SELECT name, hash FROM schema_migrations")
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	var name, hash string
	_, err = pgx.ForEachRow(rows, []any{&name, &hash}, func() error { out[name] = hash; return nil })
	return out, err
}

// apply runs a file and its record in one transaction.
func (p *postgres) apply(ctx context.Context, name, hash string, content []byte) error {
	tx, err := p.conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// The simple protocol takes a file with several statements.
	if _, err := p.conn.PgConn().Exec(ctx, string(content)).ReadAll(); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "INSERT INTO schema_migrations (name, hash) VALUES ($1, $2)", name, hash); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ---- MongoDB ------------------------------------------------------------------

type mongodb struct {
	client *mongo.Client
	db     *mongo.Database
}

const namespaceExists = 48

func (m *mongodb) connect(ctx context.Context, url string) error {
	name := databaseOf(url)
	if name == "" {
		return errors.New("the address names no database")
	}
	client, err := mongo.Connect(options.Client().ApplyURI(url))
	if err != nil {
		return err
	}
	if err := client.Ping(ctx, nil); err != nil {
		_ = client.Disconnect(ctx)
		return err
	}
	m.client, m.db = client, client.Database(name)
	return nil
}

func databaseOf(url string) string {
	_, rest, _ := strings.Cut(url, "://")
	_, rest, _ = strings.Cut(rest, "/")
	name, _, _ := strings.Cut(rest, "?")
	return name
}

func (m *mongodb) close(ctx context.Context) { _ = m.client.Disconnect(ctx) }

func (m *mongodb) applied(ctx context.Context) (map[string]string, error) {
	cur, err := m.db.Collection("schema_migrations").Find(ctx, bson.D{})
	if err != nil {
		return nil, err
	}
	var docs []struct {
		Name string `bson:"_id"`
		Hash string `bson:"hash"`
	}
	if err := cur.All(ctx, &docs); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, d := range docs {
		out[d.Name] = d.Hash
	}
	return out, nil
}

// apply runs a list of database commands. A crash can leave a file half done,
// and then its commands run again, so an existing collection is no error.
func (m *mongodb) apply(ctx context.Context, name, hash string, content []byte) error {
	var file struct {
		Commands []bson.D `bson:"commands"`
	}
	if err := bson.UnmarshalExtJSON([]byte(`{"commands":`+string(content)+`}`), false, &file); err != nil {
		return err
	}
	for _, c := range file.Commands {
		err := m.db.RunCommand(ctx, c).Err()
		if ce, ok := errors.AsType[mongo.CommandError](err); err != nil && !(ok && ce.Code == namespaceExists) {
			return err
		}
	}
	_, err := m.db.Collection("schema_migrations").InsertOne(ctx, bson.M{"_id": name, "hash": hash, "applied_at": time.Now().UTC()})
	return err
}

// ---- ClickHouse ---------------------------------------------------------------

type clickHouse struct{ conn driver.Conn }

func (c *clickHouse) connect(ctx context.Context, url string) error {
	opts, err := clickhouse.ParseDSN(url)
	if err != nil {
		return err
	}
	if c.conn, err = clickhouse.Open(opts); err != nil {
		return err
	}
	return c.conn.Ping(ctx)
}

func (c *clickHouse) close(context.Context) { _ = c.conn.Close() }

func (c *clickHouse) applied(ctx context.Context) (map[string]string, error) {
	if err := c.conn.Exec(ctx, "CREATE TABLE IF NOT EXISTS schema_migrations (name String, hash String, applied_at DateTime DEFAULT now()) ENGINE = MergeTree ORDER BY name"); err != nil {
		return nil, err
	}
	rows, err := c.conn.Query(ctx, "SELECT name, hash FROM schema_migrations")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var name, hash string
		if err := rows.Scan(&name, &hash); err != nil {
			return nil, err
		}
		out[name] = hash
	}
	return out, rows.Err()
}

// apply runs the statements one by one. ClickHouse has no transactions for
// this, so the files use IF NOT EXISTS and may run twice. A statement ends with
// a semicolon at the end of a line.
func (c *clickHouse) apply(ctx context.Context, name, hash string, content []byte) error {
	for statement := range strings.SplitSeq(string(content), ";\n") {
		if statement = strings.TrimSpace(statement); statement == "" {
			continue
		}
		if err := c.conn.Exec(ctx, statement); err != nil {
			return err
		}
	}
	return c.conn.Exec(ctx, "INSERT INTO schema_migrations (name, hash) VALUES (?, ?)", name, hash)
}

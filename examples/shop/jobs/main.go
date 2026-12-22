// Command jobs holds the platform team's two small jobs in one image. The first
// argument picks one.
package main

import (
	"context"
	_ "embed"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/jackc/pgx/v5"

	"shop.example/kit"
)

//go:embed VERSION
var version string

func main() {
	name := strings.Join(os.Args[1:], " ")
	kit.Main(name, strings.TrimSpace(version), func(ctx context.Context) error {
		switch name {
		case "bootstrap":
			return bootstrap(ctx)
		case "seed":
			// The shop needs no example data yet. The stage exists, so it can be filled later.
			slog.Info("nothing to load", "set", kit.EnvOr("SEED", "none"))
			return nil
		}
		return fmt.Errorf("want bootstrap or seed, not %q", name)
	})
}

// bootstrap creates the least a new shop needs: something to sell. It may run
// again, so it leaves existing products alone.
func bootstrap(ctx context.Context) error {
	var db *pgx.Conn
	url := kit.Env("DATABASE_URL")
	if err := kit.Retry(ctx, "PostgreSQL", func(ctx context.Context) (err error) { db, err = pgx.Connect(ctx, url); return err }); err != nil {
		return err
	}
	defer db.Close(ctx)
	tag, err := db.Exec(ctx, `INSERT INTO products (id, name, cents) VALUES
		('teapot', 'Teapot', 2400), ('mug', 'Mug', 900), ('kettle', 'Kettle', 3900) ON CONFLICT DO NOTHING`)
	if err == nil {
		slog.Info("products ready", "created", tag.RowsAffected())
	}
	return err
}

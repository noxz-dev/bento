// Command migrator brings PostgreSQL, MongoDB and ClickHouse to the schema of
// this version and ends. Each database remembers which files it has seen, so a
// second run does nothing. A database only moves forward: when an applied file
// was changed or is gone, the migrator refuses to run.
package main

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"strings"
	"time"

	"shop.example/kit"
)

//go:embed VERSION
var version string

//go:embed db
var files embed.FS

// store is one database with its own record of applied files.
type store interface {
	connect(ctx context.Context, url string) error
	applied(ctx context.Context) (map[string]string, error) // file name -> hash
	apply(ctx context.Context, name, hash string, content []byte) error
	close(ctx context.Context)
}

func main() {
	kit.Main("migrator", strings.TrimSpace(version), func(ctx context.Context) error {
		for _, t := range []struct {
			title, dir, variable string
			store                store
		}{
			{"PostgreSQL", "db/postgres", "POSTGRES_URL", &postgres{}},
			{"MongoDB", "db/mongodb", "MONGODB_URL", &mongodb{}},
			{"ClickHouse", "db/clickhouse", "CLICKHOUSE_URL", &clickHouse{}},
		} {
			url := kit.Env(t.variable)
			if err := kit.Retry(ctx, t.title, func(ctx context.Context) error { return t.store.connect(ctx, url) }); err != nil {
				return err
			}
			err := migrate(ctx, t.title, t.dir, t.store)
			t.store.close(ctx)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func migrate(ctx context.Context, title, dir string, s store) error {
	entries, err := fs.ReadDir(files, dir) // sorted by name
	if err != nil {
		return err
	}
	seen, err := s.applied(ctx)
	if err != nil {
		return fmt.Errorf("%s: read the applied migrations: %w", title, err)
	}
	have := map[string]bool{}
	for _, e := range entries {
		have[e.Name()] = true
	}
	for name := range seen {
		if !have[name] {
			return fmt.Errorf("%s: %s was applied, but this version does not have it", title, name)
		}
	}
	for _, e := range entries {
		content, err := files.ReadFile(path.Join(dir, e.Name()))
		if err != nil {
			return err
		}
		sum := sha256.Sum256(content)
		hash := hex.EncodeToString(sum[:])
		if old, ok := seen[e.Name()]; ok {
			if old != hash {
				return fmt.Errorf("%s: %s was changed after it was applied", title, e.Name())
			}
			continue
		}
		start := time.Now()
		if err := s.apply(ctx, e.Name(), hash, content); err != nil {
			return fmt.Errorf("%s: %s failed: %w", title, e.Name(), err)
		}
		slog.Info("migration applied", "store", title, "file", e.Name(), "ms", time.Since(start).Milliseconds())
	}
	slog.Info("up to date", "store", title, "files", len(entries))
	return nil
}

package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// ErrNewerSchema means a newer version of Bento wrote the database.
var ErrNewerSchema = errors.New("the database was written by a newer version of bento")

// migrations returns the scripts in order; the script at index i leads to schema
// version i+1. A released script is never edited, only followed by another.
func migrations() []string {
	names, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		panic(err)
	}
	scripts := make([]string, len(names))
	for i, name := range names {
		if want := fmt.Sprintf("migrations/%04d_", i+1); name[:len(want)] != want {
			panic("store: migration out of sequence: " + name)
		}
		b, err := migrationFiles.ReadFile(name)
		if err != nil {
			panic(err)
		}
		scripts[i] = string(b)
	}
	return scripts
}

// migrate applies the missing scripts, each in one transaction with its version
// number, so a crash leaves a complete older schema.
func migrate(ctx context.Context, db *sql.DB, scripts []string) error {
	version, err := schemaVersion(ctx, db)
	if err != nil {
		return err
	}
	if version > len(scripts) {
		return fmt.Errorf("%w: schema %d, this version knows %d", ErrNewerSchema, version, len(scripts))
	}
	if _, err := db.ExecContext(ctx, "PRAGMA journal_mode = WAL"); err != nil {
		return err
	}
	for i := version; i < len(scripts); i++ {
		if err := applyMigration(ctx, db, i+1, scripts[i]); err != nil {
			return fmt.Errorf("schema migration %d: %w", i+1, err)
		}
	}
	return nil
}

func applyMigration(ctx context.Context, db *sql.DB, version int, script string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Another process may have migrated between the first look and this lock.
	if current, err := schemaVersion(ctx, tx); err != nil || current >= version {
		return err
	}
	if _, err := tx.ExecContext(ctx, script); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", version)); err != nil {
		return err
	}
	return tx.Commit()
}

func schemaVersion(ctx context.Context, q queryer) (int, error) {
	v, _, err := value[int](ctx, q, "read schema version", "PRAGMA user_version")
	return v, err
}

// LatestSchema is the schema version that this program writes.
func LatestSchema() int { return len(migrations()) }

// SchemaVersion reads the version from the header of a database file. Opening the
// database could leave files behind that belong to the wrong user. While bento
// runs, a migration of the last moments may be missing here.
func SchemaVersion(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var header [100]byte
	if _, err := io.ReadFull(f, header[:]); err != nil || string(header[:16]) != "SQLite format 3\x00" {
		return 0, fmt.Errorf("%s is not a database", path)
	}
	return int(binary.BigEndian.Uint32(header[60:])), nil
}

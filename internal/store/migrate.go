package store

import (
	"context"
	"embed"
	"fmt"
	"io/fs"

	"github.com/jackc/pgx/v5/pgxpool"
)

// migrationFS holds every .sql file in migrations/, compiled into the binary.
//
//go:embed migrations/*.sql
var migrationFS embed.FS

// migrationLockID is an arbitrary constant for pg_advisory_lock, so two
// fleetd processes starting at once don't apply migrations concurrently.
const migrationLockID = 727_001

// Migrate applies, in filename order, every embedded migration that is not
// yet recorded in schema_migrations. Each migration runs in its own
// transaction together with its schema_migrations row, so a failure leaves
// no half-applied migration behind.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("migrate: acquire connection: %w", err)
	}
	defer conn.Release()

	// Advisory locks belong to the session (connection), so lock and unlock
	// must use the same connection.
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", migrationLockID); err != nil {
		return fmt.Errorf("migrate: lock: %w", err)
	}
	defer conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", migrationLockID)

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    text PRIMARY KEY,
		applied_at timestamptz NOT NULL DEFAULT now()
	)`); err != nil {
		return fmt.Errorf("migrate: create schema_migrations: %w", err)
	}

	// ReadDir returns entries sorted by filename, which is the apply order.
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return fmt.Errorf("migrate: read embedded migrations: %w", err)
	}
	for _, e := range entries {
		version := e.Name()
		var applied bool
		err := conn.QueryRow(ctx,
			"SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)", version).Scan(&applied)
		if err != nil {
			return fmt.Errorf("migrate: check %s: %w", version, err)
		}
		if applied {
			continue
		}
		sql, err := fs.ReadFile(migrationFS, "migrations/"+version)
		if err != nil {
			return fmt.Errorf("migrate: read %s: %w", version, err)
		}
		if err := applyMigration(ctx, conn, version, string(sql)); err != nil {
			return err
		}
	}
	return nil
}

func applyMigration(ctx context.Context, conn *pgxpool.Conn, version, sql string) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("migrate %s: begin: %w", version, err)
	}
	// Rollback after a successful Commit is a no-op, so deferring it is the
	// usual way to guarantee cleanup on every error path.
	defer tx.Rollback(ctx)

	// With no arguments pgx uses the simple query protocol, which allows a
	// file to contain several statements.
	if _, err := tx.Exec(ctx, sql); err != nil {
		return fmt.Errorf("migrate %s: %w", version, err)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO schema_migrations (version) VALUES ($1)", version); err != nil {
		return fmt.Errorf("migrate %s: record version: %w", version, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("migrate %s: commit: %w", version, err)
	}
	return nil
}

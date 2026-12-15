//go:build !lite

package storage

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const migrationAdvisoryLockKey int64 = 9021001

// RunMigrations executes unapplied SQL migration files from the provided filesystem in order.
// It tracks applied migrations in a schema_migrations table to ensure each file runs at most once.
// This is a simple forward-only migration runner for development and testing.
// Production should use Atlas for proper migration management.
func (db *DB) RunMigrations(ctx context.Context, migrationsFS fs.FS) (runErr error) {
	// Keep the SQL and the session lock on the same connection. A second
	// checkout deadlocks a one-connection pool and could let SQL continue
	// after losing the lock session. This requires a direct or session-pooled DSN.
	lease, err := db.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("storage: acquire connection for migration advisory lock: %w", err)
	}
	defer lease.Release()
	conn := lease.Conn()

	var gotLock bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, migrationAdvisoryLockKey).Scan(&gotLock); err != nil {
		// A canceled request may already have acquired the session lock.
		// Close the connection before Release so the pool cannot reuse it.
		_ = conn.Close(ctx)
		return fmt.Errorf("storage: acquire migration advisory lock: %w", err)
	}
	if !gotLock {
		return fmt.Errorf("storage: migrations already running in another process")
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		var released bool
		err := conn.QueryRow(cleanup, `SELECT pg_advisory_unlock($1)`, migrationAdvisoryLockKey).Scan(&released)
		if err == nil && !released {
			err = errors.New("session no longer owns the lock")
		}
		if err != nil {
			_ = conn.Close(cleanup)
			runErr = errors.Join(runErr, fmt.Errorf("storage: release migration advisory lock: %w", err))
		}
	}()

	// Ensure the tracking table exists. This is idempotent.
	if _, err := conn.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)
	`); err != nil {
		return fmt.Errorf("storage: create schema_migrations: %w", err)
	}

	// Load the set of already-applied migrations.
	applied, err := loadAppliedMigrations(ctx, conn)
	if err != nil {
		return fmt.Errorf("storage: load applied migrations: %w", err)
	}

	entries, err := fs.ReadDir(migrationsFS, ".")
	if err != nil {
		return fmt.Errorf("storage: read migrations dir: %w", err)
	}

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name() < entries[j].Name()
	})

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}

		name := entry.Name()
		if applied[name] {
			db.logger.Debug("migration already applied, skipping", "file", name)
			continue
		}

		content, err := fs.ReadFile(migrationsFS, name)
		if err != nil {
			return fmt.Errorf("storage: read migration %s: %w", name, err)
		}

		// Starting a transaction with a canceled context causes pgx to
		// discard the session before we can release its lock.
		if err := ctx.Err(); err != nil {
			return err
		}
		db.logger.Info("running migration", "file", name)

		sql := string(content)
		if isTxModeNone(sql) {
			// Migrations with "-- atlas:txmode none" contain statements like
			// CREATE INDEX CONCURRENTLY that cannot run inside a transaction.
			// Execute them directly, then record separately.
			if err := db.runMigrationNoTx(ctx, conn, name, sql); err != nil {
				return err
			}
		} else {
			// Execute and record the migration within a single transaction so a
			// failure between execution and recording can't leave an applied-but-
			// unrecorded migration.
			if err := runMigrationTx(ctx, conn, name, sql); err != nil {
				return err
			}
		}
	}

	return nil
}

// isTxModeNone detects the Atlas "-- atlas:txmode none" directive in a migration.
// Migrations with this directive contain statements (e.g. CREATE INDEX CONCURRENTLY)
// that PostgreSQL forbids inside a transaction block.
func isTxModeNone(sql string) bool {
	for _, line := range strings.Split(sql, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "-- atlas:txmode none" {
			return true
		}
		// Stop scanning after the comment header ends to avoid false positives
		// in SQL content. A non-comment, non-empty line means we're past the header.
		if trimmed != "" && !strings.HasPrefix(trimmed, "--") {
			break
		}
	}
	return false
}

// runMigrationNoTx executes a migration outside a transaction (for statements
// like CREATE INDEX CONCURRENTLY) and then records it in schema_migrations.
//
// IMPORTANT: txmode-none migrations MUST be fully idempotent (IF NOT EXISTS /
// IF EXISTS) because there is an unavoidable window between execution and
// recording where a crash would leave the migration applied but unrecorded.
// On restart, the migration runner will re-execute it (#62).
//
// The recording step retries up to 3 times to reduce the probability of this
// window, but it cannot be eliminated without a transaction (which is
// incompatible with statements like CREATE INDEX CONCURRENTLY).
func (db *DB) runMigrationNoTx(ctx context.Context, conn *pgx.Conn, name, sql string) error {
	if _, err := conn.Exec(ctx, sql); err != nil {
		return fmt.Errorf("storage: execute migration %s (no-tx): %w", name, err)
	}

	// Retry the recording INSERT to minimize the applied-but-unrecorded window.
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		if _, err := conn.Exec(ctx,
			`INSERT INTO schema_migrations (version) VALUES ($1) ON CONFLICT DO NOTHING`, name,
		); err != nil {
			lastErr = err
			db.logger.Warn("migration recording attempt failed",
				"file", name, "attempt", attempt, "error", err)
			continue
		}
		return nil
	}
	// If all retries fail, log at error level so operators notice.
	// The migration SQL already executed — next restart will re-run it,
	// which is safe only if the migration is idempotent.
	return fmt.Errorf("storage: record migration %s (no-tx) after 3 attempts: %w", name, lastErr)
}

// runMigrationTx executes a migration and records it in schema_migrations within
// a single transaction. If either step fails, both are rolled back.
func runMigrationTx(ctx context.Context, conn *pgx.Conn, name, sql string) error {
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return fmt.Errorf("storage: execute migration %s: %w", name, err)
		}

		if _, err := tx.Exec(ctx,
			`INSERT INTO schema_migrations (version) VALUES ($1) ON CONFLICT DO NOTHING`, name,
		); err != nil {
			return fmt.Errorf("storage: record migration %s: %w", name, err)
		}
		return nil
	})
}

// loadAppliedMigrations returns the set of migration filenames already recorded
// in the schema_migrations table.
func loadAppliedMigrations(ctx context.Context, conn *pgx.Conn) (map[string]bool, error) {
	rows, err := conn.Query(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	applied := make(map[string]bool)
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		applied[v] = true
	}
	return applied, rows.Err()
}

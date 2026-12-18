// Package sqlite provides a SQLite-backed implementation of storage.Store
// for Akashi's local-lite mode. It requires no external infrastructure
// (no Docker, no Postgres, no Qdrant, no Ollama) and starts in under 3 seconds.
//
// See ADR-009 for the architectural rationale behind this backend.
package sqlite

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite" // pure-Go SQLite driver

	"github.com/ashita-ai/akashi/internal/storage"
)

//go:embed schema.sql
var schemaSQL string

// LiteDB is a SQLite-backed storage.Store implementation.
type LiteDB struct {
	db     *sql.DB
	logger *slog.Logger
}

// New opens (or creates) a SQLite database at path and applies the schema.
// Pass ":memory:" for an in-memory database (useful for tests).
func New(ctx context.Context, path string, logger *slog.Logger) (*LiteDB, error) {
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil { //nolint:gosec // same user-data permissions as other local storage
			return nil, fmt.Errorf("sqlite: create directory: %w", err)
		}
	}
	db, err := openDB(path, false)
	if err != nil {
		return nil, err
	}

	// Enable WAL mode and foreign keys.
	for _, pragma := range []string{
		"PRAGMA journal_mode = WAL",
		"PRAGMA foreign_keys = ON",
	} {
		if _, err := db.ExecContext(ctx, pragma); err != nil {
			db.Close() //nolint:errcheck,gosec // best-effort cleanup on error path
			return nil, fmt.Errorf("sqlite: %s: %w", pragma, err)
		}
	}

	// Upgrade existing databases and initialize new ones atomically.
	if err := applySchema(ctx, db); err != nil {
		db.Close() //nolint:errcheck,gosec // best-effort cleanup on error path
		return nil, fmt.Errorf("sqlite: apply schema: %w", err)
	}

	return &LiteDB{db: db, logger: logger}, nil
}

// OpenReadOnly checks the existing schema without initializing or upgrading
// it. Use normal WAL locking so diagnostics see the latest committed state.
func OpenReadOnly(ctx context.Context, path string, logger *slog.Logger) (*LiteDB, error) {
	db, err := openDB(path, true)
	if err != nil {
		return nil, err
	}
	l := &LiteDB{db: db, logger: logger}
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		l.Close(ctx)
		return nil, fmt.Errorf("sqlite: read schema version: %w", err)
	}
	if version != schemaVersion {
		l.Close(ctx)
		return nil, fmt.Errorf("sqlite: schema version %d, expected %d. Check the binary version and test upgrades on a backup copy", version, schemaVersion)
	}
	return l, nil
}

func openDB(path string, readOnly bool) (*sql.DB, error) {
	dsn := path
	if path != ":memory:" || readOnly {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		// A filename may contain URL delimiters. Never interpret them as options.
		filename := (&url.URL{Path: filepath.ToSlash(abs)}).EscapedPath()
		options := "_txlock=immediate"
		if readOnly {
			options = "mode=ro"
		}
		dsn = "file:" + filename + "?" + options + "&_pragma=busy_timeout(5000)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("sqlite: open %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// Ping checks database connectivity.
func (l *LiteDB) Ping(ctx context.Context) error {
	return l.db.PingContext(ctx)
}

// Close shuts down the database connection.
func (l *LiteDB) Close(_ context.Context) {
	if err := l.db.Close(); err != nil {
		l.logger.Warn("sqlite: close", "error", err)
	}
}

// RawDB returns the underlying *sql.DB for use by cross-cutting concerns
// (search index, conflict scorer) that need direct database access.
func (l *LiteDB) RawDB() *sql.DB {
	return l.db
}

// Compile-time assertion: *LiteDB satisfies storage.Store.
var _ storage.Store = (*LiteDB)(nil)

// Package testutil provides shared test infrastructure for integration tests
// that require a TimescaleDB container with pgvector.
//
// Usage in TestMain:
//
//	func TestMain(m *testing.M) {
//	    tc := testutil.MustStartTimescaleDB()
//	    code := m.Run()
//	    tc.Terminate()
//	    os.Exit(code)
//	}
package testutil

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/migrations"
)

// TestContainer wraps a testcontainers container with a DSN for connecting.
type TestContainer struct {
	Container testcontainers.Container
	DSN       string
}

// MustStartTimescaleDB starts a TimescaleDB container with pgvector and timescaledb
// extensions pre-created. Calls os.Exit(1) on failure (suitable for TestMain).
func MustStartTimescaleDB() *TestContainer {
	ctx := context.Background()

	req := testcontainers.ContainerRequest{
		Image:        "timescale/timescaledb:latest-pg18",
		ExposedPorts: []string{"5432/tcp"},
		Env: map[string]string{
			"POSTGRES_USER":     "akashi",
			"POSTGRES_PASSWORD": "akashi",
			"POSTGRES_DB":       "akashi",
		},
		WaitingFor: wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).
			WithStartupTimeout(60 * time.Second),
	}

	// Multiple test packages run in parallel and race to create the
	// testcontainers reaper ("Ryuk"). The loser gets a Docker "name
	// already in use" error that is transient — the reaper becomes
	// available once the winner finishes creating it. Retry a few
	// times with a short backoff to handle this.
	var container testcontainers.Container
	var err error
	for attempt := range 5 {
		container, err = testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
			ContainerRequest: req,
			Started:          true,
		})
		if err == nil {
			break
		}
		// A failed wait may still return a container. Clean it up before
		// retrying or exiting, since os.Exit skips deferred cleanup.
		if container != nil {
			_ = container.Terminate(ctx)
		}
		if !strings.Contains(err.Error(), "is already in use") {
			break
		}
		fmt.Fprintf(os.Stderr, "testutil: reaper conflict (attempt %d/5), retrying...\n", attempt+1)
		time.Sleep(time.Duration(attempt+1) * time.Second)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "testutil: failed to start container: %v\n", err)
		os.Exit(1)
	}

	startup, cancel := context.WithTimeout(ctx, 45*time.Second)
	dsn, err := bootstrapPostgres(startup, container)
	cancel()
	if err != nil {
		_ = container.Terminate(ctx)
		fmt.Fprintf(os.Stderr, "testutil: bootstrap TimescaleDB: %v\n", err)
		os.Exit(1)
	}
	return &TestContainer{Container: container, DSN: dsn}
}

// Docker can report the final startup log before the mapped port is
// available. Resolve the endpoint on each attempt and use the authenticated
// connection itself as the readiness check. SQL errors are not retried.
func bootstrapPostgres(ctx context.Context, container testcontainers.Container) (string, error) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		endpoint, err := container.PortEndpoint(ctx, "5432/tcp", "")
		if err == nil {
			dsn := "postgres://akashi:akashi@" + endpoint + "/akashi?sslmode=disable"
			var conn *pgx.Conn
			conn, err = pgx.Connect(ctx, dsn)
			if err == nil {
				// Register the extensions before any pool's AfterConnect hook runs.
				defer func() { _ = conn.Close(ctx) }()
				for _, ext := range []string{"vector", "timescaledb"} {
					if _, err := conn.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS "+ext); err != nil {
						return "", fmt.Errorf("create %s extension: %w", ext, err)
					}
				}
				return dsn, nil
			}
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("waiting for PostgreSQL: %w (last attempt: %v)", ctx.Err(), err)
		case <-ticker.C:
		}
	}
}

// NewTestDB creates a storage.DB connected to this container and runs all migrations.
func (tc *TestContainer) NewTestDB(ctx context.Context, logger *slog.Logger) (*storage.DB, error) {
	db, err := storage.New(ctx, tc.DSN, "", logger, storage.PoolOptions{})
	if err != nil {
		return nil, fmt.Errorf("testutil: create DB: %w", err)
	}
	if err := db.RunMigrations(ctx, migrations.FS); err != nil {
		db.Close(ctx)
		return nil, fmt.Errorf("testutil: run migrations: %w", err)
	}
	return db, nil
}

// Terminate stops and removes the container.
func (tc *TestContainer) Terminate() {
	_ = tc.Container.Terminate(context.Background())
}

// TestLogger returns a logger configured for test output (warns only).
func TestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
}

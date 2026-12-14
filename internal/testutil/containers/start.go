// Package containers starts disposable test services without importing
// storage, so packages used by storage can use the same setup.
package containers

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// Testcontainers normally derives the session from the parent go command.
// When packages run sequentially the previous package's reaper can delete
// the next package's containers during startup. Give each test process its
// own cleanup session before the first provider reads its configuration.
// Honor an explicit shared session set by the runner.
var configureSession = sync.OnceValue(func() error {
	const key = "TESTCONTAINERS_SESSION_ID"
	if os.Getenv(key) != "" {
		return nil
	}
	return os.Setenv(key, uuid.NewString())
})

// Start returns a running container. The caller owns successful starts.
func Start(ctx context.Context, req testcontainers.ContainerRequest) (testcontainers.Container, error) {
	if err := configureSession(); err != nil {
		return nil, fmt.Errorf("configure testcontainers session: %w", err)
	}
	return start(ctx, func() (testcontainers.Container, error) {
		return testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
			ContainerRequest: req, Started: true,
		})
	})
}

func start(ctx context.Context, create func() (testcontainers.Container, error)) (testcontainers.Container, error) {
	const attempts = 5
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		container, err := create()
		if err == nil {
			return container, nil
		}
		// A failed wait may still return a container, even after cancellation.
		if container != nil {
			terminate(container)
		}
		if attempt == attempts || !reaperRace(err) {
			return nil, err
		}
		fmt.Fprintf(os.Stderr, "testutil: reaper conflict (attempt %d/%d), retrying...\n", attempt, attempts)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(attempt) * time.Second):
		}
	}
}

func terminate(container testcontainers.Container) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = container.Terminate(ctx)
}

// If the runner explicitly shares a reaper, a new process
// can find it mid-creation or mid-removal as the last client disconnects.
// Testcontainers wraps these Docker states in untyped errors.
func reaperRace(err error) bool {
	msg := err.Error()
	return (strings.Contains(msg, "reaper_") && strings.Contains(msg, "is already in use")) ||
		(strings.Contains(msg, "wait for reaper ") && strings.Contains(msg, `unexpected container status "removing"`))
}

// TimescaleDB returns a PostgreSQL container and authenticated DSN after
// installing extensions required by the pool's connection hooks.
func TimescaleDB(ctx context.Context) (testcontainers.Container, string, error) {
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

	container, err := Start(ctx, req)
	if err != nil {
		return nil, "", err
	}
	startup, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	dsn, err := bootstrapPostgres(startup, container)
	if err != nil {
		terminate(container)
		return nil, "", fmt.Errorf("bootstrap PostgreSQL: %w", err)
	}
	return container, dsn, nil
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

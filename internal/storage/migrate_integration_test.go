//go:build !lite && integration

package storage_test

import (
	"context"
	"io/fs"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/testutil"
)

// Use a fresh schema in TestMain's disposable database. The ordinary test
// pool remains available as an independent contender for the advisory lock.
func migrationPool(t *testing.T, size int32) *storage.DB {
	t.Helper()
	schema := "migration_" + uuid.New().String()[:8]
	_, err := testDB.Pool().Exec(t.Context(), "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	db, err := storage.New(t.Context(), testTC.DSN+"&search_path="+schema+",public", "", testutil.TestLogger(), storage.PoolOptions{MaxConns: size})
	require.NoError(t, err)
	t.Cleanup(func() { db.Close(context.Background()) })
	return db
}

func TestRunMigrationsSingleConnection(t *testing.T) {
	db := migrationPool(t, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	files := fstest.MapFS{
		"001_table.sql": {Data: []byte(`CREATE TABLE probe (kind text, pid int, locked boolean CHECK (locked));
			INSERT INTO probe SELECT 'tx', pg_backend_pid(), EXISTS (
				SELECT 1 FROM pg_locks WHERE locktype='advisory' AND pid=pg_backend_pid() AND granted);`)},
		"002_index.sql": {Data: []byte("-- atlas:txmode none\nCREATE UNIQUE INDEX CONCURRENTLY probe_kind ON probe(kind)")},
		"003_insert.sql": {Data: []byte(`-- atlas:txmode none
			INSERT INTO probe SELECT 'no-tx', pg_backend_pid(), EXISTS (
				SELECT 1 FROM pg_locks WHERE locktype='advisory' AND pid=pg_backend_pid() AND granted);`)},
	}
	require.NoError(t, db.RunMigrations(ctx, files))
	require.NoError(t, db.RunMigrations(ctx, files), "non-idempotent SQL must be skipped on restart")
	var rows, sessions, versions int
	require.NoError(t, db.Pool().QueryRow(ctx, `SELECT count(*), count(DISTINCT pid),
		(SELECT count(*) FROM schema_migrations) FROM probe`).Scan(&rows, &sessions, &versions))
	require.Equal(t, 2, rows)
	require.Equal(t, 1, sessions)
	require.Equal(t, len(files), versions)
	require.NoError(t, testDB.RunMigrations(ctx, fstest.MapFS{}), "another pool must be able to acquire the lock")
}

func TestRunMigrationsRollback(t *testing.T) {
	db := migrationPool(t, 2)
	files := fstest.MapFS{"001_bad.sql": {Data: []byte("CREATE TABLE bad (id int); SELECT 1/0;")}}
	require.ErrorContains(t, db.RunMigrations(t.Context(), files), "001_bad.sql")
	var rolledBack bool
	require.NoError(t, db.Pool().QueryRow(t.Context(), `SELECT to_regclass('bad') IS NULL
		AND NOT EXISTS(SELECT 1 FROM schema_migrations WHERE version='001_bad.sql')`).Scan(&rolledBack))
	require.True(t, rolledBack)
	require.NoError(t, testDB.RunMigrations(t.Context(), fstest.MapFS{}))
}

// Trigger a second runner after the first has the lock, without sleeps.
type observingFS struct {
	fstest.MapFS
	observe func()
}

func (f observingFS) ReadDir(name string) ([]fs.DirEntry, error) {
	f.observe()
	return f.MapFS.ReadDir(name)
}

func TestRunMigrationsExclusionAndCancellation(t *testing.T) {
	db := migrationPool(t, 2)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	files := observingFS{
		MapFS: fstest.MapFS{"001_pending.sql": {Data: []byte("SELECT 1")}},
		observe: func() {
			require.ErrorContains(t, testDB.RunMigrations(t.Context(), fstest.MapFS{}), "migrations already running")
			cancel()
		},
	}
	require.ErrorIs(t, db.RunMigrations(ctx, files), context.Canceled)
	require.NoError(t, testDB.RunMigrations(t.Context(), fstest.MapFS{}), "cleanup must survive caller cancellation")
}

func TestRunMigrationsLostLock(t *testing.T) {
	db := migrationPool(t, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var before, after int
	require.NoError(t, db.Pool().QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&before))
	// Simulate loss of backend session state. pg_advisory_unlock returns
	// false without a SQL error when the session no longer owns the lock.
	files := fstest.MapFS{"001_reset.sql": {Data: []byte("SELECT pg_advisory_unlock_all()")}}
	require.ErrorContains(t, db.RunMigrations(ctx, files), "release migration advisory lock")
	require.NoError(t, db.Pool().QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&after))
	require.NotEqual(t, before, after, "a session with uncertain lock state must be discarded")
	require.NoError(t, testDB.RunMigrations(ctx, fstest.MapFS{}))
}

package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"modernc.org/sqlite"
)

func TestUpgradeRollsBackLegacyPreparation(t *testing.T) {
	path := legacyPath(t, "reconciles")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	// An unfamiliar link layout is discovered after adding columns and
	// backfilling projects on earlier tables.
	_, err = db.Exec(`
		ALTER TABLE decision_supersedes ADD COLUMN extra TEXT;
		UPDATE decision_supersedes SET extra='preserve me' WHERE org_id='org';`)
	require.NoError(t, err)
	_, err = New(t.Context(), path, slog.Default())
	require.ErrorContains(t, err, "prepare legacy SQLite tables: unrecognized decision_supersedes schema")

	checkScalar(t, db, "PRAGMA user_version", "0")
	checkScalar(t, db, "SELECT count(*) FROM pragma_table_info('decisions') WHERE name='outcome_score'", "0")
	checkScalar(t, db, "SELECT count(*) FROM pragma_table_info('scored_conflicts') WHERE name IN ('project_a','project_b')", "0")
	checkScalar(t, db, "SELECT extra FROM decision_supersedes WHERE org_id='org' AND superseding_id='b'", "preserve me")
}

func TestUpgradeRollsBackHistoryRewrite(t *testing.T) {
	path := legacyPath(t, "reconciles")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	// Abort only the last UPDATE. The preceding 'acknowledged' rewrite
	// and the link table rebuild must also roll back.
	_, err = db.Exec(`
		UPDATE scored_conflicts SET status='wont_fix' WHERE org_id='org' AND id='review';
		CREATE TRIGGER reject_rewrite BEFORE UPDATE OF status ON scored_conflicts
		WHEN OLD.status='wont_fix'
		BEGIN SELECT RAISE(ABORT, 'status locked'); END;`)
	require.NoError(t, err)
	_, err = New(t.Context(), path, slog.Default())
	require.ErrorContains(t, err, "upgrade decision and conflict history")
	require.ErrorContains(t, err, "status locked")

	checkScalar(t, db, "PRAGMA user_version", "0")
	checkScalar(t, db, "SELECT status FROM scored_conflicts WHERE org_id='org' AND id='pending'", "acknowledged")
	checkScalar(t, db, "SELECT count(*) FROM pragma_table_info('decision_supersedes') WHERE name='suggested_by'", "0")
	checkScalar(t, db, "SELECT relationship FROM decision_supersedes WHERE org_id='org' AND superseding_id='b'", "reconciles")

	_, err = db.Exec("DROP TRIGGER reject_rewrite")
	require.NoError(t, err)
	lite, err := New(t.Context(), path, slog.Default())
	require.NoError(t, err)
	defer lite.Close(t.Context())
	checkScalar(t, db, "SELECT status FROM scored_conflicts WHERE org_id='org' AND id='pending'", "open")
	checkScalar(t, db, "SELECT status || '/' || resolution_note FROM scored_conflicts WHERE org_id='org' AND id='review'", "false_positive/preserve me")
}

// SQLite triggers cannot intercept a PRAGMA. Wrap just this test's connection
// so the table rebuild runs in SQLite and only the version write fails.
type rejectVersionConnector string

func (rejectVersionConnector) Driver() driver.Driver { return &sqlite.Driver{} }

func (c rejectVersionConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.Driver().Open(string(c))
	if err != nil {
		return nil, err
	}
	return rejectVersionConn{conn}, nil
}

type rejectVersionConn struct{ driver.Conn }

func (rejectVersionConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if strings.HasPrefix(query, "PRAGMA user_version") {
		return nil, errors.New("version write rejected")
	}
	return nil, driver.ErrSkip // database/sql prepares and executes the statement normally.
}

func TestUpgradeRollsBackOnVersionWriteFailure(t *testing.T) {
	path := v1Path(t)
	db := sql.OpenDB(rejectVersionConnector(path))
	defer func() { require.NoError(t, db.Close()) }()

	err := applySchema(t.Context(), db)
	require.ErrorContains(t, err, "set SQLite schema version: version write rejected")
	require.Zero(t, db.Stats().InUse, "upgrade must release the transaction on failure")
	checkScalar(t, db, "PRAGMA user_version", "1")
	checkScalar(t, db, "SELECT count(*) FROM pragma_table_info('conflict_groups') WHERE name='scope_key'", "0")
	checkScalar(t, db, "SELECT count(*) FROM pragma_table_info('decision_bindings')", "0")
	checkScalar(t, db, "SELECT group_topic FROM conflict_groups WHERE org_id='org' AND id='original'", "Cache")
}

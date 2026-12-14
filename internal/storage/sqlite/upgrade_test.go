package sqlite

import (
	"database/sql"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Recreate a mixture of legacy generations, as produced when opening a
// pre-assessment database with the first reconciliation-aware binary.
func legacyPath(t *testing.T, relation string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	_, err = db.Exec(schemaSQL)
	require.NoError(t, err)
	_, err = db.Exec(`
		DROP INDEX idx_assessments_auto_unique;
		ALTER TABLE decision_assessments DROP COLUMN source;
		ALTER TABLE decisions DROP COLUMN precedent_reason;
		ALTER TABLE decisions DROP COLUMN outcome_score;
		ALTER TABLE decision_claims DROP COLUMN category;
		ALTER TABLE conflict_groups DROP COLUMN group_topic;
		ALTER TABLE scored_conflicts DROP COLUMN project_a;
		ALTER TABLE scored_conflicts DROP COLUMN project_b;
		DROP TABLE decision_supersedes;
		CREATE TABLE decision_supersedes (
			superseding_id TEXT, superseded_id TEXT, org_id TEXT, relationship TEXT,
			is_primary INTEGER, recorded_at TEXT, PRIMARY KEY(superseding_id,superseded_id)
		);
		INSERT INTO organizations(id,name,slug) VALUES ('org','o','o');
		INSERT INTO agent_runs(id,agent_id,org_id,started_at) VALUES ('run','agent','org','2025-01-01');
		INSERT INTO decisions(id,org_id,run_id,agent_id,decision_type,outcome,confidence,project)
		VALUES ('a','org','run','agent','config','Enable TLS',1,'billing'),
		       ('b','org','run','agent','config','Disable TLS',1,'billing'),
		       ('c','org','run','agent','config','Other',1,'billing');
		INSERT INTO scored_conflicts(id,org_id,decision_a_id,decision_b_id,agent_a,agent_b,status,resolution_note)
		VALUES ('review','org','a','b','agent','agent','resolved','preserve me'),
		       ('pending','org','a','c','agent','agent','acknowledged',NULL);
		INSERT INTO decision_assessments (id,decision_id,org_id,assessor_agent_id,outcome)
		VALUES ('assessment','a','org','agent','correct');
	`)
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO decision_supersedes VALUES ('b','a','org',?,1,'2025-01-02')", relation)
	require.NoError(t, err)
	return path
}

func TestUpgradePreservesLegacyReviewsAndRevisions(t *testing.T) {
	path := legacyPath(t, "reconciles")
	for i := 0; i < 2; i++ {
		lite, err := New(t.Context(), path, slog.Default())
		require.NoError(t, err)
		db := lite.RawDB()
		checkScalar(t, db, "PRAGMA user_version", "1")
		checkScalar(t, db, "SELECT outcome FROM decisions WHERE id='a' AND org_id='org'", "Enable TLS")
		checkScalar(t, db, "SELECT project_a || '/' || project_b || '/' || status || '/' || resolution_note FROM scored_conflicts WHERE id='review' AND org_id='org'", "billing/billing/resolved/preserve me")
		checkScalar(t, db, "SELECT status FROM scored_conflicts WHERE id='pending' AND org_id='org'", "open")
		checkScalar(t, db, "SELECT source FROM decision_assessments WHERE id='assessment' AND org_id='org'", "manual")
		checkScalar(t, db, "SELECT relationship || '/' || recorded_at FROM decision_supersedes WHERE org_id='org' AND superseding_id='b'", "reconciles/2025-01-02")
		if i == 0 {
			_, err = db.Exec("INSERT INTO decision_supersedes(superseding_id,superseded_id,org_id,relationship,suggested_by) VALUES ('c','b','org','suggested','agent')")
			require.NoError(t, err)
		}
		checkScalar(t, db, "SELECT suggested_by FROM decision_supersedes WHERE org_id='org' AND superseding_id='c'", "agent")
		checkScalar(t, db, "SELECT count(*) FROM pragma_foreign_key_check", "0")
		lite.Close(t.Context())
	}
}

func TestUpgradeRollsBackOnInvalidLegacyData(t *testing.T) {
	path := legacyPath(t, "unknown")
	_, err := New(t.Context(), path, slog.Default())
	require.ErrorContains(t, err, "restore revision links")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	checkScalar(t, db, "PRAGMA user_version", "0")
	checkScalar(t, db, "SELECT count(*) FROM pragma_table_info('decisions') WHERE name='outcome_score'", "0")
	checkScalar(t, db, "SELECT relationship FROM decision_supersedes WHERE org_id='org'", "unknown")
}

func TestUpgradeRejectsFutureSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "future.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = db.Exec("PRAGMA user_version = 99")
	require.NoError(t, err)
	require.NoError(t, db.Close())
	_, err = New(t.Context(), path, slog.Default())
	require.ErrorContains(t, err, "unsupported Lite schema version 99")
}

func checkScalar(t *testing.T, db *sql.DB, query, want string) {
	t.Helper()
	var got string
	require.NoError(t, db.QueryRow(query).Scan(&got))
	assert.Equal(t, want, strings.TrimSpace(got), query)
}

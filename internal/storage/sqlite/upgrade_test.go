package sqlite

import (
	"database/sql"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The original table-level UNIQUE cannot be dropped with ALTER TABLE.
const v1Groups = `
	DROP TABLE conflict_groups;
	CREATE TABLE conflict_groups (
		id TEXT PRIMARY KEY, org_id TEXT NOT NULL, agent_a TEXT NOT NULL, agent_b TEXT NOT NULL,
		conflict_kind TEXT NOT NULL DEFAULT 'cross_agent', decision_type TEXT NOT NULL DEFAULT '',
		group_topic TEXT, first_detected_at TEXT NOT NULL DEFAULT (datetime('now')),
		last_detected_at TEXT NOT NULL DEFAULT (datetime('now')),
		UNIQUE(org_id, agent_a, agent_b, conflict_kind, decision_type)
	);`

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
	_, err = db.Exec(v1Groups + `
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
		INSERT INTO conflict_groups(id,org_id,agent_a,agent_b,decision_type) VALUES ('group','org','agent','agent','config');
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
		checkScalar(t, db, "PRAGMA user_version", "2")
		checkScalar(t, db, "SELECT count(*) FROM conflict_groups WHERE id='group' AND org_id='org' AND scope_key='' AND group_topic IS NULL", "1")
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

func v1Path(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v1.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	_, err = db.Exec(schemaSQL + v1Groups + `
		DROP TABLE decision_bindings;
		DROP INDEX idx_decisions_org_id;
		INSERT INTO conflict_groups (id,org_id,agent_a,agent_b,decision_type,group_topic,first_detected_at,last_detected_at)
		VALUES ('original','org','a','b','config','Cache','2025-01-01','2025-02-01');
		INSERT INTO scored_conflicts(id,org_id,decision_a_id,decision_b_id,agent_a,agent_b,status,resolution_note,group_id)
		VALUES ('review','org','a1','b1','a','b','resolved','preserve me','original'),
		       ('pending','org','a2','b2','a','b','open',NULL,'original');
		INSERT INTO conflict_labels(scored_conflict_id,org_id,label,labeled_by,labeled_at)
		VALUES ('review','org','confirmed','human','2025-02-02');
		PRAGMA user_version=1;`)
	require.NoError(t, err)
	return path
}

func TestUpgradeV1PreservesGroupsAndSeparatesScopes(t *testing.T) {
	path := v1Path(t)
	for i := range 2 {
		lite, err := New(t.Context(), path, slog.Default())
		require.NoError(t, err)
		db := lite.RawDB()
		checkScalar(t, db, "PRAGMA user_version", "2")
		checkScalar(t, db, `SELECT group_topic || '/' || first_detected_at || '/' || last_detected_at
			FROM conflict_groups WHERE org_id='org' AND id='original' AND scope_key=''`, "Cache/2025-01-01/2025-02-01")
		checkScalar(t, db, `SELECT c.status || '/' || c.resolution_note || '/' || l.label || '/' || l.labeled_by || '/' || l.labeled_at
			FROM scored_conflicts c JOIN conflict_labels l ON l.scored_conflict_id=c.id AND l.org_id=c.org_id
			WHERE c.org_id='org' AND c.group_id='original' AND c.id='review'`, "resolved/preserve me/confirmed/human/2025-02-02")
		checkScalar(t, db, "SELECT count(*) FROM scored_conflicts WHERE org_id='org' AND group_id='original' AND status='open'", "1")
		const addGroup = `INSERT INTO conflict_groups(id,org_id,agent_a,agent_b,decision_type,scope_key)
			VALUES (?,'org','a','b','config',?)`
		if i == 0 {
			_, err = db.Exec(addGroup, "new", "project-A")
			require.NoError(t, err)
		}
		_, err = db.Exec(addGroup, "duplicate", "project-A")
		require.ErrorContains(t, err, "UNIQUE")
		checkScalar(t, db, "SELECT count(*) FROM conflict_groups WHERE org_id='org' AND scope_key='project-A'", "1")
		checkScalar(t, db, "SELECT count(*) FROM pragma_foreign_key_check", "0")
		lite.Close(t.Context())
	}
}

func TestUpgradeV1RollsBackOnInvalidGroup(t *testing.T) {
	path := v1Path(t)
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	// Simulate a damaged database whose group cannot satisfy the new table.
	_, err = db.Exec(`
		ALTER TABLE conflict_groups RENAME TO damaged;
		CREATE TABLE conflict_groups AS SELECT * FROM damaged;
		DROP TABLE damaged;
		UPDATE conflict_groups SET agent_a=NULL WHERE org_id='org';`)
	require.NoError(t, err)
	_, err = New(t.Context(), path, slog.Default())
	require.ErrorContains(t, err, "restore conflict groups")
	checkScalar(t, db, "PRAGMA user_version", "1")
	checkScalar(t, db, "SELECT count(*) FROM pragma_table_info('conflict_groups') WHERE name='scope_key'", "0")
	checkScalar(t, db, "SELECT count(*) FROM pragma_table_info('decision_bindings')", "0")
	checkScalar(t, db, "SELECT group_topic FROM conflict_groups WHERE id='original' AND org_id='org'", "Cache")
	checkScalar(t, db, "SELECT count(*) FROM scored_conflicts WHERE org_id='org' AND group_id='original'", "2")
}

func TestUpgradeUnversionedScopedGroups(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unversioned.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = db.Exec(schemaSQL + `
		INSERT INTO conflict_groups(id,org_id,agent_a,agent_b,decision_type,scope_key)
		VALUES ('first','org','a','b','config','project-A'), ('second','org','a','b','config','project-B');`)
	require.NoError(t, err)
	checkScalar(t, db, "PRAGMA user_version", "0")
	require.NoError(t, db.Close())

	lite, err := New(t.Context(), path, slog.Default())
	require.NoError(t, err)
	defer lite.Close(t.Context())
	checkScalar(t, lite.RawDB(), "PRAGMA user_version", "2")
	checkScalar(t, lite.RawDB(), "SELECT scope_key FROM conflict_groups WHERE org_id='org' AND id='first'", "project-A")
	checkScalar(t, lite.RawDB(), "SELECT scope_key FROM conflict_groups WHERE org_id='org' AND id='second'", "project-B")
}

func TestUpgradeRejectsUnknownGroupLayout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unknown.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	_, err = db.Exec(schemaSQL + v1Groups + `
		ALTER TABLE conflict_groups ADD COLUMN unknown TEXT;
		INSERT INTO conflict_groups(id,org_id,agent_a,agent_b,unknown)
		VALUES ('first','org','a','b','preserve');`)
	require.NoError(t, err)
	_, err = New(t.Context(), path, slog.Default())
	require.ErrorContains(t, err, "unrecognized conflict_groups schema")
	checkScalar(t, db, "PRAGMA user_version", "0")
	checkScalar(t, db, "SELECT unknown FROM conflict_groups WHERE id='first' AND org_id='org'", "preserve")
}

func TestUpgradeRejectsFutureSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "future.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = db.Exec("PRAGMA user_version = 99")
	require.NoError(t, err)
	require.NoError(t, db.Close())
	_, err = New(t.Context(), path, slog.Default())
	require.ErrorContains(t, err, "unsupported SQLite schema version 99")
}

func checkScalar(t *testing.T, db *sql.DB, query, want string) {
	t.Helper()
	var got string
	require.NoError(t, db.QueryRow(query).Scan(&got))
	assert.Equal(t, want, strings.TrimSpace(got), query)
}

func TestReadOnlyDatabase(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	name := "résumé %20 #1.db"
	if runtime.GOOS != "windows" {
		name = "ledger?mode=ro " + name
	}
	path := filepath.Join(dir, name)
	logger := slog.Default()
	_, err := OpenReadOnly(ctx, path, logger)
	require.Error(t, err)
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, files)
	writer, err := New(ctx, path, logger)
	require.NoError(t, err)
	defer writer.Close(ctx)
	require.FileExists(t, path)
	reader, err := OpenReadOnly(ctx, path, logger)
	require.NoError(t, err)
	defer reader.Close(ctx)
	require.NoError(t, writer.EnsureDefaultOrg(ctx))
	var count int
	require.NoError(t, reader.RawDB().QueryRowContext(ctx, "SELECT COUNT(*) FROM organizations").Scan(&count))
	assert.Equal(t, 1, count, "read committed changes in the WAL")
	_, err = reader.RawDB().ExecContext(ctx, "CREATE TABLE changed(n INTEGER)")
	require.Error(t, err)
}

func TestReopenWithMalformedLegacyTask(t *testing.T) {
	ctx := t.Context()
	path := legacyPath(t, "reconciles")
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = raw.Exec(`UPDATE decisions SET agent_context='{"partial":' WHERE id='a' AND org_id='org'`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	db, err := New(ctx, path, slog.Default())
	require.NoError(t, err)
	defer db.Close(ctx)
	var count int
	require.NoError(t, db.RawDB().QueryRowContext(ctx, `SELECT count(*) FROM decisions WHERE org_id='org'`).Scan(&count))
	assert.Equal(t, 3, count)
}

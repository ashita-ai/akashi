package sqlite

import (
	"context"
	"database/sql"
	"fmt"
)

const schemaVersion = 2

// Prior Lite releases applied CREATE IF NOT EXISTS on every open. A database
// with user_version 0 can therefore contain a mixture of schema generations.
// Inspect columns before creating any indexes that depend on them.
func applySchema(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version < 0 || version > schemaVersion {
		return fmt.Errorf("unsupported SQLite schema version %d, use a compatible akashi-local binary", version)
	}
	var restoreLinks, restoreGroups bool
	if version == 0 {
		restoreLinks, err = prepareLegacy(ctx, tx)
		if err != nil {
			return fmt.Errorf("prepare legacy SQLite tables: %w", err)
		}
	}
	if version < 2 {
		restoreGroups, err = prepareLegacyGroups(ctx, tx, version)
		if err != nil {
			return fmt.Errorf("prepare conflict groups: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, schemaSQL); err != nil {
		return err
	}
	// The nullable extraction marker is compatible with older readers.
	var missing bool
	if err := tx.QueryRowContext(ctx, `SELECT NOT EXISTS (
		SELECT 1 FROM pragma_table_info('decisions') WHERE name='empty_claims_version')`).Scan(&missing); err != nil {
		return err
	}
	if missing {
		if _, err := tx.ExecContext(ctx, "ALTER TABLE decisions ADD COLUMN empty_claims_version TEXT"); err != nil {
			return fmt.Errorf("add empty claim extraction marker: %w", err)
		}
	}
	if version == 0 {
		if restoreLinks {
			// Restore first so that inferred links cannot overwrite recorded
			// timestamps or turn a reconciliation into a supersession.
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO decision_supersedes
					(superseding_id, superseded_id, org_id, relationship, is_primary, recorded_at)
				SELECT superseding_id, superseded_id, org_id, relationship, is_primary, recorded_at
				FROM legacy_supersedes;
				DROP TABLE legacy_supersedes;`); err != nil {
				return fmt.Errorf("restore revision links: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO decision_supersedes (superseding_id, superseded_id, org_id, relationship, is_primary)
			SELECT d.id, p.id, d.org_id, 'supersedes', 1 FROM decisions d
			JOIN decisions p ON p.id=d.supersedes_id AND p.org_id=d.org_id
			WHERE d.supersedes_id IS NOT NULL;
			UPDATE scored_conflicts SET status='open' WHERE status='acknowledged';
			UPDATE scored_conflicts SET status='false_positive' WHERE status='wont_fix';`); err != nil {
			return fmt.Errorf("upgrade decision and conflict history: %w", err)
		}
	}
	if restoreGroups {
		// Keep IDs referenced by scored_conflicts.group_id. Historical groups
		// have no reliable project identity, so retain the empty default scope.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO conflict_groups
				(id, org_id, agent_a, agent_b, conflict_kind, decision_type, group_topic, first_detected_at, last_detected_at)
			SELECT id, org_id, agent_a, agent_b, conflict_kind, decision_type, group_topic, first_detected_at, last_detected_at
			FROM legacy_conflict_groups;
			DROP TABLE legacy_conflict_groups;`); err != nil {
			return fmt.Errorf("restore conflict groups: %w", err)
		}
	}
	if version < 2 {
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 2"); err != nil {
			return fmt.Errorf("set SQLite schema version: %w", err)
		}
	}
	return tx.Commit()
}

// The original table-level UNIQUE grouped all projects together. SQLite
// requires rebuilding the table to replace it with the scoped constraint.
// prepareLegacy adds group_topic first on databases predating that column.
func prepareLegacyGroups(ctx context.Context, tx *sql.Tx, version int) (bool, error) {
	var columns, known, scoped int
	if err := tx.QueryRowContext(ctx, `
		SELECT count(*),
		       count(*) FILTER (WHERE name IN ('id','org_id','agent_a','agent_b','conflict_kind',
		                                      'decision_type','group_topic','first_detected_at','last_detected_at')),
		       count(*) FILTER (WHERE name='scope_key')
		FROM pragma_table_info('conflict_groups')`).Scan(&columns, &known, &scoped); err != nil {
		return false, err
	}
	// Applying schema.sql directly creates scoped groups without setting
	// user_version. Rebuilding those as historical groups would lose scope.
	if columns == 0 || (version == 0 && columns == 10 && known == 9 && scoped == 1) {
		return false, nil
	}
	if columns != 9 || known != 9 {
		return false, fmt.Errorf("unrecognized conflict_groups schema with %d columns", columns)
	}
	_, err := tx.ExecContext(ctx, "ALTER TABLE conflict_groups RENAME TO legacy_conflict_groups")
	return true, err
}

func prepareLegacy(ctx context.Context, tx *sql.Tx) (bool, error) {
	for _, c := range []struct{ table, column, stmt string }{
		{"decisions", "outcome_score", "ALTER TABLE decisions ADD COLUMN outcome_score REAL"},
		{"decisions", "precedent_reason", "ALTER TABLE decisions ADD COLUMN precedent_reason TEXT"},
		{"decision_claims", "category", "ALTER TABLE decision_claims ADD COLUMN category TEXT"},
		{"decision_assessments", "source", "ALTER TABLE decision_assessments ADD COLUMN source TEXT NOT NULL DEFAULT 'manual'"},
		{"conflict_groups", "group_topic", "ALTER TABLE conflict_groups ADD COLUMN group_topic TEXT"},
		{"scored_conflicts", "project_a", `ALTER TABLE scored_conflicts ADD COLUMN project_a TEXT;
			UPDATE scored_conflicts SET project_a=(SELECT project FROM decisions WHERE id=decision_a_id AND org_id=scored_conflicts.org_id)`},
		{"scored_conflicts", "project_b", `ALTER TABLE scored_conflicts ADD COLUMN project_b TEXT;
			UPDATE scored_conflicts SET project_b=(SELECT project FROM decisions WHERE id=decision_b_id AND org_id=scored_conflicts.org_id)`},
	} {
		var missing bool
		err := tx.QueryRowContext(ctx, `SELECT count(*)>0 AND count(*) FILTER (WHERE name=?)=0
			FROM pragma_table_info(?)`, c.column, c.table).Scan(&missing)
		if err != nil {
			return false, err
		}
		if missing {
			if _, err := tx.ExecContext(ctx, c.stmt); err != nil {
				return false, err
			}
		}
	}
	// Adding columns alone would leave the old CHECK constraint rejecting
	// suggested links. Rebuild only the known six-column legacy format.
	var columns, current int
	if err := tx.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE name='suggested_by')
		FROM pragma_table_info('decision_supersedes')`).Scan(&columns, &current); err != nil {
		return false, err
	}
	if columns == 0 || current != 0 {
		return false, nil
	}
	if columns != 6 {
		return false, fmt.Errorf("unrecognized decision_supersedes schema with %d columns", columns)
	}
	_, err := tx.ExecContext(ctx, `
		DROP TRIGGER IF EXISTS trg_decisions_sync_supersedes_insert;
		DROP TRIGGER IF EXISTS trg_decisions_sync_supersedes_update;
		DROP TRIGGER IF EXISTS trg_decisions_sync_supersedes_clear;
		DROP INDEX IF EXISTS idx_decision_supersedes_superseded;
		DROP INDEX IF EXISTS idx_decision_supersedes_superseding;
		DROP INDEX IF EXISTS idx_decision_supersedes_primary;
		ALTER TABLE decision_supersedes RENAME TO legacy_supersedes;`)
	return true, err
}

package sqlite

import (
	"context"
	"database/sql"
	"fmt"
)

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
	if version != 0 && version != 1 {
		return fmt.Errorf("unsupported Lite schema version %d, use a compatible akashi-local binary", version)
	}
	var restore bool
	if version == 0 {
		restore, err = prepareLegacy(ctx, tx)
		if err != nil {
			return fmt.Errorf("prepare legacy Lite tables: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, schemaSQL); err != nil {
		return err
	}
	if version == 0 {
		if restore {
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
			UPDATE scored_conflicts SET status='false_positive' WHERE status='wont_fix';
			PRAGMA user_version = 1;`); err != nil {
			return fmt.Errorf("upgrade Lite history: %w", err)
		}
	}
	return tx.Commit()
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

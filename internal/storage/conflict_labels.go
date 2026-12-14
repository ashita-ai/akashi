//go:build !lite

package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// UpsertConflictLabel inserts or updates a ground truth label for a scored conflict.
// Returns ErrNotFound if the scored_conflict_id does not exist or belongs to a different org.
func (db *DB) UpsertConflictLabel(ctx context.Context, cl ConflictLabel) error {
	tag, err := db.pool.Exec(ctx, `
		INSERT INTO conflict_labels (scored_conflict_id, org_id, label, labeled_by, labeled_at, notes)
		SELECT $1, $2, $3, $4, $5, $6
		FROM scored_conflicts
		WHERE id = $1 AND org_id = $2
		ON CONFLICT (scored_conflict_id)
		DO UPDATE SET label = EXCLUDED.label,
		              labeled_by = EXCLUDED.labeled_by,
		              labeled_at = EXCLUDED.labeled_at,
		              notes = EXCLUDED.notes
		WHERE conflict_labels.org_id = EXCLUDED.org_id`,
		cl.ScoredConflictID, cl.OrgID, cl.Label, cl.LabeledBy, cl.LabeledAt, cl.Notes)
	if err != nil {
		return fmt.Errorf("storage: upsert conflict label: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("storage: conflict %s: %w", cl.ScoredConflictID, ErrNotFound)
	}
	return nil
}

// GetConflictLabel returns the label for a single scored conflict.
func (db *DB) GetConflictLabel(ctx context.Context, conflictID, orgID uuid.UUID) (ConflictLabel, error) {
	var cl ConflictLabel
	err := db.pool.QueryRow(ctx, `
		SELECT scored_conflict_id, org_id, label, labeled_by, labeled_at, notes
		FROM conflict_labels
		WHERE scored_conflict_id = $1 AND org_id = $2`, conflictID, orgID).
		Scan(&cl.ScoredConflictID, &cl.OrgID, &cl.Label, &cl.LabeledBy, &cl.LabeledAt, &cl.Notes)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return cl, fmt.Errorf("storage: conflict label %s: %w", conflictID, ErrNotFound)
		}
		return cl, fmt.Errorf("storage: get conflict label: %w", err)
	}
	return cl, nil
}

// ListConflictLabels returns all ground truth labels for an org.
func (db *DB) ListConflictLabels(ctx context.Context, orgID uuid.UUID) ([]ConflictLabel, error) {
	rows, err := db.pool.Query(ctx, `
		SELECT scored_conflict_id, org_id, label, labeled_by, labeled_at, notes
		FROM conflict_labels
		WHERE org_id = $1
		ORDER BY labeled_at DESC`, orgID)
	if err != nil {
		return nil, fmt.Errorf("storage: list conflict labels: %w", err)
	}
	defer rows.Close()

	var labels []ConflictLabel
	for rows.Next() {
		var cl ConflictLabel
		if err := rows.Scan(&cl.ScoredConflictID, &cl.OrgID, &cl.Label, &cl.LabeledBy, &cl.LabeledAt, &cl.Notes); err != nil {
			return nil, fmt.Errorf("storage: scan conflict label: %w", err)
		}
		labels = append(labels, cl)
	}
	return labels, rows.Err()
}

// ConflictLabelCounts holds label distribution for precision/recall computation.
type ConflictLabelCounts struct {
	Genuine                 int `json:"genuine"`
	RelatedNotContradicting int `json:"related_not_contradicting"`
	UnrelatedFalsePositive  int `json:"unrelated_false_positive"`
	Total                   int `json:"total"`
}

// GetConflictLabelCounts returns the label distribution for an org.
func (db *DB) GetConflictLabelCounts(ctx context.Context, orgID uuid.UUID) (ConflictLabelCounts, error) {
	var c ConflictLabelCounts
	err := db.pool.QueryRow(ctx, `
		SELECT count(*),
		       count(*) FILTER (WHERE label = 'genuine'),
		       count(*) FILTER (WHERE label = 'related_not_contradicting'),
		       count(*) FILTER (WHERE label = 'unrelated_false_positive')
		FROM conflict_labels
		WHERE org_id = $1`, orgID).Scan(&c.Total, &c.Genuine, &c.RelatedNotContradicting, &c.UnrelatedFalsePositive)
	if err != nil {
		return c, fmt.Errorf("storage: conflict label counts: %w", err)
	}
	return c, nil
}

// GetConflictLabelCountsByMethod groups adjudication labels by the current
// detector on each scored pair. Historical labels remain in the evaluation
// even when the decisions have since been superseded.
func (db *DB) GetConflictLabelCountsByMethod(ctx context.Context, orgID uuid.UUID) (map[string]ConflictLabelCounts, error) {
	rows, err := db.pool.Query(ctx, `
        SELECT sc.scoring_method, count(*),
               count(*) FILTER (WHERE cl.label = 'genuine'),
               count(*) FILTER (WHERE cl.label = 'related_not_contradicting'),
               count(*) FILTER (WHERE cl.label = 'unrelated_false_positive')
        FROM conflict_labels cl
        JOIN scored_conflicts sc ON sc.org_id = cl.org_id AND sc.id = cl.scored_conflict_id
        WHERE cl.org_id = $1
        GROUP BY sc.scoring_method`, orgID)
	if err != nil {
		return nil, fmt.Errorf("storage: conflict label counts by method: %w", err)
	}
	defer rows.Close()
	counts := make(map[string]ConflictLabelCounts)
	for rows.Next() {
		var method string
		var c ConflictLabelCounts
		if err := rows.Scan(&method, &c.Total, &c.Genuine, &c.RelatedNotContradicting, &c.UnrelatedFalsePositive); err != nil {
			return nil, fmt.Errorf("storage: scan conflict label counts by method: %w", err)
		}
		counts[method] = c
	}
	return counts, rows.Err()
}

// DeleteConflictLabel removes a label. Used for re-labeling workflows.
func (db *DB) DeleteConflictLabel(ctx context.Context, conflictID, orgID uuid.UUID) error {
	tag, err := db.pool.Exec(ctx,
		`DELETE FROM conflict_labels WHERE scored_conflict_id = $1 AND org_id = $2`,
		conflictID, orgID)
	if err != nil {
		return fmt.Errorf("storage: delete conflict label: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("storage: conflict label %s: %w", conflictID, ErrNotFound)
	}
	return nil
}

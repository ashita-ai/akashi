//go:build !lite

package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ashita-ai/akashi/internal/model"
)

// CreateAssessment appends a verdict and refreshes the all-source score atomically.
// Returns ErrNotFound for missing, foreign, superseded or erased decisions.
func (db *DB) CreateAssessment(ctx context.Context, orgID uuid.UUID, a model.DecisionAssessment) (model.DecisionAssessment, error) {
	if a.Source == "" {
		a.Source = model.AssessmentSourceManual
	}
	var out model.DecisionAssessment
	err := db.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// Serialize writers and erasure on the decision. Subsequent statements
		// see any assessments committed while this transaction waited.
		var id uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT id FROM decisions
			WHERE id = $1 AND org_id = $2 AND valid_to IS NULL AND outcome <> $3
			FOR NO KEY UPDATE`, a.DecisionID, orgID, ErasedSentinel).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: assess: lock decision: %w", err)
		}

		// NOW() is the transaction start, which can predate the previous
		// writer. Timestamp after locking and break clock ties in write order.
		err = tx.QueryRow(ctx, `
			INSERT INTO decision_assessments (decision_id, org_id, assessor_agent_id, outcome, notes, source, created_at)
			SELECT $1, $2, $3, $4, $5, $6, GREATEST(clock_timestamp(), (
				SELECT MAX(created_at) + interval '1 microsecond' FROM decision_assessments
				WHERE decision_id = $1 AND org_id = $2 AND assessor_agent_id = $3
			))
			WHERE NOT EXISTS (SELECT 1 FROM decision_erasures WHERE decision_id = $1 AND org_id = $2)
			RETURNING id, decision_id, org_id, assessor_agent_id, outcome, notes, source, created_at`,
			id, orgID, a.AssessorAgentID, string(a.Outcome), a.Notes, a.Source,
		).Scan(
			&out.ID, &out.DecisionID, &out.OrgID, &out.AssessorAgentID,
			&out.Outcome, &out.Notes, &out.Source, &out.CreatedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: assess: insert: %w", err)
		}
		summary, err := assessmentSummary(ctx, tx.Query, orgID, id)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, updateOutcomeScoreSQL, summary.OutcomeScore(), id, orgID, ErasedSentinel)
		if err != nil {
			return fmt.Errorf("storage: assess: update outcome score: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return ErrNotFound
		}
		return nil
	})
	if err != nil {
		return model.DecisionAssessment{}, err
	}
	return out, nil
}

const updateOutcomeScoreSQL = `UPDATE decisions SET outcome_score = $1
	WHERE id = $2 AND org_id = $3 AND valid_to IS NULL AND outcome <> $4
	AND NOT EXISTS (SELECT 1 FROM decision_erasures WHERE decision_id = $2 AND org_id = $3)`

// ListAssessments returns the full assessment history for a decision, newest first.
// Multiple rows from the same assessor reflect verdict changes over time.
// Returns ErrNotFound if the decision does not exist in the org.
func (db *DB) ListAssessments(ctx context.Context, orgID, decisionID uuid.UUID) ([]model.DecisionAssessment, error) {
	// Anchor the query on the current decision so missing and unassessed
	// decisions are distinguishable in one snapshot. Reviewer notes are
	// immutable and may quote erased content. Hide them on either tombstone.
	var history []model.DecisionAssessment
	err := db.pool.QueryRow(ctx, `
		SELECT COALESCE(jsonb_agg(
		    CASE WHEN d.outcome = $3 OR e.decision_id IS NOT NULL
		         THEN to_jsonb(a) - 'notes' ELSE to_jsonb(a) END
		    ORDER BY a.created_at DESC, a.id DESC
		) FILTER (WHERE a.id IS NOT NULL), '[]'::jsonb)
		FROM decisions d
		LEFT JOIN decision_assessments a ON a.org_id = d.org_id AND a.decision_id = d.id
		LEFT JOIN decision_erasures e ON e.org_id = d.org_id AND e.decision_id = d.id
		WHERE d.id = $1 AND d.org_id = $2 AND d.valid_to IS NULL
		GROUP BY d.id`, decisionID, orgID, ErasedSentinel).Scan(&history)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("storage: list assessments: %w", err)
	}
	return history, nil
}

// GetDecisionFeedbackBatch returns direct feedback for ranking and
// citation advice. Counting a citation or conflict as a second, independent
// assessment would amplify the same signal twice.
func (db *DB) GetDecisionFeedbackBatch(ctx context.Context, orgID uuid.UUID, decisionIDs []uuid.UUID) (map[uuid.UUID]DecisionFeedback, error) {
	return assessmentSummaries(ctx, db.pool.Query, orgID, decisionIDs, model.AssessmentSourceManual)
}

// GetAssessmentSummary includes historical automatic assessments.
func (db *DB) GetAssessmentSummary(ctx context.Context, orgID, decisionID uuid.UUID) (model.AssessmentSummary, error) {
	return assessmentSummary(ctx, db.pool.Query, orgID, decisionID)
}

// CreateAssessment passes its transaction here so the score includes the new row.
func assessmentSummary(
	ctx context.Context,
	query func(context.Context, string, ...any) (pgx.Rows, error),
	orgID, decisionID uuid.UUID,
) (model.AssessmentSummary, error) {
	summaries, err := assessmentSummaries(ctx, query, orgID, []uuid.UUID{decisionID}, "")
	return summaries[decisionID].AssessmentSummary, err
}

func assessmentSummaries(
	ctx context.Context,
	query func(context.Context, string, ...any) (pgx.Rows, error),
	orgID uuid.UUID, decisionIDs []uuid.UUID, source string,
) (map[uuid.UUID]DecisionFeedback, error) {
	if len(decisionIDs) == 0 {
		return nil, nil
	}
	rows, err := query(ctx, `
		SELECT decision_id, COUNT(*),
			COUNT(*) FILTER (WHERE outcome = 'correct'),
			COUNT(*) FILTER (WHERE outcome = 'incorrect'),
			COUNT(*) FILTER (WHERE outcome = 'partially_correct'),
			(SELECT d.outcome_score FROM decisions d
			 WHERE d.id = latest.decision_id AND d.org_id = $2 AND d.valid_to IS NULL)
		FROM (
			SELECT DISTINCT ON (decision_id, assessor_agent_id)
				decision_id, outcome
			FROM decision_assessments
			WHERE decision_id = ANY($1) AND org_id = $2 AND ($3::text = '' OR source = $3)
			ORDER BY decision_id, assessor_agent_id, created_at DESC, id DESC
		) latest
		GROUP BY decision_id`,
		decisionIDs, orgID, source,
	)
	if err != nil {
		return nil, fmt.Errorf("storage: assessment summary batch: %w", err)
	}
	defer rows.Close()

	out := make(map[uuid.UUID]DecisionFeedback, len(decisionIDs))
	for rows.Next() {
		var id uuid.UUID
		var summary DecisionFeedback
		if err := rows.Scan(&id, &summary.Total, &summary.Correct, &summary.Incorrect, &summary.PartiallyCorrect, &summary.StoredScore); err != nil {
			return nil, fmt.Errorf("assessment summary: scan: %w", err)
		}
		out[id] = summary
	}
	return out, rows.Err()
}

// ListPendingAssessments returns active, unerased decisions whose valid_from is older
// than their per-type assessment window AND have no recorded assessment from
// any source (manual, supersession, conflict, or citation).
//
// Preserve existing assessment history without re-queuing older decisions.
// Rows are ordered by valid_from ASC so the oldest unassessed decisions surface
// first. Decisions are scoped to the org and to active rows (valid_to IS NULL).
func (db *DB) ListPendingAssessments(ctx context.Context, orgID uuid.UUID, opts ListPendingAssessmentsOpts) ([]model.PendingAssessment, error) {
	if len(opts.Windows) == 0 {
		return nil, nil
	}
	if opts.AgentIDs != nil && len(opts.AgentIDs) == 0 {
		// Caller passed an explicit empty access set — deny all rows without
		// hitting the DB.
		return nil, nil
	}
	if opts.Limit <= 0 {
		opts.Limit = 10
	}

	types := make([]string, len(opts.Windows))
	cutoffs := make([]time.Time, len(opts.Windows))
	for i, w := range opts.Windows {
		types[i] = w.DecisionType
		cutoffs[i] = w.Cutoff
	}

	// Optional project and agent filters follow the fixed arguments.
	args := []any{orgID, types, cutoffs, ErasedSentinel}
	q := `WITH windows(decision_type, cutoff) AS (
		SELECT * FROM unnest($2::text[], $3::timestamptz[])
	)
	SELECT d.id, d.agent_id, d.decision_type, d.outcome, d.confidence,
	       d.project, d.valid_from
	FROM decisions d
	JOIN windows w ON w.decision_type = d.decision_type AND d.valid_from < w.cutoff
	LEFT JOIN decision_assessments a
	    ON a.decision_id = d.id AND a.org_id = d.org_id
	WHERE d.org_id = $1
	  AND d.valid_to IS NULL AND d.outcome <> $4
	  AND NOT EXISTS (SELECT 1 FROM decision_erasures e WHERE e.org_id = d.org_id AND e.decision_id = d.id)
	  AND a.id IS NULL`
	if opts.Project != nil {
		args = append(args, *opts.Project)
		q += fmt.Sprintf(" AND d.project = $%d", len(args))
	}
	if opts.AgentIDs != nil {
		args = append(args, opts.AgentIDs)
		q += fmt.Sprintf(" AND d.agent_id = ANY($%d::text[])", len(args))
	}
	args = append(args, opts.Limit)
	q += fmt.Sprintf(" ORDER BY d.valid_from, d.id LIMIT $%d", len(args))

	rows, err := db.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: list pending assessments: %w", err)
	}
	defer rows.Close()

	now := time.Now().UTC()
	out := make([]model.PendingAssessment, 0)
	for rows.Next() {
		var p model.PendingAssessment
		if err := rows.Scan(
			&p.DecisionID, &p.AgentID, &p.DecisionType, &p.Outcome,
			&p.Confidence, &p.Project, &p.ValidFrom,
		); err != nil {
			return nil, fmt.Errorf("storage: list pending assessments: scan: %w", err)
		}
		p.AgeHours = now.Sub(p.ValidFrom).Hours()
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list pending assessments: rows: %w", err)
	}
	return out, nil
}

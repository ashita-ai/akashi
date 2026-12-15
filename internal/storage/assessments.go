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

// UpdateOutcomeScore sets the cached score directly. CreateAssessment maintains it automatically.
func (db *DB) UpdateOutcomeScore(ctx context.Context, orgID, decisionID uuid.UUID, score *float32) error {
	_, err := db.pool.Exec(ctx, updateOutcomeScoreSQL, score, decisionID, orgID, ErasedSentinel)
	if err != nil {
		return fmt.Errorf("storage: update outcome score: %w", err)
	}
	return nil
}

// ListAssessments returns the full assessment history for a decision, newest first.
// Multiple rows from the same assessor reflect verdict changes over time.
// Returns ErrNotFound if the decision does not exist in the org.
func (db *DB) ListAssessments(ctx context.Context, orgID, decisionID uuid.UUID) ([]model.DecisionAssessment, error) {
	// Verify org ownership first.
	var exists bool
	err := db.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM decisions WHERE id = $1 AND org_id = $2 AND valid_to IS NULL)`,
		decisionID, orgID,
	).Scan(&exists)
	if err != nil {
		return nil, fmt.Errorf("storage: list assessments: verify decision: %w", err)
	}
	if !exists {
		return nil, ErrNotFound
	}

	rows, err := db.pool.Query(ctx, `
		SELECT id, decision_id, org_id, assessor_agent_id, outcome, notes, source, created_at
		FROM decision_assessments
		WHERE decision_id = $1 AND org_id = $2
		ORDER BY created_at DESC, id DESC`,
		decisionID, orgID,
	)
	if err != nil {
		return nil, fmt.Errorf("storage: list assessments: query: %w", err)
	}
	defer rows.Close()

	out := make([]model.DecisionAssessment, 0)
	for rows.Next() {
		var a model.DecisionAssessment
		if err := rows.Scan(
			&a.ID, &a.DecisionID, &a.OrgID, &a.AssessorAgentID,
			&a.Outcome, &a.Notes, &a.Source, &a.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("storage: list assessments: scan: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list assessments: rows: %w", err)
	}
	return out, nil
}

// GetAssessmentSummary returns aggregated outcome counts for a decision,
// counting only the latest assessment from each assessor (DISTINCT ON).
// An assessor who changed their verdict from "correct" to "incorrect"
// counts as one "incorrect" in the summary; the history is preserved in
// ListAssessments but does not skew the current-state count.
// Returns a zero-value summary (all counts 0) if no assessments exist.
func (db *DB) GetAssessmentSummary(ctx context.Context, orgID, decisionID uuid.UUID) (model.AssessmentSummary, error) {
	return assessmentSummary(ctx, db.pool.Query, orgID, decisionID)
}

func assessmentSummary(
	ctx context.Context,
	query func(context.Context, string, ...any) (pgx.Rows, error),
	orgID, decisionID uuid.UUID,
) (model.AssessmentSummary, error) {
	rows, err := query(ctx, `
		SELECT outcome, COUNT(*)
		FROM (
			SELECT DISTINCT ON (assessor_agent_id)
				outcome
			FROM decision_assessments
			WHERE decision_id = $1 AND org_id = $2
			ORDER BY assessor_agent_id, created_at DESC, id DESC
		) latest
		GROUP BY outcome`,
		decisionID, orgID,
	)
	if err != nil {
		return model.AssessmentSummary{}, fmt.Errorf("storage: assessment summary: %w", err)
	}
	defer rows.Close()

	var s model.AssessmentSummary
	for rows.Next() {
		var outcome string
		var count int
		if err := rows.Scan(&outcome, &count); err != nil {
			return model.AssessmentSummary{}, fmt.Errorf("storage: assessment summary: scan: %w", err)
		}
		s.Total += count
		switch model.AssessmentOutcome(outcome) {
		case model.AssessmentCorrect:
			s.Correct = count
		case model.AssessmentIncorrect:
			s.Incorrect = count
		case model.AssessmentPartiallyCorrect:
			s.PartiallyCorrect = count
		}
	}
	return s, rows.Err()
}

// GetAssessmentSummaryBatch returns latest-per-assessor outcome counts for
// multiple decisions. Decisions with no assessments are omitted from the map.
func (db *DB) GetAssessmentSummaryBatch(ctx context.Context, orgID uuid.UUID, decisionIDs []uuid.UUID) (map[uuid.UUID]model.AssessmentSummary, error) {
	return db.assessmentSummaryBatch(ctx, orgID, decisionIDs, "")
}

// GetManualAssessmentSummaryBatch returns direct feedback for ranking and
// citation advice. Counting a citation or conflict as a second, independent
// assessment would amplify the same signal twice.
func (db *DB) GetManualAssessmentSummaryBatch(ctx context.Context, orgID uuid.UUID, decisionIDs []uuid.UUID) (map[uuid.UUID]model.AssessmentSummary, error) {
	return db.assessmentSummaryBatch(ctx, orgID, decisionIDs, model.AssessmentSourceManual)
}

func (db *DB) assessmentSummaryBatch(ctx context.Context, orgID uuid.UUID, decisionIDs []uuid.UUID, source string) (map[uuid.UUID]model.AssessmentSummary, error) {
	if len(decisionIDs) == 0 {
		return nil, nil
	}
	rows, err := db.pool.Query(ctx, `
		SELECT decision_id, outcome, COUNT(*)
		FROM (
			SELECT DISTINCT ON (decision_id, assessor_agent_id)
				decision_id, outcome
			FROM decision_assessments
			WHERE decision_id = ANY($1) AND org_id = $2 AND ($3::text = '' OR source = $3)
			ORDER BY decision_id, assessor_agent_id, created_at DESC, id DESC
		) latest
		GROUP BY decision_id, outcome`,
		decisionIDs, orgID, source,
	)
	if err != nil {
		return nil, fmt.Errorf("storage: assessment summary batch: %w", err)
	}
	defer rows.Close()

	out := make(map[uuid.UUID]model.AssessmentSummary)
	for rows.Next() {
		var id uuid.UUID
		var outcome string
		var count int
		if err := rows.Scan(&id, &outcome, &count); err != nil {
			return nil, fmt.Errorf("storage: assessment summary batch: scan: %w", err)
		}
		s := out[id]
		s.Total += count
		switch model.AssessmentOutcome(outcome) {
		case model.AssessmentCorrect:
			s.Correct = count
		case model.AssessmentIncorrect:
			s.Incorrect = count
		case model.AssessmentPartiallyCorrect:
			s.PartiallyCorrect = count
		}
		out[id] = s
	}
	return out, rows.Err()
}

// GetPrecedentCitationCount returns the number of active decisions that cite
// the given decision as a precedent (precedent_ref = decisionID).
func (db *DB) GetPrecedentCitationCount(ctx context.Context, orgID uuid.UUID, decisionID uuid.UUID) (int, error) {
	var count int
	err := db.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM decisions d
		 WHERE precedent_ref = $1 AND org_id = $2 AND valid_to IS NULL
		   AND NOT EXISTS (SELECT 1 FROM decision_erasures e WHERE e.org_id = d.org_id AND e.decision_id = d.id)`,
		decisionID, orgID,
	).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("storage: precedent citation count: %w", err)
	}
	return count, nil
}

// HasAssessmentFromSource returns true if an assessment from the given source
// already exists for this decision. Used for idempotency in auto-assessment.
func (db *DB) HasAssessmentFromSource(ctx context.Context, orgID, decisionID uuid.UUID, source string) (bool, error) {
	var exists bool
	err := db.pool.QueryRow(ctx,
		`SELECT EXISTS(
			SELECT 1 FROM decision_assessments
			WHERE decision_id = $1 AND org_id = $2 AND source = $3
		)`,
		decisionID, orgID, source,
	).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("storage: has assessment from source: %w", err)
	}
	return exists, nil
}

// ListPendingAssessments returns active, unerased decisions whose valid_from is older
// than their per-type assessment window AND have no recorded assessment from
// any source (manual, supersession, conflict, or citation).
//
// Any-source counts as already-assessed: if auto-assessment via supersession,
// conflict resolution, or citation threshold has already produced a verdict,
// prompting the agent again would be redundant noise.
//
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
	q += fmt.Sprintf(" ORDER BY d.valid_from ASC LIMIT $%d", len(args))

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

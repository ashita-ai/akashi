package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// CreateAssessment appends a verdict and refreshes the all-source score atomically.
// Returns storage.ErrNotFound for missing, foreign, superseded or erased decisions.
func (l *LiteDB) CreateAssessment(ctx context.Context, orgID uuid.UUID, a model.DecisionAssessment) (model.DecisionAssessment, error) {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return model.DecisionAssessment{}, fmt.Errorf("sqlite: assess: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if a.ID == uuid.Nil {
		a.ID = uuid.New()
	}
	if a.Source == "" {
		a.Source = model.AssessmentSourceManual
	}
	row := tx.QueryRowContext(ctx,
		`INSERT INTO decision_assessments (id, decision_id, org_id, assessor_agent_id, outcome, notes, source)
		 SELECT ?, id, org_id, ?, ?, ?, ? FROM decisions
		 WHERE id = ? AND org_id = ? AND valid_to IS NULL AND outcome <> ?
		 RETURNING id, decision_id, org_id, assessor_agent_id, outcome, notes, source, created_at`,
		uuidStr(a.ID), a.AssessorAgentID, string(a.Outcome), a.Notes, a.Source,
		uuidStr(a.DecisionID), uuidStr(orgID), storage.ErasedSentinel,
	)

	var (
		idStr        string
		decIDStr     string
		orgIDStr     string
		outcome      string
		notes        sql.NullString
		sourceStr    string
		createdAtStr string
	)
	err = row.Scan(&idStr, &decIDStr, &orgIDStr, &a.AssessorAgentID, &outcome, &notes, &sourceStr, &createdAtStr)
	if errors.Is(err, sql.ErrNoRows) {
		return model.DecisionAssessment{}, storage.ErrNotFound
	}
	if err != nil {
		return model.DecisionAssessment{}, fmt.Errorf("sqlite: create assessment: %w", err)
	}

	summary, err := assessmentSummary(ctx, tx.QueryContext, orgID, a.DecisionID)
	if err != nil {
		return model.DecisionAssessment{}, err
	}
	result, err := tx.ExecContext(ctx, updateOutcomeScoreSQL, summary.OutcomeScore(), uuidStr(a.DecisionID), uuidStr(orgID), storage.ErasedSentinel)
	if err != nil {
		return model.DecisionAssessment{}, fmt.Errorf("sqlite: assess: update outcome score: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return model.DecisionAssessment{}, fmt.Errorf("sqlite: assess: rows affected: %w", err)
	}
	if n != 1 {
		return model.DecisionAssessment{}, storage.ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return model.DecisionAssessment{}, fmt.Errorf("sqlite: assess: commit: %w", err)
	}

	a.ID = parseUUID(idStr)
	a.DecisionID = parseUUID(decIDStr)
	a.OrgID = parseUUID(orgIDStr)
	a.Outcome = model.AssessmentOutcome(outcome)
	if notes.Valid {
		a.Notes = &notes.String
	}
	a.Source = sourceStr
	a.CreatedAt = parseTime(createdAtStr)
	return a, nil
}

const updateOutcomeScoreSQL = `UPDATE decisions SET outcome_score = ?
	WHERE id = ? AND org_id = ? AND valid_to IS NULL AND outcome <> ?`

// GetDecisionFeedbackBatch returns direct feedback for ranking and
// citation advice. Counting a citation or conflict as a second, independent
// assessment would amplify the same signal twice.
func (l *LiteDB) GetDecisionFeedbackBatch(ctx context.Context, orgID uuid.UUID, decisionIDs []uuid.UUID) (map[uuid.UUID]storage.DecisionFeedback, error) {
	return assessmentSummaries(ctx, l.db.QueryContext, orgID, decisionIDs, model.AssessmentSourceManual)
}

// GetAssessmentSummary includes historical automatic assessments.
func (l *LiteDB) GetAssessmentSummary(ctx context.Context, orgID, decisionID uuid.UUID) (model.AssessmentSummary, error) {
	return assessmentSummary(ctx, l.db.QueryContext, orgID, decisionID)
}

// CreateAssessment passes its transaction here so the score includes the new row.
func assessmentSummary(
	ctx context.Context,
	query func(context.Context, string, ...any) (*sql.Rows, error),
	orgID, decisionID uuid.UUID,
) (model.AssessmentSummary, error) {
	summaries, err := assessmentSummaries(ctx, query, orgID, []uuid.UUID{decisionID}, "")
	return summaries[decisionID].AssessmentSummary, err
}

func assessmentSummaries(
	ctx context.Context,
	query func(context.Context, string, ...any) (*sql.Rows, error),
	orgID uuid.UUID, decisionIDs []uuid.UUID, source string,
) (map[uuid.UUID]storage.DecisionFeedback, error) {
	if len(decisionIDs) == 0 {
		return map[uuid.UUID]storage.DecisionFeedback{}, nil
	}
	idsJSON := uuidSliceToJSON(decisionIDs)

	// Use ROW_NUMBER to emulate DISTINCT ON (latest assessment per decision+assessor).
	const stmt = `
		SELECT decision_id, COUNT(*),
			COUNT(*) FILTER (WHERE outcome = 'correct'),
			COUNT(*) FILTER (WHERE outcome = 'incorrect'),
			COUNT(*) FILTER (WHERE outcome = 'partially_correct'),
			(SELECT d.outcome_score FROM decisions d
			 WHERE d.id = latest.decision_id AND d.org_id = ? AND d.valid_to IS NULL)
		FROM (
			SELECT decision_id, outcome,
				ROW_NUMBER() OVER (PARTITION BY decision_id, assessor_agent_id ORDER BY ` + storage.SQLiteAssessmentOrder + `) AS rn
			FROM decision_assessments a
			WHERE decision_id IN (SELECT value FROM json_each(?)) AND org_id = ? AND (? = '' OR source = ?)
		) latest WHERE rn = 1
		GROUP BY decision_id`
	rows, err := query(ctx, stmt,
		uuidStr(orgID), idsJSON, uuidStr(orgID), source, source,
	)
	if err != nil {
		return nil, fmt.Errorf("sqlite: get assessment summary batch: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	out := make(map[uuid.UUID]storage.DecisionFeedback, len(decisionIDs))
	for rows.Next() {
		var id uuid.UUID
		var summary storage.DecisionFeedback
		var storedScore sql.NullFloat64
		if err := rows.Scan(&id, &summary.Total, &summary.Correct, &summary.Incorrect, &summary.PartiallyCorrect, &storedScore); err != nil {
			return nil, fmt.Errorf("assessment summary: scan: %w", err)
		}
		if storedScore.Valid {
			v := float32(storedScore.Float64)
			summary.StoredScore = &v
		}
		out[id] = summary
	}
	return out, rows.Err()
}

// GetDecisionOutcomeSignalsBatch counts references visible to the caller.
// With non-nil grants, callers get conflict fate from GetConflictSignalsBatchScoped.
func (l *LiteDB) GetDecisionOutcomeSignalsBatch(ctx context.Context, ids []uuid.UUID, orgID uuid.UUID, granted map[string]bool) (map[uuid.UUID]model.OutcomeSignals, error) {
	if len(ids) == 0 {
		return map[uuid.UUID]model.OutcomeSignals{}, nil
	}
	idsJSON := uuidSliceToJSON(ids)
	result := make(map[uuid.UUID]model.OutcomeSignals, len(ids))

	// Initialize all requested IDs with zero signals.
	for _, id := range ids {
		result[id] = model.OutcomeSignals{}
	}

	var owners any
	if granted != nil {
		encoded, err := json.Marshal(granted)
		if err != nil {
			return nil, fmt.Errorf("sqlite: encode grants: %w", err)
		}
		owners = string(encoded)
	}

	// Look up only the requested IDs. Independent aggregates avoid
	// multiplying citations when the same decision has several successors.
	const signals = `SELECT d.id,
 (SELECT (min(julianday(s.valid_from)) - julianday(d.valid_from)) * 24.0
` + storage.ConfirmedSuccessors + `
  WHERE ds.org_id=d.org_id AND ds.superseded_id=d.id
    AND (?3 IS NULL OR s.agent_id IN (SELECT key FROM json_each(?3) WHERE value=1))),
 (SELECT count(*) FROM decisions c
  WHERE c.org_id=d.org_id AND c.precedent_ref=d.id AND c.valid_to IS NULL AND c.outcome<>?4
    AND (?3 IS NULL OR c.agent_id IN (SELECT key FROM json_each(?3) WHERE value=1)))
 FROM decisions d WHERE d.org_id=?2 AND d.id IN (SELECT value FROM json_each(?1))`
	rows, err := l.db.QueryContext(ctx, signals, idsJSON, uuidStr(orgID), owners, model.ErasedSentinel)
	if err != nil {
		return nil, fmt.Errorf("sqlite: decision signals: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id uuid.UUID
		var sig model.OutcomeSignals
		if err := rows.Scan(&id, &sig.SupersessionVelocityHours, &sig.PrecedentCitationCount); err != nil {
			return nil, fmt.Errorf("sqlite: scan decision signals: %w", err)
		}
		result[id] = sig
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: decision signals: %w", err)
	}

	if granted != nil {
		return result, nil
	}

	// Read open counts and reviewed outcomes in a single snapshot.
	conflicts, err := l.GetConflictSignalsBatchScoped(ctx, ids, orgID, nil)
	if err != nil {
		return nil, fmt.Errorf("sqlite: conflict signals: %w", err)
	}
	for id, conflict := range conflicts {
		sig := result[id]
		sig.ConflictFate = conflict.Fate
		sig.ConflictCount = conflict.Open
		result[id] = sig
	}
	return result, nil
}

// ListPendingAssessments returns active, unerased decisions whose valid_from is older
// than their per-type assessment window AND have no recorded assessment from
// any source. Mirrors the PostgreSQL implementation; see its doc comment for
// the full design rationale.
func (l *LiteDB) ListPendingAssessments(ctx context.Context, orgID uuid.UUID, opts storage.ListPendingAssessmentsOpts) ([]model.PendingAssessment, error) {
	if len(opts.Windows) == 0 {
		return nil, nil
	}
	if opts.AgentIDs != nil && len(opts.AgentIDs) == 0 {
		return nil, nil
	}
	if opts.Limit <= 0 {
		opts.Limit = 10
	}

	// Build dynamic VALUES (?, ?), (?, ?), ... for the windows CTE.
	values := make([]string, len(opts.Windows))
	args := make([]any, 0, len(opts.Windows)*2+5)
	for i, w := range opts.Windows {
		values[i] = "(?, ?)"
		args = append(args, w.DecisionType, w.Cutoff.UTC().Format(time.RFC3339Nano))
	}
	args = append(args, uuidStr(orgID), storage.ErasedSentinel)

	// The interpolated segment is literal "(?, ?)" placeholders only — never
	// user-controlled text. Every (decision_type, cutoff) value goes through
	// the parameterized args slice. SQLite has no array binding equivalent
	// to Postgres' unnest(), so a dynamic VALUES list is the standard pattern.
	q := `WITH windows(decision_type, cutoff) AS (VALUES ` + //nolint:gosec // G202: only "(?, ?)" placeholders are concatenated; values flow through args
		strings.Join(values, ", ") + `)
		SELECT d.id, d.agent_id, d.decision_type, d.outcome, d.confidence,
		       d.project, d.valid_from
		FROM decisions d
		JOIN windows w ON w.decision_type = d.decision_type
		             AND ` + storage.SQLiteTime("d.valid_from") + ` < rtrim(w.cutoff,'Z')
		LEFT JOIN decision_assessments a
		    ON a.decision_id = d.id AND a.org_id = d.org_id
		WHERE d.org_id = ?
		  AND d.valid_to IS NULL AND d.outcome <> ?
		  AND a.id IS NULL`

	if opts.Project != nil {
		q += " AND d.project = ?"
		args = append(args, *opts.Project)
	}
	if opts.AgentIDs != nil {
		idsJSON, err := json.Marshal(opts.AgentIDs)
		if err != nil {
			return nil, fmt.Errorf("sqlite: list pending assessments: marshal agent_ids: %w", err)
		}
		q += " AND d.agent_id IN (SELECT value FROM json_each(?))"
		args = append(args, string(idsJSON))
	}
	q += " ORDER BY " + storage.SQLiteTime("d.valid_from") + ", d.id LIMIT ?"
	args = append(args, opts.Limit)

	rows, err := l.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list pending assessments: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	now := time.Now().UTC()
	out := make([]model.PendingAssessment, 0)
	for rows.Next() {
		var (
			idStr        string
			agentID      string
			decisionType string
			outcome      string
			confidence   float32
			project      sql.NullString
			validFromStr string
		)
		if err := rows.Scan(&idStr, &agentID, &decisionType, &outcome, &confidence, &project, &validFromStr); err != nil {
			return nil, fmt.Errorf("sqlite: list pending assessments: scan: %w", err)
		}
		p := model.PendingAssessment{
			DecisionID:   parseUUID(idStr),
			AgentID:      agentID,
			DecisionType: decisionType,
			Outcome:      outcome,
			Confidence:   confidence,
			ValidFrom:    parseTime(validFromStr),
		}
		if project.Valid {
			s := project.String
			p.Project = &s
		}
		p.AgeHours = now.Sub(p.ValidFrom).Hours()
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list pending assessments: rows: %w", err)
	}
	return out, nil
}

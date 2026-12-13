//go:build !lite

package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pgvector/pgvector-go"

	"github.com/ashita-ai/akashi/internal/model"
)

// RefreshConflicts is a no-op. Semantic conflicts are populated event-driven
// by the conflict scorer when new decisions are traced. Kept for interface compatibility.
func (db *DB) RefreshConflicts(ctx context.Context) error {
	return nil
}

// RefreshAgentState refreshes the agent_current_state materialized view.
// Uses CONCURRENTLY to avoid blocking reads during refresh (requires the
// unique index idx_agent_current_state_agent_org from 001_initial.sql).
func (db *DB) RefreshAgentState(ctx context.Context) error {
	_, err := db.pool.Exec(ctx, `REFRESH MATERIALIZED VIEW CONCURRENTLY agent_current_state`)
	if err != nil {
		return fmt.Errorf("storage: refresh agent state: %w", err)
	}
	return nil
}

// conflictWhere appends WHERE conditions for the common filter set.
// It returns the query suffix and the args slice (starting from argOffset).
// decision_type uses case-insensitive match to align with view normalization.
func conflictWhere(filters ConflictFilters, argOffset int) (string, []any) {
	var clause string
	var args []any
	if filters.DecisionType != nil {
		clause += fmt.Sprintf(" AND (LOWER(TRIM(sc.decision_type_a)) = LOWER(TRIM($%d)) OR LOWER(TRIM(sc.decision_type_b)) = LOWER(TRIM($%d)))", argOffset, argOffset)
		args = append(args, *filters.DecisionType)
		argOffset++
	}
	if filters.AgentID != nil {
		clause += fmt.Sprintf(" AND (sc.agent_a = $%d OR sc.agent_b = $%d)", argOffset, argOffset)
		args = append(args, *filters.AgentID)
		argOffset++
	}
	if filters.ConflictKind != nil {
		clause += fmt.Sprintf(" AND sc.conflict_kind = $%d", argOffset)
		args = append(args, *filters.ConflictKind)
		argOffset++
	}
	if len(filters.StatusIn) > 0 {
		clause += fmt.Sprintf(" AND sc.status = ANY($%d)", argOffset)
		args = append(args, filters.StatusIn)
		argOffset++
	} else if filters.Status != nil {
		clause += fmt.Sprintf(" AND sc.status = $%d", argOffset)
		args = append(args, *filters.Status)
		argOffset++
	}
	if filters.Severity != nil {
		clause += fmt.Sprintf(" AND sc.severity = $%d", argOffset)
		args = append(args, *filters.Severity)
		argOffset++
	}
	if filters.Category != nil {
		clause += fmt.Sprintf(" AND sc.category = $%d", argOffset)
		args = append(args, *filters.Category)
		argOffset++
	}
	if filters.DecisionID != nil {
		clause += fmt.Sprintf(" AND (sc.decision_a_id = $%d OR sc.decision_b_id = $%d)", argOffset, argOffset)
		args = append(args, *filters.DecisionID)
		argOffset++
	}
	if filters.GroupID != nil {
		clause += fmt.Sprintf(" AND sc.group_id = $%d", argOffset)
		args = append(args, *filters.GroupID)
		argOffset++
	}
	if filters.Project != nil {
		// Same placeholder used twice: both sides of the OR bind to the same arg value.
		// Only one value is appended — do not append a second.
		clause += fmt.Sprintf(" AND (sc.project_a = $%d OR sc.project_b = $%d)", argOffset, argOffset)
		args = append(args, *filters.Project)
		argOffset++ //nolint:ineffassign // keep argOffset consistent so future additions don't miscount
	}
	return clause, args
}

// CountConflicts returns the total number of conflicts for an org.
func (db *DB) CountConflicts(ctx context.Context, orgID uuid.UUID, filters ConflictFilters) (int, error) {
	query := `SELECT COUNT(*) FROM scored_conflicts sc WHERE sc.org_id = $1`
	args := []any{orgID}

	suffix, extra := conflictWhere(filters, 2)
	query += suffix
	args = append(args, extra...)

	var count int
	if err := db.pool.QueryRow(ctx, query, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("storage: count conflicts: %w", err)
	}
	return count, nil
}

// GetConflictStatusCounts returns the number of conflicts per resolution status for an org,
// including both individual scored_conflicts counts and deduplicated conflict_group counts.
// When from/to are non-nil, only conflicts with detected_at in [from, to) are included.
func (db *DB) GetConflictStatusCounts(ctx context.Context, orgID uuid.UUID, from, to *time.Time) (ConflictStatusCounts, error) {
	var c ConflictStatusCounts

	// Individual scored_conflicts counts.
	q := `
		SELECT count(*),
		       count(*) FILTER (WHERE status = 'open'),
		       count(*) FILTER (WHERE status = 'resolved'),
		       count(*) FILTER (WHERE status = 'false_positive')
		FROM scored_conflicts
		WHERE org_id = $1`
	args := []any{orgID}
	if from != nil {
		args = append(args, *from)
		q += fmt.Sprintf(" AND detected_at >= $%d", len(args))
	}
	if to != nil {
		args = append(args, *to)
		q += fmt.Sprintf(" AND detected_at < $%d", len(args))
	}
	err := db.pool.QueryRow(ctx, q, args...).Scan(
		&c.Total, &c.Open, &c.Resolved, &c.FalsePositive)
	if err != nil {
		return c, fmt.Errorf("storage: conflict status counts: %w", err)
	}

	// Group-level counts — derived from scored_conflicts since conflict_groups
	// has no denormalized open_count column.
	gq := `
		SELECT count(*),
		       count(*) FILTER (WHERE EXISTS (
		           SELECT 1 FROM scored_conflicts sc2
		           WHERE sc2.group_id = cg.id AND sc2.org_id = cg.org_id AND sc2.status = 'open'
		       ))
		FROM conflict_groups cg
		WHERE cg.org_id = $1
		  AND EXISTS (
		      SELECT 1 FROM scored_conflicts sc
		      WHERE sc.group_id = cg.id AND sc.org_id = cg.org_id
		  )`
	gArgs := []any{orgID}
	if from != nil {
		gArgs = append(gArgs, *from)
		gq += fmt.Sprintf(" AND cg.last_detected_at >= $%d", len(gArgs))
	}
	if to != nil {
		gArgs = append(gArgs, *to)
		gq += fmt.Sprintf(" AND cg.first_detected_at < $%d", len(gArgs))
	}
	err = db.pool.QueryRow(ctx, gq, gArgs...).Scan(&c.TotalGroups, &c.OpenGroups)
	if err != nil {
		return c, fmt.Errorf("storage: conflict group counts: %w", err)
	}

	return c, nil
}

// ListConflicts retrieves detected conflicts within an org from scored_conflicts.
// Joins decisions for reasoning, confidence, run_id, and valid_from.
func (db *DB) ListConflicts(ctx context.Context, orgID uuid.UUID, filters ConflictFilters, limit, offset int) ([]model.DecisionConflict, error) {
	limit, offset = clampPagination(limit, offset, 50, 1000)

	query := conflictSelectBase + ` WHERE sc.org_id = $1`

	args := []any{orgID}

	suffix, extra := conflictWhere(filters, 2)
	query += suffix
	args = append(args, extra...)

	query += fmt.Sprintf(" ORDER BY sc.detected_at DESC LIMIT %d OFFSET %d", limit, offset)

	rows, err := db.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: list conflicts: %w", err)
	}
	defer rows.Close()

	return scanConflictRows(rows)
}

// conflictSelectBase is the common SELECT+JOIN clause for all conflict queries.
const conflictSelectBase = `SELECT sc.id, sc.conflict_kind, sc.decision_a_id, sc.decision_b_id, sc.org_id,
		 sc.agent_a, sc.agent_b,
		 sc.decision_type_a, sc.decision_type_b, sc.outcome_a, sc.outcome_b,
		 sc.topic_similarity, sc.outcome_divergence, sc.significance, sc.scoring_method,
		 sc.explanation, sc.detected_at,
		 sc.category, sc.severity, sc.status,
		 sc.resolved_by, sc.resolved_at, sc.resolution_note,
		 sc.relationship, sc.confidence_weight, sc.temporal_decay, sc.resolution_decision_id,
		 sc.winning_decision_id, sc.group_id,
		 sc.claim_text_a, sc.claim_text_b, sc.disputed_question,
		 sc.reopens_resolution_id,
		 sc.project_a, sc.project_b,
		 da.run_id, db.run_id, da.confidence, db.confidence, da.reasoning, db.reasoning, da.valid_from, db.valid_from
		 FROM scored_conflicts sc
		 LEFT JOIN decisions da ON da.id = sc.decision_a_id
		 LEFT JOIN decisions db ON db.id = sc.decision_b_id`

func scanConflictRows(rows pgx.Rows) ([]model.DecisionConflict, error) {
	conflicts := make([]model.DecisionConflict, 0)
	for rows.Next() {
		var c model.DecisionConflict
		var runA, runB uuid.UUID
		var confA, confB float32
		var reasonA, reasonB *string
		var validA, validB time.Time
		if err := rows.Scan(
			&c.ID, &c.ConflictKind, &c.DecisionAID, &c.DecisionBID, &c.OrgID, &c.AgentA, &c.AgentB,
			&c.DecisionTypeA, &c.DecisionTypeB, &c.OutcomeA, &c.OutcomeB,
			&c.TopicSimilarity, &c.OutcomeDivergence, &c.Significance, &c.ScoringMethod,
			&c.Explanation, &c.DetectedAt,
			&c.Category, &c.Severity, &c.Status,
			&c.ResolvedBy, &c.ResolvedAt, &c.ResolutionNote,
			&c.Relationship, &c.ConfidenceWeight, &c.TemporalDecay, &c.ResolutionDecisionID,
			&c.WinningDecisionID, &c.GroupID,
			&c.ClaimTextA, &c.ClaimTextB, &c.DisputedQuestion,
			&c.ReopensResolutionID,
			&c.ProjectA, &c.ProjectB,
			&runA, &runB, &confA, &confB, &reasonA, &reasonB, &validA, &validB,
		); err != nil {
			return nil, fmt.Errorf("storage: scan conflict: %w", err)
		}
		c.RunA, c.RunB = runA, runB
		c.ConfidenceA, c.ConfidenceB = confA, confB
		c.ReasoningA, c.ReasoningB = reasonA, reasonB
		c.DecidedAtA, c.DecidedAtB = validA, validB
		c.DecisionType = c.DecisionTypeA
		conflicts = append(conflicts, c)
	}
	return conflicts, rows.Err()
}

// BatchConflictsResult holds the result of ListConflictsByDecisionIDs,
// including a flag indicating whether the global row cap was hit.
type BatchConflictsResult struct {
	// ByDecision is keyed by decision ID. Each entry contains the conflicts
	// that involve that decision (on either the A or B side).
	ByDecision map[uuid.UUID][]model.DecisionConflict
	// GlobalTruncated is true when the database query hit the global row cap,
	// meaning some decisions may have incomplete conflict lists.
	GlobalTruncated bool
}

// ListConflictsByDecisionIDs fetches conflicts involving any of the given decision
// IDs in a single query. Returns a BatchConflictsResult with conflicts keyed by
// decision ID, where each entry contains the conflicts that involve that decision
// (on either the A or B side). A conflict may appear under multiple keys if both
// sides are in the input set. Results per decision are capped at perDecisionLimit.
// GlobalTruncated is set when the database query hit the global row cap.
func (db *DB) ListConflictsByDecisionIDs(ctx context.Context, orgID uuid.UUID, decisionIDs []uuid.UUID, perDecisionLimit int) (BatchConflictsResult, error) {
	if len(decisionIDs) == 0 {
		return BatchConflictsResult{}, nil
	}
	if perDecisionLimit <= 0 {
		perDecisionLimit = 50
	}

	// Global cap prevents unbounded result sets. Each decision can appear on
	// the A or B side, so the theoretical max is 2 * len(decisionIDs) * (perDecisionLimit+1),
	// but we use a tighter bound: len(decisionIDs) * (perDecisionLimit+1).
	globalLimit := len(decisionIDs) * (perDecisionLimit + 1)
	rows, err := db.pool.Query(ctx,
		conflictSelectBase+` WHERE sc.org_id = $1
		  AND (sc.decision_a_id = ANY($2) OR sc.decision_b_id = ANY($2))
		  ORDER BY sc.detected_at DESC
		  LIMIT $3`,
		orgID, decisionIDs, globalLimit)
	if err != nil {
		return BatchConflictsResult{}, fmt.Errorf("storage: list conflicts by decision IDs: %w", err)
	}
	defer rows.Close()

	all, err := scanConflictRows(rows)
	if err != nil {
		return BatchConflictsResult{}, err
	}

	globalTruncated := len(all) >= globalLimit

	// Build a set for fast lookup.
	idSet := make(map[uuid.UUID]struct{}, len(decisionIDs))
	for _, id := range decisionIDs {
		idSet[id] = struct{}{}
	}

	// Group by decision ID — a conflict can appear under both sides.
	result := make(map[uuid.UUID][]model.DecisionConflict, len(decisionIDs))
	for _, c := range all {
		if _, ok := idSet[c.DecisionAID]; ok {
			if len(result[c.DecisionAID]) < perDecisionLimit+1 {
				result[c.DecisionAID] = append(result[c.DecisionAID], c)
			}
		}
		if _, ok := idSet[c.DecisionBID]; ok {
			if c.DecisionBID != c.DecisionAID { // avoid double-adding self-contradictions
				if len(result[c.DecisionBID]) < perDecisionLimit+1 {
					result[c.DecisionBID] = append(result[c.DecisionBID], c)
				}
			}
		}
	}

	return BatchConflictsResult{ByDecision: result, GlobalTruncated: globalTruncated}, nil
}

// NewConflictsSinceByOrg returns conflicts detected after the given time for one
// organization from scored_conflicts.
func (db *DB) NewConflictsSinceByOrg(ctx context.Context, orgID uuid.UUID, since time.Time, limit int) ([]model.DecisionConflict, error) {
	if limit <= 0 {
		limit = 1000
	}
	rows, err := db.pool.Query(ctx,
		conflictSelectBase+` WHERE sc.org_id = $1 AND sc.detected_at > $2
		 ORDER BY sc.detected_at ASC
		 LIMIT $3`, orgID, since, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("storage: new conflicts since by org: %w", err)
	}
	defer rows.Close()

	return scanConflictRows(rows)
}

// GetResolvedConflictsByType returns recently resolved conflicts with a declared
// winner for the given decision type. Used by akashi_check to surface prior
// resolutions so agents avoid resurrecting the losing approach.
func (db *DB) GetResolvedConflictsByType(ctx context.Context, orgID uuid.UUID, decisionType string, limit int) ([]model.ConflictResolution, error) {
	if limit <= 0 {
		limit = 5
	}
	rows, err := db.pool.Query(ctx, `
		SELECT
			sc.id,
			sc.decision_type_a,
			sc.winning_decision_id,
			CASE WHEN sc.winning_decision_id = sc.decision_a_id THEN sc.outcome_a ELSE sc.outcome_b END AS winning_outcome,
			CASE WHEN sc.winning_decision_id = sc.decision_a_id THEN sc.outcome_b ELSE sc.outcome_a END AS losing_outcome,
			CASE WHEN sc.winning_decision_id = sc.decision_a_id THEN sc.agent_a  ELSE sc.agent_b  END AS winning_agent,
			CASE WHEN sc.winning_decision_id = sc.decision_a_id THEN sc.agent_b  ELSE sc.agent_a  END AS losing_agent,
			sc.explanation,
			sc.resolution_note,
			sc.resolved_at
		FROM scored_conflicts sc
		WHERE sc.org_id = $1
		  AND sc.status = 'resolved'
		  AND sc.winning_decision_id IS NOT NULL
		  AND sc.decision_type_a = $2
		ORDER BY sc.resolved_at DESC NULLS LAST
		LIMIT $3`,
		orgID, decisionType, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("storage: get resolved conflicts by type: %w", err)
	}
	defer rows.Close()

	results := make([]model.ConflictResolution, 0)
	for rows.Next() {
		var r model.ConflictResolution
		if err := rows.Scan(
			&r.ID, &r.DecisionType, &r.WinningDecisionID,
			&r.WinningOutcome, &r.LosingOutcome,
			&r.WinningAgent, &r.LosingAgent,
			&r.Explanation, &r.ResolutionNote,
			&r.ResolvedAt,
		); err != nil {
			return nil, fmt.Errorf("storage: scan resolved conflict: %w", err)
		}
		results = append(results, r)
	}
	return results, rows.Err()
}

// GetConflict retrieves a single conflict by its ID within an org.
func (db *DB) GetConflict(ctx context.Context, id, orgID uuid.UUID) (*model.DecisionConflict, error) {
	rows, err := db.pool.Query(ctx,
		conflictSelectBase+` WHERE sc.id = $1 AND sc.org_id = $2`, id, orgID)
	if err != nil {
		return nil, fmt.Errorf("storage: get conflict: %w", err)
	}
	defer rows.Close()

	conflicts, err := scanConflictRows(rows)
	if err != nil {
		return nil, err
	}
	if len(conflicts) == 0 {
		return nil, nil
	}
	return &conflicts[0], nil
}

// UpdateConflictStatusWithAudit transitions a conflict to a new lifecycle
// state and inserts a mutation audit entry, atomically in a single transaction.
// winningDecisionID is optional; when provided it is written only for "resolved" transitions.
// resolutionLabel is optional; when non-nil and the transition implies ground
// truth (false_positive, or resolved with a declared winner), a label is
// inserted atomically within the same transaction.
func (db *DB) UpdateConflictStatusWithAudit(ctx context.Context, id, orgID uuid.UUID, status, resolvedBy string, resolutionNote *string, winningDecisionID *uuid.UUID, resolutionLabel *string, audit MutationAuditEntry) (oldStatus string, err error) {
	txErr := db.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// Read old status and decision pair for audit before_data and winner validation.
		var decisionAID, decisionBID uuid.UUID
		if scanErr := tx.QueryRow(ctx,
			`SELECT status, decision_a_id, decision_b_id FROM scored_conflicts WHERE id = $1 AND org_id = $2 FOR UPDATE`,
			id, orgID).Scan(&oldStatus, &decisionAID, &decisionBID); scanErr != nil {
			if errors.Is(scanErr, pgx.ErrNoRows) {
				return fmt.Errorf("storage: conflict: %w", ErrNotFound)
			}
			return fmt.Errorf("storage: get conflict for status update: %w", scanErr)
		}

		// Validate winning_decision_id belongs to this conflict.
		if winningDecisionID != nil && status == "resolved" {
			if *winningDecisionID != decisionAID && *winningDecisionID != decisionBID {
				return ErrWinningDecisionNotInConflict
			}
		}

		var tag pgconn.CommandTag
		var err error
		switch status {
		case "resolved", "false_positive":
			// winning_decision_id is only meaningful for "resolved"; for false_positive
			// it is intentionally left NULL (no winner when the conflict is spurious).
			var winner *uuid.UUID
			if status == "resolved" {
				winner = winningDecisionID
			}
			tag, err = tx.Exec(ctx,
				`UPDATE scored_conflicts
				 SET status = $1, resolved_by = $2, resolved_at = now(),
				     resolution_note = $3, winning_decision_id = $4
				 WHERE id = $5 AND org_id = $6`,
				status, resolvedBy, resolutionNote, winner, id, orgID)
		default:
			tag, err = tx.Exec(ctx,
				`UPDATE scored_conflicts SET status = $1 WHERE id = $2 AND org_id = $3`,
				status, id, orgID)
		}
		if err != nil {
			return fmt.Errorf("storage: update conflict status: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("storage: conflict: %w", ErrNotFound)
		}

		// Atomically label the conflict for ground-truth training. Inserted in
		// the same tx so a crash between status update and label insert can
		// never leave an unlabeled terminal resolution.
		if resolutionLabel != nil && (status == "false_positive" || (status == "resolved" && winningDecisionID != nil)) {
			_, err = tx.Exec(ctx,
				`INSERT INTO conflict_labels (scored_conflict_id, org_id, label, labeled_by, labeled_at)
				 VALUES ($1, $2, $3, $4, now())
				 ON CONFLICT (scored_conflict_id) DO UPDATE SET
				   label = excluded.label,
				   labeled_by = excluded.labeled_by,
				   labeled_at = excluded.labeled_at
				 WHERE conflict_labels.org_id = excluded.org_id`,
				id, orgID, *resolutionLabel, resolvedBy)
			if err != nil {
				return fmt.Errorf("storage: label conflict in status tx: %w", err)
			}
		}

		audit.BeforeData = map[string]any{"status": oldStatus}
		afterData := map[string]any{"status": status, "resolved_by": resolvedBy}
		if winningDecisionID != nil && status == "resolved" {
			afterData["winning_decision_id"] = winningDecisionID.String()
		}
		if resolutionLabel != nil {
			afterData["resolution_label"] = *resolutionLabel
		}
		audit.AfterData = afterData
		if err := InsertMutationAuditTx(ctx, tx, audit); err != nil {
			return fmt.Errorf("storage: audit in conflict status tx: %w", err)
		}
		return nil
	})
	if txErr != nil {
		return "", txErr
	}
	return oldStatus, nil
}

// UpdateConflictResolutionNoteWithAudit amends the resolution note for a
// terminal conflict and records the change in the mutation audit log.
func (db *DB) UpdateConflictResolutionNoteWithAudit(ctx context.Context, id, orgID uuid.UUID, resolutionNote *string, amendedBy string, audit MutationAuditEntry) error {
	return db.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var oldStatus string
		var oldNote *string
		if err := tx.QueryRow(ctx,
			`SELECT status, resolution_note FROM scored_conflicts WHERE id = $1 AND org_id = $2 FOR UPDATE`,
			id, orgID).Scan(&oldStatus, &oldNote); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("storage: conflict: %w", ErrNotFound)
			}
			return fmt.Errorf("storage: get conflict resolution note: %w", err)
		}
		if oldStatus == "open" {
			return ErrConflictOpen
		}

		tag, err := tx.Exec(ctx,
			`UPDATE scored_conflicts
			 SET resolution_note = $1
			 WHERE id = $2 AND org_id = $3`,
			resolutionNote, id, orgID)
		if err != nil {
			return fmt.Errorf("storage: update conflict resolution note: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("storage: conflict: %w", ErrNotFound)
		}

		audit.BeforeData = map[string]any{"status": oldStatus, "resolution_note": oldNote}
		audit.AfterData = map[string]any{
			"status":          oldStatus,
			"resolution_note": resolutionNote,
			"amended_by":      amendedBy,
		}
		if err := InsertMutationAuditTx(ctx, tx, audit); err != nil {
			return fmt.Errorf("storage: audit conflict resolution note amendment: %w", err)
		}
		return nil
	})
}

// InsertScoredConflict inserts a semantic conflict into scored_conflicts.
// When c.GroupID is set (pre-computed by FindOrCreateTopicGroup), the conflict
// is inserted with that group_id directly. When c.GroupID is nil, a fallback
// creates a new group atomically via CTE (used by callers without embeddings).
//
// Canonical pair ordering (decision_a_id < decision_b_id by bytes) is applied
// before the insert; the UNIQUE constraint on (decision_a_id, decision_b_id)
// prevents true duplicate rows.
//
// Returns the scored_conflicts row UUID (the ID field on c is ignored).
func (db *DB) InsertScoredConflict(ctx context.Context, c model.DecisionConflict) (uuid.UUID, error) {
	da, dbID := c.DecisionAID, c.DecisionBID
	agentA, agentB := c.AgentA, c.AgentB
	typeA, typeB := c.DecisionTypeA, c.DecisionTypeB
	outcomeA, outcomeB := c.OutcomeA, c.OutcomeB
	claimTextA, claimTextB := c.ClaimTextA, c.ClaimTextB
	projectA, projectB := c.ProjectA, c.ProjectB
	if bytes.Compare(da[:], dbID[:]) > 0 {
		da, dbID = dbID, da
		agentA, agentB = agentB, agentA
		typeA, typeB = typeB, typeA
		outcomeA, outcomeB = outcomeB, outcomeA
		claimTextA, claimTextB = claimTextB, claimTextA
		projectA, projectB = projectB, projectA
	}

	topicSim := 0.0
	if c.TopicSimilarity != nil {
		topicSim = *c.TopicSimilarity
	}
	outcomeDiv := 0.0
	if c.OutcomeDivergence != nil {
		outcomeDiv = *c.OutcomeDivergence
	}
	sig := 0.0
	if c.Significance != nil {
		sig = *c.Significance
	}
	method := c.ScoringMethod
	if method == "" {
		method = "embedding"
	}

	// When the caller pre-computed a group_id (topic-aware path), insert
	// the conflict directly with that group and update the group timestamp.
	if c.GroupID != nil {
		return db.insertScoredConflictWithGroup(ctx,
			da, dbID, c.OrgID, c.ConflictKind,
			agentA, agentB, typeA, typeB, outcomeA, outcomeB,
			topicSim, outcomeDiv, sig, method, c.Explanation,
			c.Category, c.Severity, c.Relationship, c.ConfidenceWeight, c.TemporalDecay,
			claimTextA, claimTextB, *c.GroupID, c.ReopensResolutionID,
			projectA, projectB, c.DisputedQuestion,
		)
	}

	// Fallback: find or create a group without embedding similarity.
	// Reuses the first existing group for the same agent-pair + decision-type
	// (preserving the old one-group-per-pair behavior when embeddings are unavailable).
	// Use alphabetically-ordered agent pair and canonical decision_type ONLY for
	// conflict_groups; scored_conflicts retains UUID-ordered (agentA, agentB) so
	// positional correspondence with (decision_a_id, decision_b_id) is preserved.
	grpAgentA, grpAgentB := agentA, agentB
	if grpAgentA > grpAgentB {
		grpAgentA, grpAgentB = grpAgentB, grpAgentA
	}
	grpType := typeA
	if grpType == "" || (typeB != "" && typeB < grpType) {
		grpType = typeB
	}
	topicLabel := TruncateOutcome(outcomeA, 120)

	// Use earliest possible detection time for new group creation instead of now().
	firstDetected := time.Now()
	if c.EarliestPossibleAt != nil && !c.EarliestPossibleAt.IsZero() {
		firstDetected = *c.EarliestPossibleAt
	}

	var id uuid.UUID
	err := db.pool.QueryRow(ctx,
		// CTE step 1: try to find an existing group for this agent pair + type.
		// CTE step 2: update last_detected_at when reusing an existing group.
		// CTE step 3: if none exists, create a new one with decision-derived timestamp.
		// CTE step 4: pick whichever returned a row (existing preferred).
		//
		// No resurrection (#759): DO UPDATE is guarded so resolved or false_positive
		// conflicts are never reopened/overwritten, and exact binding_v1 conflicts
		// are never overwritten by non-binding scoring methods.
		`WITH existing AS (
		     SELECT id FROM conflict_groups
		     WHERE org_id = $3 AND agent_a = $29 AND agent_b = $30
		       AND conflict_kind = $4 AND LOWER(TRIM(decision_type)) = LOWER(TRIM($31))
		     ORDER BY last_detected_at DESC
		     LIMIT 1
		 ), upd AS (
		     UPDATE conflict_groups SET last_detected_at = now()
		     WHERE id = (SELECT id FROM existing) AND org_id = $3
		 ), new_grp AS (
		     INSERT INTO conflict_groups
		         (org_id, agent_a, agent_b, conflict_kind, decision_type, group_topic, first_detected_at)
		     SELECT $3, $29, $30, $4, $31, $23, $25
		     WHERE NOT EXISTS (SELECT 1 FROM existing)
		     RETURNING id
		 ), grp AS (
		     SELECT id FROM existing
		     UNION ALL
		     SELECT id FROM new_grp
		     LIMIT 1
		 )
		 INSERT INTO scored_conflicts
		     (decision_a_id, decision_b_id, org_id, conflict_kind,
		      agent_a, agent_b, decision_type_a, decision_type_b, outcome_a, outcome_b,
		      topic_similarity, outcome_divergence, significance, scoring_method, explanation,
		      category, severity, relationship, confidence_weight, temporal_decay,
		      claim_text_a, claim_text_b, group_id, reopens_resolution_id,
		      project_a, project_b, disputed_question)
		 SELECT $1, $2, $3, $4, $5, $6, $7, $8, $9, $10,
		        $11, $12, $13, $14, $15, $16, $17, $18, $19, $20,
		        $21, $22, grp.id, $24,
		        $26, $27, $28
		 FROM grp
		 ON CONFLICT (decision_a_id, decision_b_id) DO UPDATE SET
		     topic_similarity      = EXCLUDED.topic_similarity,
		     outcome_divergence    = EXCLUDED.outcome_divergence,
		     significance          = EXCLUDED.significance,
		     scoring_method        = EXCLUDED.scoring_method,
		     explanation           = EXCLUDED.explanation,
		     category              = EXCLUDED.category,
		     severity              = EXCLUDED.severity,
		     relationship          = EXCLUDED.relationship,
		     confidence_weight     = EXCLUDED.confidence_weight,
		     temporal_decay        = EXCLUDED.temporal_decay,
		     claim_text_a          = EXCLUDED.claim_text_a,
		     claim_text_b          = EXCLUDED.claim_text_b,
		     group_id              = EXCLUDED.group_id,
		     reopens_resolution_id = EXCLUDED.reopens_resolution_id,
		     project_a             = EXCLUDED.project_a,
		     project_b             = EXCLUDED.project_b,
		     disputed_question     = EXCLUDED.disputed_question,
		     detected_at           = now()
		 WHERE scored_conflicts.status = 'open'
		   AND (scored_conflicts.scoring_method <> 'binding_v1' OR EXCLUDED.scoring_method = 'binding_v1')
		 RETURNING id`,
		da, dbID, c.OrgID, string(c.ConflictKind),
		agentA, agentB, typeA, typeB, outcomeA, outcomeB,
		topicSim, outcomeDiv, sig, method, c.Explanation,
		c.Category, c.Severity, c.Relationship, c.ConfidenceWeight, c.TemporalDecay,
		claimTextA, claimTextB, topicLabel, c.ReopensResolutionID, firstDetected,
		projectA, projectB, c.DisputedQuestion,
		grpAgentA, grpAgentB, grpType,
	).Scan(&id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// DO UPDATE ... WHERE skipped an already-resolved, false_positive, or
			// binding_v1 conflict; return the existing row's ID cleanly.
			if lookupErr := db.pool.QueryRow(ctx,
				`SELECT id FROM scored_conflicts WHERE decision_a_id = $1 AND decision_b_id = $2 AND org_id = $3`,
				da, dbID, c.OrgID,
			).Scan(&id); lookupErr != nil {
				return uuid.Nil, fmt.Errorf("storage: lookup skipped conflict: %w", lookupErr)
			}
			return id, nil
		}
		return uuid.Nil, err
	}
	return id, nil
}

// insertScoredConflictWithGroup inserts a conflict row linked to a pre-determined
// group_id and updates the group's last_detected_at timestamp.
func (db *DB) insertScoredConflictWithGroup(
	ctx context.Context,
	da, dbID, orgID uuid.UUID,
	conflictKind model.ConflictKind,
	agentA, agentB, typeA, typeB, outcomeA, outcomeB string,
	topicSim, outcomeDiv, sig float64,
	method string, explanation, category, severity, relationship *string,
	confWeight, tempDecay *float64,
	claimTextA, claimTextB *string,
	groupID uuid.UUID,
	reopensResolutionID *uuid.UUID,
	projectA, projectB *string,
	disputedQuestion *string,
) (uuid.UUID, error) {
	var id uuid.UUID
	err := db.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx,
			`INSERT INTO scored_conflicts
		     (decision_a_id, decision_b_id, org_id, conflict_kind,
		      agent_a, agent_b, decision_type_a, decision_type_b, outcome_a, outcome_b,
		      topic_similarity, outcome_divergence, significance, scoring_method, explanation,
		      category, severity, relationship, confidence_weight, temporal_decay,
		      claim_text_a, claim_text_b, group_id, reopens_resolution_id,
		      project_a, project_b, disputed_question)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10,
		         $11, $12, $13, $14, $15, $16, $17, $18, $19, $20,
		         $21, $22, $23, $24, $25, $26, $27)
		 ON CONFLICT (decision_a_id, decision_b_id) DO UPDATE SET
		     topic_similarity      = EXCLUDED.topic_similarity,
		     outcome_divergence    = EXCLUDED.outcome_divergence,
		     significance          = EXCLUDED.significance,
		     scoring_method        = EXCLUDED.scoring_method,
		     explanation           = EXCLUDED.explanation,
		     category              = EXCLUDED.category,
		     severity              = EXCLUDED.severity,
		     relationship          = EXCLUDED.relationship,
		     confidence_weight     = EXCLUDED.confidence_weight,
		     temporal_decay        = EXCLUDED.temporal_decay,
		     claim_text_a          = EXCLUDED.claim_text_a,
		     claim_text_b          = EXCLUDED.claim_text_b,
		     group_id              = EXCLUDED.group_id,
		     reopens_resolution_id = EXCLUDED.reopens_resolution_id,
		     project_a             = EXCLUDED.project_a,
		     project_b             = EXCLUDED.project_b,
		     disputed_question     = EXCLUDED.disputed_question,
		     detected_at           = now()
		 WHERE scored_conflicts.status = 'open'
		   AND (scored_conflicts.scoring_method <> 'binding_v1' OR EXCLUDED.scoring_method = 'binding_v1')
		 RETURNING id`,
			da, dbID, orgID, string(conflictKind),
			agentA, agentB, typeA, typeB, outcomeA, outcomeB,
			topicSim, outcomeDiv, sig, method, explanation,
			category, severity, relationship, confWeight, tempDecay,
			claimTextA, claimTextB, groupID, reopensResolutionID,
			projectA, projectB, disputedQuestion,
		).Scan(&id)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				// DO UPDATE ... WHERE skipped an already-resolved, false_positive, or
				// binding_v1 conflict; return the existing row's ID without touching the group.
				if lookupErr := tx.QueryRow(ctx,
					`SELECT id FROM scored_conflicts WHERE decision_a_id = $1 AND decision_b_id = $2 AND org_id = $3`,
					da, dbID, orgID,
				).Scan(&id); lookupErr != nil {
					return fmt.Errorf("storage: lookup skipped conflict: %w", lookupErr)
				}
				return nil
			}
			return fmt.Errorf("storage: insert scored conflict: %w", err)
		}

		// Update the group's last_detected_at only when the conflict was inserted or updated.
		if _, err := tx.Exec(ctx,
			`UPDATE conflict_groups SET last_detected_at = now() WHERE id = $1 AND org_id = $2`,
			groupID, orgID,
		); err != nil {
			return fmt.Errorf("storage: update group timestamp: %w", err)
		}
		return nil
	})
	if err != nil {
		return uuid.Nil, err
	}
	return id, nil
}

// TopicGroupSimilarityThreshold is the minimum cosine similarity between a new
// conflict's outcome embedding and an existing group's representative outcome
// embedding for the conflict to join that group.
const TopicGroupSimilarityThreshold = 0.85

// FindOrCreateTopicGroup finds an existing conflict group whose representative
// conflict's topic embedding (checking both decision_a and decision_b) has
// cosine similarity > 0.85 to the given embedding, or creates a new group.
// Uses pgvector's cosine distance operator in SQL. The entire lookup-or-create
// is wrapped in a serializable transaction with retry on serialization failure
// (SQLSTATE 40001) to prevent duplicate groups under concurrency.
func (db *DB) FindOrCreateTopicGroup(
	ctx context.Context,
	orgID uuid.UUID,
	agentA, agentB string,
	conflictKind model.ConflictKind,
	decisionType string,
	topicEmbedding pgvector.Vector,
	topicLabel string,
	earliestPossibleAt *time.Time,
) (uuid.UUID, error) {
	// Normalize agent pair ordering.
	if agentA > agentB {
		agentA, agentB = agentB, agentA
	}

	var groupID uuid.UUID
	retryErr := WithRetry(ctx, 3, 10*time.Millisecond, func() error {
		tx, err := db.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
		if err != nil {
			return fmt.Errorf("storage: begin topic group tx: %w", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()

		// Look for an existing group whose representative conflict's decisions
		// have a topic embedding similar enough to the new conflict. Check both
		// sides (da.embedding and db.embedding), falling back safely when one
		// side's embedding is NULL.
		var id uuid.UUID
		err = tx.QueryRow(ctx,
			`SELECT cg.id
			 FROM conflict_groups cg
			 JOIN LATERAL (
			     SELECT sc.decision_a_id, sc.decision_b_id
			     FROM scored_conflicts sc
			     WHERE sc.group_id = cg.id AND sc.org_id = cg.org_id
			     ORDER BY
			         CASE WHEN sc.status = 'open' THEN 0 ELSE 1 END,
			         sc.significance DESC NULLS LAST,
			         sc.detected_at DESC
			     LIMIT 1
			 ) rep ON true
			 JOIN decisions da ON da.id = rep.decision_a_id AND da.org_id = cg.org_id
			 JOIN decisions db ON db.id = rep.decision_b_id AND db.org_id = cg.org_id
			 WHERE cg.org_id = $1
			   AND cg.agent_a = $2
			   AND cg.agent_b = $3
			   AND cg.conflict_kind = $4
			   AND LOWER(TRIM(cg.decision_type)) = LOWER(TRIM($5))
			   AND (da.embedding IS NOT NULL OR db.embedding IS NOT NULL)
			   AND GREATEST(
			       COALESCE(1 - (da.embedding <=> $6::vector), -1.0),
			       COALESCE(1 - (db.embedding <=> $6::vector), -1.0)
			   ) > $7
			 ORDER BY GREATEST(
			       COALESCE(1 - (da.embedding <=> $6::vector), -1.0),
			       COALESCE(1 - (db.embedding <=> $6::vector), -1.0)
			   ) DESC
			 LIMIT 1`,
			orgID, agentA, agentB, string(conflictKind), decisionType,
			topicEmbedding, TopicGroupSimilarityThreshold,
		).Scan(&id)

		if err == nil {
			// Found a matching group — update its timestamp.
			if _, err := tx.Exec(ctx,
				`UPDATE conflict_groups SET last_detected_at = now() WHERE id = $1 AND org_id = $2`,
				id, orgID,
			); err != nil {
				return fmt.Errorf("storage: update topic group timestamp: %w", err)
			}
			if err := tx.Commit(ctx); err != nil {
				return fmt.Errorf("storage: commit topic group tx: %w", err)
			}
			groupID = id
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("storage: find topic group: %w", err)
		}

		// No matching group — create a new one. Use the earliest possible detection
		// time (max of both decisions' transaction_time) instead of now() for
		// first_detected_at so that backfills produce historically accurate timestamps.
		firstDetected := time.Now()
		if earliestPossibleAt != nil && !earliestPossibleAt.IsZero() {
			firstDetected = *earliestPossibleAt
		}
		err = tx.QueryRow(ctx,
			`INSERT INTO conflict_groups
			     (org_id, agent_a, agent_b, conflict_kind, decision_type, group_topic, first_detected_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7)
			 RETURNING id`,
			orgID, agentA, agentB, string(conflictKind), decisionType, topicLabel, firstDetected,
		).Scan(&id)
		if err != nil {
			return fmt.Errorf("storage: create topic group: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("storage: commit topic group tx: %w", err)
		}
		groupID = id
		return nil
	})
	if retryErr != nil {
		return uuid.Nil, retryErr
	}
	return groupID, nil
}

// listOpenConflictsByGroupIDs batch-fetches all open conflicts
// for the given set of conflict_group IDs within an org. Returns conflicts ordered
// by group_id then significance DESC so callers can attach them in display order
// without additional sorting.
func (db *DB) listOpenConflictsByGroupIDs(ctx context.Context, orgID uuid.UUID, groupIDs []uuid.UUID) ([]model.DecisionConflict, error) {
	if len(groupIDs) == 0 {
		return nil, nil
	}
	rows, err := db.pool.Query(ctx,
		conflictSelectBase+`
		 WHERE sc.group_id = ANY($1) AND sc.org_id = $2
		   AND sc.status = 'open'
		 ORDER BY sc.group_id, sc.significance DESC NULLS LAST, sc.detected_at DESC`,
		groupIDs, orgID,
	)
	if err != nil {
		return nil, fmt.Errorf("storage: list open conflicts by group: %w", err)
	}
	defer rows.Close()
	return scanConflictRows(rows)
}

// conflictGroupWhere builds the WHERE clause suffix and args for ConflictGroupFilters.
// argOffset is the next positional parameter index.
func conflictGroupWhere(f ConflictGroupFilters, argOffset int) (string, []any) {
	var clause string
	var args []any
	if f.DecisionType != nil {
		clause += fmt.Sprintf(" AND cg.decision_type = $%d", argOffset)
		args = append(args, *f.DecisionType)
		argOffset++
	}
	if f.AgentID != nil {
		clause += fmt.Sprintf(" AND (cg.agent_a = $%d OR cg.agent_b = $%d)", argOffset, argOffset)
		args = append(args, *f.AgentID)
		argOffset++
	}
	if f.ConflictKind != nil {
		clause += fmt.Sprintf(" AND cg.conflict_kind = $%d", argOffset)
		args = append(args, *f.ConflictKind)
		argOffset++
	}
	if f.Project != nil {
		clause += fmt.Sprintf(" AND EXISTS (SELECT 1 FROM scored_conflicts sc_p WHERE sc_p.group_id = cg.id AND sc_p.org_id = cg.org_id AND (sc_p.project_a = $%d OR sc_p.project_b = $%d))", argOffset, argOffset)
		args = append(args, *f.Project)
		argOffset++
	}
	if f.Severity != nil {
		clause += fmt.Sprintf(" AND EXISTS (SELECT 1 FROM scored_conflicts sc_s WHERE sc_s.group_id = cg.id AND sc_s.org_id = cg.org_id AND sc_s.severity = $%d)", argOffset)
		args = append(args, *f.Severity)
		argOffset++
	}
	if f.Category != nil {
		clause += fmt.Sprintf(" AND EXISTS (SELECT 1 FROM scored_conflicts sc_c WHERE sc_c.group_id = cg.id AND sc_c.org_id = cg.org_id AND sc_c.category = $%d)", argOffset)
		args = append(args, *f.Category)
		argOffset++
	}
	if f.DetectedSince != nil {
		clause += fmt.Sprintf(" AND cg.last_detected_at >= $%d", argOffset)
		args = append(args, *f.DetectedSince)
		argOffset++ //nolint:ineffassign
	}
	return clause, args
}

// CountConflictGroups returns the total number of conflict groups matching the filters.
//
// Status filter semantics:
//   - "open": groups with at least one open conflict
//   - "resolved": groups with no open conflicts (fully closed)
//   - "false_positive": groups with no open conflicts and at least one false_positive
func (db *DB) CountConflictGroups(ctx context.Context, orgID uuid.UUID, f ConflictGroupFilters) (int, error) {
	args := []any{orgID}

	if f.Status == nil {
		query := `SELECT COUNT(*) FROM conflict_groups cg WHERE cg.org_id = $1`
		suffix, extra := conflictGroupWhere(f, 2)
		query += suffix
		args = append(args, extra...)
		var count int
		if err := db.pool.QueryRow(ctx, query, args...).Scan(&count); err != nil {
			return 0, fmt.Errorf("storage: count conflict groups: %w", err)
		}
		return count, nil
	}

	// Status filter requires aggregation over member conflicts.
	var havingClause string
	switch *f.Status {
	case "open":
		havingClause = fmt.Sprintf(
			"HAVING COUNT(CASE WHEN sc.status = $%d THEN 1 END) > 0", len(args)+1)
		args = append(args, *f.Status)
	case "resolved":
		havingClause = "HAVING COUNT(CASE WHEN sc.status = 'open' THEN 1 END) = 0 AND COUNT(sc.id) > 0"
	case "false_positive":
		havingClause = "HAVING COUNT(CASE WHEN sc.status = 'open' THEN 1 END) = 0" +
			" AND COUNT(CASE WHEN sc.status = 'false_positive' THEN 1 END) > 0"
	default:
		havingClause = fmt.Sprintf(
			"HAVING COUNT(CASE WHEN sc.status = $%d THEN 1 END) > 0", len(args)+1)
		args = append(args, *f.Status)
	}

	suffix, extra := conflictGroupWhere(f, len(args)+1)
	args = append(args, extra...)

	query := fmt.Sprintf(`
		SELECT COUNT(*) FROM (
			SELECT cg.id
			FROM conflict_groups cg
			LEFT JOIN scored_conflicts sc ON sc.group_id = cg.id
			WHERE cg.org_id = $1%s
			GROUP BY cg.id
			%s
		) sub`, suffix, havingClause)

	var count int
	if err := db.pool.QueryRow(ctx, query, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("storage: count conflict groups: %w", err)
	}
	return count, nil
}

// ListConflictGroups returns conflict groups with counts and a representative
// conflict per group. Uses a LATERAL JOIN to pick the representative in a single
// query — no N+1.
//
// The representative is the highest-significance open conflict in the
// group, falling back to the highest-significance conflict overall when all are
// closed. This ensures expanding a group shows the conflict that needs attention.
func (db *DB) ListConflictGroups(ctx context.Context, orgID uuid.UUID, f ConflictGroupFilters, limit, offset int) ([]model.ConflictGroup, error) {
	limit, offset = clampPagination(limit, offset, 50, 1000)

	// Build the optional status HAVING clause. Uses the existing sc_all join
	// rather than adding a separate join, so conflict_count/open_count
	// aggregations remain correct.
	statusHaving := ""
	statusArgs := []any{}
	if f.Status != nil {
		switch *f.Status {
		case "open":
			// Groups with at least one open conflict.
			statusHaving = " HAVING COUNT(DISTINCT sc_all.id) FILTER (WHERE sc_all.status = $2) > 0"
			statusArgs = append(statusArgs, *f.Status)
		case "resolved":
			// Groups with no open conflicts remaining (fully closed).
			statusHaving = " HAVING COUNT(DISTINCT sc_all.id) FILTER (" +
				"WHERE sc_all.status = 'open')::int = 0" +
				" AND COUNT(DISTINCT sc_all.id)::int > 0"
		case "false_positive":
			// Groups with no open conflicts and at least one false_positive.
			statusHaving = " HAVING COUNT(DISTINCT sc_all.id) FILTER (" +
				"WHERE sc_all.status = 'open')::int = 0" +
				" AND COUNT(DISTINCT sc_all.id) FILTER (WHERE sc_all.status = 'false_positive') > 0"
		default:
			statusHaving = " HAVING COUNT(DISTINCT sc_all.id) FILTER (WHERE sc_all.status = $2) > 0"
			statusArgs = append(statusArgs, *f.Status)
		}
	}

	query := `
		SELECT
		    cg.id, cg.org_id, cg.agent_a, cg.agent_b, cg.conflict_kind, cg.decision_type,
		    cg.group_topic,
		    cg.first_detected_at, cg.last_detected_at,
		    cg.times_reopened,
		    COUNT(DISTINCT sc_all.id)::int                                                AS conflict_count,
		    COUNT(DISTINCT sc_all.id) FILTER (
		        WHERE sc_all.status = 'open')::int                     AS open_count,
		    -- Representative: the highest-significance open conflict, or highest-significance overall.
		    rep.id, rep.conflict_kind, rep.decision_a_id, rep.decision_b_id,
		    rep.agent_a, rep.agent_b,
		    rep.decision_type_a, rep.decision_type_b, rep.outcome_a, rep.outcome_b,
		    rep.topic_similarity, rep.outcome_divergence, rep.significance, rep.scoring_method,
		    rep.explanation, rep.detected_at,
		    rep.category, rep.severity, rep.status,
		    rep.resolved_by, rep.resolved_at, rep.resolution_note,
		    rep.relationship, rep.confidence_weight, rep.temporal_decay,
		    rep.resolution_decision_id, rep.winning_decision_id, rep.group_id,
		    rep.claim_text_a, rep.claim_text_b, rep.disputed_question,
		    rep.reopens_resolution_id,
		    rep.project_a, rep.project_b,
		    rep_da.run_id, rep_db.run_id,
		    rep_da.confidence, rep_db.confidence,
		    rep_da.reasoning, rep_db.reasoning,
		    rep_da.valid_from, rep_db.valid_from
		FROM conflict_groups cg
		LEFT JOIN scored_conflicts sc_all ON sc_all.group_id = cg.id
		LEFT JOIN LATERAL (
		    SELECT sc2.*
		    FROM scored_conflicts sc2
		    WHERE sc2.group_id = cg.id
		    ORDER BY
		        -- Prefer actionable conflicts so expanding a group shows what needs attention.
		        CASE WHEN sc2.status = 'open' THEN 0 ELSE 1 END ASC,
		        sc2.significance DESC NULLS LAST,
		        sc2.detected_at DESC
		    LIMIT 1
		) rep ON true
		LEFT JOIN decisions rep_da ON rep_da.id = rep.decision_a_id
		LEFT JOIN decisions rep_db ON rep_db.id = rep.decision_b_id
		WHERE cg.org_id = $1`

	args := []any{orgID}
	args = append(args, statusArgs...)
	suffix, extra := conflictGroupWhere(f, len(args)+1)
	query += suffix
	args = append(args, extra...)

	query += `
		GROUP BY
		    cg.id, cg.org_id, cg.agent_a, cg.agent_b, cg.conflict_kind, cg.decision_type,
		    cg.group_topic,
		    cg.first_detected_at, cg.last_detected_at,
		    cg.times_reopened,
		    rep.id, rep.conflict_kind, rep.decision_a_id, rep.decision_b_id,
		    rep.agent_a, rep.agent_b,
		    rep.decision_type_a, rep.decision_type_b, rep.outcome_a, rep.outcome_b,
		    rep.topic_similarity, rep.outcome_divergence, rep.significance, rep.scoring_method,
		    rep.explanation, rep.detected_at,
		    rep.category, rep.severity, rep.status,
		    rep.resolved_by, rep.resolved_at, rep.resolution_note,
		    rep.relationship, rep.confidence_weight, rep.temporal_decay,
		    rep.resolution_decision_id, rep.winning_decision_id, rep.group_id,
		    rep.claim_text_a, rep.claim_text_b, rep.disputed_question,
		    rep.reopens_resolution_id,
		    rep.project_a, rep.project_b,
		    rep_da.run_id, rep_db.run_id,
		    rep_da.confidence, rep_db.confidence,
		    rep_da.reasoning, rep_db.reasoning,
		    rep_da.valid_from, rep_db.valid_from`
	query += statusHaving
	query += fmt.Sprintf(" ORDER BY cg.last_detected_at DESC LIMIT %d OFFSET %d", limit, offset)

	rows, err := db.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: list conflict groups: %w", err)
	}
	defer rows.Close()

	groups := make([]model.ConflictGroup, 0)
	for rows.Next() {
		var g model.ConflictGroup
		var rep model.DecisionConflict
		var repID *uuid.UUID
		var repRunA, repRunB *uuid.UUID
		var repConfA, repConfB *float32
		var repReasonA, repReasonB *string
		var repValidA, repValidB *time.Time
		var repConflictKind *string
		var repDecAID, repDecBID *uuid.UUID
		var repAgentA, repAgentB *string
		var repTypeA, repTypeB *string
		var repOutcomeA, repOutcomeB *string
		var repTopicSim, repOutcomeDiv, repSig *float64
		var repMethod *string
		var repExplanation *string
		var repDetectedAt *time.Time
		var repCategory, repSeverity, repStatus *string
		var repResolvedBy *string
		var repResolvedAt *time.Time
		var repResolutionNote *string
		var repRelationship *string
		var repConfWeight, repTempDecay *float64
		var repResDecID, repWinDecID, repGroupID *uuid.UUID
		var repClaimTextA, repClaimTextB, repDisputedQuestion *string
		var repReopensResID *uuid.UUID
		var repProjectA, repProjectB *string

		if err := rows.Scan(
			&g.ID, &g.OrgID, &g.AgentA, &g.AgentB, &g.ConflictKind, &g.DecisionType,
			&g.GroupTopic,
			&g.FirstDetectedAt, &g.LastDetectedAt,
			&g.TimesReopened,
			&g.ConflictCount, &g.OpenCount,
			// representative columns
			&repID, &repConflictKind, &repDecAID, &repDecBID,
			&repAgentA, &repAgentB,
			&repTypeA, &repTypeB, &repOutcomeA, &repOutcomeB,
			&repTopicSim, &repOutcomeDiv, &repSig, &repMethod,
			&repExplanation, &repDetectedAt,
			&repCategory, &repSeverity, &repStatus,
			&repResolvedBy, &repResolvedAt, &repResolutionNote,
			&repRelationship, &repConfWeight, &repTempDecay,
			&repResDecID, &repWinDecID, &repGroupID,
			&repClaimTextA, &repClaimTextB, &repDisputedQuestion,
			&repReopensResID,
			&repProjectA, &repProjectB,
			&repRunA, &repRunB,
			&repConfA, &repConfB,
			&repReasonA, &repReasonB,
			&repValidA, &repValidB,
		); err != nil {
			return nil, fmt.Errorf("storage: scan conflict group: %w", err)
		}

		// Only attach a representative if the LATERAL returned a row (group has members).
		if repID != nil {
			rep.ID = *repID
			if repConflictKind != nil {
				rep.ConflictKind = model.ConflictKind(*repConflictKind)
			}
			if repDecAID != nil {
				rep.DecisionAID = *repDecAID
			}
			if repDecBID != nil {
				rep.DecisionBID = *repDecBID
			}
			if repAgentA != nil {
				rep.AgentA = *repAgentA
			}
			if repAgentB != nil {
				rep.AgentB = *repAgentB
			}
			if repTypeA != nil {
				rep.DecisionTypeA = *repTypeA
				rep.DecisionType = *repTypeA
			}
			if repTypeB != nil {
				rep.DecisionTypeB = *repTypeB
			}
			if repOutcomeA != nil {
				rep.OutcomeA = *repOutcomeA
			}
			if repOutcomeB != nil {
				rep.OutcomeB = *repOutcomeB
			}
			rep.TopicSimilarity = repTopicSim
			rep.OutcomeDivergence = repOutcomeDiv
			rep.Significance = repSig
			if repMethod != nil {
				rep.ScoringMethod = *repMethod
			}
			rep.Explanation = repExplanation
			if repDetectedAt != nil {
				rep.DetectedAt = *repDetectedAt
			}
			rep.Category = repCategory
			rep.Severity = repSeverity
			if repStatus != nil {
				rep.Status = *repStatus
			}
			rep.ResolvedBy = repResolvedBy
			rep.ResolvedAt = repResolvedAt
			rep.ResolutionNote = repResolutionNote
			rep.Relationship = repRelationship
			rep.ConfidenceWeight = repConfWeight
			rep.TemporalDecay = repTempDecay
			rep.ResolutionDecisionID = repResDecID
			rep.WinningDecisionID = repWinDecID
			rep.GroupID = repGroupID
			rep.ClaimTextA = repClaimTextA
			rep.ClaimTextB = repClaimTextB
			rep.DisputedQuestion = repDisputedQuestion
			rep.ReopensResolutionID = repReopensResID
			rep.ProjectA = repProjectA
			rep.ProjectB = repProjectB
			if repRunA != nil {
				rep.RunA = *repRunA
			}
			if repRunB != nil {
				rep.RunB = *repRunB
			}
			if repConfA != nil {
				rep.ConfidenceA = *repConfA
			}
			if repConfB != nil {
				rep.ConfidenceB = *repConfB
			}
			rep.ReasoningA = repReasonA
			rep.ReasoningB = repReasonB
			if repValidA != nil {
				rep.DecidedAtA = *repValidA
			}
			if repValidB != nil {
				rep.DecidedAtB = *repValidB
			}
			g.Representative = &rep
		}
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: conflict groups rows: %w", err)
	}

	// Batch-fetch all open conflicts for the returned groups so
	// the UI can show every open conflict, not just the single representative.
	if len(groups) > 0 {
		groupIDs := make([]uuid.UUID, len(groups))
		for i, g := range groups {
			groupIDs[i] = g.ID
		}
		openConflicts, err := db.listOpenConflictsByGroupIDs(ctx, orgID, groupIDs)
		if err != nil {
			return nil, fmt.Errorf("storage: open conflicts for groups: %w", err)
		}
		// Index by group_id for O(1) attachment.
		openByGroup := make(map[uuid.UUID][]model.DecisionConflict, len(groups))
		for _, c := range openConflicts {
			if c.GroupID != nil {
				openByGroup[*c.GroupID] = append(openByGroup[*c.GroupID], c)
			}
		}
		for i, g := range groups {
			if cs, ok := openByGroup[g.ID]; ok {
				groups[i].OpenConflicts = cs
			}
		}
	}

	return groups, nil
}

// ResolveConflictGroup batch-resolves all open conflicts in a conflict group.
// When winningAgent is non-nil, each conflict's winning_decision_id is set to
// the decision from that agent (decision_a_id when agent_a matches,
// decision_b_id when agent_b matches). Returns ErrWinningAgentNotInGroup if
// winningAgent does not match agent_a or agent_b in the group.
//
// When resolutionLabel is non-nil, ground truth labels are inserted atomically
// within the same transaction — preventing partial-label states on crash.
// Returns the number of conflicts updated.
func (db *DB) ResolveConflictGroup(
	ctx context.Context,
	groupID, orgID uuid.UUID,
	status, resolvedBy string,
	resolutionNote *string,
	winningAgent *string,
	resolutionLabel *string,
	audit MutationAuditEntry,
) (int, error) {
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("storage: begin resolve group tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Verify the group exists and belongs to this org. Fetch the agent pair
	// so we can validate the winning agent if provided.
	var agentA, agentB string
	if err := tx.QueryRow(ctx,
		`SELECT agent_a, agent_b FROM conflict_groups WHERE id = $1 AND org_id = $2`,
		groupID, orgID,
	).Scan(&agentA, &agentB); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, fmt.Errorf("storage: conflict group: %w", ErrNotFound)
		}
		return 0, fmt.Errorf("storage: check conflict group: %w", err)
	}

	// Validate winning agent matches one of the group's participants.
	if winningAgent != nil && *winningAgent != agentA && *winningAgent != agentB {
		return 0, fmt.Errorf("storage: agent %q not in group (agent_a=%q, agent_b=%q): %w",
			*winningAgent, agentA, agentB, ErrWinningAgentNotInGroup)
	}

	// Build the UPDATE with RETURNING id so we know exactly which rows were
	// changed. This feeds the false-positive labeling below and avoids
	// the fragile pattern of re-querying by status + resolved_by.
	//
	// When winning_agent is set, derive winning_decision_id per-row by
	// JOINing the decisions table to check actual agent ownership. We cannot
	// rely on agent_a corresponding to decision_a_id because
	// InsertScoredConflict canonicalizes decisions by UUID bytes and agents
	// by string sort independently — breaking positional correspondence.
	// The JOIN also filters by valid_to IS NULL to avoid resolving conflicts
	// whose referenced decisions have been superseded.
	var updatedIDs []uuid.UUID
	if winningAgent != nil && status == "resolved" {
		// Count open conflicts before the JOIN-based UPDATE so we can detect
		// when the JOIN filters out rows due to revised (superseded) decisions.
		var openCount int
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM scored_conflicts WHERE group_id = $1 AND org_id = $2 AND status = 'open'`,
			groupID, orgID,
		).Scan(&openCount); err != nil {
			return 0, fmt.Errorf("storage: count open conflicts: %w", err)
		}

		rows, qErr := tx.Query(ctx,
			`UPDATE scored_conflicts sc
			 SET status = $1,
			     resolved_by = $2,
			     resolved_at = now(),
			     resolution_note = $3,
			     winning_decision_id = CASE
			         WHEN da.agent_id = $4 THEN sc.decision_a_id
			         WHEN db.agent_id = $4 THEN sc.decision_b_id
			         ELSE NULL
			     END
			 FROM decisions da, decisions db
			 WHERE da.id = sc.decision_a_id AND da.valid_to IS NULL AND da.org_id = $6
			   AND db.id = sc.decision_b_id AND db.valid_to IS NULL AND db.org_id = $6
			   AND sc.group_id = $5 AND sc.org_id = $6
			   AND sc.status = 'open'
			 RETURNING sc.id`,
			status, resolvedBy, resolutionNote, *winningAgent, groupID, orgID)
		if qErr != nil {
			return 0, fmt.Errorf("storage: resolve conflict group: %w", qErr)
		}
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				return 0, fmt.Errorf("storage: scan resolved conflict id: %w", err)
			}
			updatedIDs = append(updatedIDs, id)
		}
		if err := rows.Err(); err != nil {
			return 0, fmt.Errorf("storage: resolve conflict group rows: %w", err)
		}

		// If open conflicts exist but the JOIN resolved fewer, some decisions
		// have been revised (valid_to IS NOT NULL). Return a clear error rather
		// than silently succeeding with fewer resolved rows.
		if openCount > 0 && len(updatedIDs) < openCount {
			return 0, fmt.Errorf("storage: %d of %d open conflicts reference revised decisions (valid_to IS NOT NULL): %w",
				openCount-len(updatedIDs), openCount, ErrRevisedDecisions)
		}
	} else {
		rows, qErr := tx.Query(ctx,
			`UPDATE scored_conflicts
			 SET status = $1,
			     resolved_by = $2,
			     resolved_at = now(),
			     resolution_note = $3
			 WHERE group_id = $4 AND org_id = $5
			   AND status = 'open'
			 RETURNING id`,
			status, resolvedBy, resolutionNote, groupID, orgID)
		if qErr != nil {
			return 0, fmt.Errorf("storage: resolve conflict group: %w", qErr)
		}
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				return 0, fmt.Errorf("storage: scan resolved conflict id: %w", err)
			}
			updatedIDs = append(updatedIDs, id)
		}
		if err := rows.Err(); err != nil {
			return 0, fmt.Errorf("storage: resolve conflict group rows: %w", err)
		}
	}

	affected := len(updatedIDs)

	// Atomically label the exact rows we just updated. Using the RETURNING IDs
	// eliminates the fragile pattern of re-querying by status + resolved_by
	// (which could accidentally match rows from concurrent transactions).
	if resolutionLabel != nil && (status == "false_positive" || (status == "resolved" && winningAgent != nil)) && affected > 0 {
		_, err = tx.Exec(ctx,
			`INSERT INTO conflict_labels (scored_conflict_id, org_id, label, labeled_by, labeled_at)
			 SELECT unnest($1::uuid[]), $2, $3, $4, now()
			 ON CONFLICT (scored_conflict_id) DO UPDATE SET
			   label = excluded.label,
			   labeled_by = excluded.labeled_by,
			   labeled_at = excluded.labeled_at
			 WHERE conflict_labels.org_id = excluded.org_id`,
			updatedIDs, orgID, *resolutionLabel, resolvedBy)
		if err != nil {
			return 0, fmt.Errorf("storage: label conflicts in resolve group tx: %w", err)
		}
	}

	audit.BeforeData = map[string]any{"group_id": groupID.String(), "open_count": affected}
	afterData := map[string]any{"status": status, "resolved_by": resolvedBy, "resolved_count": affected}
	if winningAgent != nil {
		afterData["winning_agent"] = *winningAgent
	}
	if resolutionLabel != nil {
		afterData["resolution_label"] = *resolutionLabel
	}
	audit.AfterData = afterData
	if err := InsertMutationAuditTx(ctx, tx, audit); err != nil {
		return 0, fmt.Errorf("storage: audit in resolve group tx: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("storage: commit resolve group tx: %w", err)
	}
	return affected, nil
}

// AutoResolveSupersededConflictsTx resolves all open conflicts
// involving the superseded decision, within the caller's transaction. This is
// called from ReviseDecision so the auto-resolution is atomic with the
// revision itself.
//
// Each resolved conflict gets:
//   - status = "resolved"
//   - resolved_by = "system:revision"
//   - resolution_decision_id = revisedID (the new decision)
//   - resolution_note explaining the supersession
//
// Returns the number of conflicts auto-resolved.
func AutoResolveSupersededConflictsTx(ctx context.Context, tx pgx.Tx, orgID, supersededID, revisedID uuid.UUID) (int, error) {
	resolvedBy := "system:revision"
	note := fmt.Sprintf("Auto-resolved: decision %s superseded by revision %s", supersededID, revisedID)
	var resDecisionID *uuid.UUID
	if revisedID != uuid.Nil {
		resDecisionID = &revisedID
	} else {
		resolvedBy = "system:retraction"
		note = fmt.Sprintf("Auto-resolved: decision %s retracted", supersededID)
	}
	tag, err := tx.Exec(ctx,
		`UPDATE scored_conflicts
		 SET status = 'resolved',
		     resolved_by = $1,
		     resolved_at = now(),
		     resolution_note = $2,
		     resolution_decision_id = $3
		 WHERE org_id = $4
		   AND (decision_a_id = $5 OR decision_b_id = $5)
		   AND status = 'open'`,
		resolvedBy, note, resDecisionID, orgID, supersededID,
	)
	if err != nil {
		return 0, fmt.Errorf("storage: auto-resolve superseded conflicts: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// CascadeResolveByOutcome auto-resolves open conflicts in the same conflict
// group when their outcome embeddings align with the winning decision's outcome.
// For each candidate conflict, cosine similarity is computed between the
// winning decision's outcome_embedding and each side's outcome_embedding.
// If one side exceeds the threshold (typically 0.80), that conflict is resolved
// with the aligned side as winner.
//
// The triggering conflict (triggerID) is excluded from the cascade.
// Returns the number of conflicts auto-resolved.
func (db *DB) CascadeResolveByOutcome(
	ctx context.Context,
	orgID, groupID, winningDecisionID, triggerID uuid.UUID,
	threshold float64,
	audit MutationAuditEntry,
) (int, error) {
	var affected int
	txErr := db.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		note := fmt.Sprintf(
			"Auto-resolved via cascade from conflict %s. Aligned with winning decision %s (threshold %.2f).",
			triggerID, winningDecisionID, threshold,
		)

		// Use pgvector's cosine distance operator (<=>). Cosine similarity = 1 - distance.
		// For each open conflict in the group, compare both sides' outcome_embeddings
		// against the winner. If exactly one side exceeds the threshold, resolve with
		// that side as winner. If both exceed, pick the more aligned side.
		//
		// All decision JOINs filter valid_to IS NULL to ensure we only compare
		// current (non-revised) decision embeddings. A revised decision's embedding
		// may no longer represent the agent's actual position.
		tag, err := tx.Exec(ctx, `
		WITH winning AS (
			SELECT outcome_embedding
			FROM decisions
			WHERE id = $1 AND org_id = $2 AND valid_to IS NULL
		),
		candidates AS (
			SELECT
				sc.id,
				sc.decision_a_id,
				sc.decision_b_id,
				CASE
					WHEN da.outcome_embedding IS NOT NULL AND w.outcome_embedding IS NOT NULL
					THEN 1.0 - (da.outcome_embedding <=> w.outcome_embedding)
					ELSE 0.0
				END AS sim_a,
				CASE
					WHEN db.outcome_embedding IS NOT NULL AND w.outcome_embedding IS NOT NULL
					THEN 1.0 - (db.outcome_embedding <=> w.outcome_embedding)
					ELSE 0.0
				END AS sim_b
			FROM scored_conflicts sc
			JOIN decisions da ON da.id = sc.decision_a_id AND da.org_id = $2 AND da.valid_to IS NULL
			JOIN decisions db ON db.id = sc.decision_b_id AND db.org_id = $2 AND db.valid_to IS NULL
			CROSS JOIN winning w
			WHERE sc.group_id = $3
			  AND sc.org_id = $2
			  AND sc.id != $4
			  AND sc.status = 'open'
		)
		UPDATE scored_conflicts sc
		SET status = 'resolved',
		    resolved_by = 'cascade',
		    resolved_at = now(),
		    resolution_note = $5,
		    winning_decision_id = CASE
		        WHEN c.sim_a >= c.sim_b THEN c.decision_a_id
		        ELSE c.decision_b_id
		    END
		FROM candidates c
		WHERE sc.id = c.id
		  AND (c.sim_a >= $6 OR c.sim_b >= $6)
		  AND ABS(c.sim_a - c.sim_b) >= 0.10`,
			winningDecisionID, orgID, groupID, triggerID, note, threshold,
		)
		if err != nil {
			return fmt.Errorf("storage: cascade resolve by outcome: %w", err)
		}

		affected = int(tag.RowsAffected())
		if affected == 0 {
			// Nothing cascaded — skip audit entry and commit.
			return nil
		}

		audit.BeforeData = map[string]any{
			"trigger_conflict_id":  triggerID.String(),
			"winning_decision_id":  winningDecisionID.String(),
			"group_id":             groupID.String(),
			"similarity_threshold": threshold,
		}
		audit.AfterData = map[string]any{
			"cascade_resolved": affected,
			"resolved_by":      "cascade",
		}
		if err := InsertMutationAuditTx(ctx, tx, audit); err != nil {
			return fmt.Errorf("storage: audit in cascade resolve tx: %w", err)
		}
		return nil
	})
	if txErr != nil {
		return 0, txErr
	}
	return affected, nil
}

// AgentWinRate holds an agent's historical resolution win rate for a decision type.
type AgentWinRate struct {
	AgentID  string
	WinRate  float64
	WinCount int
	Total    int
}

// GetAgentWinRates returns resolution win rates for the given agents within a
// decision type. Only counts resolved conflicts with a declared winner.
// Results are keyed by agent ID; agents with no history are absent from the map.
func (db *DB) GetAgentWinRates(ctx context.Context, orgID uuid.UUID, agentIDs []string, decisionType string) (map[string]AgentWinRate, error) {
	if len(agentIDs) == 0 {
		return map[string]AgentWinRate{}, nil
	}

	rows, err := db.pool.Query(ctx, `
		WITH agent_conflicts AS (
			SELECT
				unnest(ARRAY[
					CASE WHEN agent_a = ANY($2) THEN agent_a END,
					CASE WHEN agent_b = ANY($2) AND agent_b <> agent_a THEN agent_b END
				]) AS agent_id,
				winning_decision_id,
				decision_a_id, decision_b_id,
				agent_a, agent_b
			FROM scored_conflicts
			WHERE org_id = $1
			  AND status = 'resolved'
			  AND winning_decision_id IS NOT NULL
			  AND (decision_type_a = $3 OR decision_type_b = $3)
			  AND (agent_a = ANY($2) OR agent_b = ANY($2))
		)
		SELECT
			agent_id,
			COUNT(*)::int AS total,
			COUNT(*) FILTER (WHERE
				(agent_id = agent_a AND winning_decision_id = decision_a_id) OR
				(agent_id = agent_b AND winning_decision_id = decision_b_id)
			)::int AS wins
		FROM agent_conflicts
		WHERE agent_id IS NOT NULL
		GROUP BY agent_id`,
		orgID, agentIDs, decisionType,
	)
	if err != nil {
		return nil, fmt.Errorf("storage: get agent win rates: %w", err)
	}
	defer rows.Close()

	result := make(map[string]AgentWinRate)
	for rows.Next() {
		var r AgentWinRate
		if err := rows.Scan(&r.AgentID, &r.Total, &r.WinCount); err != nil {
			return nil, fmt.Errorf("storage: scan agent win rate: %w", err)
		}
		if r.Total > 0 {
			r.WinRate = float64(r.WinCount) / float64(r.Total)
		}
		result[r.AgentID] = r
	}
	return result, rows.Err()
}

// ConflictAnalyticsFilters holds the time range and optional filters
// for the conflict analytics aggregation queries.
type ConflictAnalyticsFilters struct {
	From          time.Time
	To            time.Time
	AgentID       *string
	AllowedAgents []string
	DecisionType  *string
	ConflictKind  *string
}

// analyticsWhere appends WHERE conditions for analytics filters.
// argOffset is the next positional parameter ($N) to use.
func analyticsWhere(f ConflictAnalyticsFilters, argOffset int) (string, []any) {
	var clause string
	var args []any
	if f.AgentID != nil {
		clause += fmt.Sprintf(" AND (sc.agent_a = $%d OR sc.agent_b = $%d)", argOffset, argOffset)
		args = append(args, *f.AgentID)
		argOffset++
	}
	if len(f.AllowedAgents) > 0 {
		clause += fmt.Sprintf(" AND sc.agent_a = ANY($%d) AND sc.agent_b = ANY($%d)", argOffset, argOffset)
		args = append(args, f.AllowedAgents)
		argOffset++
	}
	if f.DecisionType != nil {
		clause += fmt.Sprintf(" AND (LOWER(TRIM(sc.decision_type_a)) = LOWER(TRIM($%d)) OR LOWER(TRIM(sc.decision_type_b)) = LOWER(TRIM($%d)))", argOffset, argOffset)
		args = append(args, *f.DecisionType)
		argOffset++
	}
	if f.ConflictKind != nil {
		clause += fmt.Sprintf(" AND sc.conflict_kind = $%d", argOffset)
		args = append(args, *f.ConflictKind)
		argOffset++ //nolint:ineffassign
	}
	return clause, args
}

// GetConflictAnalytics computes aggregate conflict metrics for the given
// org and time window. It returns summary stats, breakdowns by agent pair /
// decision type / severity, and a daily detected-vs-resolved trend.
func (db *DB) GetConflictAnalytics(ctx context.Context, orgID uuid.UUID, filters ConflictAnalyticsFilters) (model.ConflictAnalytics, error) {
	var result model.ConflictAnalytics
	result.Period = model.TimePeriod{Start: filters.From, End: filters.To}

	baseWhere := "sc.org_id = $1 AND sc.detected_at >= $2 AND sc.detected_at < $3"
	extraClause, extraArgs := analyticsWhere(filters, 4)
	where := baseWhere + extraClause

	// Build args slice without mutating a shared base (gocritic: appendAssign).
	args := make([]any, 0, 3+len(extraArgs))
	args = append(args, orgID, filters.From, filters.To)
	args = append(args, extraArgs...)

	// 1. Summary: total detected, resolved, MTTR, false-positive rate.
	summaryQuery := fmt.Sprintf(`
		SELECT
			count(*),
			count(*) FILTER (WHERE sc.status IN ('resolved', 'false_positive')),
			avg(EXTRACT(EPOCH FROM (sc.resolved_at - sc.detected_at)) / 3600)
				FILTER (WHERE sc.resolved_at IS NOT NULL),
			COALESCE(
				count(*) FILTER (WHERE sc.status = 'false_positive')::double precision
				/ NULLIF(count(*) FILTER (WHERE sc.status IN ('resolved', 'false_positive')), 0),
				0
			)
		FROM scored_conflicts sc
		WHERE %s`, where)

	if err := db.pool.QueryRow(ctx, summaryQuery, args...).Scan(
		&result.Summary.TotalDetected,
		&result.Summary.TotalResolved,
		&result.Summary.MeanTimeToResolutionHours,
		&result.Summary.FalsePositiveRate,
	); err != nil {
		return result, fmt.Errorf("storage: conflict analytics summary: %w", err)
	}

	// 2. By agent pair (top 50).
	pairQuery := fmt.Sprintf(`
		SELECT sc.agent_a, sc.agent_b,
			count(*),
			count(*) FILTER (WHERE sc.status = 'open'),
			count(*) FILTER (WHERE sc.status IN ('resolved', 'false_positive'))
		FROM scored_conflicts sc
		WHERE %s
		GROUP BY sc.agent_a, sc.agent_b
		ORDER BY count(*) DESC
		LIMIT 50`, where)

	pairRows, err := db.pool.Query(ctx, pairQuery, args...)
	if err != nil {
		return result, fmt.Errorf("storage: conflict analytics by agent pair: %w", err)
	}
	defer pairRows.Close()

	result.ByAgentPair = []model.AgentPairConflictStats{}
	for pairRows.Next() {
		var s model.AgentPairConflictStats
		if err := pairRows.Scan(&s.AgentA, &s.AgentB, &s.Count, &s.Open, &s.Resolved); err != nil {
			return result, fmt.Errorf("storage: scan conflict analytics agent pair: %w", err)
		}
		result.ByAgentPair = append(result.ByAgentPair, s)
	}
	if err := pairRows.Err(); err != nil {
		return result, fmt.Errorf("storage: conflict analytics agent pair rows: %w", err)
	}

	// 3. By decision type (top 50, using decision_type_a as canonical).
	typeQuery := fmt.Sprintf(`
		SELECT sc.decision_type_a,
			count(*),
			COALESCE(avg(sc.significance), 0)
		FROM scored_conflicts sc
		WHERE %s
		GROUP BY sc.decision_type_a
		ORDER BY count(*) DESC
		LIMIT 50`, where)

	typeRows, err := db.pool.Query(ctx, typeQuery, args...)
	if err != nil {
		return result, fmt.Errorf("storage: conflict analytics by decision type: %w", err)
	}
	defer typeRows.Close()

	result.ByDecisionType = []model.DecisionTypeConflictStats{}
	for typeRows.Next() {
		var s model.DecisionTypeConflictStats
		if err := typeRows.Scan(&s.DecisionType, &s.Count, &s.AvgSignificance); err != nil {
			return result, fmt.Errorf("storage: scan conflict analytics decision type: %w", err)
		}
		result.ByDecisionType = append(result.ByDecisionType, s)
	}
	if err := typeRows.Err(); err != nil {
		return result, fmt.Errorf("storage: conflict analytics decision type rows: %w", err)
	}

	// 4. By severity (ordered by rank).
	sevQuery := fmt.Sprintf(`
		SELECT sc.severity, count(*)
		FROM scored_conflicts sc
		WHERE %s AND sc.severity IS NOT NULL
		GROUP BY sc.severity
		ORDER BY CASE sc.severity
			WHEN 'critical' THEN 1
			WHEN 'high'     THEN 2
			WHEN 'medium'   THEN 3
			WHEN 'low'      THEN 4
		END`, where)

	sevRows, err := db.pool.Query(ctx, sevQuery, args...)
	if err != nil {
		return result, fmt.Errorf("storage: conflict analytics by severity: %w", err)
	}
	defer sevRows.Close()

	result.BySeverity = []model.SeverityConflictStats{}
	for sevRows.Next() {
		var s model.SeverityConflictStats
		if err := sevRows.Scan(&s.Severity, &s.Count); err != nil {
			return result, fmt.Errorf("storage: scan conflict analytics severity: %w", err)
		}
		result.BySeverity = append(result.BySeverity, s)
	}
	if err := sevRows.Err(); err != nil {
		return result, fmt.Errorf("storage: conflict analytics severity rows: %w", err)
	}

	// 5. Daily trend: detected and resolved counts per day.
	// Uses generate_series to produce a row for every day in the range,
	// then left-joins detected (by detected_at) and resolved (by resolved_at).
	// The resolved subquery matches on resolved_at within the period,
	// regardless of when the conflict was detected.
	nextArg := 4 + len(extraArgs)
	resolvedWhere := "sc.org_id = $1 AND sc.resolved_at >= $2 AND sc.resolved_at < $3"
	resolvedWhere += extraClause // same agent/type/kind filters apply
	// We need a second copy of from/to for the resolved subquery's generate_series args.
	trendQuery := fmt.Sprintf(`
		WITH days AS (
			SELECT d::date AS date
			FROM generate_series($%d::date, ($%d::date - interval '1 day')::date, '1 day') d
		),
		detected AS (
			SELECT date_trunc('day', sc.detected_at)::date AS date, count(*) AS cnt
			FROM scored_conflicts sc
			WHERE %s
			GROUP BY 1
		),
		resolved AS (
			SELECT date_trunc('day', sc.resolved_at)::date AS date, count(*) AS cnt
			FROM scored_conflicts sc
			WHERE %s
			GROUP BY 1
		)
		SELECT days.date, COALESCE(det.cnt, 0), COALESCE(res.cnt, 0)
		FROM days
		LEFT JOIN detected det ON days.date = det.date
		LEFT JOIN resolved res ON days.date = res.date
		ORDER BY days.date`,
		nextArg, nextArg+1, where, resolvedWhere)

	// Args: base args (orgID, from, to, extraArgs...) + from, to for generate_series.
	trendArgs := append(args, filters.From, filters.To) //nolint:gocritic // intentional append to new slice

	trendRows, err := db.pool.Query(ctx, trendQuery, trendArgs...)
	if err != nil {
		return result, fmt.Errorf("storage: conflict analytics trend: %w", err)
	}
	defer trendRows.Close()

	result.Trend = []model.ConflictTrendPoint{}
	for trendRows.Next() {
		var s model.ConflictTrendPoint
		var d time.Time
		if err := trendRows.Scan(&d, &s.Detected, &s.Resolved); err != nil {
			return result, fmt.Errorf("storage: scan conflict analytics trend: %w", err)
		}
		s.Date = d.Format("2006-01-02")
		result.Trend = append(result.Trend, s)
	}
	if err := trendRows.Err(); err != nil {
		return result, fmt.Errorf("storage: conflict analytics trend rows: %w", err)
	}

	return result, nil
}

// GetGlobalOpenConflictCount returns the total number of open
// conflicts across all organizations. Used by the OpenTelemetry observable
// gauge callback (runs every ~15s).
// SECURITY: Intentionally global — aggregate metric with no tenant data exposed.
func (db *DB) GetGlobalOpenConflictCount(ctx context.Context) (int64, error) {
	var count int64
	err := db.pool.QueryRow(ctx,
		`SELECT count(*) FROM scored_conflicts WHERE status = 'open'`).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("storage: global open conflict count: %w", err)
	}
	return count, nil
}

// GetFalsePositiveRate computes the false-positive rate for an org over the
// last 30 days: false_positive / (resolved + false_positive). Only conflicts
// with a resolved_at timestamp in the window are counted; open conflicts
// are excluded because they haven't been triaged yet.
func (db *DB) GetFalsePositiveRate(ctx context.Context, orgID uuid.UUID) (FalsePositiveRate, error) {
	var r FalsePositiveRate
	err := db.pool.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE status = 'resolved'),
			count(*) FILTER (WHERE status = 'false_positive'),
			COALESCE(
				count(*) FILTER (WHERE status = 'false_positive')::double precision
				/ NULLIF(count(*) FILTER (WHERE status IN ('resolved', 'false_positive')), 0),
				0
			)
		FROM scored_conflicts
		WHERE org_id = $1
		  AND status IN ('resolved', 'false_positive')
		  AND resolved_at >= now() - interval '30 days'`,
		orgID).Scan(&r.Resolved, &r.FalsePositive, &r.Rate)
	if err != nil {
		return r, fmt.Errorf("storage: false positive rate: %w", err)
	}
	return r, nil
}

// GetGlobalFalsePositiveRate computes the global false-positive rate across
// all orgs over the last 30 days. Used by the OpenTelemetry observable gauge.
// SECURITY: Intentionally global — aggregate metric with no tenant data exposed.
func (db *DB) GetGlobalFalsePositiveRate(ctx context.Context) (float64, error) {
	var rate float64
	err := db.pool.QueryRow(ctx, `
		SELECT COALESCE(
			count(*) FILTER (WHERE status = 'false_positive')::double precision
			/ NULLIF(count(*) FILTER (WHERE status IN ('resolved', 'false_positive')), 0),
			0
		)
		FROM scored_conflicts
		WHERE status IN ('resolved', 'false_positive')
		  AND resolved_at >= now() - interval '30 days'`).Scan(&rate)
	if err != nil {
		return 0, fmt.Errorf("storage: global false positive rate: %w", err)
	}
	return rate, nil
}

// GetConflictGroupKind returns the conflict_kind for a conflict group.
// Used by HTTP handlers that need the kind label for resolution metrics.
func (db *DB) GetConflictGroupKind(ctx context.Context, groupID, orgID uuid.UUID) (string, error) {
	var kind string
	err := db.pool.QueryRow(ctx,
		`SELECT conflict_kind FROM conflict_groups WHERE id = $1 AND org_id = $2`,
		groupID, orgID).Scan(&kind)
	if err != nil {
		return "", fmt.Errorf("storage: get conflict group kind: %w", err)
	}
	return kind, nil
}

// PriorResolutionMatch holds a resolved conflict whose winning outcome is
// semantically similar to one side of a new conflict pair — indicating
// that the new decision contradicts a prior resolution.
type PriorResolutionMatch struct {
	ResolutionID      uuid.UUID
	WinningOutcome    string
	WinningAgent      string
	Explanation       *string
	ResolutionNote    *string
	OutcomeSimilarity float64
}

// FindReopenedResolution checks whether a new conflict pair contradicts the
// winning side of a prior resolved conflict. It searches for resolved conflicts
// in the same org with a winning_decision_id whose outcome_embedding is similar
// to one side of the new pair (above threshold), while the other side diverges.
//
// This detects the pattern: "Resolution R said approach A wins over approach B.
// Now a new decision re-introduces approach B (or something very like it),
// which conflicts with a decision aligned with A."
//
// Returns nil when no prior resolution is contradicted.
func (db *DB) FindReopenedResolution(
	ctx context.Context,
	orgID uuid.UUID,
	decisionAID, decisionBID uuid.UUID,
	outcomeEmbeddingA, outcomeEmbeddingB pgvector.Vector,
	similarityThreshold float64,
) (*PriorResolutionMatch, error) {
	// Find a resolved conflict where:
	// - The winning outcome is similar to one side of the new pair (>= threshold)
	// - The losing outcome is similar to the OTHER side (>= threshold)
	// This means the new conflict recapitulates the same disagreement.
	//
	// We join both the winning and losing decisions, then check two cross-match
	// orientations: (winner~A AND loser~B) or (winner~B AND loser~A). The best
	// pair must have both similarities above the threshold.
	row := db.pool.QueryRow(ctx, `
		WITH target_projects AS (
			SELECT DISTINCT project
			FROM decisions
			WHERE id IN ($4, $5) AND org_id = $1 AND project IS NOT NULL
		),
		prior AS (
			SELECT
				sc.id,
				CASE WHEN sc.winning_decision_id = sc.decision_a_id THEN sc.outcome_a ELSE sc.outcome_b END AS winning_outcome,
				CASE WHEN sc.winning_decision_id = sc.decision_a_id THEN sc.agent_a  ELSE sc.agent_b  END AS winning_agent,
				sc.explanation,
				sc.resolution_note,
				1.0 - (wd.outcome_embedding <=> $2::vector) AS win_sim_a,
				1.0 - (wd.outcome_embedding <=> $3::vector) AS win_sim_b,
				1.0 - (ld.outcome_embedding <=> $2::vector) AS lose_sim_a,
				1.0 - (ld.outcome_embedding <=> $3::vector) AS lose_sim_b
			FROM scored_conflicts sc
			JOIN decisions wd ON wd.id = sc.winning_decision_id AND wd.org_id = sc.org_id
			JOIN decisions ld ON ld.id = CASE
				WHEN sc.winning_decision_id = sc.decision_a_id THEN sc.decision_b_id
				ELSE sc.decision_a_id END
				AND ld.org_id = sc.org_id
			WHERE sc.org_id = $1
			  AND sc.status = 'resolved'
			  AND sc.winning_decision_id IS NOT NULL
			  AND sc.resolved_at >= now() - interval '90 days'
			  AND wd.outcome_embedding IS NOT NULL
			  AND ld.outcome_embedding IS NOT NULL
			  AND sc.decision_a_id != $4 AND sc.decision_b_id != $4
			  AND sc.decision_a_id != $5 AND sc.decision_b_id != $5
			  AND (
				  NOT EXISTS (SELECT 1 FROM target_projects)
				  OR sc.project_a IN (SELECT project FROM target_projects)
				  OR sc.project_b IN (SELECT project FROM target_projects)
			  )
			ORDER BY sc.resolved_at DESC
			LIMIT 200
		)
		SELECT id, winning_outcome, winning_agent, explanation, resolution_note,
			GREATEST(
				LEAST(win_sim_a, lose_sim_b),
				LEAST(win_sim_b, lose_sim_a)
			) AS cross_match_similarity
		FROM prior
		WHERE (win_sim_a >= $6 AND lose_sim_b >= $6)
		   OR (win_sim_b >= $6 AND lose_sim_a >= $6)
		ORDER BY cross_match_similarity DESC
		LIMIT 1`,
		orgID,
		outcomeEmbeddingA, outcomeEmbeddingB,
		decisionAID, decisionBID,
		similarityThreshold,
	)

	var m PriorResolutionMatch
	err := row.Scan(&m.ResolutionID, &m.WinningOutcome, &m.WinningAgent,
		&m.Explanation, &m.ResolutionNote, &m.OutcomeSimilarity)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("storage: find reopened resolution: %w", err)
	}
	return &m, nil
}

// IncrementGroupTimesReopened atomically increments the times_reopened counter
// on a conflict group.
func (db *DB) IncrementGroupTimesReopened(ctx context.Context, groupID, orgID uuid.UUID) error {
	_, err := db.pool.Exec(ctx,
		`UPDATE conflict_groups SET times_reopened = times_reopened + 1
		 WHERE id = $1 AND org_id = $2`, groupID, orgID)
	if err != nil {
		return fmt.Errorf("storage: increment group times_reopened: %w", err)
	}
	return nil
}

// GetConflictResolution fetches a single resolved conflict as a ConflictResolution
// summary. Used by the conflict detail endpoint to hydrate the reopens_resolution field.
func (db *DB) GetConflictResolution(ctx context.Context, id, orgID uuid.UUID) (*model.ConflictResolution, error) {
	var r model.ConflictResolution
	err := db.pool.QueryRow(ctx, `
		SELECT
			sc.id,
			sc.decision_type_a,
			sc.winning_decision_id,
			CASE WHEN sc.winning_decision_id = sc.decision_a_id THEN sc.outcome_a ELSE sc.outcome_b END,
			CASE WHEN sc.winning_decision_id = sc.decision_a_id THEN sc.outcome_b ELSE sc.outcome_a END,
			CASE WHEN sc.winning_decision_id = sc.decision_a_id THEN sc.agent_a  ELSE sc.agent_b  END,
			CASE WHEN sc.winning_decision_id = sc.decision_a_id THEN sc.agent_b  ELSE sc.agent_a  END,
			sc.explanation,
			sc.resolution_note,
			sc.resolved_at
		FROM scored_conflicts sc
		WHERE sc.id = $1 AND sc.org_id = $2
		  AND sc.status = 'resolved'
		  AND sc.winning_decision_id IS NOT NULL`,
		id, orgID,
	).Scan(&r.ID, &r.DecisionType, &r.WinningDecisionID,
		&r.WinningOutcome, &r.LosingOutcome,
		&r.WinningAgent, &r.LosingAgent,
		&r.Explanation, &r.ResolutionNote,
		&r.ResolvedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("storage: get conflict resolution: %w", err)
	}
	return &r, nil
}

// HasGroupParticipation checks whether both decisions already participate in
// open or resolved conflicts within the same conflict group. Returns true when
// decision A is in at least one conflict in the group AND decision B is in at
// least one conflict in the group, making an A↔B conflict redundant — the
// group already captures the full disagreement topology.
//
// Uses the existing idx_scored_conflicts_group index for efficient lookups.
func (db *DB) HasGroupParticipation(ctx context.Context, orgID, groupID, decisionAID, decisionBID uuid.UUID) (bool, error) {
	var result bool
	err := db.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM scored_conflicts
			WHERE org_id = $1 AND group_id = $2 AND status IN ('open', 'resolved')
			  AND (decision_a_id = $3 OR decision_b_id = $3)
		) AND EXISTS (
			SELECT 1 FROM scored_conflicts
			WHERE org_id = $1 AND group_id = $2 AND status IN ('open', 'resolved')
			  AND (decision_a_id = $4 OR decision_b_id = $4)
		)`, orgID, groupID, decisionAID, decisionBID).Scan(&result)
	if err != nil {
		return false, fmt.Errorf("storage: has group participation: %w", err)
	}
	return result, nil
}

// GetTypePairFPRate returns the false positive rate for a given decision type
// pair based on labeled conflicts (conflict_labels table). Only meaningful when
// the returned sampleSize is >= 5 — callers should ignore the rate otherwise.
//
// Rate = (related_not_contradicting + unrelated_false_positive) / total_labeled.
// Types are compared case-insensitively and in both orderings.
func (db *DB) GetTypePairFPRate(ctx context.Context, orgID uuid.UUID, typeA, typeB string) (rate float64, sampleSize int, err error) {
	var fpCount, total int
	err = db.pool.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE cl.label IN ('related_not_contradicting', 'unrelated_false_positive')),
			count(*)
		FROM scored_conflicts sc
		JOIN conflict_labels cl ON cl.scored_conflict_id = sc.id AND cl.org_id = sc.org_id
		WHERE sc.org_id = $1
		  AND (
			(LOWER(TRIM(sc.decision_type_a)) = LOWER(TRIM($2)) AND LOWER(TRIM(sc.decision_type_b)) = LOWER(TRIM($3)))
			OR
			(LOWER(TRIM(sc.decision_type_a)) = LOWER(TRIM($3)) AND LOWER(TRIM(sc.decision_type_b)) = LOWER(TRIM($2)))
		  )
		  AND sc.detected_at > now() - interval '90 days'`,
		orgID, typeA, typeB).Scan(&fpCount, &total)
	if err != nil {
		return 0, 0, fmt.Errorf("storage: get type pair fp rate: %w", err)
	}
	if total == 0 {
		return 0, 0, nil
	}
	return float64(fpCount) / float64(total), total, nil
}

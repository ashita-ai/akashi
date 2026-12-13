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

// ListConflicts retrieves detected conflicts within an org from scored_conflicts.
// Joins decisions for reasoning, confidence, run_id, and valid_from.
func (db *DB) ListConflicts(ctx context.Context, orgID uuid.UUID, filters ConflictFilters, limit, offset int) ([]model.DecisionConflict, error) {
	limit, offset = clampPagination(limit, offset, 50, 1000)

	query := conflictSelectBase + ` WHERE sc.org_id = $1`

	args := []any{orgID}

	suffix, extra := conflictWhere(filters, 2)
	query += suffix
	args = append(args, extra...)

	args = append(args, limit, offset)
	query += fmt.Sprintf(" ORDER BY sc.detected_at DESC LIMIT $%d OFFSET $%d", len(args)-1, len(args))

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

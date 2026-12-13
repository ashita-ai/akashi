//go:build !lite

package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pgvector/pgvector-go"

	"github.com/ashita-ai/akashi/internal/model"
)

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
	args = append(args, limit, offset)
	query += fmt.Sprintf(" ORDER BY cg.last_detected_at DESC LIMIT $%d OFFSET $%d", len(args)-1, len(args))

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

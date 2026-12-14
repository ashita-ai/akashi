package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// Repair legacy agent ordering only when both decision owners confirm
// the reversal. Never substitute agents from outside the recorded pair.
const conflictSelectBase = `SELECT sc.id, sc.conflict_kind, sc.decision_a_id, sc.decision_b_id, sc.org_id,
		        CASE WHEN da.agent_id = sc.agent_b AND db.agent_id = sc.agent_a THEN sc.agent_b ELSE sc.agent_a END,
		        CASE WHEN da.agent_id = sc.agent_b AND db.agent_id = sc.agent_a THEN sc.agent_a ELSE sc.agent_b END,
		        sc.decision_type_a, sc.decision_type_b,
		        sc.outcome_a, sc.outcome_b,
		        sc.topic_similarity, sc.outcome_divergence, sc.significance, sc.scoring_method,
		        sc.explanation, sc.detected_at,
		        sc.category, sc.severity, sc.status,
		        sc.resolved_by, sc.resolved_at, sc.resolution_note,
		        sc.relationship, sc.confidence_weight, sc.temporal_decay,
		        sc.resolution_decision_id, sc.winning_decision_id, sc.group_id,
		        sc.project_a, sc.project_b,
		        da.run_id, db.run_id, da.confidence, db.confidence,
		        da.reasoning, db.reasoning, da.valid_from, db.valid_from
		 FROM scored_conflicts sc
		 LEFT JOIN decisions da ON da.id = sc.decision_a_id AND da.org_id = sc.org_id
		 LEFT JOIN decisions db ON db.id = sc.decision_b_id AND db.org_id = sc.org_id`

// ListConflicts returns filtered conflicts.
func (l *LiteDB) ListConflicts(ctx context.Context, orgID uuid.UUID, filters storage.ConflictFilters, limit, offset int) ([]model.DecisionConflict, error) {
	if limit <= 0 {
		limit = 20
	}

	where, args := conflictWhere(orgID, filters)

	// conflictWhere binds all user values through the args slice.
	q := conflictSelectBase + " " + where + " ORDER BY sc.detected_at DESC, sc.id LIMIT ? OFFSET ?" //nolint:gosec // G202: only fixed predicates
	args = append(args, limit, offset)

	rows, err := l.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list conflicts: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	return scanConflictRows(rows)
}

// ListConflictGroups batch-loads the representatives and all open members of
// this page in a single SQLite snapshot.
func (l *LiteDB) ListConflictGroups(ctx context.Context, orgID uuid.UUID, filters storage.ConflictGroupFilters, limit, offset int) ([]model.ConflictGroup, error) {
	if limit <= 0 {
		limit = 20
	}
	scope := storage.ConflictGroupQuery{OrgID: orgID, Filters: filters, SQLite: true}
	tx, err := l.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("sqlite: read conflict groups: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	q, args := scope.Page(limit, offset)
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list conflict groups: %w", err)
	}
	defer rows.Close() //nolint:errcheck
	var ids []uuid.UUID
	groups := make([]model.ConflictGroup, 0)
	for rows.Next() {
		var (
			g        model.ConflictGroup
			idStr    string
			orgIDStr string
			kind     string
			firstStr string
			lastStr  string
		)
		err := rows.Scan(&idStr, &orgIDStr, &g.AgentA, &g.AgentB, &kind, &g.DecisionType,
			&firstStr, &lastStr, &g.ConflictCount, &g.OpenCount)
		if err != nil {
			return nil, fmt.Errorf("sqlite: scan conflict group: %w", err)
		}
		g.ID = parseUUID(idStr)
		g.OrgID = parseUUID(orgIDStr)
		g.ConflictKind = model.ConflictKind(kind)
		g.FirstDetectedAt = parseTime(firstStr)
		g.LastDetectedAt = parseTime(lastStr)
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: conflict group rows: %w", err)
	}

	if len(groups) > 0 {
		for _, g := range groups {
			ids = append(ids, g.ID)
		}
		join, args := scope.Members(uuidSliceToJSON(ids))
		rows, err := tx.QueryContext(ctx, conflictSelectBase+join, args...)
		if err != nil {
			return nil, fmt.Errorf("sqlite: list conflict group members: %w", err)
		}
		defer rows.Close() //nolint:errcheck
		members, err := scanConflictRows(rows)
		if err != nil {
			return nil, err
		}
		scope.Attach(groups, members)
	}
	return groups, tx.Commit()
}

func (l *LiteDB) CountConflictGroups(ctx context.Context, orgID uuid.UUID, filters storage.ConflictGroupFilters) (int, error) {
	q, args := (storage.ConflictGroupQuery{OrgID: orgID, Filters: filters, SQLite: true}).Count()
	var n int
	if err := l.db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("sqlite: count conflict groups: %w", err)
	}
	return n, nil
}

// GetConflictCount returns the number of open conflicts for a decision.
func (l *LiteDB) GetConflictCount(ctx context.Context, decisionID, orgID uuid.UUID) (int, error) {
	var count int
	err := l.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM scored_conflicts
		 WHERE org_id = ? AND status = 'open'
		   AND (decision_a_id = ? OR decision_b_id = ?)`,
		uuidStr(orgID), uuidStr(decisionID), uuidStr(decisionID),
	).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("sqlite: get conflict count: %w", err)
	}
	return count, nil
}

// GetConflictCountsBatch returns conflict counts for multiple decisions.
func (l *LiteDB) GetConflictCountsBatch(ctx context.Context, ids []uuid.UUID, orgID uuid.UUID) (map[uuid.UUID]int, error) {
	if len(ids) == 0 {
		return map[uuid.UUID]int{}, nil
	}
	idsJSON := uuidSliceToJSON(ids)
	rows, err := l.db.QueryContext(ctx,
		`WITH batch AS (SELECT value AS id FROM json_each(?))
		 SELECT b.id, COUNT(*) AS conflict_count
		 FROM batch b
		 JOIN scored_conflicts sc
		      ON (sc.decision_a_id = b.id OR sc.decision_b_id = b.id)
		      AND sc.org_id = ?
		      AND sc.status = 'open'
		 GROUP BY b.id`,
		idsJSON, uuidStr(orgID),
	)
	if err != nil {
		return nil, fmt.Errorf("sqlite: get conflict counts batch: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	result := make(map[uuid.UUID]int, len(ids))
	for rows.Next() {
		var idStr string
		var count int
		if err := rows.Scan(&idStr, &count); err != nil {
			return nil, fmt.Errorf("sqlite: scan conflict count: %w", err)
		}
		result[parseUUID(idStr)] = count
	}
	return result, rows.Err()
}

// GetResolvedConflictsByType returns resolutions with a current winner.
// Either side may match the requested type and optional project.
func (l *LiteDB) GetResolvedConflictsByType(ctx context.Context, orgID uuid.UUID, decisionType, project string, limit int) ([]model.ConflictResolution, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := l.db.QueryContext(ctx,
		`SELECT sc.id,
		        CASE WHEN LOWER(TRIM(sc.decision_type_a)) = LOWER(TRIM(?2)) THEN sc.decision_type_a ELSE sc.decision_type_b END,
		        sc.winning_decision_id,
		        winner.agent_id,
		        CASE WHEN sc.winning_decision_id = sc.decision_a_id THEN sc.outcome_a ELSE sc.outcome_b END,
		        loser.agent_id,
		        CASE WHEN sc.winning_decision_id = sc.decision_a_id THEN sc.outcome_b ELSE sc.outcome_a END,
		        sc.explanation, sc.resolution_note, sc.resolved_at
		 FROM scored_conflicts sc
		 JOIN decisions winner ON winner.id = sc.winning_decision_id AND winner.org_id = sc.org_id
		 JOIN decisions loser ON loser.org_id = sc.org_id AND loser.id = CASE
		     WHEN sc.winning_decision_id = sc.decision_a_id THEN sc.decision_b_id
		     WHEN sc.winning_decision_id = sc.decision_b_id THEN sc.decision_a_id END
		 WHERE sc.org_id = ?1 AND sc.status = 'resolved' AND winner.valid_to IS NULL
		   AND LOWER(TRIM(?2)) IN (LOWER(TRIM(sc.decision_type_a)), LOWER(TRIM(sc.decision_type_b)))
		   AND (?3 = '' OR sc.project_a = ?3 OR sc.project_b = ?3)
		 ORDER BY sc.resolved_at DESC
		 LIMIT ?4`,
		uuidStr(orgID), decisionType, project, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("sqlite: get resolved conflicts by type: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	results := make([]model.ConflictResolution, 0)
	for rows.Next() {
		var (
			r          model.ConflictResolution
			idStr      string
			winIDStr   string
			resolvedAt sql.NullString
		)
		err := rows.Scan(&idStr, &r.DecisionType, &winIDStr,
			&r.WinningAgent, &r.WinningOutcome, &r.LosingAgent, &r.LosingOutcome,
			&r.Explanation, &r.ResolutionNote, &resolvedAt)
		if err != nil {
			return nil, fmt.Errorf("sqlite: scan resolved conflict: %w", err)
		}
		r.ID = parseUUID(idStr)
		r.WinningDecisionID = parseUUID(winIDStr)
		if resolvedAt.Valid {
			r.ResolvedAt = parseTime(resolvedAt.String)
		}
		results = append(results, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: resolved conflicts rows: %w", err)
	}
	return results, nil
}

// GetConflict returns a single conflict by ID.
func (l *LiteDB) GetConflict(ctx context.Context, id, orgID uuid.UUID) (*model.DecisionConflict, error) {
	q := conflictSelectBase + ` WHERE sc.id = ? AND sc.org_id = ?`
	rows, err := l.db.QueryContext(ctx, q, uuidStr(id), uuidStr(orgID))
	if err != nil {
		return nil, fmt.Errorf("sqlite: get conflict: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	conflicts, err := scanConflictRows(rows)
	if err != nil {
		return nil, err
	}
	if len(conflicts) == 0 {
		return nil, nil
	}
	return &conflicts[0], nil
}

// UpdateConflictStatusWithAudit transitions a conflict to a new lifecycle state.
// When resolutionLabel is non-nil and the transition implies ground truth, a
// label is inserted atomically within the same transaction.
func (l *LiteDB) UpdateConflictStatusWithAudit(ctx context.Context, id, orgID uuid.UUID, status, resolvedBy string, resolutionNote *string, winningDecisionID *uuid.UUID, resolutionLabel *string, audit storage.MutationAuditEntry) (string, error) {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("sqlite: begin conflict status tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	var oldStatus, decAIDStr, decBIDStr string
	err = tx.QueryRowContext(ctx,
		`SELECT status, decision_a_id, decision_b_id FROM scored_conflicts WHERE id = ? AND org_id = ?`,
		uuidStr(id), uuidStr(orgID),
	).Scan(&oldStatus, &decAIDStr, &decBIDStr)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("sqlite: conflict: %w", storage.ErrNotFound)
		}
		return "", fmt.Errorf("sqlite: get old conflict status: %w", err)
	}

	// Validate winning_decision_id belongs to this conflict.
	if winningDecisionID != nil && status == "resolved" {
		winStr := uuidStr(*winningDecisionID)
		if winStr != decAIDStr && winStr != decBIDStr {
			return "", storage.ErrWinningDecisionNotInConflict
		}
	}

	nowStr := timeStr(time.Now().UTC())
	switch status {
	case "resolved", "false_positive":
		var winIDVal any
		if status == "resolved" && winningDecisionID != nil {
			winIDVal = uuidStr(*winningDecisionID)
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE scored_conflicts
			 SET status = ?, resolved_by = ?, resolved_at = ?,
			     resolution_note = ?, winning_decision_id = ?
			 WHERE id = ? AND org_id = ?`,
			status, resolvedBy, nowStr, resolutionNote, winIDVal,
			uuidStr(id), uuidStr(orgID),
		)
	default:
		_, err = tx.ExecContext(ctx,
			`UPDATE scored_conflicts SET status = ? WHERE id = ? AND org_id = ?`,
			status, uuidStr(id), uuidStr(orgID),
		)
	}
	if err != nil {
		return "", fmt.Errorf("sqlite: update conflict status: %w", err)
	}

	// Atomically label the conflict for ground-truth training.
	if resolutionLabel != nil && (status == "false_positive" || (status == "resolved" && winningDecisionID != nil)) {
		_, err = tx.ExecContext(ctx,
			`INSERT INTO conflict_labels (scored_conflict_id, org_id, label, labeled_by, labeled_at)
			 VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT (scored_conflict_id) DO UPDATE SET
			   label = excluded.label,
			   labeled_by = excluded.labeled_by,
			   labeled_at = excluded.labeled_at
			 WHERE conflict_labels.org_id = excluded.org_id`,
			uuidStr(id), uuidStr(orgID), *resolutionLabel, resolvedBy, nowStr,
		)
		if err != nil {
			return "", fmt.Errorf("sqlite: label conflict in conflict status tx: %w", err)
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
	if err := insertAuditTx(ctx, tx, audit); err != nil {
		return "", fmt.Errorf("sqlite: audit in conflict status tx: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("sqlite: commit conflict status: %w", err)
	}
	return oldStatus, nil
}

// UpdateConflictResolutionNoteWithAudit amends the resolution note for a
// terminal conflict and records the change in the mutation audit log.
func (l *LiteDB) UpdateConflictResolutionNoteWithAudit(ctx context.Context, id, orgID uuid.UUID, resolutionNote *string, amendedBy string, audit storage.MutationAuditEntry) error {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: begin resolution note tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	var oldStatus string
	var oldNote sql.NullString
	err = tx.QueryRowContext(ctx,
		`SELECT status, resolution_note FROM scored_conflicts WHERE id = ? AND org_id = ?`,
		uuidStr(id), uuidStr(orgID),
	).Scan(&oldStatus, &oldNote)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("sqlite: conflict: %w", storage.ErrNotFound)
		}
		return fmt.Errorf("sqlite: get conflict resolution note: %w", err)
	}
	if oldStatus == "open" {
		return storage.ErrConflictOpen
	}

	var noteVal any
	if resolutionNote != nil {
		noteVal = *resolutionNote
	}
	result, err := tx.ExecContext(ctx,
		`UPDATE scored_conflicts SET resolution_note = ? WHERE id = ? AND org_id = ?`,
		noteVal, uuidStr(id), uuidStr(orgID),
	)
	if err != nil {
		return fmt.Errorf("sqlite: update conflict resolution note: %w", err)
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return fmt.Errorf("sqlite: conflict: %w", storage.ErrNotFound)
	}

	var oldNotePtr *string
	if oldNote.Valid {
		oldNotePtr = &oldNote.String
	}
	audit.BeforeData = map[string]any{"status": oldStatus, "resolution_note": oldNotePtr}
	audit.AfterData = map[string]any{
		"status":          oldStatus,
		"resolution_note": resolutionNote,
		"amended_by":      amendedBy,
	}
	if err := insertAuditTx(ctx, tx, audit); err != nil {
		return fmt.Errorf("sqlite: audit conflict resolution note amendment: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: commit resolution note tx: %w", err)
	}
	return nil
}

// ResolveConflictGroup atomically resolves all open conflicts in a group.
// Validates winningAgent against the group's agent pair. When resolutionLabel
// is non-nil, ground truth labels are inserted atomically within the same
// transaction.
func (l *LiteDB) ResolveConflictGroup(ctx context.Context, groupID, orgID uuid.UUID, status, resolvedBy string, resolutionNote *string, winningAgent *string, resolutionLabel *string, audit storage.MutationAuditEntry) (int, error) {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("sqlite: begin resolve group tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// Verify the group exists, belongs to this org, and fetch agent pair
	// for winning agent validation.
	var agentA, agentB string
	err = tx.QueryRowContext(ctx,
		`SELECT agent_a, agent_b FROM conflict_groups WHERE id = ? AND org_id = ?`,
		uuidStr(groupID), uuidStr(orgID),
	).Scan(&agentA, &agentB)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("sqlite: conflict group: %w", storage.ErrNotFound)
		}
		return 0, fmt.Errorf("sqlite: check conflict group: %w", err)
	}

	// Validate winning agent matches one of the group's participants.
	if winningAgent != nil && *winningAgent != agentA && *winningAgent != agentB {
		return 0, fmt.Errorf("sqlite: agent %q not in group (agent_a=%q, agent_b=%q): %w",
			*winningAgent, agentA, agentB, storage.ErrWinningAgentNotInGroup)
	}

	if winningAgent != nil && agentA == agentB {
		return 0, storage.ErrAmbiguousWinningAgent
	}

	// A legacy group can include multiple projects. Check the current decisions
	// inside this transaction, not the conflict's cached project hints. Once
	// both sides of every pair match, counting just side A covers the group.
	var openCount, missing, mismatched, projects int
	if err := tx.QueryRowContext(ctx,
		`SELECT count(*),
		        count(*) FILTER (WHERE da.id IS NULL OR db.id IS NULL),
		        count(*) FILTER (WHERE coalesce(da.project, '') <> coalesce(db.project, '')),
		        count(DISTINCT coalesce(da.project, ''))
		 FROM scored_conflicts sc
		 LEFT JOIN decisions da ON da.id = sc.decision_a_id AND da.org_id = sc.org_id AND da.valid_to IS NULL
		 LEFT JOIN decisions db ON db.id = sc.decision_b_id AND db.org_id = sc.org_id AND db.valid_to IS NULL
		 WHERE sc.group_id = ? AND sc.org_id = ? AND sc.status = 'open'`,
		uuidStr(groupID), uuidStr(orgID),
	).Scan(&openCount, &missing, &mismatched, &projects); err != nil {
		return 0, fmt.Errorf("sqlite: check conflict group scope: %w", err)
	}
	if missing > 0 {
		return 0, fmt.Errorf("sqlite: %d of %d open conflicts lack two current decisions: %w", missing, openCount, storage.ErrRevisedDecisions)
	}
	if mismatched > 0 || projects > 1 {
		return 0, fmt.Errorf("%w. This group spans projects. Resolve each pair using its individual conflict ID", storage.ErrReviewScopeConflict)
	}

	// Bind a single UTC timestamp across the UPDATE, null-winner check, and
	// label INSERT so a second boundary mid-transaction can never cause a mismatch.
	nowStr := timeStr(time.Now().UTC())

	var result sql.Result
	if winningAgent != nil && status == "resolved" {
		// Use correlated subqueries to determine which decision belongs to
		// the winning agent. We cannot rely on agent_a corresponding to
		// decision_a_id because InsertScoredConflict canonicalizes decisions
		// by UUID bytes and agents by string sort independently.
		result, err = tx.ExecContext(ctx,
			`UPDATE scored_conflicts
			 SET status = ?, resolved_by = ?, resolved_at = ?,
			     resolution_note = ?,
			     winning_decision_id = CASE
			         WHEN (SELECT agent_id FROM decisions WHERE id = scored_conflicts.decision_a_id AND valid_to IS NULL AND org_id = ?) = ?
			             THEN decision_a_id
			         WHEN (SELECT agent_id FROM decisions WHERE id = scored_conflicts.decision_b_id AND valid_to IS NULL AND org_id = ?) = ?
			             THEN decision_b_id
			         ELSE NULL
			     END
			 WHERE group_id = ? AND org_id = ? AND status = 'open'`,
			status, resolvedBy, nowStr, resolutionNote,
			uuidStr(orgID), *winningAgent, uuidStr(orgID), *winningAgent,
			uuidStr(groupID), uuidStr(orgID),
		)

		// If neither decision belongs to the chosen agent, roll back the batch.
		if err == nil && openCount > 0 {
			var nullWinners int
			if scanErr := tx.QueryRowContext(ctx,
				`SELECT count(*) FROM scored_conflicts
				 WHERE group_id = ? AND org_id = ? AND status = 'resolved'
				   AND winning_decision_id IS NULL AND resolved_at = ?`,
				uuidStr(groupID), uuidStr(orgID), nowStr,
			).Scan(&nullWinners); scanErr != nil {
				return 0, fmt.Errorf("sqlite: check for null winners: %w", scanErr)
			}
			if nullWinners > 0 {
				return 0, fmt.Errorf("sqlite: %d of %d open conflicts have no decision by the winning agent: %w",
					nullWinners, openCount, storage.ErrRevisedDecisions)
			}
		}
	} else {
		result, err = tx.ExecContext(ctx,
			`UPDATE scored_conflicts
			 SET status = ?, resolved_by = ?, resolved_at = ?,
			     resolution_note = ?
			 WHERE group_id = ? AND org_id = ? AND status = 'open'`,
			status, resolvedBy, nowStr, resolutionNote,
			uuidStr(groupID), uuidStr(orgID),
		)
	}
	if err != nil {
		return 0, fmt.Errorf("sqlite: resolve conflict group: %w", err)
	}

	affected, _ := result.RowsAffected()

	// Atomically label all just-resolved conflicts for ground truth training.
	// Using the bound nowStr matches the exact rows updated in THIS transaction.
	if resolutionLabel != nil && (status == "false_positive" || (status == "resolved" && winningAgent != nil)) && affected > 0 {
		_, err = tx.ExecContext(ctx,
			`INSERT INTO conflict_labels (scored_conflict_id, org_id, label, labeled_by, labeled_at)
			 SELECT sc.id, sc.org_id, ?, ?, ?
			 FROM scored_conflicts sc
			 WHERE sc.group_id = ? AND sc.org_id = ?
			   AND sc.status = ?
			   AND sc.resolved_at = ?
			 ON CONFLICT (scored_conflict_id) DO UPDATE SET
			   label = excluded.label,
			   labeled_by = excluded.labeled_by,
			   labeled_at = excluded.labeled_at
			 WHERE conflict_labels.org_id = excluded.org_id`,
			*resolutionLabel, resolvedBy, nowStr, uuidStr(groupID), uuidStr(orgID), status, nowStr,
		)
		if err != nil {
			return 0, fmt.Errorf("sqlite: label conflicts in resolve group tx: %w", err)
		}
	}

	audit.BeforeData = map[string]any{"group_id": groupID.String(), "open_count": int(affected)}
	afterData := map[string]any{"status": status, "resolved_by": resolvedBy, "resolved_count": int(affected)}
	if winningAgent != nil {
		afterData["winning_agent"] = *winningAgent
	}
	if resolutionLabel != nil {
		afterData["resolution_label"] = *resolutionLabel
	}
	audit.AfterData = afterData
	if err := insertAuditTx(ctx, tx, audit); err != nil {
		return 0, fmt.Errorf("sqlite: audit in resolve group tx: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("sqlite: commit resolve group: %w", err)
	}
	return int(affected), nil
}

// CascadeResolveByOutcome is a no-op in SQLite mode (no pgvector for embedding similarity).
func (l *LiteDB) CascadeResolveByOutcome(_ context.Context, _, _, _, _ uuid.UUID, _ float64, _ storage.MutationAuditEntry) (int, error) {
	return 0, nil
}

// ---- Internal helpers ----

func conflictWhere(orgID uuid.UUID, f storage.ConflictFilters) (string, []any) {
	var conds []string
	var args []any

	conds = append(conds, "sc.org_id = ?")
	args = append(args, uuidStr(orgID))

	if f.DecisionType != nil {
		conds = append(conds, "(LOWER(TRIM(sc.decision_type_a)) = LOWER(TRIM(?)) OR LOWER(TRIM(sc.decision_type_b)) = LOWER(TRIM(?)))")
		args = append(args, *f.DecisionType, *f.DecisionType)
	}
	if f.AgentID != nil {
		conds = append(conds, "(sc.agent_a = ? OR sc.agent_b = ?)")
		args = append(args, *f.AgentID, *f.AgentID)
	}
	if f.ConflictKind != nil {
		conds = append(conds, "sc.conflict_kind = ?")
		args = append(args, *f.ConflictKind)
	}
	if len(f.StatusIn) > 0 {
		conds = append(conds, fmt.Sprintf("sc.status IN (%s)", placeholders(len(f.StatusIn))))
		for _, s := range f.StatusIn {
			args = append(args, s)
		}
	} else if f.Status != nil {
		conds = append(conds, "sc.status = ?")
		args = append(args, *f.Status)
	}
	if f.Severity != nil {
		conds = append(conds, "sc.severity = ?")
		args = append(args, *f.Severity)
	}
	if f.Category != nil {
		conds = append(conds, "sc.category = ?")
		args = append(args, *f.Category)
	}
	if f.DecisionID != nil {
		conds = append(conds, "(sc.decision_a_id = ? OR sc.decision_b_id = ?)")
		args = append(args, uuidStr(*f.DecisionID), uuidStr(*f.DecisionID))
	}
	if f.GroupID != nil {
		conds = append(conds, "sc.group_id = ?")
		args = append(args, uuidStr(*f.GroupID))
	}
	if f.Project != nil {
		conds = append(conds, "(sc.project_a = ? OR sc.project_b = ?)")
		args = append(args, *f.Project, *f.Project)
	}

	return "WHERE " + strings.Join(conds, " AND "), args
}

func scanConflictRows(rows *sql.Rows) ([]model.DecisionConflict, error) {
	conflicts := make([]model.DecisionConflict, 0)
	for rows.Next() {
		var (
			c             model.DecisionConflict
			idStr         string
			kind          string
			decAStr       string
			decBStr       string
			orgStr        string
			detectedStr   string
			category      sql.NullString
			severity      sql.NullString
			resolvedBy    sql.NullString
			resolvedAt    sql.NullString
			resNote       sql.NullString
			relationship  sql.NullString
			resDecisionID sql.NullString
			winningDecID  sql.NullString
			groupID       sql.NullString
			projectA      sql.NullString
			projectB      sql.NullString
			runAStr       sql.NullString
			runBStr       sql.NullString
			confA         sql.NullFloat64
			confB         sql.NullFloat64
			reasonA       sql.NullString
			reasonB       sql.NullString
			decidedAtAStr sql.NullString
			decidedAtBStr sql.NullString
		)
		err := rows.Scan(
			&idStr, &kind, &decAStr, &decBStr, &orgStr,
			&c.AgentA, &c.AgentB, &c.DecisionTypeA, &c.DecisionTypeB,
			&c.OutcomeA, &c.OutcomeB,
			&c.TopicSimilarity, &c.OutcomeDivergence, &c.Significance, &c.ScoringMethod,
			&c.Explanation, &detectedStr,
			&category, &severity, &c.Status,
			&resolvedBy, &resolvedAt, &resNote,
			&relationship, &c.ConfidenceWeight, &c.TemporalDecay,
			&resDecisionID, &winningDecID, &groupID,
			&projectA, &projectB,
			&runAStr, &runBStr, &confA, &confB,
			&reasonA, &reasonB, &decidedAtAStr, &decidedAtBStr,
		)
		if err != nil {
			return nil, fmt.Errorf("sqlite: scan conflict: %w", err)
		}

		c.ID = parseUUID(idStr)
		c.ConflictKind = model.ConflictKind(kind)
		c.DecisionAID = parseUUID(decAStr)
		c.DecisionBID = parseUUID(decBStr)
		c.OrgID = parseUUID(orgStr)
		c.DetectedAt = parseTime(detectedStr)

		if category.Valid {
			c.Category = &category.String
		}
		if severity.Valid {
			c.Severity = &severity.String
		}
		if resolvedBy.Valid {
			c.ResolvedBy = &resolvedBy.String
		}
		c.ResolvedAt = parseNullTime(resolvedAt)
		if resNote.Valid {
			c.ResolutionNote = &resNote.String
		}
		if relationship.Valid {
			c.Relationship = &relationship.String
		}
		c.ResolutionDecisionID = parseNullUUID(resDecisionID)
		c.WinningDecisionID = parseNullUUID(winningDecID)
		c.GroupID = parseNullUUID(groupID)
		if projectA.Valid {
			c.ProjectA = &projectA.String
		}
		if projectB.Valid {
			c.ProjectB = &projectB.String
		}

		if runAStr.Valid {
			c.RunA = parseUUID(runAStr.String)
		}
		if runBStr.Valid {
			c.RunB = parseUUID(runBStr.String)
		}
		if confA.Valid {
			c.ConfidenceA = float32(confA.Float64)
		}
		if confB.Valid {
			c.ConfidenceB = float32(confB.Float64)
		}
		if reasonA.Valid {
			c.ReasoningA = &reasonA.String
		}
		if reasonB.Valid {
			c.ReasoningB = &reasonB.String
		}
		if decidedAtAStr.Valid {
			t := parseTime(decidedAtAStr.String)
			c.DecidedAtA = t
		}
		if decidedAtBStr.Valid {
			t := parseTime(decidedAtBStr.String)
			c.DecidedAtB = t
		}

		// Set DecisionType from the A-side as the canonical type.
		c.DecisionType = c.DecisionTypeA

		conflicts = append(conflicts, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: conflict rows: %w", err)
	}
	if conflicts == nil {
		conflicts = []model.DecisionConflict{}
	}
	return conflicts, nil
}

// UpsertConflictLabel inserts or updates a ground truth label for a scored conflict.
// Mirrors the Postgres version: only inserts if the conflict belongs to the given org,
// and the ON CONFLICT update is guarded by org_id to prevent cross-tenant overwrites.
func (l *LiteDB) UpsertConflictLabel(ctx context.Context, cl storage.ConflictLabel) error {
	res, err := l.db.ExecContext(ctx,
		`INSERT INTO conflict_labels (scored_conflict_id, org_id, label, labeled_by, labeled_at, notes)
		 SELECT ?, ?, ?, ?, ?, ?
		 FROM scored_conflicts
		 WHERE id = ? AND org_id = ?
		 ON CONFLICT (scored_conflict_id) DO UPDATE SET
		   label = excluded.label,
		   labeled_by = excluded.labeled_by,
		   labeled_at = excluded.labeled_at,
		   notes = excluded.notes
		 WHERE conflict_labels.org_id = excluded.org_id`,
		uuidStr(cl.ScoredConflictID), uuidStr(cl.OrgID),
		cl.Label, cl.LabeledBy, cl.LabeledAt, cl.Notes,
		uuidStr(cl.ScoredConflictID), uuidStr(cl.OrgID),
	)
	if err != nil {
		return fmt.Errorf("sqlite: upsert conflict label: %w", err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return fmt.Errorf("sqlite: conflict %s: %w", cl.ScoredConflictID, storage.ErrNotFound)
	}
	return nil
}

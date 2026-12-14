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

// ListConflicts returns filtered conflicts.
func (l *LiteDB) ListConflicts(ctx context.Context, orgID uuid.UUID, filters storage.ConflictFilters, limit, offset int) ([]model.DecisionConflict, error) {
	if limit <= 0 {
		limit = 20
	}

	where, args := conflictWhere(orgID, filters)

	q := fmt.Sprintf( //nolint:gosec // G201
		`SELECT sc.id, sc.conflict_kind, sc.decision_a_id, sc.decision_b_id, sc.org_id,
		        sc.agent_a, sc.agent_b, sc.decision_type_a, sc.decision_type_b,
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
		 LEFT JOIN decisions da ON da.id = sc.decision_a_id
		 LEFT JOIN decisions db ON db.id = sc.decision_b_id
		 %s
		 ORDER BY sc.detected_at DESC
		 LIMIT ? OFFSET ?`,
		where,
	)
	args = append(args, limit, offset)

	rows, err := l.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list conflicts: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	return scanConflictRows(rows)
}

// conflictGroupWhere builds the shared WHERE clause for ListConflictGroups
// and CountConflictGroups. Pre-pends "cg.org_id = ?" so callers don't have
// to. Status is intentionally excluded — it requires aggregation over
// scored_conflicts and is built per-call as a HAVING clause.
func conflictGroupWhere(orgID uuid.UUID, filters storage.ConflictGroupFilters) (string, []any) {
	conds := []string{"cg.org_id = ?"}
	args := []any{uuidStr(orgID)}

	if filters.DecisionType != nil {
		conds = append(conds, "cg.decision_type = ?")
		args = append(args, *filters.DecisionType)
	}
	if filters.AgentID != nil {
		conds = append(conds, "(cg.agent_a = ? OR cg.agent_b = ?)")
		args = append(args, *filters.AgentID, *filters.AgentID)
	}
	if filters.ConflictKind != nil {
		conds = append(conds, "cg.conflict_kind = ?")
		args = append(args, *filters.ConflictKind)
	}
	if filters.Project != nil {
		conds = append(conds, "EXISTS (SELECT 1 FROM scored_conflicts sc_p WHERE sc_p.group_id = cg.id AND sc_p.org_id = cg.org_id AND (sc_p.project_a = ? OR sc_p.project_b = ?))")
		args = append(args, *filters.Project, *filters.Project)
	}
	if filters.Severity != nil {
		conds = append(conds, "EXISTS (SELECT 1 FROM scored_conflicts sc_s WHERE sc_s.group_id = cg.id AND sc_s.org_id = cg.org_id AND sc_s.severity = ?)")
		args = append(args, *filters.Severity)
	}
	if filters.Category != nil {
		conds = append(conds, "EXISTS (SELECT 1 FROM scored_conflicts sc_c WHERE sc_c.group_id = cg.id AND sc_c.org_id = cg.org_id AND sc_c.category = ?)")
		args = append(args, *filters.Category)
	}
	if filters.DetectedSince != nil {
		// last_detected_at is written by the column DEFAULT (datetime('now'),
		// space-separated, no fractional seconds). Callers pass RFC3339Nano
		// (T-separated, with Z). These don't compare correctly as raw text:
		// space (0x20) sorts before T (0x54), so a stale local-format time
		// can collate after a fresher ISO time. Wrap both sides in datetime()
		// to canonicalize to UTC second precision.
		conds = append(conds, "datetime(cg.last_detected_at) >= datetime(?)")
		args = append(args, filters.DetectedSince.UTC().Format(time.RFC3339Nano))
	}

	return "WHERE " + strings.Join(conds, " AND "), args
}

// ListConflictGroups returns grouped conflicts.
func (l *LiteDB) ListConflictGroups(ctx context.Context, orgID uuid.UUID, filters storage.ConflictGroupFilters, limit, offset int) ([]model.ConflictGroup, error) {
	if limit <= 0 {
		limit = 20
	}

	where, args := conflictGroupWhere(orgID, filters)

	// Status filter semantics:
	//   - "open": groups with at least one open conflict
	//   - "resolved": groups with no open conflicts (fully closed)
	//   - "false_positive": groups with no open conflicts and at least one false_positive
	// Uses EXISTS subqueries so the conflict_count/open_count aggregations
	// still reflect the full group, not just the filtered status.
	having := ""
	var havingArgs []any
	if filters.Status != nil {
		switch *filters.Status {
		case "open":
			having = "HAVING EXISTS (SELECT 1 FROM scored_conflicts sc2 WHERE sc2.group_id = cg.id AND sc2.status = ?)"
			havingArgs = append(havingArgs, *filters.Status)
		case "resolved":
			having = "HAVING NOT EXISTS (SELECT 1 FROM scored_conflicts sc2 WHERE sc2.group_id = cg.id AND sc2.status = 'open')" +
				" AND COUNT(DISTINCT sc.id) > 0"
		case "false_positive":
			having = "HAVING NOT EXISTS (SELECT 1 FROM scored_conflicts sc2 WHERE sc2.group_id = cg.id AND sc2.status = 'open')" +
				" AND EXISTS (SELECT 1 FROM scored_conflicts sc3 WHERE sc3.group_id = cg.id AND sc3.status = 'false_positive')"
		default:
			having = "HAVING EXISTS (SELECT 1 FROM scored_conflicts sc2 WHERE sc2.group_id = cg.id AND sc2.status = ?)"
			havingArgs = append(havingArgs, *filters.Status)
		}
	}

	q := fmt.Sprintf( //nolint:gosec // G201
		`SELECT cg.id, cg.org_id, cg.agent_a, cg.agent_b, cg.conflict_kind, cg.decision_type,
		        cg.first_detected_at, cg.last_detected_at,
		        COUNT(DISTINCT sc.id) AS conflict_count,
		        SUM(CASE WHEN sc.status = 'open' THEN 1 ELSE 0 END) AS open_count
		 FROM conflict_groups cg
		 LEFT JOIN scored_conflicts sc ON sc.group_id = cg.id
		 %s
		 GROUP BY cg.id, cg.org_id, cg.agent_a, cg.agent_b, cg.conflict_kind, cg.decision_type,
		          cg.first_detected_at, cg.last_detected_at
		 %s
		 ORDER BY cg.last_detected_at DESC
		 LIMIT ? OFFSET ?`,
		where, having,
	)
	args = append(args, havingArgs...)
	args = append(args, limit, offset)

	rows, err := l.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list conflict groups: %w", err)
	}
	defer rows.Close() //nolint:errcheck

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

	// Load representative and open conflicts for each group.
	for i := range groups {
		rep, err := l.loadRepresentativeConflict(ctx, groups[i].ID)
		if err != nil {
			return nil, err
		}
		groups[i].Representative = rep
	}

	if len(groups) == 0 {
		return []model.ConflictGroup{}, nil
	}
	return groups, nil
}

// CountConflictGroups returns the total number of conflict groups matching
// the filters. Mirrors the Postgres semantics: when Status is set, the count
// reflects groups whose member scored_conflicts satisfy the status predicate
// ("open" = at least one open; "resolved" = all closed; "false_positive" =
// all closed and at least one labeled false_positive).
func (l *LiteDB) CountConflictGroups(ctx context.Context, orgID uuid.UUID, filters storage.ConflictGroupFilters) (int, error) {
	where, args := conflictGroupWhere(orgID, filters)

	if filters.Status == nil {
		q := fmt.Sprintf( //nolint:gosec // G201
			`SELECT COUNT(*) FROM conflict_groups cg %s`, where,
		)
		var n int
		if err := l.db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
			return 0, fmt.Errorf("sqlite: count conflict groups: %w", err)
		}
		return n, nil
	}

	// Status branch: wrap the per-group filter in a sub-SELECT and apply the
	// same EXISTS-based predicates ListConflictGroups uses, so counts and
	// listings always agree.
	var statusPred string
	switch *filters.Status {
	case "open":
		statusPred = "EXISTS (SELECT 1 FROM scored_conflicts sc WHERE sc.group_id = cg.id AND sc.status = ?)"
		args = append(args, *filters.Status)
	case "resolved":
		statusPred = "NOT EXISTS (SELECT 1 FROM scored_conflicts sc WHERE sc.group_id = cg.id AND sc.status = 'open')" +
			" AND EXISTS (SELECT 1 FROM scored_conflicts sc WHERE sc.group_id = cg.id)"
	case "false_positive":
		statusPred = "NOT EXISTS (SELECT 1 FROM scored_conflicts sc WHERE sc.group_id = cg.id AND sc.status = 'open')" +
			" AND EXISTS (SELECT 1 FROM scored_conflicts sc WHERE sc.group_id = cg.id AND sc.status = 'false_positive')"
	default:
		statusPred = "EXISTS (SELECT 1 FROM scored_conflicts sc WHERE sc.group_id = cg.id AND sc.status = ?)"
		args = append(args, *filters.Status)
	}

	q := fmt.Sprintf( //nolint:gosec // G201
		`SELECT COUNT(*) FROM conflict_groups cg %s AND %s`,
		where, statusPred,
	)

	var n int
	if err := l.db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("sqlite: count conflict groups (status=%s): %w", *filters.Status, err)
	}
	return n, nil
}

// loadRepresentativeConflict loads the most significant open conflict in a group.
func (l *LiteDB) loadRepresentativeConflict(ctx context.Context, groupID uuid.UUID) (*model.DecisionConflict, error) {
	rows, err := l.db.QueryContext(ctx,
		`SELECT sc.id, sc.conflict_kind, sc.decision_a_id, sc.decision_b_id, sc.org_id,
		        sc.agent_a, sc.agent_b, sc.decision_type_a, sc.decision_type_b,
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
		 LEFT JOIN decisions da ON da.id = sc.decision_a_id
		 LEFT JOIN decisions db ON db.id = sc.decision_b_id
		 WHERE sc.group_id = ?
		 ORDER BY
		     CASE WHEN sc.status = 'open' THEN 0 ELSE 1 END ASC,
		     sc.significance DESC,
		     sc.detected_at DESC
		 LIMIT 1`,
		uuidStr(groupID),
	)
	if err != nil {
		return nil, fmt.Errorf("sqlite: load representative conflict: %w", err)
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
		        CASE WHEN sc.winning_decision_id = sc.decision_a_id THEN sc.agent_a ELSE sc.agent_b END,
		        CASE WHEN sc.winning_decision_id = sc.decision_a_id THEN sc.outcome_a ELSE sc.outcome_b END,
		        CASE WHEN sc.winning_decision_id = sc.decision_a_id THEN sc.agent_b ELSE sc.agent_a END,
		        CASE WHEN sc.winning_decision_id = sc.decision_a_id THEN sc.outcome_b ELSE sc.outcome_a END,
		        sc.explanation, sc.resolution_note, sc.resolved_at
		 FROM scored_conflicts sc
		 JOIN decisions winner ON winner.id = sc.winning_decision_id AND winner.org_id = sc.org_id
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
	q := `SELECT sc.id, sc.conflict_kind, sc.decision_a_id, sc.decision_b_id, sc.org_id,
		        sc.agent_a, sc.agent_b, sc.decision_type_a, sc.decision_type_b,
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
		 LEFT JOIN decisions da ON da.id = sc.decision_a_id
		 LEFT JOIN decisions db ON db.id = sc.decision_b_id
		 WHERE sc.id = ? AND sc.org_id = ?`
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

	// Bind a single UTC timestamp across the UPDATE, null-winner check, and
	// label INSERT so a second boundary mid-transaction can never cause a mismatch.
	nowStr := timeStr(time.Now().UTC())

	var result sql.Result
	if winningAgent != nil && status == "resolved" {
		// Count open conflicts before the UPDATE so we can detect revised decisions.
		var openCount int
		if err := tx.QueryRowContext(ctx,
			`SELECT count(*) FROM scored_conflicts WHERE group_id = ? AND org_id = ? AND status = 'open'`,
			uuidStr(groupID), uuidStr(orgID),
		).Scan(&openCount); err != nil {
			return 0, fmt.Errorf("sqlite: count open conflicts: %w", err)
		}

		// Use correlated subqueries to determine which decision belongs to
		// the winning agent. We cannot rely on agent_a corresponding to
		// decision_a_id because InsertScoredConflict canonicalizes decisions
		// by UUID bytes and agents by string sort independently.
		//
		// Unlike PostgreSQL's FROM/JOIN approach (which drops rows when
		// decisions are revised), correlated subqueries still UPDATE the row
		// but set winning_decision_id = NULL via the ELSE branch. We detect
		// this after the UPDATE by counting NULL winners.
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

		// Detect revised decisions: the correlated subqueries set
		// winning_decision_id = NULL when a decision's valid_to IS NOT NULL.
		// Roll back and return a clear error rather than committing rows with
		// status='resolved' but no winner.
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
				return 0, fmt.Errorf("sqlite: %d of %d open conflicts reference revised decisions (valid_to IS NOT NULL): %w",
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

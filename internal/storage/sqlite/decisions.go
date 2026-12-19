package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/integrity"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// ---- Trace (write path) ----

// CreateTraceTx creates a run, decision, alternatives, bindings, evidence, and audit in a single transaction.
func (l *LiteDB) CreateTraceTx(ctx context.Context, params storage.CreateTraceParams) (model.AgentRun, model.Decision, error) {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return model.AgentRun{}, model.Decision{}, fmt.Errorf("sqlite: begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	run, dec, err := createTraceInTx(ctx, tx, params)
	if err != nil {
		return model.AgentRun{}, model.Decision{}, err
	}

	if err := tx.Commit(); err != nil {
		return model.AgentRun{}, model.Decision{}, fmt.Errorf("sqlite: commit trace: %w", err)
	}
	return run, dec, nil
}

// CreateTraceAndAdjudicateConflictTx creates a trace and resolves a conflict atomically.
func (l *LiteDB) CreateTraceAndAdjudicateConflictTx(ctx context.Context, traceParams storage.CreateTraceParams, conflictParams storage.AdjudicateConflictInTraceParams) (model.AgentRun, model.Decision, error) {
	supersedesIDs := uniqueUUIDs(conflictParams.SupersedesIDs)
	if len(supersedesIDs) > 0 {
		if traceParams.Decision.SupersedesID == nil {
			primary := supersedesIDs[0]
			traceParams.Decision.SupersedesID = &primary
		} else if !uuidInSlice(*traceParams.Decision.SupersedesID, supersedesIDs) {
			return model.AgentRun{}, model.Decision{}, storage.ErrSupersededDecisionNotInConflict
		}
	}

	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return model.AgentRun{}, model.Decision{}, fmt.Errorf("sqlite: begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	if conflictParams.Granted != nil {
		// Replacing an original closes every open pair that references it.
		// Check the source decisions in the same transaction as retirement.
		rows, err := tx.QueryContext(ctx, `
			WITH retired AS (SELECT value AS id FROM json_each(?))
			SELECT da.agent_id, db.agent_id FROM scored_conflicts sc
			LEFT JOIN decisions da ON da.org_id=sc.org_id AND da.id=sc.decision_a_id
			LEFT JOIN decisions db ON db.org_id=sc.org_id AND db.id=sc.decision_b_id
			WHERE sc.org_id=? AND (sc.id=? OR (sc.status='open' AND
				(sc.decision_a_id IN (SELECT id FROM retired) OR sc.decision_b_id IN (SELECT id FROM retired))))`,
			uuidSliceToJSON(supersedesIDs), uuidStr(traceParams.OrgID), uuidStr(conflictParams.ConflictID))
		if err != nil {
			return model.AgentRun{}, model.Decision{}, fmt.Errorf("sqlite: check adjudication access: %w", err)
		}
		defer rows.Close() //nolint:errcheck
		for rows.Next() {
			var a, b sql.NullString
			if err := rows.Scan(&a, &b); err != nil {
				return model.AgentRun{}, model.Decision{}, err
			}
			if !a.Valid || !b.Valid || !conflictParams.Granted[a.String] || !conflictParams.Granted[b.String] {
				return model.AgentRun{}, model.Decision{}, storage.ErrReviewAccess
			}
		}
		if err := rows.Err(); err != nil {
			return model.AgentRun{}, model.Decision{}, err
		}
	}
	if len(supersedesIDs) > 0 {
		if err := validateAdjudicationSupersedes(ctx, tx, traceParams.OrgID, conflictParams.ConflictID, supersedesIDs); err != nil {
			return model.AgentRun{}, model.Decision{}, err
		}
	}

	run, dec, err := createTraceInTx(ctx, tx, traceParams)
	if err != nil {
		return model.AgentRun{}, model.Decision{}, err
	}

	// Adjudicate conflict.
	res, err := tx.ExecContext(ctx,
		`UPDATE scored_conflicts
		 SET status = 'resolved', resolved_by = ?, resolved_at = datetime('now'),
		     resolution_note = ?, resolution_decision_id = ?, winning_decision_id = ?
		 WHERE id = ? AND org_id = ?`,
		conflictParams.ResolvedBy,
		conflictParams.ResNote,
		uuidStr(dec.ID),
		nullUUIDStr(conflictParams.WinningDecisionID),
		uuidStr(conflictParams.ConflictID),
		uuidStr(traceParams.OrgID),
	)
	if err != nil {
		return model.AgentRun{}, model.Decision{}, fmt.Errorf("sqlite: adjudicate conflict: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return model.AgentRun{}, model.Decision{}, fmt.Errorf("sqlite: conflict: %w", storage.ErrNotFound)
	}

	conflictParams.Audit.ResourceID = conflictParams.ConflictID.String()
	afterData := map[string]any{
		"status":                 "resolved",
		"resolved_by":            conflictParams.ResolvedBy,
		"resolution_decision_id": dec.ID.String(),
	}
	if conflictParams.WinningDecisionID != nil {
		afterData["winning_decision_id"] = conflictParams.WinningDecisionID.String()
	}
	conflictParams.Audit.AfterData = afterData
	if err := insertAuditTx(ctx, tx, conflictParams.Audit); err != nil {
		return model.AgentRun{}, model.Decision{}, err
	}

	if len(supersedesIDs) > 0 {
		relationship := conflictParams.Relationship
		if relationship == "" {
			relationship = "supersedes"
		}
		if err := insertDecisionSupersedesRowsTx(ctx, tx, traceParams.OrgID, dec.ID, supersedesIDs, traceParams.Decision.SupersedesID, relationship); err != nil {
			return model.AgentRun{}, model.Decision{}, err
		}
		for _, supersededID := range supersedesIDs {
			if traceParams.Decision.SupersedesID != nil && supersededID == *traceParams.Decision.SupersedesID {
				continue
			}
			if err := invalidateSupersededDecisionInTraceTx(ctx, tx, traceParams.OrgID, traceParams.AgentID, supersededID, dec.ID, dec.ValidFrom); err != nil {
				return model.AgentRun{}, model.Decision{}, err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return model.AgentRun{}, model.Decision{}, fmt.Errorf("sqlite: commit trace+adjudicate: %w", err)
	}
	return run, dec, nil
}

func uniqueUUIDs(ids []uuid.UUID) []uuid.UUID {
	seen := make(map[uuid.UUID]struct{}, len(ids))
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if id == uuid.Nil {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func uuidInSlice(needle uuid.UUID, haystack []uuid.UUID) bool {
	for _, id := range haystack {
		if id == needle {
			return true
		}
	}
	return false
}

func validateAdjudicationSupersedes(ctx context.Context, tx *sql.Tx, orgID, conflictID uuid.UUID, supersedesIDs []uuid.UUID) error {
	var decisionAStr, decisionBStr string
	if err := tx.QueryRowContext(ctx,
		`SELECT decision_a_id, decision_b_id FROM scored_conflicts WHERE id = ? AND org_id = ?`,
		uuidStr(conflictID), uuidStr(orgID),
	).Scan(&decisionAStr, &decisionBStr); err != nil {
		return fmt.Errorf("sqlite: conflict: %w", storage.ErrNotFound)
	}
	decisionAID, err := uuid.Parse(decisionAStr)
	if err != nil {
		return fmt.Errorf("sqlite: parse conflict decision_a_id: %w", err)
	}
	decisionBID, err := uuid.Parse(decisionBStr)
	if err != nil {
		return fmt.Errorf("sqlite: parse conflict decision_b_id: %w", err)
	}
	for _, id := range supersedesIDs {
		if id != decisionAID && id != decisionBID {
			return storage.ErrSupersededDecisionNotInConflict
		}
	}
	return nil
}

func insertDecisionSupersedesRowsTx(ctx context.Context, tx *sql.Tx, orgID, supersedingID uuid.UUID, supersededIDs []uuid.UUID, primaryID *uuid.UUID, relationship string) error {
	for _, supersededID := range supersededIDs {
		isPrimary := 0
		if primaryID != nil && supersededID == *primaryID {
			isPrimary = 1
			if _, err := tx.ExecContext(ctx,
				`UPDATE decision_supersedes SET is_primary = 0
				 WHERE superseding_id = ? AND org_id = ? AND superseded_id != ? AND is_primary = 1`,
				uuidStr(supersedingID), uuidStr(orgID), uuidStr(supersededID),
			); err != nil {
				return fmt.Errorf("sqlite: clear primary supersedes row: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO decision_supersedes (superseding_id, superseded_id, org_id, relationship, is_primary)
			 VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT(superseding_id, superseded_id) DO UPDATE
			 SET relationship = excluded.relationship,
			     is_primary = excluded.is_primary`,
			uuidStr(supersedingID), uuidStr(supersededID), uuidStr(orgID), relationship, isPrimary,
		); err != nil {
			return fmt.Errorf("sqlite: insert decision supersedes row: %w", err)
		}
	}
	return nil
}

// retireDecisionTx closes the decision and its open conflicts in the same
// transaction. A revision does not pick a winner or supply a training label.
func retireDecisionTx(ctx context.Context, tx *sql.Tx, orgID, supersededID, newDecisionID uuid.UUID, validTo time.Time) error {
	if validTo.IsZero() {
		validTo = time.Now().UTC()
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE decisions SET valid_to = ? WHERE id = ? AND org_id = ? AND valid_to IS NULL`,
		timeStr(validTo), uuidStr(supersededID), uuidStr(orgID),
	)
	if err != nil {
		return fmt.Errorf("sqlite: close superseded decision: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlite: count superseded decisions: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("sqlite: superseded decision %s not found (or already superseded): %w", supersededID, storage.ErrNotFound)
	}
	note := storage.RevisionNote(supersededID)
	if _, err := tx.ExecContext(ctx,
		`UPDATE scored_conflicts
		 SET status = 'resolved', resolved_by = 'system:revision', resolved_at = ?,
		     resolution_note = ?, resolution_decision_id = ?
		 WHERE org_id = ? AND status = 'open' AND (decision_a_id = ? OR decision_b_id = ?)`,
		timeStr(time.Now().UTC()), note, uuidStr(newDecisionID),
		uuidStr(orgID), uuidStr(supersededID), uuidStr(supersededID),
	); err != nil {
		return fmt.Errorf("sqlite: close superseded conflicts: %w", err)
	}
	return nil
}

func invalidateSupersededDecisionInTraceTx(ctx context.Context, tx *sql.Tx, orgID uuid.UUID, agentID string, supersededID, newDecisionID uuid.UUID, validTo time.Time) error {
	if err := retireDecisionTx(ctx, tx, orgID, supersededID, newDecisionID, validTo); err != nil {
		return err
	}
	if err := insertAuditTx(ctx, tx, storage.MutationAuditEntry{
		OrgID:        orgID,
		ActorAgentID: agentID,
		ActorRole:    "agent",
		Operation:    "supersede_decision",
		ResourceType: "decision",
		ResourceID:   supersededID.String(),
		BeforeData:   map[string]any{"valid_to": nil},
		AfterData: map[string]any{
			"valid_to":        validTo,
			"superseded_by":   newDecisionID,
			"new_decision_id": newDecisionID,
			"superseded_id":   supersededID,
		},
	}); err != nil {
		return err
	}
	return nil
}

func fillAttributionColumnsFromContext(d *model.Decision) {
	if d.AgentContext == nil {
		return
	}
	if d.Tool == nil {
		if v := contextString(d.AgentContext, "server", "tool"); v != "" {
			d.Tool = &v
		} else if v := contextString(d.AgentContext, "tool"); v != "" {
			d.Tool = &v
		}
	}
	if d.Model == nil {
		if v := contextString(d.AgentContext, "client", "model"); v != "" {
			d.Model = &v
		} else if v := contextString(d.AgentContext, "server", "model"); v != "" {
			d.Model = &v
		} else if v := contextString(d.AgentContext, "model"); v != "" {
			d.Model = &v
		}
	}
	if d.Project == nil {
		if v := contextString(d.AgentContext, "client", "project"); v != "" {
			d.Project = &v
		} else if v := contextString(d.AgentContext, "server", "project"); v != "" {
			d.Project = &v
		} else if v := contextString(d.AgentContext, "project"); v != "" {
			d.Project = &v
		} else if v := contextString(d.AgentContext, "server", "repo"); v != "" {
			d.Project = &v
		} else if v := contextString(d.AgentContext, "client", "repo"); v != "" {
			d.Project = &v
		} else if v := contextString(d.AgentContext, "repo"); v != "" {
			d.Project = &v
		}
	}
}

func contextString(ctx map[string]any, path ...string) string {
	var cur any = ctx
	for _, key := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur, ok = m[key]
		if !ok {
			return ""
		}
	}
	v, _ := cur.(string)
	return v
}

func createTraceInTx(ctx context.Context, tx *sql.Tx, p storage.CreateTraceParams) (model.AgentRun, model.Decision, error) {
	now := time.Now().UTC()
	d := p.Decision

	// 1. Create run.
	run := model.AgentRun{
		ID:        uuid.New(),
		AgentID:   p.AgentID,
		OrgID:     p.OrgID,
		TraceID:   p.TraceID,
		Status:    "completed",
		StartedAt: now,
		Metadata:  p.Metadata,
		CreatedAt: now,
	}
	completedAt := now
	run.CompletedAt = &completedAt

	_, err := tx.ExecContext(ctx,
		`INSERT INTO agent_runs (id, agent_id, org_id, trace_id, parent_run_id, status, started_at, completed_at, metadata, created_at)
		 VALUES (?, ?, ?, ?, NULL, ?, ?, ?, ?, ?)`,
		uuidStr(run.ID),
		run.AgentID,
		uuidStr(run.OrgID),
		p.TraceID,
		run.Status,
		timeStr(run.StartedAt),
		timeStr(completedAt),
		jsonStr(run.Metadata),
		timeStr(run.CreatedAt),
	)
	if err != nil {
		return model.AgentRun{}, model.Decision{}, fmt.Errorf("sqlite: insert run: %w", err)
	}

	// 2. Create decision.
	d.ID = uuid.New()
	d.RunID = run.ID
	d.AgentID = p.AgentID
	d.OrgID = p.OrgID
	d.SessionID = p.SessionID
	if p.AgentContext != nil {
		d.AgentContext = p.AgentContext
	}
	if d.AgentContext == nil {
		d.AgentContext = map[string]any{}
	}
	fillAttributionColumnsFromContext(&d)
	if d.Metadata == nil {
		d.Metadata = map[string]any{}
	}
	if d.ValidFrom.IsZero() {
		d.ValidFrom = now
	}
	if d.TransactionTime.IsZero() {
		d.TransactionTime = now
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = now
	}
	// SQLite stores negative zero as positive zero. Hash the value that
	// will round-trip so a valid confidence of -0 never fails verification.
	if d.Confidence == 0 {
		d.Confidence = 0
	}
	// Hash new local traces using the same fields and version as PostgreSQL.
	d.ContentHash = integrity.ComputeContentHash(d.ID, d.DecisionType, d.Outcome, d.Confidence, d.Reasoning, d.ValidFrom)

	_, err = tx.ExecContext(ctx,
		`INSERT INTO decisions
		 (id, run_id, agent_id, org_id, decision_type, outcome, confidence, reasoning,
		  embedding, outcome_embedding, metadata, completeness_score, outcome_score, precedent_ref,
		  precedent_reason, supersedes_id, content_hash, valid_from, valid_to, transaction_time, created_at,
		  session_id, agent_context, api_key_id, tool, model, project)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		uuidStr(d.ID),
		uuidStr(d.RunID),
		d.AgentID,
		uuidStr(d.OrgID),
		d.DecisionType,
		d.Outcome,
		d.Confidence,
		d.Reasoning,
		vectorToBlob(d.Embedding),
		vectorToBlob(d.OutcomeEmbedding),
		jsonStr(d.Metadata),
		d.CompletenessScore,
		d.OutcomeScore,
		nullUUIDStr(d.PrecedentRef),
		d.PrecedentReason,
		nullUUIDStr(d.SupersedesID),
		d.ContentHash,
		timeStr(d.ValidFrom),
		nullTimeStr(d.ValidTo),
		timeStr(d.TransactionTime),
		timeStr(d.CreatedAt),
		nullUUIDStr(d.SessionID),
		jsonStr(d.AgentContext),
		nullUUIDStr(d.APIKeyID),
		d.Tool,
		d.Model,
		d.Project,
	)
	if err != nil {
		return model.AgentRun{}, model.Decision{}, fmt.Errorf("sqlite: insert decision: %w", err)
	}

	// 3. Insert alternatives.
	for i := range p.Alternatives {
		alt := &p.Alternatives[i]
		if alt.ID == uuid.Nil {
			alt.ID = uuid.New()
		}
		if alt.CreatedAt.IsZero() {
			alt.CreatedAt = now
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO alternatives (id, decision_id, label, rejection_reason, metadata, created_at)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			uuidStr(alt.ID),
			uuidStr(d.ID),
			alt.Label,
			alt.RejectionReason,
			jsonStr(alt.Metadata),
			timeStr(alt.CreatedAt),
		)
		if err != nil {
			return model.AgentRun{}, model.Decision{}, fmt.Errorf("sqlite: insert alternative: %w", err)
		}
	}

	// The trace service canonicalizes bindings before opening the transaction.
	// A missing key would silently exclude a binding from conflict detection.
	d.Bindings = nil
	for _, b := range p.Bindings {
		if b.ParameterKey == "" || b.ValueKey == "" {
			return model.AgentRun{}, model.Decision{}, fmt.Errorf(
				"sqlite: binding %q has no canonical key; call model.CanonicalizeBindings first", b.Parameter)
		}
		if b.ID == uuid.Nil {
			b.ID = uuid.New()
		}
		if b.Provenance == "" {
			b.Provenance = model.BindingProvenanceDeclared
		}
		b.DecisionID, b.OrgID = d.ID, d.OrgID
		_, err = tx.ExecContext(ctx,
			`INSERT INTO decision_bindings
			 (id, decision_id, org_id, parameter, parameter_key, value, value_key, provenance, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			uuidStr(b.ID), uuidStr(b.DecisionID), uuidStr(b.OrgID),
			b.Parameter, b.ParameterKey, b.Value, b.ValueKey, b.Provenance, timeStr(now),
		)
		if err != nil {
			return model.AgentRun{}, model.Decision{}, fmt.Errorf("sqlite: insert binding: %w", err)
		}
		d.Bindings = append(d.Bindings, b)
	}

	// 4. Insert evidence.
	for i := range p.Evidence {
		ev := &p.Evidence[i]
		if ev.ID == uuid.Nil {
			ev.ID = uuid.New()
		}
		if ev.CreatedAt.IsZero() {
			ev.CreatedAt = now
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO evidence (id, decision_id, org_id, source_type, source_uri, content, relevance_score, embedding, metadata, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			uuidStr(ev.ID),
			uuidStr(d.ID),
			uuidStr(p.OrgID),
			string(ev.SourceType),
			ev.SourceURI,
			ev.Content,
			ev.RelevanceScore,
			vectorToBlob(ev.Embedding),
			jsonStr(ev.Metadata),
			timeStr(ev.CreatedAt),
		)
		if err != nil {
			return model.AgentRun{}, model.Decision{}, fmt.Errorf("sqlite: insert evidence: %w", err)
		}
	}

	// 5. Supersession: if this decision supersedes another, close the old one.
	if d.SupersedesID != nil {
		if err := insertDecisionSupersedesRowsTx(ctx, tx, p.OrgID, d.ID, []uuid.UUID{*d.SupersedesID}, d.SupersedesID, "supersedes"); err != nil {
			return model.AgentRun{}, model.Decision{}, err
		}
		if err := invalidateSupersededDecisionInTraceTx(ctx, tx, p.OrgID, p.AgentID, *d.SupersedesID, d.ID, d.ValidFrom); err != nil {
			return model.AgentRun{}, model.Decision{}, err
		}
	}

	// 6. Insert audit if provided.
	if p.AuditEntry != nil {
		audit := *p.AuditEntry
		audit.ResourceID = d.ID.String()
		audit.AfterData = map[string]any{
			"run_id": run.ID, "decision_id": d.ID,
			"event_count": len(p.Alternatives) + len(p.Evidence) + 1,
		}
		if err := insertAuditTx(ctx, tx, audit); err != nil {
			return model.AgentRun{}, model.Decision{}, err
		}
	}

	d.Alternatives = p.Alternatives
	d.Evidence = p.Evidence
	return run, d, nil
}

// ---- Query (read path) ----

// decisionCols is the SELECT column list used by all decision queries.
const decisionCols = `id, run_id, agent_id, org_id, decision_type, outcome, confidence, reasoning,
	metadata, completeness_score, outcome_score, precedent_ref, precedent_reason, supersedes_id, content_hash,
	valid_from, valid_to, transaction_time, created_at, session_id, agent_context,
	api_key_id, tool, model, project`

// QueryDecisions returns filtered, paginated decisions.
func (l *LiteDB) QueryDecisions(ctx context.Context, orgID uuid.UUID, req model.QueryRequest) ([]model.Decision, int, error) {
	where, whereArgs := buildDecisionWhere(orgID, req.Filters, req.TraceID, true)

	// Order.
	orderCol := sanitizeOrderCol(req.OrderBy)
	orderDir := "DESC"
	if strings.EqualFold(req.OrderDir, "asc") {
		orderDir = "ASC"
	}

	if orderCol == "valid_from" || orderCol == "created_at" {
		orderCol = storage.SQLiteTime(orderCol)
	}
	order := orderCol + " " + orderDir + ", id"
	totalExpr := "COUNT(*) OVER()"
	if req.SkipTotal {
		totalExpr = "0"
	}
	var bindingCols string
	from := "decisions"
	withBinding := req.DeclaredBindingKey != ""
	if withBinding {
		bindingCols = storage.DeclaredBindingColumns
		// SQLite preserves CROSS JOIN order. Look up the setting in
		// idx_decision_bindings_lookup before fetching the matching owners.
		from = storage.DeclaredBindings + " CROSS JOIN decisions" + storage.BindingOwner
		where += " AND b.parameter_key = ?"
		whereArgs = append(whereArgs, req.DeclaredBindingKey)
		if req.DeclaredParameter != "" {
			where += " AND b.parameter = ?"
			whereArgs = append(whereArgs, req.DeclaredParameter)
		}
	}
	if req.EvidencePath != "" {
		// Look up the document once. DISTINCT also keeps a decision with
		// repeated references from occupying several slots on the page.
		from += ` JOIN (
			SELECT DISTINCT org_id AS ref_org, decision_id AS ref_id FROM evidence
			WHERE org_id = ? AND source_type = 'document' AND source_uri = ?
		) refs ON refs.ref_org = decisions.org_id AND refs.ref_id = decisions.id`
		whereArgs = append([]any{uuidStr(orgID), req.EvidencePath}, whereArgs...)
	}
	if req.TaskReference != "" {
		// Reject obvious misses before decoding five JSON fields. The
		// numeric suffix (or #number) survives case folding. Escaped
		// JSON may encode the digits, so verify those rows in full.
		marker := req.TaskReference[strings.LastIndexByte(req.TaskReference, '-')+1:]
		where += ` AND (instr(outcome, ?) OR instr(reasoning, ?)
            OR instr(agent_context, ?) OR instr(agent_context, '\'))`
		whereArgs = append(whereArgs, marker, marker, marker)

		// The service only supplies ASCII identifiers without glob operators.
		// Match the whole key, including at the edges of individual fields.
		// Normalize tab/CR/LF to spaces before collapsing ". " so multiline
		// references like "Fix #42.\nFollow-up" match Postgres regex parity.
		where += ` AND replace(replace(replace(replace(upper(' ' || outcome || ' ' || coalesce(reasoning,'') || ' ' ||
            CASE WHEN json_valid(agent_context) THEN
                CASE WHEN json_type(agent_context,'$.client.task') = 'text' THEN json_extract(agent_context,'$.client.task') ELSE '' END || ' ' ||
                CASE WHEN json_type(agent_context,'$.task') = 'text' THEN json_extract(agent_context,'$.task') ELSE '' END || ' ' ||
                CASE WHEN json_type(agent_context,'$.client.git_branch') = 'text' THEN json_extract(agent_context,'$.client.git_branch') ELSE '' END || ' ' ||
                CASE WHEN json_type(agent_context,'$.server.git_branch') = 'text' THEN json_extract(agent_context,'$.server.git_branch') ELSE '' END || ' ' ||
                CASE WHEN json_type(agent_context,'$.git_branch') = 'text' THEN json_extract(agent_context,'$.git_branch') ELSE '' END
            ELSE '' END || ' '), char(13), ' '), char(10), ' '), char(9), ' '), '. ', ' ') GLOB ?`
		pattern := "*[^A-Z0-9]" + req.TaskReference + "[^A-Z0-9]*"
		if strings.HasPrefix(req.TaskReference, "#") {
			// Exclude repo#42, ##42 and numeric suffixes such as #42.1.
			pattern = "*[ \t\r\n(]" + req.TaskReference + "[ \t\r\n),:?!;]*"
		}
		whereArgs = append(whereArgs, pattern)
	}
	if req.TaskTitle != "" {
		// Match nested and legacy task names by rowid. UNION prevents
		// duplicates when an old client wrote both fields.
		from = `(
    SELECT rowid AS task_id FROM decisions WHERE org_id=? AND valid_to IS NULL
      AND CASE WHEN json_valid(agent_context) THEN json_type(agent_context,'$.client.task')='text' END
      AND json_extract(agent_context,'$.client.task')=?
    UNION
    SELECT rowid FROM decisions WHERE org_id=? AND valid_to IS NULL
      AND CASE WHEN json_valid(agent_context) THEN json_type(agent_context,'$.task')='text' END
      AND json_extract(agent_context,'$.task')=?
    ) AS tasks CROSS JOIN ` + from
		where += " AND decisions.rowid=tasks.task_id"
		whereArgs = append([]any{uuidStr(orgID), req.TaskTitle, uuidStr(orgID), req.TaskTitle}, whereArgs...)
	}
	if withBinding || req.EvidencePath != "" || req.TaskReference != "" || req.TaskTitle != "" {
		where += " AND outcome <> ?"
		whereArgs = append(whereArgs, model.ErasedSentinel)
	}

	limit := req.Limit
	if limit <= 0 {
		limit = 20
	}
	offset := req.Offset
	if offset < 0 {
		offset = 0
	}

	// Count and sort keys before fetching the text of the requested page.
	// The outer ORDER BY also handles tied timestamps deterministically.
	//nolint:gosec // G201: SQL fragments are fixed or allowlisted. Filter values are bound.
	q := fmt.Sprintf(`SELECT %s, b.total%s FROM (
		SELECT decisions.rowid AS rid, %s AS total%s FROM %s %s
		ORDER BY %s LIMIT ? OFFSET ?
	) b CROSS JOIN decisions ON decisions.rowid = b.rid AND decisions.org_id = ?
	ORDER BY %s`, decisionCols, bindingCols, totalExpr, bindingCols, from, where, order, order)
	args := append(append([]any(nil), whereArgs...), limit, offset, uuidStr(orgID))

	rows, err := l.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("sqlite: query decisions: %w", err)
	}

	decisions, total, err := scanDecisionRowsWithTotal(rows, withBinding)
	_ = rows.Close()
	if err != nil {
		return nil, 0, err
	}

	// COUNT(*) OVER() returns no rows (so total == 0) when offset >= total.
	// Run a lightweight fallback COUNT(*) only for empty non-zero-offset pages.
	if !req.SkipTotal && len(decisions) == 0 && offset > 0 {
		countQ := "SELECT COUNT(*) FROM " + from + " " + where
		if err := l.db.QueryRowContext(ctx, countQ, whereArgs...).Scan(&total); err != nil {
			return nil, 0, fmt.Errorf("sqlite: count decisions fallback: %w", err)
		}
	}

	// Load alternatives and evidence if requested.
	if len(decisions) > 0 {
		include := make(map[string]bool, len(req.Include))
		for _, inc := range req.Include {
			include[inc] = true
		}
		if include["alternatives"] || include["all"] {
			if err := l.loadAlternatives(ctx, orgID, decisions); err != nil {
				return nil, 0, err
			}
		}
		if include["evidence"] || include["all"] {
			if err := l.loadEvidence(ctx, orgID, decisions); err != nil {
				return nil, 0, err
			}
		}
	}

	return decisions, total, nil
}

// QueryDecisionsTemporal returns decisions as they were at a specific point in time.
func (l *LiteDB) QueryDecisionsTemporal(ctx context.Context, orgID uuid.UUID, req model.TemporalQueryRequest) ([]model.Decision, error) {
	where, args := buildDecisionWhere(orgID, req.Filters, nil, false)

	// Add temporal conditions: transaction_time <= asOf AND valid_from <= asOf AND (valid_to IS NULL OR valid_to > asOf).
	asOfStr := timeStr(req.AsOf)
	where += " AND " + storage.SQLiteTime("transaction_time") + " <= rtrim(?,'Z') AND " + storage.SQLiteTime("valid_from") + " <= rtrim(?,'Z')" +
		" AND (valid_to IS NULL OR " + storage.SQLiteTime("valid_to") + " > rtrim(?,'Z'))"
	args = append(args, asOfStr, asOfStr, asOfStr)

	limit := req.Limit
	if limit <= 0 {
		limit = 20
	}

	q := fmt.Sprintf("SELECT %s FROM decisions %s ORDER BY "+storage.SQLiteTime("valid_from")+" DESC, id LIMIT ?", //nolint:gosec // G201
		decisionCols, where)
	args = append(args, limit)

	rows, err := l.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlite: query decisions temporal: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	return scanDecisionRows(rows)
}

// PrecedentExists checks visibility without excluding historical decisions.
func (l *LiteDB) PrecedentExists(ctx context.Context, orgID, id uuid.UUID, granted map[string]bool) (bool, error) {
	var owner string
	err := l.db.QueryRowContext(ctx,
		`SELECT agent_id FROM decisions WHERE org_id = ? AND id = ? AND outcome <> ?`,
		uuidStr(orgID), uuidStr(id), model.ErasedSentinel).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return granted == nil || granted[owner], nil
}

// GetDecisionsByIDs returns decisions by their IDs.
func (l *LiteDB) GetDecisionsByIDs(ctx context.Context, orgID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]model.Decision, error) {
	if len(ids) == 0 {
		return map[uuid.UUID]model.Decision{}, nil
	}
	idsJSON := uuidSliceToJSON(ids)
	q := fmt.Sprintf(
		`SELECT %s FROM decisions
		 WHERE org_id = ? AND id IN (SELECT value FROM json_each(?)) AND valid_to IS NULL`,
		decisionCols,
	)
	rows, err := l.db.QueryContext(ctx, q, uuidStr(orgID), idsJSON)
	if err != nil {
		return nil, fmt.Errorf("sqlite: get decisions by ids: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	decisions, err := scanDecisionRows(rows)
	if err != nil {
		return nil, err
	}

	result := make(map[uuid.UUID]model.Decision, len(decisions))
	for _, d := range decisions {
		result[d.ID] = d
	}
	return result, nil
}

// GetDecisionsByAgent returns paginated decisions for an agent.
func (l *LiteDB) GetDecisionsByAgent(ctx context.Context, orgID uuid.UUID, agentID string, limit, offset int, from, to *time.Time) ([]model.Decision, int, error) {
	filters := model.QueryFilters{
		AgentIDs: []string{agentID},
	}
	if from != nil || to != nil {
		filters.TimeRange = &model.TimeRange{From: from, To: to}
	}
	req := model.QueryRequest{
		Filters: filters,
		Limit:   limit,
		Offset:  offset,
	}
	return l.QueryDecisions(ctx, orgID, req)
}

// GetDecisionForScoring returns a single decision with embedding fields for conflict scoring.
func (l *LiteDB) GetDecisionForScoring(ctx context.Context, id, orgID uuid.UUID) (model.Decision, error) {
	row := l.db.QueryRowContext(ctx,
		`SELECT id, run_id, agent_id, org_id, decision_type, outcome, confidence, reasoning,
		        valid_from, embedding, outcome_embedding, session_id, agent_context, project, transaction_time,
		        precedent_ref, supersedes_id
		 FROM decisions WHERE id = ? AND org_id = ? AND valid_to IS NULL`,
		uuidStr(id), uuidStr(orgID),
	)

	var (
		d             model.Decision
		idStr         string
		runIDStr      string
		orgIDStr      string
		validFromStr  string
		embBlob       []byte
		outEmbBlob    []byte
		sessionIDStr  sql.NullString
		agentCtxJSON  sql.NullString
		project       sql.NullString
		txTimeStr     string
		precedentStr  sql.NullString
		supersedesStr sql.NullString
	)
	var confidence float64
	err := row.Scan(&idStr, &runIDStr, &d.AgentID, &orgIDStr, &d.DecisionType,
		&d.Outcome, &confidence, &d.Reasoning,
		&validFromStr, &embBlob, &outEmbBlob,
		&sessionIDStr, &agentCtxJSON, &project, &txTimeStr,
		&precedentStr, &supersedesStr)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Decision{}, storage.ErrNotFound
		}
		return model.Decision{}, fmt.Errorf("sqlite: get decision for scoring: %w", err)
	}

	d.Confidence = float32(confidence)
	d.ID = parseUUID(idStr)
	d.RunID = parseUUID(runIDStr)
	d.OrgID = parseUUID(orgIDStr)
	d.ValidFrom = parseTime(validFromStr)
	d.TransactionTime = parseTime(txTimeStr)
	d.Embedding = blobToVector(embBlob)
	d.OutcomeEmbedding = blobToVector(outEmbBlob)
	d.SessionID = parseNullUUID(sessionIDStr)
	if agentCtxJSON.Valid {
		d.AgentContext = map[string]any{}
		_ = scanJSON(agentCtxJSON, &d.AgentContext)
	}
	if project.Valid {
		d.Project = &project.String
	}
	d.PrecedentRef = parseNullUUID(precedentStr)
	d.SupersedesID = parseNullUUID(supersedesStr)
	return d, nil
}

// ---- Search ----

// SearchDecisionsByText performs FTS5 full-text search over decisions.
func (l *LiteDB) SearchDecisionsByText(ctx context.Context, orgID uuid.UUID, query string, filters model.QueryFilters, limit int) ([]model.SearchResult, error) {
	if limit <= 0 {
		limit = 20
	}

	// A trailing question mark is prose, not FTS5 syntax. Sending it to
	// MATCH forces a literal LIKE search and loses non-adjacent terms.
	raw := strings.TrimSpace(query)
	query = strings.TrimSpace(strings.TrimRight(raw, "?？"))
	if query == "" {
		return []model.SearchResult{}, nil
	}

	match, exact := questionKeywords(query, raw != query)
	// For ordinary prose prefer the original results, retrying only on a
	// miss. For identifiers and numbers in questions apply literal checks
	// immediately. Both MATCH and LIKE can mistake a different value for a hit.
	if len(exact) == 0 {
		rows, err := l.queryDecisionMatches(ctx, orgID, query, filters, limit, nil)
		var results []model.SearchResult
		if err != nil {
			// Malformed FTS expressions can still be literal identifiers.
			results, err = l.searchDecisionsByLike(ctx, orgID, query, filters, limit)
		} else {
			results, err = scanSearchResults(rows, true)
		}
		if err != nil || len(results) > 0 || match == "" {
			return results, err
		}
	}

	rows, err := l.queryDecisionMatches(ctx, orgID, match, filters, limit, exact)
	if err != nil {
		return nil, fmt.Errorf("sqlite: question keyword search: %w", err)
	}
	return scanSearchResults(rows, true)
}

var (
	questionOpening = regexp.MustCompile(`(?i)^what (?:did we decide|(?:is|was) (?:the|our) (?:decision|policy)) (?:about|on|for) (?:the )?`)
	questionWord    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*([._-][A-Za-z0-9]+)*$`)
	questionNumber  = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]+)?|\.[0-9]+)(?:[A-Za-z]+|%)?$`)
)

// questionKeywords strips only a recognized question opening. Preserve every
// remaining term, including negation. Leave operators and complex expressions
// to the original search. Each quoted token must pass a strict allowlist.
func questionKeywords(query string, hasQuestionMark bool) (string, []string) {
	if len(query) > 512 {
		return "", nil
	}
	query = strings.Join(strings.Fields(query), " ")
	keywords := questionOpening.ReplaceAllString(query, "")
	if keywords == query && !hasQuestionMark {
		return "", nil
	}
	terms := strings.Fields(keywords)
	if len(terms) == 0 || len(terms) > 8 {
		return "", nil
	}
	var exact []string
	hasTopic := false
	for i, term := range terms {
		term = strings.TrimSuffix(term, ",")
		if len(term) >= 2 && term[0] == '`' && term[len(term)-1] == '`' {
			term = term[1 : len(term)-1]
		}
		switch term {
		case "AND", "OR", "NOT", "NEAR":
			return "", nil
		}
		number := questionNumber.MatchString(term)
		if !number && !questionWord.MatchString(term) {
			return "", nil
		}
		if !number && len(term) >= 3 {
			hasTopic = true
		}
		if number || strings.ContainsAny(term, "._-") {
			exact = append(exact, strings.ToLower(term))
		}
		terms[i] = `"` + term + `"`
	}
	if !hasTopic || (keywords == query && len(exact) == 0 && !strings.ContainsAny(query, ",`")) {
		return "", nil
	}
	return strings.Join(terms, " AND "), exact
}

// Qualify the decision columns because FTS5 shares the text field names.
const searchDecisionCols = `d.id, d.run_id, d.agent_id, d.org_id, d.decision_type, d.outcome,
		        d.confidence, d.reasoning, d.metadata, d.completeness_score,
		        d.outcome_score, d.precedent_ref, d.precedent_reason, d.supersedes_id, d.content_hash,
		        d.valid_from, d.valid_to, d.transaction_time, d.created_at,
		        d.session_id, d.agent_context, d.api_key_id, d.tool, d.model, d.project`

// Keep the existing FTS5 rank at neutral (no review or partial credit).
// Normalize the PostgreSQL text weight by its midpoint. The indexed EXISTS
// avoids running a window per hit on the common unassessed path. A correction
// in the same second wins by rowid, as in assessmentSummaries.
const textFeedbackWeight = `CASE WHEN d.outcome <> '` + model.ErasedSentinel + `' AND EXISTS (
	SELECT 1 FROM decision_assessments a
	WHERE a.org_id = d.org_id AND a.decision_id = d.id AND a.source = 'manual'
) THEN (0.5 + 0.3 * (
	SELECT AVG(CASE outcome WHEN 'correct' THEN 1.0 WHEN 'incorrect' THEN 0.0 ELSE 0.5 END)
	FROM (
		SELECT a.outcome, ROW_NUMBER() OVER (
			PARTITION BY a.assessor_agent_id ORDER BY ` + storage.SQLiteAssessmentOrder + `
		) AS rn
		FROM decision_assessments a
		WHERE a.org_id = d.org_id AND a.decision_id = d.id AND a.source = 'manual'
	) latest WHERE rn = 1
)) / 0.65 ELSE 1.0 END`

func (l *LiteDB) queryDecisionMatches(ctx context.Context, orgID uuid.UUID, query string, filters model.QueryFilters, limit int, exact []string) (*sql.Rows, error) {
	filterWhere, filterArgs := buildDecisionFilterWhere("d", filters)
	// FTS5 drops punctuation. Check identifiers and numbers literally before
	// LIMIT so cache.ttl cannot match cache_ttl and -1 cannot match 1 or -1.5.
	// Pad field edges and ignore a sentence-ending period. Require a
	// known boundary so even a Unicode minus sign cannot disappear.
	const boundary = "[ \t\r\n:;,=(){}\"'`]"
	for _, term := range exact {
		filterWhere += ` AND lower(replace(' ' || d.outcome || ' ' || COALESCE(d.reasoning,'')
			|| ' ' || d.decision_type || ' ', '. ', ' ')) GLOB ?`
		filterArgs = append(filterArgs, "*"+boundary+term+boundary+"*")
	}

	// Keep FTS5 as the outer loop. When a project or owner has an
	// index, SQLite can otherwise run MATCH once per decision. Fetch the
	// matching rowids first and enforce every scope predicate before LIMIT.
	q := fmt.Sprintf( //nolint:gosec // G201
		`SELECT `+searchDecisionCols+`,
		        -rank * `+textFeedbackWeight+` AS relevance
		 FROM decisions_fts f
		 CROSS JOIN decisions d ON d.rowid = f.rowid
		 WHERE decisions_fts MATCH ?
		   AND d.org_id = ? AND d.valid_to IS NULL
		   %s
		 ORDER BY relevance DESC, `+storage.SQLiteDecisionOrder+`
		 LIMIT ?`,
		filterWhere,
	)

	args := []any{query, uuidStr(orgID)}
	args = append(args, filterArgs...)
	args = append(args, limit)

	return l.db.QueryContext(ctx, q, args...)
}

func scanSearchResults(rows *sql.Rows, fullText bool) ([]model.SearchResult, error) {
	defer rows.Close() //nolint:errcheck

	results := make([]model.SearchResult, 0)
	for rows.Next() {
		var d model.Decision
		var relevance float32
		if err := scanDecision(rows, &d, &relevance); err != nil {
			return nil, err
		}
		results = append(results, model.SearchResult{
			Decision:        d,
			SimilarityScore: relevance,
			FullTextMatch:   fullText,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: search rows: %w", err)
	}
	return results, nil
}

// searchDecisionsByLike is a fallback when FTS5 MATCH fails (e.g. bad query syntax).
func (l *LiteDB) searchDecisionsByLike(ctx context.Context, orgID uuid.UUID, query string, filters model.QueryFilters, limit int) ([]model.SearchResult, error) {
	// User input is literal here. In particular, "%" must not match every decision.
	// Every literal match still scores 1.0. Feedback orders those matches
	// before applying the recency tie-breaker and result limit.
	literal := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(query)
	pattern := "%" + literal + "%"
	filterWhere, filterArgs := buildDecisionFilterWhere("d", filters)

	q := fmt.Sprintf( //nolint:gosec // G201
		`SELECT `+searchDecisionCols+`,
		        1.0 AS relevance
		 FROM decisions d
		 WHERE d.org_id = ? AND d.valid_to IS NULL
		   AND (d.outcome LIKE ? ESCAPE '!' OR COALESCE(d.reasoning, '') LIKE ? ESCAPE '!' OR d.decision_type LIKE ? ESCAPE '!')
		   %s
		 ORDER BY `+textFeedbackWeight+` DESC, `+storage.SQLiteDecisionOrder+`
		 LIMIT ?`,
		filterWhere,
	)

	args := []any{uuidStr(orgID), pattern, pattern, pattern}
	args = append(args, filterArgs...)
	args = append(args, limit)

	rows, err := l.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlite: like search: %w", err)
	}
	return scanSearchResults(rows, false)
}

// ---- WHERE clause builder ----

// buildDecisionWhere builds a WHERE clause for the decisions table (no alias).
func buildDecisionWhere(orgID uuid.UUID, f model.QueryFilters, traceID *string, currentOnly bool) (string, []any) {
	var conds []string
	var args []any

	conds = append(conds, "org_id = ?")
	args = append(args, uuidStr(orgID))

	if currentOnly {
		conds = append(conds, "valid_to IS NULL")
	}

	filters, values := decisionFilters("", f)
	conds = append(conds, filters...)
	args = append(args, values...)
	if traceID != nil {
		conds = append(conds, "run_id IN (SELECT id FROM agent_runs WHERE trace_id = ? AND org_id = ?)")
		args = append(args, *traceID, uuidStr(orgID))
	}

	return "WHERE " + strings.Join(conds, " AND "), args
}

// confidenceLowerBound returns the smallest SQLite REAL that rounds to
// the requested float32 or above. A decimal export can store 0.8 just
// below float64(float32(0.8)). A fixed tolerance would also admit lower
// scores. The exact midpoint belongs to the even float32.
func confidenceLowerBound(minimum float32) float64 {
	if minimum <= 0 {
		return float64(minimum)
	}
	previous := math.Nextafter32(minimum, 0)
	mid := (float64(previous) + float64(minimum)) / 2
	if float32(mid) < minimum {
		return math.Nextafter(mid, float64(minimum))
	}
	return mid
}

// decisionFilters is shared by structured lookups, FTS and literal search.
// A constant prefix qualifies columns in searches joined to FTS.
func decisionFilters(prefix string, f model.QueryFilters) ([]string, []any) {
	var conds []string
	var args []any

	if len(f.AgentIDs) > 0 {
		conds = append(conds, prefix+"agent_id IN ("+placeholders(len(f.AgentIDs))+")")
		for _, id := range f.AgentIDs {
			args = append(args, id)
		}
	}
	if f.RunID != nil {
		conds = append(conds, prefix+"run_id = ?")
		args = append(args, uuidStr(*f.RunID))
	}
	if f.DecisionType != nil {
		conds = append(conds, prefix+"decision_type = ?")
		args = append(args, *f.DecisionType)
	}
	if f.ConfidenceMin != nil {
		conds = append(conds, prefix+"confidence >= ?")
		args = append(args, confidenceLowerBound(*f.ConfidenceMin))
	}
	if f.Outcome != nil {
		conds = append(conds, prefix+"outcome = ?")
		args = append(args, *f.Outcome)
	}
	if f.SessionID != nil {
		conds = append(conds, prefix+"session_id = ?")
		args = append(args, uuidStr(*f.SessionID))
	}
	if f.Tool != nil {
		conds = append(conds, prefix+"tool = ?")
		args = append(args, *f.Tool)
	}
	if f.Model != nil {
		conds = append(conds, prefix+"model = ?")
		args = append(args, *f.Model)
	}
	if f.Project != nil {
		conds = append(conds, prefix+"project = ?")
		args = append(args, *f.Project)
	}
	if f.TimeRange != nil {
		if f.TimeRange.From != nil {
			conds = append(conds, storage.SQLiteTime(prefix+"valid_from")+" >= rtrim(?,'Z')")
			args = append(args, timeStr(*f.TimeRange.From))
		}
		if f.TimeRange.To != nil {
			conds = append(conds, storage.SQLiteTime(prefix+"valid_from")+" <= rtrim(?,'Z')")
			args = append(args, timeStr(*f.TimeRange.To))
		}
	}
	return conds, args
}

// The base search query applies org_id and valid_to.
func buildDecisionFilterWhere(alias string, f model.QueryFilters) (string, []any) {
	conds, args := decisionFilters(alias+".", f)
	if len(conds) == 0 {
		return "", nil
	}
	return "AND " + strings.Join(conds, " AND "), args
}

// sanitizeOrderCol restricts order columns to known-safe values.
func sanitizeOrderCol(col string) string {
	col = strings.ToLower(col)
	switch col {
	case "valid_from", "created_at", "confidence", "completeness_score", "outcome_score", "decision_type":
		return col
	default:
		return "valid_from"
	}
}

// ---- Row scanning ----

// scanDecisionRows scans multiple decision rows (25 columns matching decisionCols).
func scanDecisionRows(rows *sql.Rows) ([]model.Decision, error) {
	decisions := make([]model.Decision, 0)
	for rows.Next() {
		var d model.Decision
		if err := scanDecision(rows, &d); err != nil {
			return nil, err
		}
		decisions = append(decisions, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: decision rows: %w", err)
	}
	return decisions, nil
}

// scanDecisionRowsWithTotal reads the decision columns followed by the total
// and, for exact binding checks only, a single declared binding.
func scanDecisionRowsWithTotal(rows *sql.Rows, withBinding bool) ([]model.Decision, int, error) {
	decisions := make([]model.Decision, 0)
	var total int
	for rows.Next() {
		var d model.Decision
		extra := []any{&total}
		if withBinding {
			extra = storage.AppendDeclaredBindingDest(extra, &d)
		}
		if err := scanDecision(rows, &d, extra...); err != nil {
			return nil, 0, err
		}
		decisions = append(decisions, d)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("sqlite: decision rows: %w", err)
	}
	return decisions, total, nil
}

// scanDecision decodes the same 25 columns for search and structured reads.
// The optional trailing columns contain a rank, total or declared binding.
func scanDecision(row *sql.Rows, d *model.Decision, extra ...any) error {
	var (
		idStr        string
		runIDStr     string
		orgIDStr     string
		metaJSON     sql.NullString
		precedent    sql.NullString
		supersedes   sql.NullString
		hash         sql.NullString
		validFromStr string
		validToStr   sql.NullString
		txTimeStr    string
		createdStr   string
		sessionStr   sql.NullString
		ctxJSON      sql.NullString
		apiKeyStr    sql.NullString
		tool         sql.NullString
		modelStr     sql.NullString
		project      sql.NullString
	)
	// Scan as REAL first. database/sql converts directly to float32 via
	// decimal text, which can round exact midpoints in the wrong direction.
	var confidence float64
	dest := []any{&idStr, &runIDStr, &d.AgentID, &orgIDStr, &d.DecisionType,
		&d.Outcome, &confidence, &d.Reasoning, &metaJSON, &d.CompletenessScore,
		&d.OutcomeScore, &precedent, &d.PrecedentReason, &supersedes, &hash,
		&validFromStr, &validToStr, &txTimeStr, &createdStr,
		&sessionStr, &ctxJSON, &apiKeyStr, &tool, &modelStr, &project}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return fmt.Errorf("sqlite: scan decision: %w", err)
	}

	d.Confidence = float32(confidence)
	d.ID = parseUUID(idStr)
	d.RunID = parseUUID(runIDStr)
	d.OrgID = parseUUID(orgIDStr)
	d.PrecedentRef = parseNullUUID(precedent)
	d.SupersedesID = parseNullUUID(supersedes)
	d.ContentHash = hash.String
	d.ValidFrom = parseTime(validFromStr)
	d.ValidTo = parseNullTime(validToStr)
	d.TransactionTime = parseTime(txTimeStr)
	d.CreatedAt = parseTime(createdStr)
	d.SessionID = parseNullUUID(sessionStr)
	d.APIKeyID = parseNullUUID(apiKeyStr)
	d.Metadata = map[string]any{}
	_ = scanJSON(metaJSON, &d.Metadata)
	d.AgentContext = map[string]any{}
	_ = scanJSON(ctxJSON, &d.AgentContext)
	if tool.Valid {
		d.Tool = &tool.String
	}
	if modelStr.Valid {
		d.Model = &modelStr.String
	}
	if project.Valid {
		d.Project = &project.String
	}
	return nil
}

// ---- Batch loaders for alternatives and evidence ----

func (l *LiteDB) loadAlternatives(ctx context.Context, orgID uuid.UUID, decisions []model.Decision) error {
	args := make([]any, 0, len(decisions)+1)
	args = append(args, uuidStr(orgID))
	for _, d := range decisions {
		args = append(args, uuidStr(d.ID))
	}
	q := fmt.Sprintf( //nolint:gosec // G201
		`SELECT a.id, a.decision_id, a.label, a.rejection_reason, a.metadata, a.created_at
		 FROM alternatives a
		 JOIN decisions d ON d.id = a.decision_id AND d.org_id = ?
		 WHERE a.decision_id IN (%s)`,
		placeholders(len(decisions)),
	)
	rows, err := l.db.QueryContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("sqlite: load alternatives: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	byDecision := make(map[uuid.UUID][]model.Alternative)
	for rows.Next() {
		var (
			a          model.Alternative
			idStr      string
			decIDStr   string
			metaJSON   sql.NullString
			createdStr string
		)
		if err := rows.Scan(&idStr, &decIDStr, &a.Label,
			&a.RejectionReason, &metaJSON, &createdStr); err != nil {
			return fmt.Errorf("sqlite: scan alternative: %w", err)
		}
		a.ID = parseUUID(idStr)
		a.DecisionID = parseUUID(decIDStr)
		a.Metadata = map[string]any{}
		_ = scanJSON(metaJSON, &a.Metadata)
		a.CreatedAt = parseTime(createdStr)
		byDecision[a.DecisionID] = append(byDecision[a.DecisionID], a)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("sqlite: alternatives rows: %w", err)
	}

	for i := range decisions {
		if alts, ok := byDecision[decisions[i].ID]; ok {
			decisions[i].Alternatives = alts
		}
	}
	return nil
}

func (l *LiteDB) loadEvidence(ctx context.Context, orgID uuid.UUID, decisions []model.Decision) error {
	ids := make([]any, len(decisions))
	for i, d := range decisions {
		ids[i] = uuidStr(d.ID)
	}
	q := fmt.Sprintf( //nolint:gosec // G201
		`SELECT id, decision_id, org_id, source_type, source_uri, content,
		        relevance_score, metadata, created_at
		 FROM evidence WHERE decision_id IN (%s) AND org_id = ?`,
		placeholders(len(ids)),
	)
	args := make([]any, len(ids)+1)
	copy(args, ids)
	args[len(ids)] = uuidStr(orgID)
	rows, err := l.db.QueryContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("sqlite: load evidence: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	byDecision := make(map[uuid.UUID][]model.Evidence)
	for rows.Next() {
		var (
			e          model.Evidence
			idStr      string
			decIDStr   string
			orgIDStr   string
			sourceType string
			metaJSON   sql.NullString
			createdStr string
		)
		if err := rows.Scan(&idStr, &decIDStr, &orgIDStr, &sourceType,
			&e.SourceURI, &e.Content, &e.RelevanceScore, &metaJSON, &createdStr); err != nil {
			return fmt.Errorf("sqlite: scan evidence: %w", err)
		}
		e.ID = parseUUID(idStr)
		e.DecisionID = parseUUID(decIDStr)
		e.OrgID = parseUUID(orgIDStr)
		e.SourceType = model.SourceType(sourceType)
		e.Metadata = map[string]any{}
		_ = scanJSON(metaJSON, &e.Metadata)
		e.CreatedAt = parseTime(createdStr)
		byDecision[e.DecisionID] = append(byDecision[e.DecisionID], e)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("sqlite: evidence rows: %w", err)
	}

	for i := range decisions {
		if evs, ok := byDecision[decisions[i].ID]; ok {
			decisions[i].Evidence = evs
		}
	}
	return nil
}

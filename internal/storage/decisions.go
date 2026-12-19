//go:build !lite

package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ashita-ai/akashi/internal/integrity"
	"github.com/ashita-ai/akashi/internal/model"
)

// decisionCols is the SELECT column list for the standard 25-column decision query.
// Every function that scans into model.Decision via scanOneDecision must SELECT
// exactly these columns in this order.
const decisionCols = `id, run_id, agent_id, org_id, decision_type, outcome, confidence, reasoning,
	metadata, completeness_score, outcome_score, precedent_ref, precedent_reason, supersedes_id, content_hash,
	valid_from, valid_to, transaction_time, created_at, session_id, agent_context, api_key_id, tool, model, project`

// pgxRowScanner is satisfied by both pgx.Row (single-row) and pgx.Rows (multi-row).
type pgxRowScanner interface {
	Scan(dest ...any) error
}

// decisionDest matches decisionCols, before optional rank or count columns.
func decisionDest(d *model.Decision) []any {
	return []any{
		&d.ID, &d.RunID, &d.AgentID, &d.OrgID, &d.DecisionType, &d.Outcome, &d.Confidence,
		&d.Reasoning, &d.Metadata, &d.CompletenessScore, &d.OutcomeScore, &d.PrecedentRef,
		&d.PrecedentReason, &d.SupersedesID, &d.ContentHash,
		&d.ValidFrom, &d.ValidTo, &d.TransactionTime, &d.CreatedAt,
		&d.SessionID, &d.AgentContext, &d.APIKeyID,
		&d.Tool, &d.Model, &d.Project,
	}
}

// scanOneDecision scans the 25-column decisionCols from a single row.
func scanOneDecision(row pgxRowScanner) (model.Decision, error) {
	var d model.Decision
	if err := row.Scan(decisionDest(&d)...); err != nil {
		return model.Decision{}, fmt.Errorf("storage: scan decision: %w", err)
	}
	return d, nil
}

// queueSearchOutbox inserts or resets a search outbox entry for a decision.
// operation must be "upsert" or "delete".
func queueSearchOutbox(ctx context.Context, exec pgxExecer, decisionID, orgID uuid.UUID, operation string) error {
	_, err := exec.Exec(ctx,
		`INSERT INTO search_outbox (decision_id, org_id, operation)
		 VALUES ($1, $2, $3)
		 ON CONFLICT (decision_id, operation) DO UPDATE SET created_at = now(), attempts = 0, locked_until = NULL`,
		decisionID, orgID, operation)
	return err
}

// Replace both pending operations, allocating a fresh work ID so a worker
// acknowledging a previously leased operation cannot delete the new intent.
// A worker may already have sent a request to Qdrant. Respect its 60-second
// lease before publishing the inverse operation, ignoring longer retry delays.
func replaceSearchOutboxIntent(ctx context.Context, tx pgx.Tx, id, org uuid.UUID, op string) error {
	_, err := tx.Exec(ctx, `
		WITH replaced AS (
			DELETE FROM search_outbox WHERE org_id=$1 AND decision_id=$2
			RETURNING locked_until
		)
		INSERT INTO search_outbox(org_id,decision_id,operation,locked_until)
		SELECT d.org_id,d.id,$3,(SELECT least(max(locked_until),now()+interval '60 seconds')
			FROM replaced HAVING max(locked_until)>now())
		FROM decisions d WHERE d.org_id=$1 AND d.id=$2
		  AND ($3='delete' OR (d.valid_to IS NULL AND d.embedding IS NOT NULL))`, org, id, op)
	return err
}

// CreateDecision inserts a decision and queues a search outbox entry if the
// decision has an embedding. Both writes happen atomically in a single transaction.
//
// WARNING: This function does NOT insert a mutation audit entry. It exists for
// test/eval use only (conflicts/eval.go). Production traces MUST use
// CreateTraceTx, which atomically records the audit trail.
// Do not call this from handler or service code.
func (db *DB) CreateDecision(ctx context.Context, d model.Decision) (model.Decision, error) {
	if d.ID == uuid.Nil {
		d.ID = uuid.New()
	}
	now := time.Now().UTC()
	if d.ValidFrom.IsZero() {
		d.ValidFrom = now
	}
	if d.TransactionTime.IsZero() {
		d.TransactionTime = now
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = now
	}
	if d.Metadata == nil {
		d.Metadata = map[string]any{}
	}
	if d.AgentContext == nil {
		d.AgentContext = map[string]any{}
	}

	d.ContentHash = integrity.ComputeContentHash(d.ID, d.DecisionType, d.Outcome, d.Confidence, d.Reasoning, d.ValidFrom)

	err := db.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`INSERT INTO decisions (id, run_id, agent_id, org_id, decision_type, outcome, confidence,
			 reasoning, embedding, outcome_embedding, metadata, completeness_score, outcome_score, precedent_ref, precedent_reason, supersedes_id, content_hash,
			 valid_from, valid_to, transaction_time, created_at, session_id, agent_context, api_key_id)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24)`,
			d.ID, d.RunID, d.AgentID, d.OrgID, d.DecisionType, d.Outcome, d.Confidence,
			d.Reasoning, d.Embedding, d.OutcomeEmbedding, d.Metadata, d.CompletenessScore, d.OutcomeScore, d.PrecedentRef,
			d.PrecedentReason, d.SupersedesID, d.ContentHash,
			d.ValidFrom, d.ValidTo, d.TransactionTime, d.CreatedAt,
			d.SessionID, d.AgentContext, d.APIKeyID,
		)
		if err != nil {
			return fmt.Errorf("storage: create decision: %w", err)
		}

		// Queue search index update inside the same transaction.
		// Always queue regardless of embedding status — the outbox worker will
		// generate embeddings asynchronously if needed. Without this, decisions
		// created without an embedding (e.g. via the REST API) are permanently
		// invisible to search.
		if err := queueSearchOutbox(ctx, tx, d.ID, d.OrgID, "upsert"); err != nil {
			return fmt.Errorf("storage: queue search outbox in create decision: %w", err)
		}
		return nil
	})
	if err != nil {
		return model.Decision{}, err
	}
	return d, nil
}

// GetDecisionOpts controls GetDecision behavior.
type GetDecisionOpts struct {
	IncludeAlts     bool // Load alternatives.
	IncludeEvidence bool // Load evidence.
	CurrentOnly     bool // If true, return only if the decision has not been superseded (valid_to IS NULL).
}

// GetDecision retrieves a decision by ID with configurable includes and filtering.
func (db *DB) GetDecision(ctx context.Context, orgID, id uuid.UUID, opts GetDecisionOpts) (model.Decision, error) {
	query := `SELECT ` + decisionCols + ` FROM decisions WHERE id = $1 AND org_id = $2`
	if opts.CurrentOnly {
		query += ` AND valid_to IS NULL`
	}

	d, err := scanOneDecision(db.pool.QueryRow(ctx, query, id, orgID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return model.Decision{}, fmt.Errorf("storage: decision %s: %w", id, ErrNotFound)
		}
		return model.Decision{}, fmt.Errorf("storage: get decision: %w", err)
	}

	if opts.IncludeAlts {
		alts, err := db.GetAlternativesByDecision(ctx, id, orgID)
		if err != nil {
			return model.Decision{}, err
		}
		d.Alternatives = alts
	}

	if opts.IncludeEvidence {
		ev, err := db.GetEvidenceByDecision(ctx, id, orgID)
		if err != nil {
			return model.Decision{}, err
		}
		d.Evidence = ev
	}

	return d, nil
}

// ReviseDecision invalidates an existing decision by setting valid_to
// and creates a new decision with the revised data. When audit is non-nil,
// a mutation audit entry recording the revision is inserted in the same transaction.
func (db *DB) ReviseDecision(ctx context.Context, originalID uuid.UUID, revised model.Decision, audit *MutationAuditEntry) (model.Decision, error) {
	now := time.Now().UTC()

	// Prepare revised decision fields before entering the transaction.
	revised.ID = uuid.New()
	revised.ValidFrom = now
	revised.TransactionTime = now
	revised.CreatedAt = now
	revised.SupersedesID = &originalID
	if revised.Metadata == nil {
		revised.Metadata = map[string]any{}
	}
	revised.ContentHash = integrity.ComputeContentHash(revised.ID, revised.DecisionType, revised.Outcome, revised.Confidence, revised.Reasoning, revised.ValidFrom)
	if revised.AgentContext == nil {
		revised.AgentContext = map[string]any{}
	}

	err := db.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// Invalidate original decision, scoped by org_id for tenant isolation.
		tag, err := tx.Exec(ctx,
			`UPDATE decisions SET valid_to = $1 WHERE id = $2 AND org_id = $3 AND valid_to IS NULL`,
			now, originalID, revised.OrgID,
		)
		if err != nil {
			return fmt.Errorf("storage: invalidate decision: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("storage: original decision %s (or already revised): %w", originalID, ErrNotFound)
		}

		_, err = tx.Exec(ctx,
			`INSERT INTO decisions (id, run_id, agent_id, org_id, decision_type, outcome, confidence,
			 reasoning, embedding, outcome_embedding, metadata, completeness_score, outcome_score, precedent_ref, precedent_reason, supersedes_id, content_hash,
			 valid_from, valid_to, transaction_time, created_at, session_id, agent_context, api_key_id)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24)`,
			revised.ID, revised.RunID, revised.AgentID, revised.OrgID, revised.DecisionType, revised.Outcome,
			revised.Confidence, revised.Reasoning, revised.Embedding, revised.OutcomeEmbedding, revised.Metadata,
			revised.CompletenessScore, revised.OutcomeScore, revised.PrecedentRef, revised.PrecedentReason, revised.SupersedesID, revised.ContentHash,
			revised.ValidFrom, revised.ValidTo, revised.TransactionTime, revised.CreatedAt,
			revised.SessionID, revised.AgentContext, revised.APIKeyID,
		)
		if err != nil {
			return fmt.Errorf("storage: insert revised decision: %w", err)
		}
		if err := insertDecisionSupersedesRowsTx(ctx, tx, revised.OrgID, revised.ID, []uuid.UUID{originalID}, &originalID, "supersedes"); err != nil {
			return err
		}

		// Queue search index updates: delete the old decision, upsert the new one.
		if err := queueSearchOutbox(ctx, tx, originalID, revised.OrgID, "delete"); err != nil {
			return fmt.Errorf("storage: queue search outbox delete in revision: %w", err)
		}
		if err := queueSearchOutbox(ctx, tx, revised.ID, revised.OrgID, "upsert"); err != nil {
			return fmt.Errorf("storage: queue search outbox upsert in revision: %w", err)
		}

		// Auto-resolve open conflicts involving the superseded decision. The revised
		// decision replaces the old one, so stale conflicts should not persist.
		// If the revision still conflicts, the scorer will create a new conflict.
		autoResolved, err := AutoResolveSupersededConflictsTx(ctx, tx, revised.OrgID, originalID, revised.ID)
		if err != nil {
			return fmt.Errorf("storage: auto-resolve in revision tx: %w", err)
		}

		// Insert revision audit entry (same tx — atomic with the revision).
		if audit != nil {
			audit.Operation = "decision_revised"
			audit.ResourceType = "decision"
			audit.ResourceID = originalID.String()
			audit.BeforeData = map[string]any{"valid_to": nil}
			audit.AfterData = map[string]any{
				"superseded_by":           revised.ID.String(),
				"valid_to":                now,
				"conflicts_auto_resolved": autoResolved,
			}
			if err := InsertMutationAuditTx(ctx, tx, *audit); err != nil {
				return fmt.Errorf("storage: audit in revision tx: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return model.Decision{}, err
	}
	return revised, nil
}

// RetractDecision soft-deletes a decision by setting valid_to, recording a
// DecisionRetracted event, queuing a search index deletion, and inserting a
// mutation audit entry — all atomically in a single transaction.
func (db *DB) RetractDecision(ctx context.Context, orgID, decisionID uuid.UUID, reason, retractedBy string, audit *MutationAuditEntry) error {
	return db.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		now := time.Now().UTC()

		// Fetch and lock the decision's run_id and agent_id for the retraction event.
		var runID uuid.UUID
		var agentID string
		err := tx.QueryRow(ctx,
			`SELECT run_id, agent_id FROM decisions WHERE id = $1 AND org_id = $2 AND valid_to IS NULL FOR UPDATE`,
			decisionID, orgID,
		).Scan(&runID, &agentID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("storage: decision %s: %w", decisionID, ErrNotFound)
			}
			return fmt.Errorf("storage: fetch decision for retraction: %w", err)
		}

		// Soft-delete: set valid_to on the decision.
		tag, err := tx.Exec(ctx,
			`UPDATE decisions SET valid_to = $1 WHERE id = $2 AND org_id = $3 AND valid_to IS NULL`,
			now, decisionID, orgID,
		)
		if err != nil {
			return fmt.Errorf("storage: retract decision: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("storage: decision %s: %w", decisionID, ErrNotFound)
		}

		// Auto-resolve any open conflicts involving the retracted decision.
		if _, err := AutoResolveSupersededConflictsTx(ctx, tx, orgID, decisionID, uuid.Nil); err != nil {
			return fmt.Errorf("storage: auto-resolve conflicts in retraction: %w", err)
		}

		// Queue search index deletion.
		if err := queueSearchOutbox(ctx, tx, decisionID, orgID, "delete"); err != nil {
			return fmt.Errorf("storage: queue search outbox delete in retraction: %w", err)
		}

		// Insert DecisionRetracted event.
		payload := map[string]any{
			"decision_id":  decisionID.String(),
			"retracted_by": retractedBy,
		}
		if reason != "" {
			payload["reason"] = reason
		}
		var seqNum int64
		err = tx.QueryRow(ctx, `SELECT nextval('event_sequence_num_seq')`).Scan(&seqNum)
		if err != nil {
			return fmt.Errorf("storage: reserve sequence num for retraction event: %w", err)
		}
		_, err = tx.Exec(ctx,
			`INSERT INTO agent_events (id, run_id, org_id, event_type, sequence_num, occurred_at, agent_id, payload, created_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			uuid.New(), runID, orgID, string(model.EventDecisionRetracted), seqNum,
			now, agentID, payload, now,
		)
		if err != nil {
			return fmt.Errorf("storage: insert retraction event: %w", err)
		}

		// Insert mutation audit entry.
		if audit != nil {
			audit.Operation = "decision_retracted"
			audit.ResourceType = "decision"
			audit.ResourceID = decisionID.String()
			audit.BeforeData = map[string]any{"valid_to": nil}
			audit.AfterData = map[string]any{
				"valid_to":     now,
				"retracted_by": retractedBy,
				"reason":       reason,
			}
			if err := InsertMutationAuditTx(ctx, tx, *audit); err != nil {
				return fmt.Errorf("storage: audit in retraction tx: %w", err)
			}
		}
		return nil
	})
}

// DecisionErasureResult contains the erasure record and affected row counts.
type DecisionErasureResult struct {
	Erasure            model.DecisionErasure
	AlternativesErased int64
	EvidenceErased     int64
	ClaimsErased       int64
}

// EraseDecision scrubs PII from a decision in-place (GDPR Art. 17 tombstone erasure).
// Within a single transaction it:
//  1. Activates the immutability trigger bypass via SET LOCAL
//  2. Scrubs outcome/reasoning to "[erased]" and recomputes the content hash
//  3. Scrubs alternatives (label, rejection_reason) and evidence (content, source_uri)
//  4. Scrubs claims (claim_text derived from reasoning contains PII)
//  5. Nulls out embeddings (contain semantic PII)
//  6. Inserts a decision_erasures row, triggering cleanup of copied conflict evidence
//  7. Records a DecisionErased event and mutation audit entry
//  8. Queues a search index deletion
//
// Does NOT set valid_to — the decision remains "active" but scrubbed.
func (db *DB) EraseDecision(
	ctx context.Context,
	orgID, decisionID uuid.UUID,
	reason, erasedBy string,
	audit *MutationAuditEntry,
) (DecisionErasureResult, error) {
	var result DecisionErasureResult
	err := db.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// Activate the erasure bypass for the immutability trigger.
		// SET LOCAL is scoped to this transaction and auto-resets on commit/rollback.
		if _, err := tx.Exec(ctx, `SET LOCAL akashi.erasure_in_progress = 'true'`); err != nil {
			return fmt.Errorf("storage: set erasure session var: %w", err)
		}

		// Serialize erasers before checking for a tombstone in a fresh
		// statement. A second request must return ErrAlreadyErased.
		// Do not select raw outcome/reasoning so PII is never copied into immutable audit logs.
		var runID uuid.UUID
		var agentID, oldContentHash string
		var decisionType string
		var confidence float32
		var validFrom time.Time
		err := tx.QueryRow(ctx,
			`SELECT run_id, agent_id, decision_type, confidence,
		        content_hash, valid_from
		 FROM decisions WHERE id = $1 AND org_id = $2 FOR NO KEY UPDATE`,
			decisionID, orgID,
		).Scan(&runID, &agentID, &decisionType,
			&confidence, &oldContentHash, &validFrom)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("storage: decision %s: %w", decisionID, ErrNotFound)
			}
			return fmt.Errorf("storage: fetch decision for erasure: %w", err)
		}

		// Check idempotency: if already erased, return error.
		var alreadyErased bool
		err = tx.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM decision_erasures WHERE decision_id = $1 AND org_id = $2)`,
			decisionID, orgID,
		).Scan(&alreadyErased)
		if err != nil {
			return fmt.Errorf("storage: check existing erasure: %w", err)
		}
		if alreadyErased {
			return fmt.Errorf("storage: decision %s: %w", decisionID, ErrAlreadyErased)
		}

		// Compute new content hash over scrubbed fields.
		erasedReasoning := ErasedSentinel
		newHash := integrity.ComputeContentHash(
			decisionID, decisionType, ErasedSentinel, confidence, &erasedReasoning, validFrom,
		)

		// Scrub the decision row (including precedent_reason which may contain PII).
		_, err = tx.Exec(ctx,
			`UPDATE decisions
		 SET outcome = $1, reasoning = $2, precedent_reason = NULL, content_hash = $3,
		     embedding = NULL, outcome_embedding = NULL
		 WHERE id = $4 AND org_id = $5`,
			ErasedSentinel, ErasedSentinel, newHash, decisionID, orgID,
		)
		if err != nil {
			return fmt.Errorf("storage: scrub decision: %w", err)
		}

		// Scrub bindings (parameter/value pairs may contain PII).
		if _, err := tx.Exec(ctx,
			`DELETE FROM decision_bindings WHERE decision_id = $1 AND org_id = $2`,
			decisionID, orgID,
		); err != nil {
			return fmt.Errorf("storage: scrub bindings: %w", err)
		}

		// Scrub alternatives.
		altTag, err := tx.Exec(ctx,
			`UPDATE alternatives
		 SET label = $1, rejection_reason = $1
		 WHERE decision_id = $2
		   AND decision_id IN (SELECT id FROM decisions WHERE org_id = $3)`,
			ErasedSentinel, decisionID, orgID,
		)
		if err != nil {
			return fmt.Errorf("storage: scrub alternatives: %w", err)
		}

		// Scrub evidence.
		evTag, err := tx.Exec(ctx,
			`UPDATE evidence
		 SET content = $1, source_uri = NULL, embedding = NULL
		 WHERE decision_id = $2 AND org_id = $3`,
			ErasedSentinel, decisionID, orgID,
		)
		if err != nil {
			return fmt.Errorf("storage: scrub evidence: %w", err)
		}

		// Scrub claims (claim_text is derived from reasoning and may contain PII).
		claimTag, err := tx.Exec(ctx,
			`UPDATE decision_claims
		 SET claim_text = $1, embedding = NULL
		 WHERE decision_id = $2 AND org_id = $3`,
			ErasedSentinel, decisionID, orgID,
		)
		if err != nil {
			return fmt.Errorf("storage: scrub claims: %w", err)
		}

		// A pre-erasure indexing job may already be leased. Replace the
		// obsolete upsert and let any in-flight request finish before deletion.
		if err := replaceSearchOutboxIntent(ctx, tx, decisionID, orgID, "delete"); err != nil {
			return fmt.Errorf("storage: queue search outbox delete in erasure: %w", err)
		}

		// Insert decision_erasures row.
		var erasure model.DecisionErasure
		err = tx.QueryRow(ctx,
			`INSERT INTO decision_erasures (decision_id, org_id, erased_by, original_hash, erased_hash, reason)
		 VALUES ($1, $2, $3, $4, $5, $6)
		 RETURNING id, decision_id, org_id, erased_by, original_hash, erased_hash, reason, erased_at`,
			decisionID, orgID, erasedBy, oldContentHash, newHash, reason,
		).Scan(&erasure.ID, &erasure.DecisionID, &erasure.OrgID, &erasure.ErasedBy,
			&erasure.OriginalHash, &erasure.ErasedHash, &erasure.Reason, &erasure.ErasedAt)
		if err != nil {
			return fmt.Errorf("storage: insert decision erasure: %w", err)
		}

		// Insert DecisionErased event.
		now := time.Now().UTC()
		payload := map[string]any{
			"decision_id":   decisionID.String(),
			"erased_by":     erasedBy,
			"original_hash": oldContentHash,
		}
		if reason != "" {
			payload["reason"] = reason
		}
		var seqNum int64
		err = tx.QueryRow(ctx, `SELECT nextval('event_sequence_num_seq')`).Scan(&seqNum)
		if err != nil {
			return fmt.Errorf("storage: reserve sequence num for erasure event: %w", err)
		}
		_, err = tx.Exec(ctx,
			`INSERT INTO agent_events (id, run_id, org_id, event_type, sequence_num, occurred_at, agent_id, payload, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			uuid.New(), runID, orgID, string(model.EventDecisionErased), seqNum,
			now, agentID, payload, now,
		)
		if err != nil {
			return fmt.Errorf("storage: insert erasure event: %w", err)
		}

		// Insert mutation audit entry. Never persist raw PII (outcome/reasoning)
		// into the immutable mutation_audit_log — record only the hash and marker.
		if audit != nil {
			audit.Operation = "decision_erased"
			audit.ResourceType = "decision"
			audit.ResourceID = decisionID.String()
			audit.BeforeData = map[string]any{
				"content_hash": oldContentHash,
				"erased":       true,
			}
			audit.AfterData = map[string]any{
				"outcome":      ErasedSentinel,
				"reasoning":    ErasedSentinel,
				"content_hash": newHash,
				"erased_by":    erasedBy,
				"reason":       reason,
			}
			if err := InsertMutationAuditTx(ctx, tx, *audit); err != nil {
				return fmt.Errorf("storage: audit in erasure tx: %w", err)
			}
		}

		result = DecisionErasureResult{
			Erasure:            erasure,
			AlternativesErased: altTag.RowsAffected(),
			EvidenceErased:     evTag.RowsAffected(),
			ClaimsErased:       claimTag.RowsAffected(),
		}
		return nil
	})
	if err != nil {
		return DecisionErasureResult{}, err
	}
	return result, nil
}

// GetDecisionErasure retrieves the erasure record for a decision, if one exists.
// Returns ErrNotFound if no erasure record exists for this decision.
func (db *DB) GetDecisionErasure(ctx context.Context, orgID, decisionID uuid.UUID) (model.DecisionErasure, error) {
	var e model.DecisionErasure
	err := db.pool.QueryRow(ctx,
		`SELECT id, decision_id, org_id, erased_by, original_hash, erased_hash, reason, erased_at
		 FROM decision_erasures WHERE decision_id = $1 AND org_id = $2`,
		decisionID, orgID,
	).Scan(&e.ID, &e.DecisionID, &e.OrgID, &e.ErasedBy,
		&e.OriginalHash, &e.ErasedHash, &e.Reason, &e.ErasedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return model.DecisionErasure{}, fmt.Errorf("storage: erasure for decision %s: %w", decisionID, ErrNotFound)
		}
		return model.DecisionErasure{}, fmt.Errorf("storage: get decision erasure: %w", err)
	}
	return e, nil
}

// UpdateDecisionProject updates the project field on a decision by setting the
// client.project key in agent_context JSONB. The project column is GENERATED
// ALWAYS from agent_context, so this is the only correct way to change it.
// agent_context is listed as mutable in the immutability trigger (migration 036).
func (db *DB) UpdateDecisionProject(ctx context.Context, orgID, decisionID uuid.UUID, project string, audit *MutationAuditEntry) (string, error) {
	var oldProject *string
	err := db.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// Fetch the current project for the audit before/after record.
		err := tx.QueryRow(ctx,
			`SELECT project FROM decisions WHERE id = $1 AND org_id = $2 AND valid_to IS NULL`,
			decisionID, orgID,
		).Scan(&oldProject)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("storage: decision %s: %w", decisionID, ErrNotFound)
			}
			return fmt.Errorf("storage: fetch decision for project update: %w", err)
		}

		// Update agent_context JSONB to set client.project.
		// jsonb_set's create_if_missing only applies to the leaf key, not intermediate
		// keys. The inner jsonb_set ensures the 'client' object exists before the outer
		// one sets 'project' within it.
		_, err = tx.Exec(ctx,
			`UPDATE decisions
			 SET agent_context = jsonb_set(
			     jsonb_set(
			         COALESCE(agent_context, '{}'::jsonb),
			         '{client}',
			         COALESCE(COALESCE(agent_context, '{}'::jsonb) -> 'client', '{}'::jsonb)
			     ),
			     '{client,project}',
			     to_jsonb($1::text),
			     true
			 )
			 WHERE id = $2 AND org_id = $3 AND valid_to IS NULL`,
			project, decisionID, orgID,
		)
		if err != nil {
			return fmt.Errorf("storage: update decision project: %w", err)
		}

		// Queue search index update so the project filter takes effect in search.
		if err := queueSearchOutbox(ctx, tx, decisionID, orgID, "upsert"); err != nil {
			return fmt.Errorf("storage: queue search outbox in project update: %w", err)
		}

		// Record mutation audit entry.
		if audit != nil {
			audit.Operation = "decision_project_updated"
			audit.ResourceType = "decision"
			audit.ResourceID = decisionID.String()
			var before any = nil
			if oldProject != nil {
				before = *oldProject
			}
			audit.BeforeData = map[string]any{"project": before}
			audit.AfterData = map[string]any{"project": project}
			if err := InsertMutationAuditTx(ctx, tx, *audit); err != nil {
				return fmt.Errorf("storage: audit in project update tx: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	prev := ""
	if oldProject != nil {
		prev = *oldProject
	}
	return prev, nil
}

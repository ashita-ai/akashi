//go:build !lite

package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ErrAgentHasErasedDecisions prevents deleting a decision that anchors an
// immutable decision_erasures record (migrations 055 and 083).
var ErrAgentHasErasedDecisions = errors.New("agent has decisions protected by immutable erasure records")

// replaceSearchDeletesSQL follows a targets(id) CTE scoped to organization $2.
// As in replaceSearchOutboxIntent, retire both operations so a leased worker
// cannot acknowledge the new delete. Wait for in-flight requests to finish,
// capping longer retry delays at the worker's 60-second lease.
const replaceSearchDeletesSQL = `
	, replaced AS (
		DELETE FROM search_outbox o USING targets t
		WHERE o.org_id=$2 AND o.decision_id=t.id
		RETURNING o.decision_id, o.locked_until
	)
	INSERT INTO search_outbox (decision_id, org_id, operation, locked_until)
	SELECT t.id, $2, 'delete',
		CASE WHEN max(r.locked_until) > statement_timestamp()
			THEN least(max(r.locked_until), statement_timestamp() + interval '60 seconds') END
	FROM targets t LEFT JOIN replaced r ON r.decision_id=t.id
	GROUP BY t.id`

// DeleteAgentResult contains the count of rows deleted per table.
type DeleteAgentResult struct {
	Evidence            int64 `json:"evidence"`
	Alternatives        int64 `json:"alternatives"`
	Claims              int64 `json:"claims"`
	Assessments         int64 `json:"assessments"`
	ConflictResolutions int64 `json:"conflict_resolutions"`
	Decisions           int64 `json:"decisions"`
	Events              int64 `json:"events"`
	Runs                int64 `json:"runs"`
	Grants              int64 `json:"grants"`
	APIKeys             int64 `json:"api_keys"`
	Agents              int64 `json:"agents"`
}

// DeleteAgentData removes all data associated with an agent within an org in a single
// transaction. Deletes respect foreign key ordering: evidence and alternatives
// first, then decisions, events, runs, grants, and finally the agent row.
//
// When audit is non-nil, a mutation audit entry is inserted inside the same
// transaction before commit. This ensures the destructive delete is atomically
// recorded in the audit log.
func (db *DB) DeleteAgentData(ctx context.Context, orgID uuid.UUID, agentID string, audit *MutationAuditEntry) (DeleteAgentResult, error) {
	var result DeleteAgentResult
	txErr := db.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// Look up the agent's internal UUID for grant deletion.
		var agentUUID uuid.UUID
		err := tx.QueryRow(ctx, `SELECT id FROM agents WHERE org_id = $1 AND agent_id = $2 FOR UPDATE`, orgID, agentID).Scan(&agentUUID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("%w: %s", ErrAgentNotFound, agentID)
			}
			return fmt.Errorf("storage: lookup agent: %w", err)
		}

		// Lock decisions before touching dependent rows, in the same order as
		// erasure. Check the proofs in a separate statement so a concurrent
		// erasure that committed while we waited is visible at READ COMMITTED.
		if _, err := tx.Exec(ctx, `
			SELECT count(*) FROM (
				SELECT id FROM decisions WHERE org_id=$1 AND agent_id=$2 ORDER BY id FOR UPDATE
			) AS locked`, orgID, agentID); err != nil {
			return fmt.Errorf("storage: lock agent decisions: %w", err)
		}
		var erased bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM decisions d
				JOIN decision_erasures e ON e.org_id=d.org_id AND e.decision_id=d.id
				WHERE d.org_id=$1 AND d.agent_id=$2
			)`, orgID, agentID).Scan(&erased); err != nil {
			return fmt.Errorf("storage: check agent erasure records: %w", err)
		}
		if erased {
			return ErrAgentHasErasedDecisions
		}

		// 1. Delete evidence (via decision_id for this agent's decisions within the org).
		_, err = tx.Exec(ctx,
			`INSERT INTO deletion_audit_log (org_id, agent_id, table_name, record_id, record_data)
		 SELECT $1, $2, 'evidence', e.id::text, to_jsonb(e)
		 FROM evidence e
		 WHERE e.decision_id IN (
		     SELECT id FROM decisions WHERE org_id = $1 AND agent_id = $2
		 )`,
			orgID, agentID,
		)
		if err != nil {
			return fmt.Errorf("storage: archive evidence for delete: %w", err)
		}

		tag, err := tx.Exec(ctx,
			`DELETE FROM evidence WHERE decision_id IN (
			SELECT id FROM decisions WHERE org_id = $1 AND agent_id = $2
		)`, orgID, agentID)
		if err != nil {
			return fmt.Errorf("storage: delete evidence: %w", err)
		}
		result.Evidence = tag.RowsAffected()

		// 2. Delete alternatives (via decision_id for this agent's decisions within the org).
		_, err = tx.Exec(ctx,
			`INSERT INTO deletion_audit_log (org_id, agent_id, table_name, record_id, record_data)
		 SELECT $1, $2, 'alternatives', a.id::text, to_jsonb(a)
		 FROM alternatives a
		 WHERE a.decision_id IN (
		     SELECT id FROM decisions WHERE org_id = $1 AND agent_id = $2
		 )`,
			orgID, agentID,
		)
		if err != nil {
			return fmt.Errorf("storage: archive alternatives for delete: %w", err)
		}

		tag, err = tx.Exec(ctx,
			`DELETE FROM alternatives WHERE decision_id IN (
			SELECT id FROM decisions WHERE org_id = $1 AND agent_id = $2
		)`, orgID, agentID)
		if err != nil {
			return fmt.Errorf("storage: delete alternatives: %w", err)
		}
		result.Alternatives = tag.RowsAffected()

		// 3. Clear precedent_ref self-references before deleting decisions.
		_, err = tx.Exec(ctx,
			`UPDATE decisions SET precedent_ref = NULL WHERE org_id = $1 AND agent_id = $2 AND precedent_ref IS NOT NULL`,
			orgID, agentID)
		if err != nil {
			return fmt.Errorf("storage: clear precedent refs: %w", err)
		}

		// Also clear precedent_ref from OTHER agents that reference this agent's decisions.
		_, err = tx.Exec(ctx,
			`UPDATE decisions SET precedent_ref = NULL
		 WHERE org_id = $1 AND precedent_ref IN (SELECT id FROM decisions WHERE org_id = $1 AND agent_id = $2)`,
			orgID, agentID)
		if err != nil {
			return fmt.Errorf("storage: clear external precedent refs: %w", err)
		}

		// Also clear supersedes_id from OTHER agents that reference this agent's decisions.
		_, err = tx.Exec(ctx,
			`UPDATE decisions SET supersedes_id = NULL
		 WHERE org_id = $1 AND supersedes_id IN (SELECT id FROM decisions WHERE org_id = $1 AND agent_id = $2)`,
			orgID, agentID)
		if err != nil {
			return fmt.Errorf("storage: clear external supersedes refs: %w", err)
		}

		// 3b. Queue search index deletions for this agent's decisions.
		// Insert outbox entries before deleting the decisions so the worker can remove them from Qdrant.
		_, err = tx.Exec(ctx,
			`WITH targets AS (SELECT id FROM decisions WHERE agent_id=$1 AND org_id=$2)`+replaceSearchDeletesSQL,
			agentID, orgID)
		if err != nil {
			return fmt.Errorf("storage: queue search outbox deletes: %w", err)
		}

		// 4. Delete conflict_resolutions BEFORE scored_conflicts.
		// conflict_resolutions.conflict_id uses ON DELETE RESTRICT (migration 085),
		// so resolutions must be explicitly archived and removed first.
		_, err = tx.Exec(ctx,
			`INSERT INTO deletion_audit_log (org_id, agent_id, table_name, record_id, record_data)
		 SELECT $1, $2, 'conflict_resolutions', cr.id::text, to_jsonb(cr)
		 FROM conflict_resolutions cr
		 WHERE cr.org_id = $1
		   AND cr.conflict_id IN (
		     SELECT sc.id FROM scored_conflicts sc
		     WHERE sc.decision_a_id IN (SELECT id FROM decisions WHERE org_id = $1 AND agent_id = $2)
		        OR sc.decision_b_id IN (SELECT id FROM decisions WHERE org_id = $1 AND agent_id = $2)
		 )`,
			orgID, agentID,
		)
		if err != nil {
			return fmt.Errorf("storage: archive conflict resolutions for delete: %w", err)
		}

		// SET LOCAL is transaction-scoped: it authorizes the immutability trigger
		// (prevent_conflict_resolutions_modify) to permit deletes within this tx only.
		if _, err = tx.Exec(ctx, `SET LOCAL akashi.allow_conflict_resolution_delete = 'true'`); err != nil {
			return fmt.Errorf("storage: set conflict resolution delete flag: %w", err)
		}

		tag, err = tx.Exec(ctx,
			`DELETE FROM conflict_resolutions
		 WHERE org_id = $1
		   AND conflict_id IN (
		     SELECT sc.id FROM scored_conflicts sc
		     WHERE sc.decision_a_id IN (SELECT id FROM decisions WHERE org_id = $1 AND agent_id = $2)
		        OR sc.decision_b_id IN (SELECT id FROM decisions WHERE org_id = $1 AND agent_id = $2)
		 )`,
			orgID, agentID)
		if err != nil {
			return fmt.Errorf("storage: delete conflict resolutions: %w", err)
		}
		result.ConflictResolutions = tag.RowsAffected()

		if _, err = tx.Exec(ctx, `SET LOCAL akashi.allow_conflict_resolution_delete = 'false'`); err != nil {
			return fmt.Errorf("storage: reset conflict resolution delete flag: %w", err)
		}

		// 4b. Delete scored conflicts referencing this agent's decisions.
		_, err = tx.Exec(ctx,
			`INSERT INTO deletion_audit_log (org_id, agent_id, table_name, record_id, record_data)
		 SELECT $1, $2, 'scored_conflicts',
		        (sc.decision_a_id::text || '::' || sc.decision_b_id::text),
		        to_jsonb(sc)
		 FROM scored_conflicts sc
		 WHERE sc.decision_a_id IN (SELECT id FROM decisions WHERE org_id = $1 AND agent_id = $2)
		    OR sc.decision_b_id IN (SELECT id FROM decisions WHERE org_id = $1 AND agent_id = $2)`,
			orgID, agentID,
		)
		if err != nil {
			return fmt.Errorf("storage: archive scored conflicts for delete: %w", err)
		}

		_, err = tx.Exec(ctx,
			`DELETE FROM scored_conflicts
		 WHERE decision_a_id IN (SELECT id FROM decisions WHERE org_id = $1 AND agent_id = $2)
		    OR decision_b_id IN (SELECT id FROM decisions WHERE org_id = $1 AND agent_id = $2)`,
			orgID, agentID)
		if err != nil {
			return fmt.Errorf("storage: delete scored conflicts: %w", err)
		}

		// 4b. Delete decision_claims (contains PII — claim_text from agent reasoning).
		_, err = tx.Exec(ctx,
			`INSERT INTO deletion_audit_log (org_id, agent_id, table_name, record_id, record_data)
		 SELECT $1, $2, 'decision_claims', c.id::text, to_jsonb(c)
		 FROM decision_claims c
		 WHERE c.decision_id IN (
		     SELECT id FROM decisions WHERE org_id = $1 AND agent_id = $2
		 )`,
			orgID, agentID,
		)
		if err != nil {
			return fmt.Errorf("storage: archive claims for delete: %w", err)
		}

		tag, err = tx.Exec(ctx,
			`DELETE FROM decision_claims WHERE decision_id IN (
			SELECT id FROM decisions WHERE org_id = $1 AND agent_id = $2
		)`, orgID, agentID)
		if err != nil {
			return fmt.Errorf("storage: delete claims: %w", err)
		}
		result.Claims = tag.RowsAffected()

		// 4c. Archive and delete decision_assessments BEFORE deleting decisions.
		// decision_assessments.decision_id uses ON DELETE RESTRICT (migration 086),
		// so assessments must be explicitly removed before their parent decision.
		_, err = tx.Exec(ctx,
			`INSERT INTO deletion_audit_log (org_id, agent_id, table_name, record_id, record_data)
		 SELECT $1, $2, 'decision_assessments', da.id::text, to_jsonb(da)
		 FROM decision_assessments da
		 WHERE da.org_id = $1 AND da.decision_id IN (
		     SELECT id FROM decisions WHERE org_id = $1 AND agent_id = $2
		 )`,
			orgID, agentID,
		)
		if err != nil {
			return fmt.Errorf("storage: archive assessments for delete: %w", err)
		}

		// SET LOCAL is transaction-scoped: it authorizes the immutability trigger
		// (prevent_assessment_mutation) to permit deletes within this tx only.
		if _, err = tx.Exec(ctx, `SET LOCAL akashi.allow_assessment_delete = 'true'`); err != nil {
			return fmt.Errorf("storage: set assessment delete flag: %w", err)
		}

		tag, err = tx.Exec(ctx,
			`DELETE FROM decision_assessments WHERE org_id = $1 AND decision_id IN (
			SELECT id FROM decisions WHERE org_id = $1 AND agent_id = $2
		)`, orgID, agentID)
		if err != nil {
			return fmt.Errorf("storage: delete assessments: %w", err)
		}
		result.Assessments = tag.RowsAffected()

		// Reset the flag so no other statements in this tx can accidentally delete assessments.
		if _, err = tx.Exec(ctx, `SET LOCAL akashi.allow_assessment_delete = 'false'`); err != nil {
			return fmt.Errorf("storage: reset assessment delete flag: %w", err)
		}

		// 5. Delete decisions.
		_, err = tx.Exec(ctx,
			`INSERT INTO deletion_audit_log (org_id, agent_id, table_name, record_id, record_data)
		 SELECT $1, $2, 'decisions', d.id::text, to_jsonb(d)
		 FROM decisions d
		 WHERE d.org_id = $1 AND d.agent_id = $2`,
			orgID, agentID,
		)
		if err != nil {
			return fmt.Errorf("storage: archive decisions for delete: %w", err)
		}

		tag, err = tx.Exec(ctx, `DELETE FROM decisions WHERE org_id = $1 AND agent_id = $2`, orgID, agentID)
		if err != nil {
			return fmt.Errorf("storage: delete decisions: %w", err)
		}
		result.Decisions = tag.RowsAffected()

		// 6. Delete agent_events (hypertable — no FK, uses agent_id text).
		_, err = tx.Exec(ctx,
			`INSERT INTO deletion_audit_log (org_id, agent_id, table_name, record_id, record_data)
		 SELECT $1, $2, 'agent_events', ae.id::text, to_jsonb(ae)
		 FROM agent_events ae
		 WHERE ae.org_id = $1 AND ae.agent_id = $2`,
			orgID, agentID,
		)
		if err != nil {
			return fmt.Errorf("storage: archive events for delete: %w", err)
		}

		tag, err = tx.Exec(ctx, `DELETE FROM agent_events WHERE org_id = $1 AND agent_id = $2`, orgID, agentID)
		if err != nil {
			return fmt.Errorf("storage: delete events: %w", err)
		}
		result.Events = tag.RowsAffected()

		// 7. Clear parent_run_id self-references before deleting runs.
		_, err = tx.Exec(ctx,
			`UPDATE agent_runs SET parent_run_id = NULL WHERE org_id = $1 AND agent_id = $2 AND parent_run_id IS NOT NULL`,
			orgID, agentID)
		if err != nil {
			return fmt.Errorf("storage: clear parent run refs: %w", err)
		}

		// Also clear parent_run_id from OTHER agents that reference this agent's runs.
		_, err = tx.Exec(ctx,
			`UPDATE agent_runs SET parent_run_id = NULL
		 WHERE org_id = $1 AND parent_run_id IN (SELECT id FROM agent_runs WHERE org_id = $1 AND agent_id = $2)`,
			orgID, agentID)
		if err != nil {
			return fmt.Errorf("storage: clear external parent run refs: %w", err)
		}

		// 8. Delete agent_runs.
		_, err = tx.Exec(ctx,
			`INSERT INTO deletion_audit_log (org_id, agent_id, table_name, record_id, record_data)
		 SELECT $1, $2, 'agent_runs', ar.id::text, to_jsonb(ar)
		 FROM agent_runs ar
		 WHERE ar.org_id = $1 AND ar.agent_id = $2`,
			orgID, agentID,
		)
		if err != nil {
			return fmt.Errorf("storage: archive runs for delete: %w", err)
		}

		tag, err = tx.Exec(ctx, `DELETE FROM agent_runs WHERE org_id = $1 AND agent_id = $2`, orgID, agentID)
		if err != nil {
			return fmt.Errorf("storage: delete runs: %w", err)
		}
		result.Runs = tag.RowsAffected()

		// 9. Delete access_grants (where agent is grantor or grantee within org).
		_, err = tx.Exec(ctx,
			`INSERT INTO deletion_audit_log (org_id, agent_id, table_name, record_id, record_data)
		 SELECT $1, $3, 'access_grants', g.id::text, to_jsonb(g)
		 FROM access_grants g
		 WHERE g.org_id = $1 AND (g.grantor_id = $2 OR g.grantee_id = $2)`,
			orgID, agentUUID, agentID,
		)
		if err != nil {
			return fmt.Errorf("storage: archive grants for delete: %w", err)
		}

		tag, err = tx.Exec(ctx,
			`DELETE FROM access_grants WHERE org_id = $1 AND (grantor_id = $2 OR grantee_id = $2)`, orgID, agentUUID)
		if err != nil {
			return fmt.Errorf("storage: delete grants: %w", err)
		}
		result.Grants = tag.RowsAffected()

		// 9b. Archive and revoke api_keys before the agent DELETE cascades them away.
		// key_hash is redacted in the archive — credential material must not persist
		// in audit logs. The ON DELETE CASCADE on fk_api_keys_agent (migration 045)
		// would silently drop them; we archive first so the deletion is traceable.
		_, err = tx.Exec(ctx,
			`INSERT INTO deletion_audit_log (org_id, agent_id, table_name, record_id, record_data)
		 SELECT $1, $2, 'api_keys', k.id::text,
		        (to_jsonb(k) - 'key_hash') || '{"key_hash":"[REDACTED]"}'::jsonb
		 FROM api_keys k
		 WHERE k.org_id = $1 AND k.agent_id = $2`,
			orgID, agentID,
		)
		if err != nil {
			return fmt.Errorf("storage: archive api keys for delete: %w", err)
		}

		tag, err = tx.Exec(ctx, `DELETE FROM api_keys WHERE org_id = $1 AND agent_id = $2`, orgID, agentID)
		if err != nil {
			return fmt.Errorf("storage: delete api keys: %w", err)
		}
		result.APIKeys = tag.RowsAffected()

		// 10. Delete the agent itself.
		_, err = tx.Exec(ctx,
			`INSERT INTO deletion_audit_log (org_id, agent_id, table_name, record_id, record_data)
		 SELECT $1, $2, 'agents', a.id::text, to_jsonb(a) - 'api_key_hash'
		 FROM agents a
		 WHERE a.org_id = $1 AND a.agent_id = $2`,
			orgID, agentID,
		)
		if err != nil {
			return fmt.Errorf("storage: archive agent for delete: %w", err)
		}

		tag, err = tx.Exec(ctx, `DELETE FROM agents WHERE org_id = $1 AND agent_id = $2`, orgID, agentID)
		if err != nil {
			return fmt.Errorf("storage: delete agent: %w", err)
		}
		result.Agents = tag.RowsAffected()

		// Insert mutation audit inside the same transaction.
		if audit != nil {
			// A canceled request must never leave a committed agent deletion
			// without the corresponding operation log. Record the exact counts
			// from the response in the same transaction as the mutation.
			if _, err := tx.Exec(ctx, `
				INSERT INTO deletion_log (org_id, trigger, initiated_by, criteria, deleted_counts, completed_at)
				VALUES ($1, 'gdpr', $2, $3, $4, clock_timestamp())`,
				orgID, audit.ActorAgentID, map[string]string{"agent_id": agentID}, result); err != nil {
				return fmt.Errorf("storage: record agent deletion: %w", err)
			}
			audit.ResourceID = agentID
			audit.AfterData = map[string]any{"deleted": result}
			if err := InsertMutationAuditTx(ctx, tx, *audit); err != nil {
				return fmt.Errorf("storage: audit in delete agent tx: %w", err)
			}
		}

		return nil
	})
	if txErr != nil {
		return DeleteAgentResult{}, txErr
	}
	return result, nil
}

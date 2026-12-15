//go:build !lite

package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// RetentionPolicy holds an org's data retention configuration.
type RetentionPolicy struct {
	RetentionDays         *int     `json:"retention_days"`          // nil = retain forever
	RetentionExcludeTypes []string `json:"retention_exclude_types"` // nil = no exemptions
	// Read-only: populated from deletion_log.
	LastRunAt      *time.Time `json:"last_run,omitempty"`
	LastRunDeleted *int       `json:"last_run_deleted,omitempty"`
	NextRunAt      *time.Time `json:"next_run,omitempty"`
}

// RetentionHold is a legal hold that exempts matching decisions from auto-deletion.
type RetentionHold struct {
	ID            uuid.UUID  `json:"id"`
	OrgID         uuid.UUID  `json:"org_id"`
	Reason        string     `json:"reason"`
	HoldFrom      time.Time  `json:"from"`
	HoldTo        time.Time  `json:"to"`
	DecisionTypes []string   `json:"decision_types,omitempty"` // nil = all types
	AgentIDs      []string   `json:"agent_ids,omitempty"`      // nil = all agents
	CreatedBy     string     `json:"created_by"`
	CreatedAt     time.Time  `json:"created_at"`
	ReleasedAt    *time.Time `json:"released_at,omitempty"`
}

// DeletionLog is an operation-level record of a retention run.
type DeletionLog struct {
	ID            uuid.UUID      `json:"id"`
	OrgID         uuid.UUID      `json:"org_id"`
	Trigger       string         `json:"trigger"` // policy, manual, gdpr
	InitiatedBy   *string        `json:"initiated_by,omitempty"`
	Criteria      map[string]any `json:"criteria"`
	DeletedCounts map[string]any `json:"deleted_counts"`
	StartedAt     time.Time      `json:"started_at"`
	CompletedAt   *time.Time     `json:"completed_at,omitempty"`
}

// PurgeCount holds row counts for a purge operation (real or dry-run).
type PurgeCount struct {
	Decisions    int64 `json:"decisions"`
	Alternatives int64 `json:"alternatives"`
	Evidence     int64 `json:"evidence"`
	Claims       int64 `json:"claims"`
	Assessments  int64 `json:"assessments"`
	Events       int64 `json:"events"`
}

// Counts returns the same fields for retention responses and deletion logs.
func (c PurgeCount) Counts() map[string]any {
	return map[string]any{
		"decisions":    c.Decisions,
		"alternatives": c.Alternatives,
		"evidence":     c.Evidence,
		"claims":       c.Claims,
		"assessments":  c.Assessments,
		"events":       c.Events,
	}
}

// OrgRetentionConfig is returned by GetOrgsWithRetention for the background loop.
type OrgRetentionConfig struct {
	OrgID                 uuid.UUID
	RetentionDays         int
	RetentionExcludeTypes []string
}

// GetRetentionPolicy returns the retention policy for an org.
// Always succeeds — if no policy is set, RetentionDays is nil.
func (db *DB) GetRetentionPolicy(ctx context.Context, orgID uuid.UUID, retentionInterval time.Duration) (RetentionPolicy, error) {
	var p RetentionPolicy
	var days *int
	var excludeTypes []string

	err := db.pool.QueryRow(ctx,
		`SELECT retention_days, retention_exclude_types FROM organizations WHERE id = $1`,
		orgID,
	).Scan(&days, &excludeTypes)
	if err != nil {
		return p, fmt.Errorf("storage: get retention policy: %w", err)
	}
	p.RetentionDays = days
	p.RetentionExcludeTypes = excludeTypes

	// Populate last_run and last_run_deleted from deletion_log.
	var lastStarted time.Time
	var lastDeleted int
	err = db.pool.QueryRow(ctx,
		`SELECT started_at,
		        COALESCE((deleted_counts->>'decisions')::int, 0)
		 FROM deletion_log
		 WHERE org_id = $1 AND trigger = 'policy' AND completed_at IS NOT NULL
		 ORDER BY started_at DESC
		 LIMIT 1`,
		orgID,
	).Scan(&lastStarted, &lastDeleted)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return p, fmt.Errorf("storage: get last retention run: %w", err)
	}
	if err == nil {
		p.LastRunAt = &lastStarted
		p.LastRunDeleted = &lastDeleted
		if retentionInterval > 0 {
			next := lastStarted.Add(retentionInterval)
			p.NextRunAt = &next
		}
	}
	// ErrNoRows → no previous run, fields remain nil.
	return p, nil
}

// SetRetentionPolicy upserts retention_days and retention_exclude_types on the org.
// Pass nil retentionDays to clear the policy (retain forever).
func (db *DB) SetRetentionPolicy(ctx context.Context, orgID uuid.UUID, retentionDays *int, excludeTypes []string) error {
	_, err := db.pool.Exec(ctx,
		`UPDATE organizations
		 SET retention_days = $2, retention_exclude_types = $3, updated_at = now()
		 WHERE id = $1`,
		orgID, retentionDays, excludeTypes,
	)
	if err != nil {
		return fmt.Errorf("storage: set retention policy: %w", err)
	}
	return nil
}

// GetOrgsWithRetention returns all orgs that have a non-null retention_days set.
// Used by the background retention loop to find orgs that need processing.
func (db *DB) GetOrgsWithRetention(ctx context.Context) ([]OrgRetentionConfig, error) {
	rows, err := db.pool.Query(ctx,
		`SELECT id, retention_days, COALESCE(retention_exclude_types, '{}')
		 FROM organizations
		 WHERE retention_days IS NOT NULL`,
	)
	if err != nil {
		return nil, fmt.Errorf("storage: get orgs with retention: %w", err)
	}
	defer rows.Close()

	var out []OrgRetentionConfig
	for rows.Next() {
		var c OrgRetentionConfig
		if err := rows.Scan(&c.OrgID, &c.RetentionDays, &c.RetentionExcludeTypes); err != nil {
			return nil, fmt.Errorf("storage: scan org retention config: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CreateHold inserts a new legal hold for an org.
func (db *DB) CreateHold(ctx context.Context, h RetentionHold) (RetentionHold, error) {
	err := db.pool.QueryRow(ctx,
		`INSERT INTO retention_holds (org_id, reason, hold_from, hold_to, decision_types, agent_ids, created_by)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)
		 RETURNING id, created_at`,
		h.OrgID, h.Reason, h.HoldFrom, h.HoldTo, h.DecisionTypes, h.AgentIDs, h.CreatedBy,
	).Scan(&h.ID, &h.CreatedAt)
	if err != nil {
		return RetentionHold{}, fmt.Errorf("storage: create hold: %w", err)
	}
	return h, nil
}

// ReleaseHold sets released_at = now() on the hold, deactivating it.
// Returns false if the hold was not found or already released.
func (db *DB) ReleaseHold(ctx context.Context, id, orgID uuid.UUID) (bool, error) {
	tag, err := db.pool.Exec(ctx,
		`UPDATE retention_holds SET released_at = now()
		 WHERE id = $1 AND org_id = $2 AND released_at IS NULL`,
		id, orgID,
	)
	if err != nil {
		return false, fmt.Errorf("storage: release hold: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// ListHolds returns all active (unreleased) holds for an org.
func (db *DB) ListHolds(ctx context.Context, orgID uuid.UUID) ([]RetentionHold, error) {
	rows, err := db.pool.Query(ctx,
		`SELECT id, org_id, reason, hold_from, hold_to, decision_types, agent_ids,
		        created_by, created_at, released_at
		 FROM retention_holds
		 WHERE org_id = $1 AND released_at IS NULL
		 ORDER BY created_at DESC
		 LIMIT 1000`,
		orgID,
	)
	if err != nil {
		return nil, fmt.Errorf("storage: list holds: %w", err)
	}
	defer rows.Close()

	var out []RetentionHold
	for rows.Next() {
		var h RetentionHold
		if err := rows.Scan(
			&h.ID, &h.OrgID, &h.Reason, &h.HoldFrom, &h.HoldTo,
			&h.DecisionTypes, &h.AgentIDs, &h.CreatedBy, &h.CreatedAt, &h.ReleasedAt,
		); err != nil {
			return nil, fmt.Errorf("storage: scan hold: %w", err)
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// ActiveHoldsExistForAgent reports whether any active hold covers any decision
// made by agentID within the org. Used to block GDPR deletion when a hold is active.
func (db *DB) ActiveHoldsExistForAgent(ctx context.Context, orgID uuid.UUID, agentID string) (bool, error) {
	var exists bool
	err := db.pool.QueryRow(ctx,
		`SELECT EXISTS (
		     SELECT 1 FROM retention_holds rh
		     JOIN decisions d ON d.org_id = rh.org_id
		     WHERE rh.org_id = $1
		       AND rh.released_at IS NULL
		       AND d.agent_id = $2
		       AND d.created_at BETWEEN rh.hold_from AND rh.hold_to
		       AND (rh.decision_types IS NULL OR d.decision_type = ANY(rh.decision_types))
		       AND (rh.agent_ids IS NULL OR $2 = ANY(rh.agent_ids))
		 )`,
		orgID, agentID,
	).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("storage: check holds for agent: %w", err)
	}
	return exists, nil
}

// ActiveHoldsExistForDecision reports whether any active hold covers the given
// decision. Used to block GDPR erasure when a legal hold is active.
func (db *DB) ActiveHoldsExistForDecision(ctx context.Context, orgID, decisionID uuid.UUID) (bool, error) {
	var exists bool
	err := db.pool.QueryRow(ctx,
		`SELECT EXISTS (
		     SELECT 1 FROM retention_holds rh
		     JOIN decisions d ON d.org_id = rh.org_id AND d.id = $2
		     WHERE rh.org_id = $1
		       AND rh.released_at IS NULL
		       AND d.created_at BETWEEN rh.hold_from AND rh.hold_to
		       AND (rh.decision_types IS NULL OR d.decision_type = ANY(rh.decision_types))
		       AND (rh.agent_ids IS NULL OR d.agent_id = ANY(rh.agent_ids))
		 )`,
		orgID, decisionID,
	).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("storage: check holds for decision: %w", err)
	}
	return exists, nil
}

// StartDeletionLog inserts a deletion_log row and returns its ID.
// Call CompleteDeletionLog after the run finishes to record counts and completion time.
func (db *DB) StartDeletionLog(ctx context.Context, orgID uuid.UUID, trigger, initiatedBy string, criteria map[string]any) (uuid.UUID, error) {
	var logID uuid.UUID
	var by *string
	if initiatedBy != "" {
		by = &initiatedBy
	}
	err := db.pool.QueryRow(ctx,
		`INSERT INTO deletion_log (org_id, trigger, initiated_by, criteria, deleted_counts)
		 VALUES ($1, $2, $3, $4, '{}')
		 RETURNING id`,
		orgID, trigger, by, criteria,
	).Scan(&logID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("storage: start deletion log: %w", err)
	}
	return logID, nil
}

// CompleteDeletionLog records the final counts and sets completed_at.
func (db *DB) CompleteDeletionLog(ctx context.Context, orgID, logID uuid.UUID, counts map[string]any) error {
	_, err := db.pool.Exec(ctx,
		`UPDATE deletion_log SET deleted_counts = $2, completed_at = now() WHERE id = $1 AND org_id = $3`,
		logID, counts, orgID,
	)
	if err != nil {
		return fmt.Errorf("storage: complete deletion log: %w", err)
	}
	return nil
}

// CompletePurgeLog records committed work even if the purge request was canceled.
func (db *DB) CompletePurgeLog(ctx context.Context, orgID, logID uuid.UUID, counts PurgeCount, partial bool) error {
	m := counts.Counts()
	if partial {
		m["partial"] = true
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return db.CompleteDeletionLog(cleanup, orgID, logID, m)
}

// Erasure records are append-only and reference the scrubbed decision by FK.
// Leave both the tombstone and its proof in place, even after a hold expires.
const purgeProtections = `
 AND NOT EXISTS (
     SELECT 1 FROM decision_erasures de
     WHERE de.org_id = d.org_id AND de.decision_id = d.id
 )
 AND NOT EXISTS (
     SELECT 1 FROM retention_holds rh
     WHERE rh.org_id = d.org_id
       AND rh.released_at IS NULL
       AND d.created_at BETWEEN rh.hold_from AND rh.hold_to
       AND (rh.decision_types IS NULL OR d.decision_type = ANY(rh.decision_types))
       AND (rh.agent_ids IS NULL OR d.agent_id = ANY(rh.agent_ids))
 )`

// Manual previews and both purge paths use the same definition of eligibility.
// Retention covers historical versions as well as current decisions.
const purgeDecisions = `
 FROM decisions d
 WHERE d.org_id = $1 AND d.created_at < $2
   AND ($3::text IS NULL OR d.agent_id = $3)
   AND ($4::text IS NULL OR d.decision_type = $4)
   AND ($5::text[] IS NULL OR d.decision_type <> ALL($5))` + purgeProtections

// Event holds conservatively cover every event in the matching agent and
// time window because agent_events has no reliable decision type.
const purgeEvents = `
 FROM agent_events ae
 WHERE ae.org_id = $1 AND ae.created_at < $2
   AND ($3::text IS NULL OR ae.agent_id = $3)
   AND ae.event_type <> 'DecisionErased'
   AND NOT EXISTS (
       SELECT 1 FROM retention_holds rh
       WHERE rh.org_id = ae.org_id
         AND rh.released_at IS NULL
         AND ae.created_at BETWEEN rh.hold_from AND rh.hold_to
         AND (rh.agent_ids IS NULL OR ae.agent_id = ANY(rh.agent_ids))
   )`

// For type filters and policy exclusions only purge events for runs where
// every remaining decision is eligible. A mixed or unclassified run stays
// intact. For runs spanning batches, only the final batch removes events.
const purgeEligibleRuns = `
 AND ae.run_id IN (
     SELECT d.run_id
     FROM decisions d
     LEFT JOIN eligible e ON e.id = d.id
     WHERE d.org_id = $1 AND d.run_id IN (SELECT run_id FROM eligible)
     GROUP BY d.run_id
     HAVING count(*) = count(e.id)
 )`

// CountEligibleDecisions returns the manual purge preview from one snapshot.
// Count each dependent table separately to avoid multiplying rows across joins.
func (db *DB) CountEligibleDecisions(ctx context.Context, orgID uuid.UUID, before time.Time, decisionType *string, agentID *string) (PurgeCount, error) {
	events := purgeEvents
	if decisionType != nil {
		events += purgeEligibleRuns
	}
	q := `WITH eligible AS (SELECT d.id, d.run_id` + purgeDecisions + `)
	    SELECT
	        (SELECT count(*) FROM eligible),
	        (SELECT count(*) FROM alternatives WHERE decision_id IN (SELECT id FROM eligible)),
	        (SELECT count(*) FROM evidence WHERE org_id = $1 AND decision_id IN (SELECT id FROM eligible)),
	        (SELECT count(*) FROM decision_claims WHERE org_id = $1 AND decision_id IN (SELECT id FROM eligible)),
	        (SELECT count(*) FROM decision_assessments WHERE org_id = $1 AND decision_id IN (SELECT id FROM eligible)),
	        (SELECT count(*)` + events + `)`
	var c PurgeCount
	if err := db.pool.QueryRow(ctx, q, orgID, before, agentID, decisionType, nil).Scan(
		&c.Decisions, &c.Alternatives, &c.Evidence, &c.Claims, &c.Assessments, &c.Events,
	); err != nil {
		return PurgeCount{}, fmt.Errorf("storage: count eligible decisions: %w", err)
	}
	return c, nil
}

// BatchDeleteDecisions deletes decisions and dependents in short transactions.
// On failure the returned counts include only previously committed work.
func (db *DB) BatchDeleteDecisions(ctx context.Context, orgID uuid.UUID, before time.Time, decisionType *string, agentID *string, excludeTypes []string, batchSize int) (PurgeCount, error) {
	if batchSize <= 0 {
		batchSize = 1000
	}

	filterTypes := decisionType != nil || len(excludeTypes) != 0
	var total PurgeCount
	for {
		cnt, found, err := db.deleteBatch(ctx, orgID, before, decisionType, agentID, excludeTypes, batchSize)
		if err != nil {
			return total, err
		}
		if !found {
			break
		}
		total.Evidence += cnt.Evidence
		total.Alternatives += cnt.Alternatives
		total.Claims += cnt.Claims
		total.Assessments += cnt.Assessments
		total.Decisions += cnt.Decisions
		total.Events += cnt.Events
	}

	// Without a decision type constraint, event-only runs are eligible too.
	// Never drop hypertable chunks here as they contain other tenants' data.
	if !filterTypes {
		tag, err := db.pool.Exec(ctx, "DELETE"+purgeEvents, orgID, before, agentID)
		if err != nil {
			return total, fmt.Errorf("storage: delete expired agent events: %w", err)
		}
		total.Events = tag.RowsAffected()
	}
	return total, nil
}

// deleteBatch locks eligible decisions and archives them and their dependents
// in a single transaction. The boolean reports whether the scan found any
// candidates, including rows protected by a concurrent erasure while waiting.
func (db *DB) deleteBatch(ctx context.Context, orgID uuid.UUID, before time.Time, decisionType, agentID *string, excludeTypes []string, batchSize int) (PurgeCount, bool, error) {
	var cnt PurgeCount
	var found bool
	txErr := db.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "SELECT d.id"+purgeDecisions+" ORDER BY d.id LIMIT $6 FOR UPDATE OF d",
			orgID, before, agentID, decisionType, excludeTypes, batchSize)
		if err != nil {
			return fmt.Errorf("storage: fetch deletion batch: %w", err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			return fmt.Errorf("storage: scan deletion batch: %w", err)
		}
		if len(ids) == 0 {
			return nil
		}
		found = true

		// A concurrent erasure can commit while FOR UPDATE waits. Recheck
		// protections on a fresh READ COMMITTED snapshot under the row locks
		// before archiving or deleting any dependent rows.
		rows, err = tx.Query(ctx, `SELECT d.id FROM decisions d
			WHERE d.org_id = $1 AND d.id = ANY($2)`+purgeProtections, orgID, ids)
		if err != nil {
			return fmt.Errorf("storage: recheck deletion protections: %w", err)
		}
		ids, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			return fmt.Errorf("storage: scan protected deletion batch: %w", err)
		}
		if len(ids) == 0 {
			return nil
		}

		if decisionType != nil || len(excludeTypes) != 0 {
			// Resolve run membership while the parent decisions still exist.
			tag, err := tx.Exec(ctx, `WITH eligible AS (
				SELECT id, run_id FROM decisions WHERE org_id = $1 AND id = ANY($4)
			) DELETE`+purgeEvents+purgeEligibleRuns, orgID, before, agentID, ids)
			if err != nil {
				return fmt.Errorf("storage: delete expired events for eligible runs: %w", err)
			}
			cnt.Events = tag.RowsAffected()
		}

		// 1. Archive and delete evidence (scoped by org_id for defense in depth).
		if _, err := tx.Exec(ctx,
			`INSERT INTO deletion_audit_log (org_id, agent_id, table_name, record_id, record_data)
		 SELECT $2, d.agent_id, 'evidence', e.id::text, to_jsonb(e)
		 FROM evidence e
		 JOIN decisions d ON d.id = e.decision_id
		 WHERE e.decision_id = ANY($1) AND e.org_id = $2`,
			ids, orgID,
		); err != nil {
			return fmt.Errorf("storage: archive evidence batch: %w", err)
		}
		tag, err := tx.Exec(ctx, `DELETE FROM evidence WHERE decision_id = ANY($1) AND org_id = $2`, ids, orgID)
		if err != nil {
			return fmt.Errorf("storage: delete evidence batch: %w", err)
		}
		cnt.Evidence = tag.RowsAffected()

		// 2. Archive and delete alternatives (no org_id column; decision_id FK provides scoping).
		if _, err := tx.Exec(ctx,
			`INSERT INTO deletion_audit_log (org_id, agent_id, table_name, record_id, record_data)
		 SELECT $2, d.agent_id, 'alternatives', a.id::text, to_jsonb(a)
		 FROM alternatives a
		 JOIN decisions d ON d.id = a.decision_id
		 WHERE a.decision_id = ANY($1) AND d.org_id = $2`,
			ids, orgID,
		); err != nil {
			return fmt.Errorf("storage: archive alternatives batch: %w", err)
		}
		tag, err = tx.Exec(ctx,
			`DELETE FROM alternatives WHERE decision_id = ANY($1)
		 AND decision_id IN (SELECT id FROM decisions WHERE org_id = $2)`,
			ids, orgID)
		if err != nil {
			return fmt.Errorf("storage: delete alternatives batch: %w", err)
		}
		cnt.Alternatives = tag.RowsAffected()

		// 3. Archive and delete decision_claims (scoped by org_id for defense in depth).
		if _, err := tx.Exec(ctx,
			`INSERT INTO deletion_audit_log (org_id, agent_id, table_name, record_id, record_data)
		 SELECT $2, d.agent_id, 'decision_claims', c.id::text, to_jsonb(c)
		 FROM decision_claims c
		 JOIN decisions d ON d.id = c.decision_id
		 WHERE c.decision_id = ANY($1) AND c.org_id = $2`,
			ids, orgID,
		); err != nil {
			return fmt.Errorf("storage: archive claims batch: %w", err)
		}
		tag, err = tx.Exec(ctx, `DELETE FROM decision_claims WHERE decision_id = ANY($1) AND org_id = $2`, ids, orgID)
		if err != nil {
			return fmt.Errorf("storage: delete claims batch: %w", err)
		}
		cnt.Claims = tag.RowsAffected()

		// 4. Archive and delete decision_assessments. The FK uses ON DELETE RESTRICT
		// (migration 086), so assessments must be explicitly removed before decisions.
		if _, err := tx.Exec(ctx,
			`INSERT INTO deletion_audit_log (org_id, agent_id, table_name, record_id, record_data)
		 SELECT $2, da.assessor_agent_id, 'decision_assessments', da.id::text, to_jsonb(da)
		 FROM decision_assessments da
		 WHERE da.decision_id = ANY($1) AND da.org_id = $2`,
			ids, orgID,
		); err != nil {
			return fmt.Errorf("storage: archive assessments batch: %w", err)
		}
		// SET LOCAL is transaction-scoped: it authorizes the immutability trigger
		// (prevent_assessment_mutation) to permit deletes within this tx only.
		if _, err := tx.Exec(ctx, `SET LOCAL akashi.allow_assessment_delete = 'true'`); err != nil {
			return fmt.Errorf("storage: set assessment delete flag: %w", err)
		}
		tag, err = tx.Exec(ctx,
			`DELETE FROM decision_assessments WHERE decision_id = ANY($1) AND org_id = $2`,
			ids, orgID,
		)
		if err != nil {
			return fmt.Errorf("storage: delete assessments batch: %w", err)
		}
		cnt.Assessments = tag.RowsAffected()
		if _, err := tx.Exec(ctx, `SET LOCAL akashi.allow_assessment_delete = 'false'`); err != nil {
			return fmt.Errorf("storage: reset assessment delete flag: %w", err)
		}

		// 5. Null out precedent_ref / supersedes_id references to these decisions.
		if _, err := tx.Exec(ctx, `UPDATE decisions SET precedent_ref = NULL WHERE precedent_ref = ANY($1) AND org_id = $2`, ids, orgID); err != nil {
			return fmt.Errorf("storage: clear precedent refs batch: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE decisions SET supersedes_id = NULL WHERE supersedes_id = ANY($1) AND org_id = $2`, ids, orgID); err != nil {
			return fmt.Errorf("storage: clear supersedes refs batch: %w", err)
		}

		// 6. Queue Qdrant deletions via search_outbox.
		if _, err := tx.Exec(ctx,
			`WITH targets AS (SELECT id FROM decisions WHERE id = ANY($1) AND org_id = $2)`+replaceSearchDeletesSQL,
			ids, orgID,
		); err != nil {
			return fmt.Errorf("storage: queue outbox deletes batch: %w", err)
		}

		// 7a. Archive and delete conflict_resolutions BEFORE scored_conflicts.
		// conflict_resolutions.conflict_id uses ON DELETE RESTRICT (migration 085),
		// so resolutions must be explicitly archived and removed first.
		if _, err := tx.Exec(ctx,
			`INSERT INTO deletion_audit_log (org_id, agent_id, table_name, record_id, record_data)
		 SELECT $2, 'system', 'conflict_resolutions', cr.id::text, to_jsonb(cr)
		 FROM conflict_resolutions cr
		 WHERE cr.org_id = $2
		   AND cr.conflict_id IN (
		       SELECT sc.id FROM scored_conflicts sc
		       WHERE (sc.decision_a_id = ANY($1) OR sc.decision_b_id = ANY($1)) AND sc.org_id = $2
		   )`,
			ids, orgID,
		); err != nil {
			return fmt.Errorf("storage: archive conflict resolutions batch: %w", err)
		}
		if _, err := tx.Exec(ctx, `SET LOCAL akashi.allow_conflict_resolution_delete = 'true'`); err != nil {
			return fmt.Errorf("storage: set conflict resolution delete flag: %w", err)
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM conflict_resolutions
		 WHERE org_id = $2
		   AND conflict_id IN (
		       SELECT sc.id FROM scored_conflicts sc
		       WHERE (sc.decision_a_id = ANY($1) OR sc.decision_b_id = ANY($1)) AND sc.org_id = $2
		   )`,
			ids, orgID,
		); err != nil {
			return fmt.Errorf("storage: delete conflict resolutions batch: %w", err)
		}
		if _, err := tx.Exec(ctx, `SET LOCAL akashi.allow_conflict_resolution_delete = 'false'`); err != nil {
			return fmt.Errorf("storage: reset conflict resolution delete flag: %w", err)
		}

		// 7b. Archive and delete scored conflicts referencing these decisions.
		if _, err := tx.Exec(ctx,
			`INSERT INTO deletion_audit_log (org_id, agent_id, table_name, record_id, record_data)
		 SELECT $2,
		        'system',
		        'scored_conflicts',
		        (sc.decision_a_id::text || '::' || sc.decision_b_id::text),
		        to_jsonb(sc)
		 FROM scored_conflicts sc
		 WHERE (sc.decision_a_id = ANY($1) OR sc.decision_b_id = ANY($1)) AND sc.org_id = $2`,
			ids, orgID,
		); err != nil {
			return fmt.Errorf("storage: archive conflicts batch: %w", err)
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM scored_conflicts WHERE (decision_a_id = ANY($1) OR decision_b_id = ANY($1)) AND org_id = $2`, ids, orgID,
		); err != nil {
			return fmt.Errorf("storage: delete conflicts batch: %w", err)
		}

		// 8. Archive and delete decisions.
		if _, err := tx.Exec(ctx,
			`INSERT INTO deletion_audit_log (org_id, agent_id, table_name, record_id, record_data)
		 SELECT $2, d.agent_id, 'decisions', d.id::text, to_jsonb(d)
		 FROM decisions d
		 WHERE d.id = ANY($1) AND d.org_id = $2`,
			ids, orgID,
		); err != nil {
			return fmt.Errorf("storage: archive decisions batch: %w", err)
		}
		tag, err = tx.Exec(ctx, `DELETE FROM decisions WHERE id = ANY($1) AND org_id = $2`, ids, orgID)
		if err != nil {
			return fmt.Errorf("storage: delete decisions batch: %w", err)
		}
		cnt.Decisions = tag.RowsAffected()

		return nil
	})
	if txErr != nil {
		return PurgeCount{}, false, txErr
	}
	return cnt, found, nil
}

// DropEventChunks drops TimescaleDB chunks from agent_events older than olderThan.
// Before dropping, it archives a per-org summary record to deletion_audit_log so
// the audit trail records what was purged. Returns the number of chunks dropped
// (not rows — each chunk is a time partition).
func (db *DB) DropEventChunks(ctx context.Context, olderThan time.Time) (int64, error) {
	var dropped int64
	txErr := db.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {

		// Archive a summary record per (org_id, chunk) into deletion_audit_log.
		// drop_chunks removes chunks whose range_end <= the cutoff, so we identify
		// those chunks via timescaledb_information.chunks and aggregate the events
		// they contain, grouped by org_id.
		_, err := tx.Exec(ctx,
			`WITH droppable_chunks AS (
		     SELECT chunk_name,
		            range_start::timestamptz AS range_start,
		            range_end::timestamptz   AS range_end
		     FROM timescaledb_information.chunks
		     WHERE hypertable_name = 'agent_events'
		       AND range_end::timestamptz <= $1
		 )
		 INSERT INTO deletion_audit_log (org_id, agent_id, table_name, record_id, record_data)
		 SELECT ae.org_id,
		        'system',
		        'agent_events',
		        dc.chunk_name,
		        jsonb_build_object(
		            'operation',       'retention_chunk_drop',
		            'chunk_name',      dc.chunk_name,
		            'chunk_range_start', dc.range_start,
		            'chunk_range_end',   dc.range_end,
		            'cutoff',          $1::timestamptz,
		            'event_count',     COUNT(*),
		            'min_occurred_at', MIN(ae.occurred_at),
		            'max_occurred_at', MAX(ae.occurred_at),
		            'event_types',     jsonb_agg(DISTINCT ae.event_type)
		        )
		 FROM droppable_chunks dc
		 JOIN agent_events ae ON ae.occurred_at >= dc.range_start
		                      AND ae.occurred_at <  dc.range_end
		 GROUP BY ae.org_id, dc.chunk_name, dc.range_start, dc.range_end`,
			olderThan,
		)
		if err != nil {
			return fmt.Errorf("storage: archive event chunk summary: %w", err)
		}

		err = tx.QueryRow(ctx,
			`SELECT count(*) FROM drop_chunks('agent_events', $1::timestamptz)`,
			olderThan,
		).Scan(&dropped)
		if err != nil {
			return fmt.Errorf("storage: drop event chunks: %w", err)
		}
		return nil
	})
	if txErr != nil {
		return 0, txErr
	}
	return dropped, nil
}

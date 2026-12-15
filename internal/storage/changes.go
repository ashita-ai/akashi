//go:build !lite

package storage

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// ChangeSource deliberately omits reasoning, lineage and attribution to
// third decisions. Opening the source rechecks the caller's current grants.
type ChangeSource struct {
	ID           uuid.UUID `json:"id"`
	RunID        uuid.UUID `json:"run_id"`
	AgentID      string    `json:"agent_id"`
	DecisionType string    `json:"decision_type"`
	Project      *string   `json:"project,omitempty"`
	Outcome      string    `json:"outcome"`
	Active       bool      `json:"active"`
}

// Change describes a current fact about a day, not an immutable event log.
// For replacements Decision is the successor and Peer its predecessor.
type Change struct {
	Kind              string        `json:"kind"`
	At                time.Time     `json:"at"`
	Decision          ChangeSource  `json:"decision"`
	Peer              *ChangeSource `json:"peer,omitempty"`
	ConflictID        *uuid.UUID    `json:"conflict_id,omitempty"`
	WinningDecisionID *uuid.UUID    `json:"winning_decision_id,omitempty"`
}

type DailyChanges struct {
	Changes   []Change `json:"changes"`
	Truncated bool     `json:"truncated"`
}

const changesLimit = 100

// ListChanges uses a single snapshot for both sides of every pair. Grant,
// project and erasure checks must precede LIMIT, including its lookahead row.
// A nil allowlist is unrestricted, an empty one grants no access.
func (db *DB) ListChanges(ctx context.Context, orgID uuid.UUID, from, to time.Time, project string, allowed []string) (DailyChanges, error) {
	result := DailyChanges{Changes: []Change{}}
	if allowed != nil && len(allowed) == 0 {
		return result, nil
	}
	// Confirmation preserves the original suggestion timestamp. Use the
	// predecessor's retirement time for confirmed edges, bounded below by
	// the successor's recording time in case its effective date was backdated.
	const query = `
    WITH visible AS NOT MATERIALIZED (
        SELECT d.org_id, d.id, d.run_id, d.agent_id, d.decision_type, d.project,
               d.outcome, d.valid_to IS NULL AS active
        FROM decisions d
        WHERE d.org_id=$1 AND ($4::text='' OR d.project=$4)
          AND ($5::text[] IS NULL OR d.agent_id=ANY($5))
          AND NOT EXISTS (SELECT 1 FROM decision_erasures e
                          WHERE e.org_id=d.org_id AND e.decision_id=d.id)
    ), retractions AS (
        -- Archiving may leave a copy in both tables. Only project the
        -- decision identifier, never the reason or the reviewer's identity.
        SELECT org_id, run_id, occurred_at, payload->>'decision_id' AS decision_id
        FROM agent_events
        WHERE org_id=$1 AND event_type='DecisionRetracted' AND occurred_at >= $2 AND occurred_at < $3
        UNION
        SELECT org_id, run_id, occurred_at, payload->>'decision_id'
        FROM agent_events_archive
        WHERE org_id=$1 AND event_type='DecisionRetracted' AND occurred_at >= $2 AND occurred_at < $3
    ), events(priority, kind, at_time, decision_id, peer_id, conflict_id, winner) AS (
        SELECT 0, 'conflict', detected_at, decision_a_id, decision_b_id, id, NULL::uuid
        FROM scored_conflicts
        WHERE org_id=$1 AND status='open' AND detected_at >= $2 AND detected_at < $3
        UNION ALL
        SELECT 1, status, resolved_at, decision_a_id, decision_b_id, id,
               CASE WHEN status='resolved' AND winning_decision_id IN (decision_a_id, decision_b_id)
                    THEN winning_decision_id END
        FROM scored_conflicts
        WHERE org_id=$1 AND status IN ('resolved','false_positive')
          AND resolved_at >= $2 AND resolved_at < $3
        UNION ALL
        SELECT 0, relationship, recorded_at, superseding_id, superseded_id, NULL, NULL
        FROM decision_supersedes ds
        WHERE org_id=$1 AND relationship='suggested' AND recorded_at >= $2 AND recorded_at < $3
          AND ` + SuggestionScopeSQL + `
        UNION ALL
        SELECT 1, s.relationship, greatest(a.transaction_time,b.valid_to), a.id, b.id, NULL, NULL
        FROM decision_supersedes s
        JOIN decisions a ON a.org_id=s.org_id AND a.id=s.superseding_id
        JOIN decisions b ON b.org_id=s.org_id AND b.id=s.superseded_id
        WHERE s.org_id=$1 AND s.relationship IN ('supersedes','reconciles')
          AND NOT EXISTS (
              SELECT 1 FROM resolution_batches rb
              WHERE rb.org_id=s.org_id AND rb.synthesis_id=s.superseding_id AND rb.undone_at IS NOT NULL
          )
          AND b.valid_to IS NOT NULL AND greatest(a.transaction_time,b.valid_to) >= $2
          AND greatest(a.transaction_time,b.valid_to) < $3
        UNION ALL
        SELECT 1, 'retracted', r.occurred_at, d.id, NULL, NULL, NULL
        FROM retractions r
        JOIN decisions d ON d.org_id=r.org_id AND d.run_id=r.run_id
                        AND d.id::text=r.decision_id AND d.valid_to=r.occurred_at
        UNION ALL
        SELECT 2, 'recorded', transaction_time, id, NULL, NULL, NULL
        FROM decisions
        WHERE org_id=$1 AND transaction_time >= $2 AND transaction_time < $3
    )
    SELECT e.kind, e.at_time, e.conflict_id, e.winner,
           to_jsonb(a) - 'org_id',
           to_jsonb(b) - 'org_id'
    FROM events e
    JOIN visible a ON a.org_id=$1 AND a.id=e.decision_id
    LEFT JOIN visible b ON b.org_id=$1 AND b.id=e.peer_id
    WHERE (e.kind IN ('recorded','retracted') OR b.id IS NOT NULL)
      AND (e.priority<>0 OR (a.active AND b.active))
    ORDER BY e.priority, e.at_time DESC, e.kind, e.decision_id, e.peer_id, e.conflict_id
    LIMIT $6`
	rows, err := db.pool.Query(ctx, query, orgID, from, to, project, allowed, changesLimit+1)
	if err != nil {
		return DailyChanges{}, fmt.Errorf("storage: list changes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		if len(result.Changes) == changesLimit {
			result.Truncated = true
			break
		}
		var item Change
		if err := rows.Scan(&item.Kind, &item.At, &item.ConflictID, &item.WinningDecisionID, &item.Decision, &item.Peer); err != nil {
			return DailyChanges{}, fmt.Errorf("storage: scan change: %w", err)
		}
		result.Changes = append(result.Changes, item)
	}
	if err := rows.Err(); err != nil {
		return DailyChanges{}, fmt.Errorf("storage: read changes: %w", err)
	}
	return result, nil
}

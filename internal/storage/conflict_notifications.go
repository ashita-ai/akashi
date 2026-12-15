//go:build !lite

package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ashita-ai/akashi/internal/model"
)

// ConflictNotification is one opening or reopening. Positions are only used
// internally. Public cursors are UUIDs, never a tenant's count of events.
type ConflictNotification struct {
	Position int64
	EventID  uuid.UUID
	Payload  string
}

// ConflictNotificationHead returns the most recent retained event for a new
// live subscription. No events is a valid starting position.
func (db *DB) ConflictNotificationHead(ctx context.Context, orgID uuid.UUID) (ConflictNotification, error) {
	var event ConflictNotification
	err := db.pool.QueryRow(ctx, `SELECT position, event_id FROM conflict_notifications
		WHERE org_id = $1 ORDER BY position DESC LIMIT 1`, orgID).Scan(&event.Position, &event.EventID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return event, fmt.Errorf("storage: conflict notification head: %w", err)
	}
	return event, nil
}

// ConflictNotificationPosition never resolves another organization's cursor.
func (db *DB) ConflictNotificationPosition(ctx context.Context, orgID, eventID uuid.UUID) (int64, bool, error) {
	if eventID == uuid.Nil {
		return 0, true, nil
	}
	var pos int64
	err := db.pool.QueryRow(ctx, `SELECT position FROM conflict_notifications
		WHERE org_id = $1 AND event_id = $2`, orgID, eventID).Scan(&pos)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("storage: conflict notification cursor: %w", err)
	}
	return pos, true, nil
}

// ListConflictNotifications is used by both live and catch-up delivery.
func (db *DB) ListConflictNotifications(ctx context.Context, orgID uuid.UUID, after int64, limit int) ([]ConflictNotification, error) {
	rows, err := db.pool.Query(ctx, `SELECT position, event_id, payload::text FROM conflict_notifications
		WHERE org_id = $1 AND position > $2 ORDER BY position LIMIT $3`, orgID, after, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: conflict notification page: %w", err)
	}
	events, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ConflictNotification])
	if err != nil {
		return nil, fmt.Errorf("storage: read conflict notifications: %w", err)
	}
	return events, nil
}

// Check eligibility when claiming and again when loading the callback data.
// An erasure can leave an active decision tombstone and an old explanation.
// Do not pass that explanation to external hooks.
const actionableConflictHook = `
	n.hook_delivered_at IS NULL AND sc.status='open'
	AND da.id IS NOT NULL AND db.id IS NOT NULL AND da.valid_to IS NULL AND db.valid_to IS NULL
	AND NOT EXISTS (SELECT 1 FROM decision_erasures e
		WHERE e.org_id=n.org_id AND e.decision_id IN (da.id,db.id))
	AND NOT EXISTS (SELECT 1 FROM conflict_notifications newer
		WHERE newer.org_id=n.org_id AND newer.conflict_id=n.conflict_id AND newer.position>n.position)`

// ClaimConflictHook leases one actionable event. A crashed worker's lease
// expires automatically. A later reopening supersedes any old pending lease.
func (db *DB) ClaimConflictHook(ctx context.Context, orgID uuid.UUID) (uuid.UUID, *model.DecisionConflict, error) {
	var id uuid.UUID
	var claimed *model.DecisionConflict
	// The lease must not outlive a failed read. READ COMMITTED gives
	// the second statement a fresh snapshot for the eligibility check.
	err := db.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		id, claimed, err = claimConflictHook(ctx, tx, orgID)
		return err
	})
	if err != nil {
		return uuid.Nil, nil, err
	}
	return id, claimed, nil
}

func claimConflictHook(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) (uuid.UUID, *model.DecisionConflict, error) {
	var eventID uuid.UUID
	var attempt int
	err := tx.QueryRow(ctx, `
		WITH candidate AS (
			SELECT n.event_id FROM conflict_notifications n
			JOIN scored_conflicts sc ON sc.id = n.conflict_id AND sc.org_id = n.org_id
			JOIN decisions da ON da.id = sc.decision_a_id AND da.org_id = n.org_id
			JOIN decisions db ON db.id = sc.decision_b_id AND db.org_id = n.org_id
			WHERE n.org_id = $1 AND n.hook_retry_at <= now() AND `+actionableConflictHook+`
			ORDER BY n.position LIMIT 1 FOR UPDATE OF n SKIP LOCKED
		)
		UPDATE conflict_notifications AS n SET hook_attempts = hook_attempts + 1,
			hook_retry_at = now() + interval '1 minute' * least(60, 1 << least(hook_attempts,6))
		FROM candidate WHERE n.org_id = $1 AND n.event_id = candidate.event_id
		RETURNING n.event_id,n.hook_attempts`, orgID).Scan(&eventID, &attempt)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, nil, nil
	}
	if err != nil {
		return uuid.Nil, nil, fmt.Errorf("storage: claim conflict hook: %w", err)
	}
	// The lease and the read run in separate snapshots. A concurrent
	// reopen gives the same conflict a new event ID. Never pair that
	// newer state with an old idempotency key or an expired lease.
	rows, err := tx.Query(ctx, conflictSelectBase+`
		JOIN conflict_notifications n ON n.org_id=sc.org_id AND n.conflict_id=sc.id
		WHERE n.org_id=$1 AND n.event_id=$2 AND n.hook_attempts=$3
		  AND n.hook_retry_at>now() AND `+actionableConflictHook, orgID, eventID, attempt)
	if err != nil {
		return uuid.Nil, nil, fmt.Errorf("storage: load claimed conflict hook: %w", err)
	}
	defer rows.Close()
	conflicts, err := scanConflictRows(rows)
	if err != nil {
		return uuid.Nil, nil, err
	}
	if len(conflicts) == 0 {
		return uuid.Nil, nil, nil
	}
	return eventID, &conflicts[0], nil
}

func (db *DB) CompleteConflictHook(ctx context.Context, orgID, eventID uuid.UUID) error {
	_, err := db.pool.Exec(ctx, `UPDATE conflict_notifications SET hook_delivered_at = now()
		WHERE org_id = $1 AND event_id = $2 AND hook_delivered_at IS NULL`, orgID, eventID)
	if err != nil {
		return fmt.Errorf("storage: complete conflict hook: %w", err)
	}
	return nil
}

func (db *DB) PruneConflictNotifications(ctx context.Context, orgID uuid.UUID) error {
	_, err := db.pool.Exec(ctx, `DELETE FROM conflict_notifications WHERE org_id = $1 AND position IN
		(SELECT position FROM conflict_notifications WHERE org_id = $1 AND created_at < now() - interval '30 days'
		 ORDER BY created_at LIMIT 1000)`, orgID)
	if err != nil {
		return fmt.Errorf("storage: prune conflict notifications: %w", err)
	}
	return nil
}

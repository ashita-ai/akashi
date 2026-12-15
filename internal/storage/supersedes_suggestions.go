//go:build !lite

package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ashita-ai/akashi/internal/model"
)

// InsertSupersedesSuggestion writes a detector-inferred supersedes link as a
// 'suggested' row in decision_supersedes. Idempotent: if a row already exists
// for (superseding_id, superseded_id) — whether confirmed or earlier-suggested
// — the insert is a no-op, leaving any confirmed link intact.
//
// It also refuses to write when the INVERSE row exists. The primary key is the
// ordered pair (superseding_id, superseded_id), so (X,Y) and (Y,X) do not
// collide, and direction is no longer a function of stored data: it is whatever
// the judge answered on that pass, sampled at the provider's default
// temperature. The same pair is judged in both orientations routinely — the
// per-run pairCache does not span backfill runs — so an inconsistent answer
// across two passes would otherwise persist two contradictory, agent-facing
// links with no reconciliation path. Reports inverseExists so the caller can
// surface the disagreement rather than silently resolve it.
//
// Lock both decisions in canonical order before checking the inverse. Taking
// the locks in a separate statement lets READ COMMITTED see a concurrent
// worker's committed suggestion, even if we started while it was inserting.
//
// Stale results (retired or erased decisions) are silently discarded.
// SuggestedBy must be non-empty (enforced by migration 105's CHECK constraint).
// SupersedingID and SupersededID must be distinct (enforced by table CHECK).
func (db *DB) InsertSupersedesSuggestion(ctx context.Context, s SupersedesSuggestionInsert) (inverseExists bool, err error) {
	if s.SuggestedBy == "" {
		return false, errors.New("storage: suggested_by is required for supersedes suggestion")
	}
	if s.SupersedingID == s.SupersededID {
		return false, errors.New("storage: superseding_id and superseded_id must differ")
	}
	err = db.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		current, err := scoringPairCurrent(ctx, tx, s.OrgID, s.SupersedingID, s.SupersededID)
		if err != nil || !current {
			return err
		}
		return tx.QueryRow(ctx,
			`WITH inverse AS (
		     SELECT 1 FROM decision_supersedes
		      WHERE superseding_id = $2 AND superseded_id = $1 AND org_id = $3
		 ), ins AS (
		     INSERT INTO decision_supersedes
		         (superseding_id, superseded_id, org_id, relationship, is_primary,
		          suggested_by, suggested_confidence, suggested_reason)
		     SELECT $1, $2, $3, 'suggested', FALSE, $4, $5, $6
		      WHERE NOT EXISTS (SELECT 1 FROM inverse)
		     ON CONFLICT (superseding_id, superseded_id) DO NOTHING
		     RETURNING 1
		 )
		 SELECT EXISTS (SELECT 1 FROM inverse)`,
			s.SupersedingID, s.SupersededID, s.OrgID,
			s.SuggestedBy, s.Confidence, nullableString(s.Reason),
		).Scan(&inverseExists)
	})
	if err != nil {
		return false, fmt.Errorf("storage: insert supersedes suggestion: %w", err)
	}
	return inverseExists, nil
}

// ListSupersedesSuggestionsForDecisions returns all detector-suggested
// supersedes links where the superseding decision is in the supplied set.
// Returned in (superseding_id, recorded_at DESC) order so callers can group
// by superseding decision and present newest-first.
//
// Returns an empty slice when supersedingIDs is empty.
func (db *DB) ListSupersedesSuggestionsForDecisions(ctx context.Context, orgID uuid.UUID, supersedingIDs []uuid.UUID) ([]model.SupersedesSuggestion, error) {
	return db.listSupersedesSuggestions(ctx, orgID, supersedingIDs, false)
}

// ListSupersedesSuggestionsForCheck includes incoming links for citation safety.
// The check response still presents only suggestions from matching decisions.
func (db *DB) ListSupersedesSuggestionsForCheck(ctx context.Context, orgID uuid.UUID, ids []uuid.UUID) ([]model.SupersedesSuggestion, error) {
	return db.listSupersedesSuggestions(ctx, orgID, ids, true)
}

func (db *DB) listSupersedesSuggestions(ctx context.Context, orgID uuid.UUID, ids []uuid.UUID, includeIncoming bool) ([]model.SupersedesSuggestion, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := db.pool.Query(ctx,
		`SELECT superseding_id, superseded_id, suggested_by,
		        suggested_confidence, suggested_reason, recorded_at
		 FROM decision_supersedes ds
		 WHERE org_id = $1
		   AND relationship = 'suggested'
		   AND (superseding_id = ANY($2) OR ($3 AND superseded_id = ANY($2)))
		   AND `+SuggestionScopeSQL+`
		   AND NOT EXISTS (SELECT 1 FROM decision_erasures e
		                   WHERE e.org_id=ds.org_id AND e.decision_id IN (ds.superseding_id, ds.superseded_id))
		 ORDER BY superseding_id, recorded_at DESC`,
		orgID, ids, includeIncoming)
	if err != nil {
		return nil, fmt.Errorf("storage: list supersedes suggestions: %w", err)
	}
	defer rows.Close()

	// No capacity hint: a single superseding decision can have multiple
	// suggested predecessors, so len(ids) is a poor lower bound.
	var out []model.SupersedesSuggestion
	for rows.Next() {
		var s model.SupersedesSuggestion
		var reason *string
		if err := rows.Scan(&s.SupersedingID, &s.SupersededID, &s.SuggestedBy,
			&s.Confidence, &reason, &s.RecordedAt); err != nil {
			return nil, fmt.Errorf("storage: scan supersedes suggestion: %w", err)
		}
		if reason != nil {
			s.Reason = *reason
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: iterate supersedes suggestions: %w", err)
	}
	return out, nil
}

// ListPendingSupersedesSuggestions returns pending ('suggested') supersedes
// suggestions for an org, joined with both the superseding and superseded
// decisions (both active: valid_to IS NULL) so callers get full display
// metadata in a single query. Ordered newest-first by recorded_at.
func (db *DB) ListPendingSupersedesSuggestions(ctx context.Context, orgID uuid.UUID, limit int) ([]model.SupersedesSuggestion, error) {
	return db.ListPendingSupersedesSuggestionsScoped(ctx, orgID, limit, nil, uuid.Nil, uuid.Nil)
}

// ListPendingSupersedesSuggestionsScoped applies both grants before paging.
// A link from a previous day's changes can put a visible older pair first.
// A missing, closed or inaccessible pair leaves the normal order unchanged.
func (db *DB) ListPendingSupersedesSuggestionsScoped(ctx context.Context, orgID uuid.UUID, limit int, allowed []string, successor, predecessor uuid.UUID) ([]model.SupersedesSuggestion, error) {
	limit, _ = clampPagination(limit, 0, 50, 500)

	rows, err := db.pool.Query(ctx,
		`SELECT ds.superseding_id, ds.superseded_id, ds.suggested_by,
		        ds.suggested_confidence, ds.suggested_reason, ds.recorded_at,
		        d_new.outcome, d_new.agent_id, d_new.decision_type, d_new.run_id::text,
		        d_old.outcome, d_old.agent_id, d_old.decision_type, d_old.run_id::text
		 FROM decision_supersedes ds
		 JOIN decisions d_new ON d_new.id = ds.superseding_id AND d_new.org_id = ds.org_id
		 JOIN decisions d_old ON d_old.id = ds.superseded_id AND d_old.org_id = ds.org_id
		 WHERE ds.org_id = $1
		   AND ds.relationship = 'suggested'
		   AND `+SuggestionScopeSQL+`
		   AND d_new.valid_to IS NULL
		   AND d_old.valid_to IS NULL
		   AND NOT EXISTS (SELECT 1 FROM decision_erasures e
		                   WHERE e.org_id=ds.org_id AND e.decision_id IN (ds.superseding_id, ds.superseded_id))
		   AND ($3::text[] IS NULL OR (d_new.agent_id=ANY($3) AND d_old.agent_id=ANY($3)))
		 ORDER BY (ds.superseding_id=$4 AND ds.superseded_id=$5) DESC,
		          ds.recorded_at DESC, ds.superseding_id, ds.superseded_id
		 LIMIT $2`,
		orgID, limit, allowed, successor, predecessor,
	)
	if err != nil {
		return nil, fmt.Errorf("storage: list pending supersedes suggestions: %w", err)
	}
	defer rows.Close()

	var out []model.SupersedesSuggestion
	for rows.Next() {
		var s model.SupersedesSuggestion
		var reason *string
		if err := rows.Scan(
			&s.SupersedingID, &s.SupersededID, &s.SuggestedBy,
			&s.Confidence, &reason, &s.RecordedAt,
			&s.SupersedingOutcome, &s.SupersedingAgentID, &s.SupersedingDecisionType, &s.SupersedingRunID,
			&s.SupersededOutcome, &s.SupersededAgentID, &s.SupersededDecisionType, &s.SupersededRunID,
		); err != nil {
			return nil, fmt.Errorf("storage: scan pending supersedes suggestion: %w", err)
		}
		if reason != nil {
			s.Reason = *reason
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: iterate pending supersedes suggestions: %w", err)
	}
	return out, nil
}

// ConfirmSupersedesSuggestion promotes a pending ('suggested') supersedes link
// to a confirmed 'supersedes' link within a single org-scoped transaction.
//
// In addition to promoting the decision_supersedes row (and clearing its
// suggestion attribution columns per migration 105's CHECK constraint), it:
//   - attaches supersedes_id on the superseding decision if unset (triggering
//     migration 106 to set is_primary and retire duplicate same-agent hints),
//   - soft-invalidates the superseded decision if still active (valid_to IS NULL),
//   - queues a search_outbox delete and auto-resolves open conflicts on it.
//
// Returns ErrNotFound if no matching pending suggestion exists in orgID or
// either decision is no longer current.
func (db *DB) ConfirmSupersedesSuggestion(ctx context.Context, orgID, supersedingID, supersededID uuid.UUID) error {
	return db.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// A suggestion may go stale between listing and confirmation. Lock both
		// current decisions in a consistent order before promoting the link so
		// a concurrent retraction cannot leave us retiring the only live side.
		current, err := scoringPairCurrent(ctx, tx, orgID, supersedingID, supersededID)
		if err != nil {
			return err
		}
		if !current {
			return ErrNotFound
		}
		tag, err := tx.Exec(ctx,
			`UPDATE decision_supersedes AS ds
			 SET relationship = 'supersedes',
			     is_primary = FALSE,
			     suggested_by = NULL,
			     suggested_confidence = NULL,
			     suggested_reason = NULL
			 WHERE org_id = $1
			   AND superseding_id = $2
			   AND superseded_id = $3
			   AND relationship = 'suggested'
			   AND `+SuggestionScopeSQL,
			orgID, supersedingID, supersededID,
		)
		if err != nil {
			return fmt.Errorf("storage: confirm supersedes suggestion: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("storage: supersedes suggestion (%s -> %s): %w", supersedingID, supersededID, ErrNotFound)
		}

		if _, err := tx.Exec(ctx,
			`UPDATE decisions
			 SET supersedes_id = $1
			 WHERE id = $2 AND org_id = $3 AND supersedes_id IS NULL AND valid_to IS NULL`,
			supersededID, supersedingID, orgID,
		); err != nil {
			return fmt.Errorf("storage: set supersedes_id on confirm: %w", err)
		}

		now := time.Now().UTC()
		invTag, err := tx.Exec(ctx,
			`UPDATE decisions
			 SET valid_to = $1
			 WHERE id = $2 AND org_id = $3 AND valid_to IS NULL`,
			now, supersededID, orgID,
		)
		if err != nil {
			return fmt.Errorf("storage: invalidate superseded decision on confirm: %w", err)
		}
		if invTag.RowsAffected() > 0 {
			if err := queueSearchOutbox(ctx, tx, supersededID, orgID, "delete"); err != nil {
				return fmt.Errorf("storage: queue search outbox delete on confirm: %w", err)
			}
			if _, err := AutoResolveSupersededConflictsTx(ctx, tx, orgID, supersededID, supersedingID); err != nil {
				return fmt.Errorf("storage: auto-resolve conflicts on confirm: %w", err)
			}
		}
		return nil
	})
}

// DismissSupersedesSuggestion deletes a pending ('suggested') supersedes link
// scoped to orgID. Confirmed ('supersedes', 'reconciles') rows are never
// deleted. Returns ErrNotFound if no matching pending suggestion exists.
func (db *DB) DismissSupersedesSuggestion(ctx context.Context, orgID, supersedingID, supersededID uuid.UUID) error {
	tag, err := db.pool.Exec(ctx,
		`DELETE FROM decision_supersedes
		 WHERE org_id = $1
		   AND superseding_id = $2
		   AND superseded_id = $3
		   AND relationship = 'suggested'`,
		orgID, supersedingID, supersededID,
	)
	if err != nil {
		return fmt.Errorf("storage: dismiss supersedes suggestion: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("storage: supersedes suggestion (%s -> %s): %w", supersedingID, supersededID, ErrNotFound)
	}
	return nil
}

// DeleteOldSupersedesSuggestions removes 'suggested' rows older than the
// given cutoff. Confirmed rows (relationship='supersedes' or 'reconciles')
// are never touched. Returns the number of rows deleted.
//
// Used by the retention worker to bound suggestion-table growth — agents
// either confirm a suggestion (which promotes the row via the trigger from
// migration 104) or implicitly dismiss it by letting the cutoff pass.
func (db *DB) DeleteOldSupersedesSuggestions(ctx context.Context, before time.Time) (int64, error) {
	tag, err := db.pool.Exec(ctx,
		`DELETE FROM decision_supersedes
		 WHERE relationship = 'suggested' AND recorded_at < $1`,
		before)
	if err != nil {
		return 0, fmt.Errorf("storage: delete old supersedes suggestions: %w", err)
	}
	return tag.RowsAffected(), nil
}

// nullableString returns nil for empty strings so the database stores NULL
// rather than the empty string. Used for optional VARCHAR columns where the
// distinction matters for CHECK constraints.
func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

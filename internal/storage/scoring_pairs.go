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

const (
	MaxScoringAttempts = 5
	minScoringLease    = 10 * time.Minute
)

// ScoringPair preserves the original judge's A/B input direction. The table
// key is ordered independently so discovering B from A and A from B coalesces.
type ScoringPair struct {
	OrgID, SourceID, CandidateID uuid.UUID
	Version                      string
}

// ScoringAttempt is a lease, not a database transaction. The random token
// fences a delayed response after recovery or an operator replay.
type ScoringAttempt struct {
	ScoringPair
	Token    uuid.UUID
	Attempts int
}

// Lock the current rows in one order before writing derived data. A worker
// may have been waiting on an erasure transaction during the lock query.
// Read the tombstones in a fresh statement so that commit is visible.
func lockScoringTargets(ctx context.Context, tx pgx.Tx, ids, orgs []uuid.UUID) (int64, error) {
	tag, err := tx.Exec(ctx, `SELECT d.id
		FROM unnest($1::uuid[], $2::uuid[]) AS input(id,org_id)
		JOIN decisions d ON d.id=input.id AND d.org_id=input.org_id
		WHERE d.valid_to IS NULL ORDER BY d.id FOR NO KEY UPDATE OF d`, ids, orgs)
	if err != nil {
		return 0, fmt.Errorf("storage: lock scoring targets: %w", err)
	}
	return tag.RowsAffected(), nil
}

// All-or-nothing writes must reject the whole input if one side disappeared.
func scoringTargetsCurrent(ctx context.Context, tx pgx.Tx, ids, orgs []uuid.UUID) (bool, error) {
	n, err := lockScoringTargets(ctx, tx, ids, orgs)
	if err != nil || int(n) != len(ids) {
		return false, err
	}
	var current bool
	err = tx.QueryRow(ctx, `SELECT NOT EXISTS (
		SELECT 1 FROM unnest($1::uuid[], $2::uuid[]) AS input(id,org_id)
		JOIN decision_erasures e ON e.decision_id=input.id AND e.org_id=input.org_id
	)`, ids, orgs).Scan(&current)
	if err != nil {
		return false, fmt.Errorf("storage: check scoring tombstones: %w", err)
	}
	return current, nil
}

func scoringPairCurrent(ctx context.Context, tx pgx.Tx, org, a, b uuid.UUID) (bool, error) {
	if a == b {
		return false, nil
	}
	return scoringTargetsCurrent(ctx, tx, []uuid.UUID{a, b}, []uuid.UUID{org, org})
}

// BeginScoringPair claims a fresh pair or an explicitly scheduled retry.
// A nil attempt means the pair was already claimed, completed or exhausted.
// SELECTing both decisions scopes the insert to a single tenant and rejects
// retirements between candidate hydration and the paid call.
func (db *DB) BeginScoringPair(ctx context.Context, pair ScoringPair, retry bool, validationBudget time.Duration) (*ScoringAttempt, error) {
	a := &ScoringAttempt{ScoringPair: pair, Token: uuid.New()}
	const first = `
		INSERT INTO conflict_scoring_pairs
		  (org_id, decision_a_id, decision_b_id, source_is_a, scorer_version, status, attempts, lease_id, next_attempt_at)
		SELECT $1, LEAST(d.id,c.id), GREATEST(d.id,c.id), d.id < c.id, $4, 'running', 1, $5,
		       now() + $6 * interval '1 second'
		FROM decisions d JOIN decisions c ON c.org_id = d.org_id
		WHERE d.org_id = $1 AND d.id = $2 AND c.id = $3 AND d.id <> c.id
		  AND d.valid_to IS NULL AND c.valid_to IS NULL
		  AND NOT EXISTS (SELECT 1 FROM decision_erasures e WHERE e.org_id=$1 AND e.decision_id IN(d.id,c.id))
		ON CONFLICT DO NOTHING RETURNING attempts`
	const reclaim = `
		UPDATE conflict_scoring_pairs
		SET status = 'running', attempts = attempts + 1, lease_id = $5,
		    next_attempt_at = now() + $6 * interval '1 second', updated_at = now()
		WHERE org_id = $1 AND decision_a_id = LEAST($2::uuid,$3::uuid)
		  AND decision_b_id = GREATEST($2::uuid,$3::uuid) AND scorer_version = $4
		  AND source_is_a = ($2::uuid < $3::uuid)
		  AND status IN ('running','retry') AND next_attempt_at <= now() AND attempts < $7
		RETURNING attempts`
	sql := first
	// Allow a long configured provider deadline (including both stages of
	// a cascade) plus time for result persistence and sibling validation.
	lease := max(minScoringLease, validationBudget+5*time.Minute)
	args := []any{pair.OrgID, pair.SourceID, pair.CandidateID, pair.Version, a.Token, lease.Seconds()}
	if retry {
		sql = reclaim
		args = append(args, MaxScoringAttempts)
	}
	err := db.pool.QueryRow(ctx, sql, args...).Scan(&a.Attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("storage: begin scoring pair: %w", err)
	}
	return a, nil
}

// DueScoringPairs includes abandoned leases even after the originating
// decision leaves the backfill window. Only a successful BeginScoringPair
// grants permission to run the call. A crash on the last attempt exhausts it.
// SECURITY: global background sweep, as for FindEmbeddedDecisionIDsSince.
// Every result carries its org ID and every claim is tenant-scoped.
func (db *DB) DueScoringPairs(ctx context.Context, version string, limit int) ([]ScoringPair, error) {
	rows, err := db.pool.Query(ctx, `
		WITH expired AS (
			UPDATE conflict_scoring_pairs
			   SET status = 'exhausted', lease_id = NULL, next_attempt_at = NULL,
			       last_error = 'lease_expired', updated_at = now()
			 WHERE scorer_version = $1 AND status = 'running'
			   AND next_attempt_at <= now() AND attempts >= $2
		)
		SELECT org_id, CASE WHEN source_is_a THEN decision_a_id ELSE decision_b_id END,
		               CASE WHEN source_is_a THEN decision_b_id ELSE decision_a_id END
		FROM conflict_scoring_pairs
		WHERE scorer_version = $1 AND status IN ('running','retry')
		  AND next_attempt_at <= now() AND attempts < $2
		ORDER BY next_attempt_at, org_id, decision_a_id, decision_b_id
		LIMIT $3`, version, MaxScoringAttempts, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: list scoring retries: %w", err)
	}
	defer rows.Close()
	var pairs []ScoringPair
	for rows.Next() {
		pair := ScoringPair{Version: version}
		if err := rows.Scan(&pair.OrgID, &pair.SourceID, &pair.CandidateID); err != nil {
			return nil, fmt.Errorf("storage: scan scoring retry: %w", err)
		}
		pairs = append(pairs, pair)
	}
	return pairs, rows.Err()
}

// CheckScoringLease fences a delayed result before any externally visible
// writes. Reserve enough time for the bounded write context so a retry cannot
// reclaim the pair while a conflict or suggestion is being saved.
func (db *DB) CheckScoringLease(ctx context.Context, a *ScoringAttempt, writeBudget time.Duration) error {
	var held, current bool
	err := db.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM conflict_scoring_pairs
			 WHERE org_id = $1 AND decision_a_id = LEAST($2::uuid,$3::uuid)
			   AND decision_b_id = GREATEST($2::uuid,$3::uuid) AND scorer_version = $4
			   AND lease_id = $5 AND status = 'running'
			   AND next_attempt_at > now() + $6 * interval '1 second'
		), (SELECT count(*)=2 FROM decisions d
		    WHERE d.org_id=$1 AND d.id IN($2,$3) AND d.valid_to IS NULL
		      AND NOT EXISTS (SELECT 1 FROM decision_erasures e WHERE e.org_id=d.org_id AND e.decision_id=d.id))
		`, a.OrgID, a.SourceID, a.CandidateID, a.Version, a.Token, writeBudget.Seconds()).Scan(&held, &current)
	if err != nil {
		return fmt.Errorf("storage: check scoring lease: %w", err)
	}
	if !held {
		return fmt.Errorf("storage: scoring lease no longer owned: %w", ErrNotFound)
	}
	if !current {
		return ErrRevisedDecisions
	}
	return nil
}

// FinishScoringPair accepts a short error class only, never a provider error.
// Empty means the pair is complete, including non-conflicts and suppressions.
func (db *DB) FinishScoringPair(ctx context.Context, a *ScoringAttempt, failure string) (string, error) {
	status := "complete"
	var delay *float64
	if failure != "" {
		status = "exhausted"
		if a.Attempts < MaxScoringAttempts {
			status = "retry"
			seconds := (time.Minute << (a.Attempts - 1)).Seconds()
			delay = &seconds
		}
	}
	tag, err := db.pool.Exec(ctx, `
		UPDATE conflict_scoring_pairs
		   SET status = $6, lease_id = NULL, next_attempt_at = now() + $7 * interval '1 second',
		       last_error = NULLIF($8,''), updated_at = now()
		 WHERE org_id = $1 AND decision_a_id = LEAST($2::uuid,$3::uuid)
		   AND decision_b_id = GREATEST($2::uuid,$3::uuid) AND scorer_version = $4
		   AND lease_id = $5 AND status = 'running'`,
		a.OrgID, a.SourceID, a.CandidateID, a.Version, a.Token, status, delay, failure)
	if err != nil {
		return "", fmt.Errorf("storage: finish scoring pair: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return "", fmt.Errorf("storage: scoring lease no longer owned: %w", ErrNotFound)
	}
	return status, nil
}

// HasUnfinishedScoring looks for a failed attempt without a later completion,
// including recovery by a different scorer version. A failure has no severity,
// category or detection date. The warning describes the decision scope only.
func (db *DB) HasUnfinishedScoring(ctx context.Context, orgID uuid.UUID, f ConflictGroupFilters) (bool, error) {
	var pending bool
	err := db.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM conflict_scoring_pairs p
			JOIN decisions a ON a.org_id = p.org_id AND a.id = p.decision_a_id
			JOIN decisions b ON b.org_id = p.org_id AND b.id = p.decision_b_id
			WHERE p.org_id = $1 AND a.valid_to IS NULL AND b.valid_to IS NULL
			  AND (p.status IN ('retry', 'exhausted')
			       OR (p.status = 'running' AND (p.last_error IS NOT NULL OR p.next_attempt_at <= now())))
			  AND ($2::text[] IS NULL OR (a.agent_id = ANY($2) AND b.agent_id = ANY($2)))
			  AND ($3::text IS NULL OR a.project = $3 OR b.project = $3)
			  AND ($4::text IS NULL OR a.agent_id = $4 OR b.agent_id = $4)
			  AND ($5::text IS NULL OR LOWER(TRIM(a.decision_type)) = LOWER(TRIM($5))
			                        OR LOWER(TRIM(b.decision_type)) = LOWER(TRIM($5)))
			  AND ($6::text IS NULL OR ($6 = 'cross_agent' AND a.agent_id <> b.agent_id)
			                       OR ($6 = 'self_contradiction' AND a.agent_id = b.agent_id))
			  AND ($7::uuid[] IS NULL OR p.decision_a_id = ANY($7) OR p.decision_b_id = ANY($7))
			  AND NOT EXISTS (SELECT 1 FROM decision_erasures e
			                  WHERE e.org_id = p.org_id AND e.decision_id IN (a.id,b.id))
			  AND NOT EXISTS (
			      SELECT 1 FROM conflict_scoring_pairs done
			      WHERE done.org_id = p.org_id AND done.decision_a_id = p.decision_a_id
			        AND done.decision_b_id = p.decision_b_id AND done.status = 'complete'
			        AND done.updated_at >= p.updated_at)
		)`, orgID, grantedAgentIDs(f.Granted), f.Project, f.AgentID, f.DecisionType, f.ConflictKind, f.ScoringDecisionIDs).Scan(&pending)
	return pending, err
}

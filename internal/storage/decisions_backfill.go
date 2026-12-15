//go:build !lite

package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pgvector/pgvector-go"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/search"
)

// FindUnembeddedDecisions returns active decisions that have no embedding vector,
// ordered newest-first so recent decisions become searchable and conflict-scorable
// immediately even while draining a large outage backlog.
// SECURITY: Intentionally global — background backfill across all orgs. Each
// returned row includes OrgID for downstream scoping (BackfillEmbedding).
func (db *DB) FindUnembeddedDecisions(ctx context.Context, limit int) ([]UnembeddedDecision, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := db.pool.Query(ctx,
		`SELECT d.id, d.org_id, d.decision_type, d.outcome, d.reasoning
		 FROM decisions d
		 WHERE d.embedding IS NULL AND d.valid_to IS NULL
		   AND NOT EXISTS (
		       SELECT 1 FROM decision_erasures de
		       WHERE de.decision_id = d.id AND de.org_id = d.org_id
		   )
		 ORDER BY d.valid_from DESC
		 LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: find unembedded decisions: %w", err)
	}
	defer rows.Close()

	var results []UnembeddedDecision
	for rows.Next() {
		var d UnembeddedDecision
		if err := rows.Scan(&d.ID, &d.OrgID, &d.DecisionType, &d.Outcome, &d.Reasoning); err != nil {
			return nil, fmt.Errorf("storage: scan unembedded decision: %w", err)
		}
		results = append(results, d)
	}
	return results, rows.Err()
}

// EmbeddingBackfillItem pairs a decision with the embedding vector to persist
// during batched backfill writes.
type EmbeddingBackfillItem struct {
	DecisionID uuid.UUID
	OrgID      uuid.UUID
	Embedding  pgvector.Vector
}

// BackfillEmbedding updates a decision's embedding and queues a search outbox
// entry so the outbox worker syncs it to Qdrant. Both writes are atomic.
func (db *DB) BackfillEmbedding(ctx context.Context, id, orgID uuid.UUID, emb pgvector.Vector) error {
	_, err := db.BackfillEmbeddingsBatch(ctx, []EmbeddingBackfillItem{{DecisionID: id, OrgID: orgID, Embedding: emb}})
	return err
}

// BackfillEmbeddingsBatch updates embeddings for a batch of active decisions
// and queues search_outbox upsert entries for every updated decision inside a
// single transaction. Decisions revised or deleted concurrently are skipped
// silently. Returns the number of decisions updated.
func (db *DB) BackfillEmbeddingsBatch(ctx context.Context, items []EmbeddingBackfillItem) (int, error) {
	if len(items) == 0 {
		return 0, nil
	}

	ids := make([]uuid.UUID, len(items))
	orgIDs := make([]uuid.UUID, len(items))
	embeddings := make([]pgvector.Vector, len(items))
	for i, item := range items {
		ids[i] = item.DecisionID
		orgIDs[i] = item.OrgID
		embeddings[i] = item.Embedding
	}

	var updated int
	err := db.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := lockScoringTargets(ctx, tx, ids, orgIDs); err != nil {
			return err
		}
		rows, err := tx.Query(ctx,
			`UPDATE decisions d
			 SET embedding = u.emb
			 FROM unnest($1::uuid[], $2::uuid[], $3::vector[]) AS u(id, org_id, emb)
			 WHERE d.id = u.id AND d.org_id = u.org_id AND d.valid_to IS NULL
			   AND NOT EXISTS(SELECT 1 FROM decision_erasures e WHERE e.org_id=d.org_id AND e.decision_id=d.id)
			 RETURNING d.id, d.org_id`,
			ids, orgIDs, embeddings,
		)
		if err != nil {
			return fmt.Errorf("storage: batch update embeddings: %w", err)
		}

		var updatedIDs []uuid.UUID
		var updatedOrgIDs []uuid.UUID
		for rows.Next() {
			var id, orgID uuid.UUID
			if err := rows.Scan(&id, &orgID); err != nil {
				rows.Close()
				return fmt.Errorf("storage: scan updated embedding row: %w", err)
			}
			updatedIDs = append(updatedIDs, id)
			updatedOrgIDs = append(updatedOrgIDs, orgID)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("storage: iterate updated embedding rows: %w", err)
		}

		updated = len(updatedIDs)
		if updated == 0 {
			return nil
		}

		_, err = tx.Exec(ctx,
			`INSERT INTO search_outbox (decision_id, org_id, operation)
			 SELECT DISTINCT u.id, u.org_id, 'upsert'
			 FROM unnest($1::uuid[], $2::uuid[]) AS u(id, org_id)
			 ON CONFLICT (decision_id, operation) DO UPDATE SET created_at = now(), attempts = 0, locked_until = NULL`,
			updatedIDs, updatedOrgIDs,
		)
		if err != nil {
			return fmt.Errorf("storage: queue batch backfill outbox: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return updated, nil
}

// FindDecisionsMissingOutcomeEmbedding returns active decisions that have
// embedding but no outcome_embedding (for backfilling Option B), ordered newest-first.
// SECURITY: Intentionally global — background backfill across all orgs. Each
// returned row includes OrgID for downstream scoping (BackfillOutcomeEmbedding).
func (db *DB) FindDecisionsMissingOutcomeEmbedding(ctx context.Context, limit int) ([]UnembeddedDecision, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := db.pool.Query(ctx,
		`SELECT d.id, d.org_id, d.decision_type, d.outcome, d.reasoning
		 FROM decisions d
		 WHERE d.embedding IS NOT NULL AND d.outcome_embedding IS NULL AND d.valid_to IS NULL
		   AND NOT EXISTS (
		       SELECT 1 FROM decision_erasures de
		       WHERE de.decision_id = d.id AND de.org_id = d.org_id
		   )
		 ORDER BY d.valid_from DESC
		 LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: find decisions missing outcome embedding: %w", err)
	}
	defer rows.Close()

	var results []UnembeddedDecision
	for rows.Next() {
		var d UnembeddedDecision
		if err := rows.Scan(&d.ID, &d.OrgID, &d.DecisionType, &d.Outcome, &d.Reasoning); err != nil {
			return nil, fmt.Errorf("storage: scan decision: %w", err)
		}
		results = append(results, d)
	}
	return results, rows.Err()
}

// BackfillOutcomeEmbedding updates a decision's outcome_embedding. Unlike
// BackfillEmbedding, this does not queue an outbox entry — outcome_embedding
// is used only for semantic conflict detection, not for Qdrant vector search.
func (db *DB) BackfillOutcomeEmbedding(ctx context.Context, id, orgID uuid.UUID, emb pgvector.Vector) error {
	_, err := db.BackfillOutcomeEmbeddingsBatch(ctx, []EmbeddingBackfillItem{{DecisionID: id, OrgID: orgID, Embedding: emb}})
	return err
}

// BackfillOutcomeEmbeddingsBatch updates outcome_embedding for a batch of
// active decisions inside a single transaction. Unlike BackfillEmbeddingsBatch,
// this does not queue search_outbox entries because outcome_embedding is used
// only for semantic conflict detection. Returns the number of rows updated.
func (db *DB) BackfillOutcomeEmbeddingsBatch(ctx context.Context, items []EmbeddingBackfillItem) (int, error) {
	if len(items) == 0 {
		return 0, nil
	}

	ids := make([]uuid.UUID, len(items))
	orgIDs := make([]uuid.UUID, len(items))
	embeddings := make([]pgvector.Vector, len(items))
	for i, item := range items {
		ids[i] = item.DecisionID
		orgIDs[i] = item.OrgID
		embeddings[i] = item.Embedding
	}

	var updated int
	err := db.WithTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := lockScoringTargets(ctx, tx, ids, orgIDs); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx,
			`UPDATE decisions d
			 SET outcome_embedding = u.emb
			 FROM unnest($1::uuid[], $2::uuid[], $3::vector[]) AS u(id, org_id, emb)
			 WHERE d.id = u.id AND d.org_id = u.org_id AND d.valid_to IS NULL
			   AND NOT EXISTS(SELECT 1 FROM decision_erasures e WHERE e.org_id=d.org_id AND e.decision_id=d.id)`,
			ids, orgIDs, embeddings,
		)
		if err != nil {
			return fmt.Errorf("storage: batch update outcome embeddings: %w", err)
		}
		updated = int(tag.RowsAffected())
		return nil
	})
	if err != nil {
		return 0, err
	}
	return updated, nil
}

// PgCandidateFinder implements search.CandidateFinder using a Postgres sequential scan.
// This is the "no-Qdrant" fallback: acceptable for small deployments (<100k decisions)
// where latency from a sequential scan is tolerable. At scale, use QdrantIndex instead.
//
// Once Postgres HNSW indexes are dropped (migration 049), this performs a full sequential
// scan for each ANN call — suitable only when Qdrant is unavailable and the dataset is small.
type PgCandidateFinder struct {
	db *DB
}

// NewPgCandidateFinder returns a CandidateFinder backed by Postgres sequential scan.
func NewPgCandidateFinder(db *DB) *PgCandidateFinder {
	return &PgCandidateFinder{db: db}
}

// FindSimilar returns the top-limit decisions ordered by cosine distance to embedding,
// scoped to the org. excludeID is filtered in SQL. project scoping is strict: a non-nil
// project matches only decisions with that exact project value; a nil project matches only
// decisions with no project set. This mirrors the Qdrant path and prevents cross-project
// conflict contamination.
func (f *PgCandidateFinder) FindSimilar(ctx context.Context, orgID uuid.UUID, embedding []float32, excludeID uuid.UUID, projects []string, limit int) ([]search.Result, error) {
	return f.FindSimilarInWindow(ctx, orgID, embedding, excludeID, projects, limit, nil)
}

// FindSimilarInWindow limits the eligible set before ordering by cosine distance.
// A nil or empty list selects only decisions without a project.
func (f *PgCandidateFinder) FindSimilarInWindow(ctx context.Context, orgID uuid.UUID, embedding []float32, excludeID uuid.UUID, projects []string, limit int, window *search.CandidateWindow) ([]search.Result, error) {
	if limit <= 0 {
		limit = 50
	}
	var scope any
	if len(projects) > 0 {
		scope = projects
	}
	q := `SELECT id, 1 - (embedding <=> $3) AS score
		  FROM decisions
		  WHERE org_id = $1 AND id != $2 AND embedding IS NOT NULL AND outcome_embedding IS NOT NULL AND valid_to IS NULL
		    AND NOT EXISTS(SELECT 1 FROM decision_erasures e WHERE e.org_id=$1 AND e.decision_id=decisions.id)
		    AND (project = ANY($5::text[]) OR ($5 IS NULL AND project IS NULL))`
	args := []any{orgID, excludeID, pgvector.NewVector(embedding), limit, scope}
	if window != nil {
		q += " AND valid_from BETWEEN $6 AND $7"
		args = append(args, window.From, window.To)
	}
	q += " ORDER BY embedding <=> $3 LIMIT $4"

	rows, err := f.db.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: pg candidate finder: %w", err)
	}
	defer rows.Close()

	var results []search.Result
	for rows.Next() {
		var id uuid.UUID
		var score float32
		if err := rows.Scan(&id, &score); err != nil {
			return nil, fmt.Errorf("storage: scan candidate: %w", err)
		}
		results = append(results, search.Result{DecisionID: id, Score: score})
	}
	return results, rows.Err()
}

// GetDecisionEmbeddings returns (embedding, outcome_embedding) pairs for a batch of decisions.
// Used by consensus scoring to prepare Qdrant queries and pairwise cosine comparisons.
// Only decisions with both embeddings populated are included in the result.
func (db *DB) GetDecisionEmbeddings(ctx context.Context, ids []uuid.UUID, orgID uuid.UUID) (map[uuid.UUID][2]pgvector.Vector, error) {
	if len(ids) == 0 {
		return map[uuid.UUID][2]pgvector.Vector{}, nil
	}

	rows, err := db.pool.Query(ctx,
		`SELECT id, embedding, outcome_embedding
		 FROM decisions
		 WHERE id = ANY($1) AND org_id = $2 AND valid_to IS NULL
		   AND embedding IS NOT NULL AND outcome_embedding IS NOT NULL
		   AND NOT EXISTS(SELECT 1 FROM decision_erasures e WHERE e.org_id=$2 AND e.decision_id=decisions.id)`,
		ids, orgID)
	if err != nil {
		return nil, fmt.Errorf("storage: get decision embeddings: %w", err)
	}
	defer rows.Close()

	result := make(map[uuid.UUID][2]pgvector.Vector, len(ids))
	for rows.Next() {
		var id uuid.UUID
		var emb, outcomeEmb pgvector.Vector
		if err := rows.Scan(&id, &emb, &outcomeEmb); err != nil {
			return nil, fmt.Errorf("storage: scan decision embeddings: %w", err)
		}
		result[id] = [2]pgvector.Vector{emb, outcomeEmb}
	}
	return result, rows.Err()
}

// GetConsensusNeighbors rechecks candidate ownership and project against
// current, unerased decisions without loading full decisions or topic vectors.
func (db *DB) GetConsensusNeighbors(ctx context.Context, ids []uuid.UUID, orgID uuid.UUID) (map[uuid.UUID]ConsensusNeighbor, error) {
	result := make(map[uuid.UUID]ConsensusNeighbor, len(ids))
	if len(ids) == 0 {
		return result, nil
	}
	rows, err := db.pool.Query(ctx, `SELECT id, agent_id, COALESCE(project, ''), outcome_embedding
		FROM decisions d
		WHERE id = ANY($1) AND org_id = $2 AND valid_to IS NULL
		  AND embedding IS NOT NULL AND outcome_embedding IS NOT NULL AND outcome <> $3
		  AND NOT EXISTS (SELECT 1 FROM decision_erasures e WHERE e.org_id = d.org_id AND e.decision_id = d.id)`,
		ids, orgID, ErasedSentinel)
	if err != nil {
		return nil, fmt.Errorf("storage: get consensus neighbors: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var n ConsensusNeighbor
		if err := rows.Scan(&id, &n.AgentID, &n.Project, &n.OutcomeEmbedding); err != nil {
			return nil, fmt.Errorf("storage: scan consensus neighbor: %w", err)
		}
		result[id] = n
	}
	return result, rows.Err()
}

// GetConflictCount returns the number of open conflicts involving a decision.
func (db *DB) GetConflictCount(ctx context.Context, decisionID, orgID uuid.UUID) (int, error) {
	var count int
	err := db.pool.QueryRow(ctx,
		`SELECT COUNT(*)
		 FROM scored_conflicts
		 WHERE org_id = $2
		   AND status = 'open'
		   AND (decision_a_id = $1 OR decision_b_id = $1)`,
		decisionID, orgID,
	).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("storage: conflict count: %w", err)
	}
	return count, nil
}

// GetConflictCountsBatch returns conflict counts for a batch of decisions.
// A conflict is counted if there is an open entry in scored_conflicts.
// Decisions with no conflicts are absent from the returned map.
func (db *DB) GetConflictCountsBatch(ctx context.Context, ids []uuid.UUID, orgID uuid.UUID) (map[uuid.UUID]int, error) {
	if len(ids) == 0 {
		return map[uuid.UUID]int{}, nil
	}

	rows, err := db.pool.Query(ctx, `
		WITH batch AS (SELECT unnest($1::uuid[]) AS id)
		SELECT b.id, COUNT(*) AS conflict_count
		FROM batch b
		JOIN scored_conflicts sc
		     ON (sc.decision_a_id = b.id OR sc.decision_b_id = b.id)
		     AND sc.org_id = $2
		     AND sc.status = 'open'
		GROUP BY b.id`, ids, orgID)
	if err != nil {
		return nil, fmt.Errorf("storage: conflict counts batch: %w", err)
	}
	defer rows.Close()

	result := make(map[uuid.UUID]int, len(ids))
	for rows.Next() {
		var id uuid.UUID
		var count int
		if err := rows.Scan(&id, &count); err != nil {
			return nil, fmt.Errorf("storage: scan conflict count: %w", err)
		}
		result[id] = count
	}
	return result, rows.Err()
}

// FindEmbeddedDecisionIDs returns IDs of current decisions that have both
// embedding and outcome_embedding populated but have NOT yet been scored for
// conflicts (conflict_scored_at IS NULL). Used by conflict scoring backfill
// so that server restarts only score new decisions, not the entire corpus.
// SECURITY: Intentionally global — background backfill across all orgs. Each
// returned row includes OrgID for downstream scoping (ScoreForDecision).
func (db *DB) FindEmbeddedDecisionIDs(ctx context.Context, limit int) ([]DecisionRef, error) {
	return db.FindEmbeddedDecisionIDsSince(ctx, limit, time.Time{})
}

// FindEmbeddedDecisionIDsSince is FindEmbeddedDecisionIDs bounded to decisions
// with valid_from at or after since. A zero since is unbounded.
//
// The window exists because scoring the whole corpus and scoring the actionable
// part of it are very different amounts of work for nearly the same value. A
// forced rescore resets every decision's scored mark, and re-judging months-old
// pairs costs a full LLM call each to surface disputes that were settled in
// practice long ago. Decisions outside the window keep conflict_scored_at NULL
// rather than being marked scored: they are genuinely unscored, and widening or
// removing the window later picks them up with no further bookkeeping.
//
// SECURITY: Intentionally global — background backfill across all orgs. Each
// returned row includes OrgID for downstream scoping (ScoreForDecision).
func (db *DB) FindEmbeddedDecisionIDsSince(ctx context.Context, limit int, since time.Time) ([]DecisionRef, error) {
	if limit <= 0 {
		limit = 1000
	}
	var sinceArg any
	if !since.IsZero() {
		sinceArg = since
	}
	rows, err := db.pool.Query(ctx,
		`SELECT id, org_id FROM decisions
		 WHERE valid_to IS NULL
		   AND embedding IS NOT NULL
		   AND outcome_embedding IS NOT NULL
		   AND conflict_scored_at IS NULL
		   AND NOT EXISTS(SELECT 1 FROM decision_erasures e WHERE e.org_id=decisions.org_id AND e.decision_id=decisions.id)
		   AND ($2::timestamptz IS NULL OR valid_from >= $2)
		 ORDER BY valid_from ASC
		 LIMIT $1`, limit, sinceArg)
	if err != nil {
		return nil, fmt.Errorf("storage: find embedded decision IDs: %w", err)
	}
	defer rows.Close()

	var refs []DecisionRef
	for rows.Next() {
		var r DecisionRef
		if err := rows.Scan(&r.ID, &r.OrgID); err != nil {
			return nil, fmt.Errorf("storage: scan embedded decision ref: %w", err)
		}
		refs = append(refs, r)
	}
	return refs, rows.Err()
}

// MarkDecisionConflictScored sets conflict_scored_at to now() for a decision.
// Called after ScoreForDecision completes so the decision won't be re-processed
// on subsequent backfill runs.
func (db *DB) MarkDecisionConflictScored(ctx context.Context, id, orgID uuid.UUID) error {
	_, err := db.pool.Exec(ctx,
		`UPDATE decisions SET conflict_scored_at = now() WHERE id = $1 AND org_id = $2`, id, orgID)
	if err != nil {
		return fmt.Errorf("storage: mark decision conflict scored: %w", err)
	}
	return nil
}

// CountUnscoredDecisions returns the number of decisions that have embeddings
// but have not yet been conflict-scored. Used by the OpenTelemetry observable
// gauge callback to report backfill progress.
// SECURITY: Intentionally global — aggregate metric with no tenant data exposed.
func (db *DB) CountUnscoredDecisions(ctx context.Context) (int64, error) {
	var count int64
	err := db.pool.QueryRow(ctx,
		`SELECT count(*) FROM decisions
		 WHERE valid_to IS NULL
		   AND embedding IS NOT NULL
		   AND outcome_embedding IS NOT NULL
		   AND conflict_scored_at IS NULL
		   AND NOT EXISTS(SELECT 1 FROM decision_erasures e WHERE e.org_id=decisions.org_id AND e.decision_id=decisions.id)`).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("storage: count unscored decisions: %w", err)
	}
	return count, nil
}

// ResetConflictScoredAt clears conflict_scored_at for all decisions, forcing
// the next backfill to re-score everything. Used when transitioning from
// embedding-only to LLM-validated scoring so all pairs get re-evaluated.
// SECURITY: Intentionally global — this is a one-time migration operation on
// startup that transitions ALL orgs from embedding-only to LLM-validated
// scoring. Scoping per-org would require iterating ListOrganizationIDs and
// yield the same result since the condition is server-wide (HasLLMValidator).
func (db *DB) ResetConflictScoredAt(ctx context.Context) (int64, error) {
	return resetConflictScoredAt(ctx, db.pool)
}

// ResetConflictScoringTx invalidates discovery and the active judge's pair
// history together with the caller's removal of open conflicts. Otherwise a
// successful validation could suppress its own replacement after a rescore.
// SECURITY: Intentionally global, only used by the forced startup rescore.
func ResetConflictScoringTx(ctx context.Context, tx pgx.Tx, version string) (decisions, pairs int64, err error) {
	tag, err := tx.Exec(ctx, `DELETE FROM conflict_scoring_pairs WHERE scorer_version = $1`, version)
	if err != nil {
		return 0, 0, fmt.Errorf("storage: clear pair ledger for rescore: %w", err)
	}
	decisions, err = resetConflictScoredAt(ctx, tx)
	return decisions, tag.RowsAffected(), err
}

func resetConflictScoredAt(ctx context.Context, exec pgxExecer) (int64, error) {
	tag, err := exec.Exec(ctx,
		`UPDATE decisions SET conflict_scored_at = NULL WHERE conflict_scored_at IS NOT NULL`)
	if err != nil {
		return 0, fmt.Errorf("storage: reset conflict scored_at: %w", err)
	}
	return tag.RowsAffected(), nil
}

// Binding conflicts can exist without embeddings, so a semantic rescore
// cannot reliably regenerate them. Both label tables cascade on deletion.
const resettableConflicts = `
	status = 'open'
	AND scoring_method NOT IN ('binding_v1','binding_extracted_v1')
	AND ($1::boolean OR scoring_method NOT IN ('llm_v2','external'))
	AND NOT EXISTS (SELECT 1 FROM conflict_gold_labels g WHERE g.scored_conflict_id=scored_conflicts.id)
	AND NOT EXISTS (SELECT 1 FROM conflict_labels l WHERE l.scored_conflict_id=scored_conflicts.id)
	AND NOT EXISTS (SELECT 1 FROM conflict_resolutions r WHERE r.conflict_id=scored_conflicts.id)`

// ClearScoringConflictsTx removes only recoverable open conflicts. A forced
// rescore includes previously validated results. Keep this predicate shared
// with the startup count to avoid repeatedly triggering a no-op migration.
// SECURITY: Intentionally global startup maintenance across organizations.
func ClearScoringConflictsTx(ctx context.Context, tx pgx.Tx, force bool) (int, error) {
	tag, err := tx.Exec(ctx, "DELETE FROM scored_conflicts WHERE "+resettableConflicts, force)
	if err != nil {
		return 0, fmt.Errorf("storage: clear scoring conflicts: %w", err)
	}
	if tag.RowsAffected() > 0 {
		if _, err := tx.Exec(ctx, `DELETE FROM conflict_groups cg WHERE NOT EXISTS (
			SELECT 1 FROM scored_conflicts sc WHERE sc.group_id=cg.id
		)`); err != nil {
			return 0, fmt.Errorf("storage: prune orphaned conflict groups: %w", err)
		}
	}
	return int(tag.RowsAffected()), nil
}

// CountUnvalidatedConflicts counts eligible conflicts across all organizations
// to decide whether to run the one-time migration to LLM validation.
func (db *DB) CountUnvalidatedConflicts(ctx context.Context) (int, error) {
	var count int
	err := db.pool.QueryRow(ctx, `SELECT COUNT(*) FROM scored_conflicts WHERE `+resettableConflicts, false).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("storage: count unvalidated conflicts: %w", err)
	}
	return count, nil
}

// GetDecisionForScoring returns a decision with embedding, outcome_embedding,
// session_id, agent_context, and repo for conflict scoring. The additional fields
// provide project, task, and session context to the LLM validator.
func (db *DB) GetDecisionForScoring(ctx context.Context, id, orgID uuid.UUID) (model.Decision, error) {
	var d model.Decision
	err := db.pool.QueryRow(ctx,
		`SELECT id, run_id, agent_id, org_id, decision_type, outcome, confidence, reasoning,
		 valid_from, embedding, outcome_embedding, session_id, agent_context, project, transaction_time,
		 precedent_ref, supersedes_id
		 FROM decisions WHERE id = $1 AND org_id = $2 AND valid_to IS NULL
		   AND NOT EXISTS(SELECT 1 FROM decision_erasures e WHERE e.org_id=$2 AND e.decision_id=$1)`,
		id, orgID,
	).Scan(
		&d.ID, &d.RunID, &d.AgentID, &d.OrgID, &d.DecisionType, &d.Outcome, &d.Confidence, &d.Reasoning,
		&d.ValidFrom, &d.Embedding, &d.OutcomeEmbedding, &d.SessionID, &d.AgentContext, &d.Project, &d.TransactionTime,
		&d.PrecedentRef, &d.SupersedesID,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return model.Decision{}, fmt.Errorf("storage: decision %s: %w", id, ErrNotFound)
		}
		return model.Decision{}, fmt.Errorf("storage: get decision for scoring: %w", err)
	}
	return d, nil
}

// FindRecentScoringIDs covers recent writes and older decisions still awaiting
// indexing, e.g. after embedding recovery. Read one extra pending ID to avoid
// declaring discovery complete when the queue exceeds the fallback budget.
// The direct PostgreSQL finder needs no outbox coverage.
func (db *DB) FindRecentScoringIDs(ctx context.Context, orgID, excludeID uuid.UUID, projects []string,
	since time.Time, limit int, window *search.CandidateWindow, includePending bool,
) ([]uuid.UUID, bool, error) {
	if limit <= 0 {
		limit = 50
	}
	if len(projects) == 0 {
		projects = nil
	}
	var from, to any
	if window != nil {
		from, to = window.From, window.To
	}

	// Keep separate indexed paths for the outbox and the 60s creation window.
	// Apply scope and embedding eligibility before limiting either branch.
	rows, err := db.pool.Query(ctx, `
		WITH eligible AS NOT MATERIALIZED (
			SELECT d.id, d.created_at FROM decisions d
			WHERE d.org_id = $1 AND d.id <> $2 AND d.valid_to IS NULL
			  AND (d.project = ANY($3::text[]) OR ($3 IS NULL AND d.project IS NULL))
			  AND d.embedding IS NOT NULL AND d.outcome_embedding IS NOT NULL
			  AND ($6::timestamptz IS NULL OR d.valid_from BETWEEN $6 AND $7)
			  AND d.outcome <> $9
			  AND NOT EXISTS (SELECT 1 FROM decision_erasures e WHERE e.org_id = d.org_id AND e.decision_id = d.id)
		), pending AS (
			SELECT d.id, d.created_at, true AS queued
			FROM search_outbox o JOIN eligible d ON d.id = o.decision_id
			WHERE $8 AND o.org_id = $1 AND o.operation = 'upsert'
			LIMIT ($5 + 1)
		), recent AS (
			SELECT d.id, d.created_at, false AS queued FROM eligible d
			WHERE d.created_at >= $4 AND NOT EXISTS (SELECT 1 FROM pending p WHERE p.id = d.id)
			ORDER BY d.created_at DESC LIMIT $5
		)
		SELECT id, queued FROM (
			SELECT * FROM pending UNION ALL SELECT * FROM recent
		) candidates
		ORDER BY queued DESC, created_at DESC, id
		LIMIT ($5 + 1)`, orgID, excludeID, projects, since, limit, from, to, includePending, model.ErasedSentinel)
	if err != nil {
		return nil, false, fmt.Errorf("storage: find recent scoring IDs: %w", err)
	}
	defer rows.Close()

	var ids []uuid.UUID
	complete := true
	for rows.Next() {
		var id uuid.UUID
		var queued bool
		if err := rows.Scan(&id, &queued); err != nil {
			return nil, false, fmt.Errorf("storage: scan recent scoring ID: %w", err)
		}
		if len(ids) == limit {
			complete = !queued
			break
		}
		ids = append(ids, id)
	}
	return ids, complete, rows.Err()
}

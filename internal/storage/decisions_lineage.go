//go:build !lite

package storage

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ashita-ai/akashi/internal/model"
)

// GetDecisionRevisions returns the full revision chain for a decision, walking
// both backwards (via supersedes_id) and forwards (via decisions that reference
// this one's id as their supersedes_id). Results are ordered by valid_from ASC.
//
// The CTE is split into two separate recursive queries (forward_chain and
// backward_chain) then UNIONed, because PostgreSQL only treats the last
// branch of a UNION as the recursive term. A single CTE with three branches
// would only recurse on the last (forward) branch, truncating deep backward chains.
// Each recursive branch has a LIMIT 100 safety cap to prevent infinite loops from
// circular supersedes_id references.
func (db *DB) GetDecisionRevisions(ctx context.Context, orgID, id uuid.UUID) ([]model.Decision, error) {
	query := `
	WITH RECURSIVE
	forward_chain AS (
		-- Anchor: the target decision.
		SELECT id, run_id, agent_id, org_id, decision_type, outcome, confidence, reasoning,
		       metadata, completeness_score, outcome_score, precedent_ref, precedent_reason, supersedes_id, content_hash,
		       valid_from, valid_to, transaction_time, created_at, session_id, agent_context, api_key_id, tool, model, project, 0 AS depth
		FROM decisions
		WHERE id = $1 AND org_id = $2

		UNION ALL

		-- Walk forward: find decisions that supersede the current one.
		SELECT d.id, d.run_id, d.agent_id, d.org_id, d.decision_type, d.outcome, d.confidence, d.reasoning,
		       d.metadata, d.completeness_score, d.outcome_score, d.precedent_ref, d.precedent_reason, d.supersedes_id, d.content_hash,
		       d.valid_from, d.valid_to, d.transaction_time, d.created_at, d.session_id, d.agent_context, d.api_key_id, d.tool, d.model, d.project, fc.depth + 1
		FROM decisions d
		INNER JOIN forward_chain fc ON d.supersedes_id = fc.id
		WHERE d.org_id = $2 AND fc.depth < 100
	),
	backward_chain AS (
		-- Anchor: the target decision.
		SELECT id, run_id, agent_id, org_id, decision_type, outcome, confidence, reasoning,
		       metadata, completeness_score, outcome_score, precedent_ref, precedent_reason, supersedes_id, content_hash,
		       valid_from, valid_to, transaction_time, created_at, session_id, agent_context, api_key_id, tool, model, project, 0 AS depth
		FROM decisions
		WHERE id = $1 AND org_id = $2

		UNION ALL

		-- Walk backward: follow supersedes_id links.
		SELECT d.id, d.run_id, d.agent_id, d.org_id, d.decision_type, d.outcome, d.confidence, d.reasoning,
		       d.metadata, d.completeness_score, d.outcome_score, d.precedent_ref, d.precedent_reason, d.supersedes_id, d.content_hash,
		       d.valid_from, d.valid_to, d.transaction_time, d.created_at, d.session_id, d.agent_context, d.api_key_id, d.tool, d.model, d.project, bc.depth + 1
		FROM decisions d
		INNER JOIN backward_chain bc ON bc.supersedes_id = d.id
		WHERE d.org_id = $2 AND bc.depth < 100
	),
	all_revisions AS (
		SELECT id, run_id, agent_id, org_id, decision_type, outcome, confidence, reasoning,
		       metadata, completeness_score, outcome_score, precedent_ref, precedent_reason, supersedes_id, content_hash,
		       valid_from, valid_to, transaction_time, created_at, session_id, agent_context, api_key_id, tool, model, project
		FROM forward_chain
		UNION
		SELECT id, run_id, agent_id, org_id, decision_type, outcome, confidence, reasoning,
		       metadata, completeness_score, outcome_score, precedent_ref, precedent_reason, supersedes_id, content_hash,
		       valid_from, valid_to, transaction_time, created_at, session_id, agent_context, api_key_id, tool, model, project
		FROM backward_chain
	)
	SELECT DISTINCT ON (id) id, run_id, agent_id, org_id, decision_type, outcome, confidence, reasoning,
	       metadata, completeness_score, outcome_score, precedent_ref, precedent_reason, supersedes_id, content_hash,
	       valid_from, valid_to, transaction_time, created_at, session_id, agent_context, api_key_id, tool, model, project
	FROM all_revisions
	ORDER BY id, valid_from ASC`

	rows, err := db.pool.Query(ctx, query, id, orgID)
	if err != nil {
		return nil, fmt.Errorf("storage: get decision revisions: %w", err)
	}
	defer rows.Close()

	decisions, err := scanDecisions(rows)
	if err != nil {
		return nil, err
	}

	// Re-sort by valid_from ASC for chronological ordering.
	// DISTINCT ON (id) sorts by (id, valid_from) which doesn't give us valid_from ASC across IDs.
	sortDecisionsByValidFrom(decisions)
	return decisions, nil
}

// GetRevisionChainIDs returns the IDs of all decisions in the same revision
// chain as the given decision. Walks both forward (decisions that supersede
// this one) and backward (decisions this one supersedes), capped at 100 hops
// in each direction. The result excludes the input ID itself.
//
// This is a lightweight alternative to GetDecisionRevisions for cases where
// only membership testing is needed (e.g., conflict scorer exclusion).
func (db *DB) GetRevisionChainIDs(ctx context.Context, id, orgID uuid.UUID) ([]uuid.UUID, error) {
	query := `
	WITH RECURSIVE
	edges AS (
		SELECT id AS superseding_id, supersedes_id AS superseded_id, org_id
		FROM decisions
		WHERE supersedes_id IS NOT NULL AND org_id = $2
		UNION
		SELECT superseding_id, superseded_id, org_id
		FROM decision_supersedes
		WHERE org_id = $2 AND relationship <> 'suggested'
	),
	forward_chain AS (
		SELECT id, 0 AS depth, ARRAY[id] AS visited
		FROM decisions
		WHERE id = $1 AND org_id = $2
		UNION ALL
		SELECT d.id, fc.depth + 1, fc.visited || d.id
		FROM edges e
		INNER JOIN decisions d ON d.id = e.superseding_id AND d.org_id = e.org_id
		INNER JOIN forward_chain fc ON e.superseded_id = fc.id
		WHERE e.org_id = $2 AND fc.depth < 100 AND NOT (d.id = ANY(fc.visited))
	),
	backward_chain AS (
		SELECT id, 0 AS depth, ARRAY[id] AS visited
		FROM decisions
		WHERE id = $1 AND org_id = $2
		UNION ALL
		SELECT d.id, bc.depth + 1, bc.visited || d.id
		FROM edges e
		INNER JOIN decisions d ON d.id = e.superseded_id AND d.org_id = e.org_id
		INNER JOIN backward_chain bc ON e.superseding_id = bc.id
		WHERE e.org_id = $2 AND bc.depth < 100 AND NOT (d.id = ANY(bc.visited))
	)
	SELECT DISTINCT id FROM (
		SELECT id FROM forward_chain WHERE id != $1
		UNION
		SELECT id FROM backward_chain WHERE id != $1
	) chain_ids`

	rows, err := db.pool.Query(ctx, query, id, orgID)
	if err != nil {
		return nil, fmt.Errorf("storage: get revision chain IDs: %w", err)
	}
	defer rows.Close()

	var ids []uuid.UUID
	for rows.Next() {
		var chainID uuid.UUID
		if err := rows.Scan(&chainID); err != nil {
			return nil, fmt.Errorf("storage: scan revision chain ID: %w", err)
		}
		ids = append(ids, chainID)
	}
	return ids, rows.Err()
}

// GetRevisionDepth returns how many preceding revisions exist for a decision
// by walking backward through the supersedes_id chain. A decision with no
// supersedes_id has depth 0. Capped at 100 hops to prevent infinite loops.
func (db *DB) GetRevisionDepth(ctx context.Context, id, orgID uuid.UUID) (int, error) {
	var depth int
	err := db.pool.QueryRow(ctx, `
		WITH RECURSIVE chain AS (
			SELECT supersedes_id, 0 AS depth
			FROM decisions
			WHERE id = $1 AND org_id = $2
			UNION ALL
			SELECT d.supersedes_id, c.depth + 1
			FROM decisions d
			INNER JOIN chain c ON c.supersedes_id = d.id
			WHERE d.org_id = $2 AND c.depth < 100
		)
		SELECT COALESCE(MAX(depth), 0) FROM chain`,
		id, orgID,
	).Scan(&depth)
	if err != nil {
		return 0, fmt.Errorf("storage: get revision depth: %w", err)
	}
	return depth, nil
}

// sortDecisionsByValidFrom sorts a slice of decisions by valid_from ascending.
func sortDecisionsByValidFrom(decisions []model.Decision) {
	sort.Slice(decisions, func(i, j int) bool {
		return decisions[i].ValidFrom.Before(decisions[j].ValidFrom)
	})
}

// Undo preserves the synthesis and its pointer for audit. Ignore only those
// reversed edges. A subsequent revision of a real successor does not undo
// the original supersession.
const effectiveSupersessionSQL = `NOT EXISTS (
	SELECT 1 FROM resolution_batches rb
	WHERE rb.org_id = s.org_id AND rb.synthesis_id = s.id AND rb.undone_at IS NOT NULL
)`

// GetDecisionOutcomeSignals returns temporal, graph, and fate outcome signals for a single decision.
// All signals are computed at query time from existing schema columns; none are stored.
func (db *DB) GetDecisionOutcomeSignals(ctx context.Context, id, orgID uuid.UUID) (model.OutcomeSignals, error) {
	var signals model.OutcomeSignals

	// Supersession velocity: hours from this decision's valid_from to the superseding decision's valid_from.
	if err := db.pool.QueryRow(ctx, `
		SELECT EXTRACT(EPOCH FROM (s.valid_from - d.valid_from)) / 3600
		FROM decisions d
		JOIN decisions s ON s.supersedes_id = d.id AND s.org_id = d.org_id
		WHERE d.id = $1 AND d.org_id = $2
		  AND `+effectiveSupersessionSQL+`
		LIMIT 1`, id, orgID).Scan(&signals.SupersessionVelocityHours); err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return signals, fmt.Errorf("storage: supersession velocity: %w", err)
		}
		// ErrNoRows → never superseded, SupersessionVelocityHours remains nil.
	}

	// Precedent citation count: how many live decisions cite this one as a precedent.
	count, err := db.GetPrecedentCitationCount(ctx, orgID, id)
	if err != nil {
		return signals, err
	}
	signals.PrecedentCitationCount = count

	// Conflict fate: won/lost/no-winner counts across all resolved conflicts involving this decision.
	if err := db.pool.QueryRow(ctx, `
		SELECT
		    COUNT(*) FILTER (WHERE winning_decision_id = $1)::int,
		    COUNT(*) FILTER (WHERE winning_decision_id IS NOT NULL AND winning_decision_id != $1)::int,
		    COUNT(*) FILTER (WHERE winning_decision_id IS NULL AND status = 'resolved')::int
		FROM scored_conflicts
		WHERE org_id = $2
		  AND status IN ('resolved', 'false_positive')
		  AND (decision_a_id = $1 OR decision_b_id = $1)`,
		id, orgID).Scan(
		&signals.ConflictFate.Won,
		&signals.ConflictFate.Lost,
		&signals.ConflictFate.ResolvedNoWinner,
	); err != nil {
		return signals, fmt.Errorf("storage: conflict fate: %w", err)
	}

	return signals, nil
}

// GetDecisionOutcomeSignalsBatch counts references visible to the caller.
// With non-nil grants, callers get conflict fate from GetConflictSignalsBatchScoped.
func (db *DB) GetDecisionOutcomeSignalsBatch(ctx context.Context, ids []uuid.UUID, orgID uuid.UUID, granted map[string]bool) (map[uuid.UUID]model.OutcomeSignals, error) {
	if len(ids) == 0 {
		return map[uuid.UUID]model.OutcomeSignals{}, nil
	}

	result := make(map[uuid.UUID]model.OutcomeSignals, len(ids))
	for _, id := range ids {
		result[id] = model.OutcomeSignals{}
	}

	// Batched supersession velocity.
	velRows, err := db.pool.Query(ctx, `
		SELECT d.id, EXTRACT(EPOCH FROM (s.valid_from - d.valid_from)) / 3600
		FROM decisions d
		JOIN decisions s ON s.supersedes_id = d.id AND s.org_id = d.org_id
		WHERE d.id = ANY($1) AND d.org_id = $2
		  AND `+effectiveSupersessionSQL+`
		  AND ($3::text[] IS NULL OR s.agent_id = ANY($3))`, ids, orgID, grantedAgentIDs(granted))
	if err != nil {
		return nil, fmt.Errorf("storage: batch supersession velocity: %w", err)
	}
	defer velRows.Close()
	for velRows.Next() {
		var id uuid.UUID
		var v float64
		if err := velRows.Scan(&id, &v); err != nil {
			return nil, fmt.Errorf("storage: scan batch supersession velocity: %w", err)
		}
		s := result[id]
		s.SupersessionVelocityHours = &v
		result[id] = s
	}
	if err := velRows.Err(); err != nil {
		return nil, fmt.Errorf("storage: batch supersession velocity rows: %w", err)
	}

	// Batched precedent citation counts.
	citeRows, err := db.pool.Query(ctx, `
		SELECT precedent_ref, COUNT(*)::int
		FROM decisions d
		WHERE precedent_ref = ANY($1) AND org_id = $2 AND valid_to IS NULL
		  AND ($3::text[] IS NULL OR agent_id = ANY($3))
		  AND NOT EXISTS (SELECT 1 FROM decision_erasures e WHERE e.org_id = d.org_id AND e.decision_id = d.id)
		GROUP BY precedent_ref`, ids, orgID, grantedAgentIDs(granted))
	if err != nil {
		return nil, fmt.Errorf("storage: batch precedent citations: %w", err)
	}
	defer citeRows.Close()
	for citeRows.Next() {
		var id uuid.UUID
		var count int
		if err := citeRows.Scan(&id, &count); err != nil {
			return nil, fmt.Errorf("storage: scan batch precedent citations: %w", err)
		}
		s := result[id]
		s.PrecedentCitationCount = count
		result[id] = s
	}
	if err := citeRows.Err(); err != nil {
		return nil, fmt.Errorf("storage: batch precedent citations rows: %w", err)
	}

	if granted != nil {
		return result, nil
	}

	// Batched conflict fate. Use UNION ALL so both sides of each conflict are correctly attributed.
	fateRows, err := db.pool.Query(ctx, `
		WITH sides AS (
		    SELECT decision_a_id AS target_id, winning_decision_id, status
		    FROM scored_conflicts
		    WHERE org_id = $2
		      AND status IN ('resolved', 'false_positive')
		      AND decision_a_id = ANY($1)
		    UNION ALL
		    SELECT decision_b_id AS target_id, winning_decision_id, status
		    FROM scored_conflicts
		    WHERE org_id = $2
		      AND status IN ('resolved', 'false_positive')
		      AND decision_b_id = ANY($1)
		)
		SELECT
		    target_id,
		    COUNT(*) FILTER (WHERE winning_decision_id = target_id)::int,
		    COUNT(*) FILTER (WHERE winning_decision_id IS NOT NULL AND winning_decision_id != target_id)::int,
		    COUNT(*) FILTER (WHERE winning_decision_id IS NULL AND status = 'resolved')::int,
		    MIN(winning_decision_id::text) FILTER (WHERE status = 'resolved' AND winning_decision_id <> target_id)
		FROM sides
		GROUP BY target_id`, ids, orgID)
	if err != nil {
		return nil, fmt.Errorf("storage: batch conflict fate: %w", err)
	}
	defer fateRows.Close()
	for fateRows.Next() {
		var id uuid.UUID
		var won, lost, noWinner int
		var winner uuid.NullUUID
		if err := fateRows.Scan(&id, &won, &lost, &noWinner, &winner); err != nil {
			return nil, fmt.Errorf("storage: scan batch conflict fate: %w", err)
		}
		s := result[id]
		s.ConflictFate = model.ConflictFate{Won: won, Lost: lost, ResolvedNoWinner: noWinner}
		if lost == 1 && winner.Valid {
			s.ConflictFate.OverriddenBy = winner.UUID
		}
		result[id] = s
	}
	if err := fateRows.Err(); err != nil {
		return nil, fmt.Errorf("storage: batch conflict fate rows: %w", err)
	}

	return result, nil
}

// GetCitationPercentilesForOrg computes percentile breakpoints [p25, p50, p75, p90]
// for precedent citation counts within an org's active decisions. Returns nil if
// no decisions have citations. Used by the percentile refresh loop to populate the
// in-memory PercentileCache for distribution-aware ReScore normalization (issue #264).
func (db *DB) GetCitationPercentilesForOrg(ctx context.Context, orgID uuid.UUID) ([]float64, error) {
	row := db.pool.QueryRow(ctx, `
		SELECT percentile_cont(ARRAY[0.25, 0.50, 0.75, 0.90])
		       WITHIN GROUP (ORDER BY cnt)
		FROM (
			SELECT precedent_ref, COUNT(*)::int AS cnt
			FROM decisions d
			WHERE org_id = $1 AND valid_to IS NULL AND precedent_ref IS NOT NULL
			  AND NOT EXISTS (SELECT 1 FROM decision_erasures e WHERE e.org_id = d.org_id AND e.decision_id = d.id)
			GROUP BY precedent_ref
		) citation_counts`, orgID)

	var breakpoints []float64
	if err := row.Scan(&breakpoints); err != nil {
		// No rows = no citations in this org → return nil (cache miss → log fallback).
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("storage: citation percentiles for org %s: %w", orgID, err)
	}
	return breakpoints, nil
}

const lineageCols = `id, run_id, agent_id, decision_type, outcome, confidence, project, created_at, valid_from, valid_to`

func scanLineageEntry(row pgxRowScanner) (LineageEntry, error) {
	var e LineageEntry
	if err := row.Scan(
		&e.ID, &e.RunID, &e.AgentID, &e.DecisionType, &e.Outcome,
		&e.Confidence, &e.Project, &e.CreatedAt, &e.ValidFrom, &e.ValidTo,
	); err != nil {
		return LineageEntry{}, fmt.Errorf("storage: scan lineage entry: %w", err)
	}
	return e, nil
}

// GetDecisionLineage returns the precedent chain for a decision: the decision it
// cites (preceded_by) and decisions that cite it (cited_by), scoped by org_id.
// cited_by is capped at limit+1 rows so the caller can detect has_more.
func (db *DB) GetDecisionLineage(ctx context.Context, id, orgID uuid.UUID, limit int) (DecisionLineage, error) {
	if limit <= 0 {
		limit = 20
	}

	result := DecisionLineage{DecisionID: id, CitedBy: []LineageEntry{}}

	// Look up this decision's precedent_ref.
	var precedentRef *uuid.UUID
	if err := db.pool.QueryRow(ctx,
		`SELECT precedent_ref FROM decisions WHERE id = $1 AND org_id = $2`,
		id, orgID).Scan(&precedentRef); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return result, fmt.Errorf("storage: decision %s not found: %w", id, err)
		}
		return result, fmt.Errorf("storage: lineage lookup: %w", err)
	}

	// Fetch the precedent decision summary if one exists.
	if precedentRef != nil {
		row := db.pool.QueryRow(ctx,
			`SELECT `+lineageCols+` FROM decisions WHERE id = $1 AND org_id = $2`,
			*precedentRef, orgID)
		entry, err := scanLineageEntry(row)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return result, fmt.Errorf("storage: precedent fetch: %w", err)
		}
		if err == nil {
			result.PrecededBy = &entry
		}
	}

	// Fetch decisions that cite this one as their precedent, most recent first.
	rows, err := db.pool.Query(ctx,
		`SELECT `+lineageCols+` FROM decisions
		 WHERE precedent_ref = $1 AND org_id = $2 AND valid_to IS NULL
		 ORDER BY created_at DESC
		 LIMIT $3`,
		id, orgID, limit+1)
	if err != nil {
		return result, fmt.Errorf("storage: cited_by query: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		entry, err := scanLineageEntry(rows)
		if err != nil {
			return result, err
		}
		result.CitedBy = append(result.CitedBy, entry)
	}
	if err := rows.Err(); err != nil {
		return result, fmt.Errorf("storage: cited_by rows: %w", err)
	}

	// Trim to limit and set has_more flag.
	if len(result.CitedBy) > limit {
		result.CitedBy = result.CitedBy[:limit]
		result.CitedByMore = true
	}

	return result, nil
}

// GetDecisionLineageBatch fetches lineage for multiple decisions in three queries
// instead of 3*N queries. Returns a map keyed by decision ID.
func (db *DB) GetDecisionLineageBatch(ctx context.Context, ids []uuid.UUID, orgID uuid.UUID, citedByLimit int) (map[uuid.UUID]DecisionLineage, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if citedByLimit <= 0 {
		citedByLimit = 20
	}

	result := make(map[uuid.UUID]DecisionLineage, len(ids))
	for _, id := range ids {
		result[id] = DecisionLineage{DecisionID: id, CitedBy: []LineageEntry{}}
	}

	// Step 1: Fetch precedent_ref for all target decisions.
	precRows, err := db.pool.Query(ctx,
		`SELECT id, precedent_ref FROM decisions WHERE id = ANY($1) AND org_id = $2`,
		ids, orgID)
	if err != nil {
		return nil, fmt.Errorf("storage: batch lineage precedent_ref: %w", err)
	}
	defer precRows.Close()

	var precedentRefs []uuid.UUID
	precMap := make(map[uuid.UUID]uuid.UUID) // decision_id -> precedent_ref
	for precRows.Next() {
		var id uuid.UUID
		var ref *uuid.UUID
		if err := precRows.Scan(&id, &ref); err != nil {
			return nil, fmt.Errorf("storage: scan precedent_ref: %w", err)
		}
		if ref != nil {
			precMap[id] = *ref
			precedentRefs = append(precedentRefs, *ref)
		}
	}
	if err := precRows.Err(); err != nil {
		return nil, fmt.Errorf("storage: precedent_ref rows: %w", err)
	}

	// Step 2: Fetch the precedent decisions in bulk.
	if len(precedentRefs) > 0 {
		precDecRows, err := db.pool.Query(ctx,
			`SELECT `+lineageCols+` FROM decisions WHERE id = ANY($1) AND org_id = $2`,
			precedentRefs, orgID)
		if err != nil {
			return nil, fmt.Errorf("storage: batch lineage precedent fetch: %w", err)
		}
		defer precDecRows.Close()

		precEntries := make(map[uuid.UUID]LineageEntry)
		for precDecRows.Next() {
			entry, err := scanLineageEntry(precDecRows)
			if err != nil {
				return nil, err
			}
			precEntries[entry.ID] = entry
		}
		if err := precDecRows.Err(); err != nil {
			return nil, fmt.Errorf("storage: batch lineage precedent rows: %w", err)
		}

		for decID, ref := range precMap {
			if entry, ok := precEntries[ref]; ok {
				entryCopy := entry
				l := result[decID]
				l.PrecededBy = &entryCopy
				result[decID] = l
			}
		}
	}

	// Step 3: Fetch cited_by for all target decisions in one query.
	// Use ROW_NUMBER() to cap per-decision so we don't blow up memory.
	citedRows, err := db.pool.Query(ctx,
		`SELECT precedent_ref, `+lineageCols+`
		 FROM (
		   SELECT precedent_ref, `+lineageCols+`,
		          ROW_NUMBER() OVER (PARTITION BY precedent_ref ORDER BY created_at DESC) AS rn
		   FROM decisions
		   WHERE precedent_ref = ANY($1) AND org_id = $2 AND valid_to IS NULL
		 ) sub
		 WHERE rn <= $3`,
		ids, orgID, citedByLimit+1)
	if err != nil {
		return nil, fmt.Errorf("storage: batch lineage cited_by: %w", err)
	}
	defer citedRows.Close()

	for citedRows.Next() {
		var precRef uuid.UUID
		var entry LineageEntry
		if err := citedRows.Scan(
			&precRef,
			&entry.ID, &entry.RunID, &entry.AgentID, &entry.DecisionType, &entry.Outcome,
			&entry.Confidence, &entry.Project, &entry.CreatedAt, &entry.ValidFrom, &entry.ValidTo,
		); err != nil {
			return nil, fmt.Errorf("storage: scan cited_by: %w", err)
		}
		l := result[precRef]
		l.CitedBy = append(l.CitedBy, entry)
		result[precRef] = l
	}
	if err := citedRows.Err(); err != nil {
		return nil, fmt.Errorf("storage: batch lineage cited_by rows: %w", err)
	}

	// Trim to limit and set has_more flag.
	for id, l := range result {
		if len(l.CitedBy) > citedByLimit {
			l.CitedBy = l.CitedBy[:citedByLimit]
			l.CitedByMore = true
			result[id] = l
		}
	}

	return result, nil
}

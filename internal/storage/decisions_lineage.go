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

// Revision history follows the primary pointer. Scoring must also exclude
// confirmed branches that were reconciled by a later decision. Never follow
// a suggestion, or turn around at a common ancestor to include siblings.
const primaryRevisions = `
 WITH RECURSIVE origin(id) AS (SELECT id FROM decisions WHERE id=$1 AND org_id=$2),
 edges(newer, older) AS NOT MATERIALIZED (
   SELECT id, supersedes_id FROM decisions
   WHERE org_id=$2 AND supersedes_id IS NOT NULL`

const confirmedBranches = `
   UNION ALL
   SELECT superseding_id, superseded_id FROM decision_supersedes
   WHERE org_id=$2 AND relationship <> 'suggested'`

// UNION visits a merged decision once per depth instead of copying the
// whole path for every approach. The hop limit also bounds legacy cycles.
const revisionWalk = `
 ),
 later(id, depth) AS (
   SELECT id, 0 FROM origin
   UNION
   SELECT d.id, c.depth + 1 FROM later c
   JOIN edges e ON e.older = c.id
   JOIN decisions d ON d.id = e.newer AND d.org_id=$2
   WHERE c.depth < 100
 ),
 earlier(id, depth) AS (
   SELECT id, 0 FROM origin
   UNION
   SELECT d.id, c.depth + 1 FROM earlier c
   JOIN edges e ON e.newer = c.id
   JOIN decisions d ON d.id = e.older AND d.org_id=$2
   WHERE c.depth < 100
 ),
 revisions AS (SELECT id FROM later UNION SELECT id FROM earlier)
`

// GetDecisionRevisions returns the primary revision chain including the given decision.
func (db *DB) GetDecisionRevisions(ctx context.Context, orgID, id uuid.UUID) ([]model.Decision, error) {
	const query = primaryRevisions + revisionWalk + `
 SELECT ` + decisionCols + ` FROM decisions
 WHERE org_id=$2 AND id IN (SELECT id FROM revisions)
 ORDER BY valid_from, id`
	rows, err := db.pool.Query(ctx, query, id, orgID)
	if err != nil {
		return nil, fmt.Errorf("storage: get decision revisions: %w", err)
	}
	defer rows.Close()
	return scanDecisions(rows)
}

// GetRevisionChainIDs returns related IDs in both directions, excluding the source.
func (db *DB) GetRevisionChainIDs(ctx context.Context, id, orgID uuid.UUID) ([]uuid.UUID, error) {
	const query = primaryRevisions + confirmedBranches + revisionWalk + `SELECT id FROM revisions WHERE id<>$1`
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

// Undo preserves the synthesis and its edges for audit.
const effectiveSuccessors = ConfirmedSuccessors + `
    AND NOT EXISTS (
        SELECT 1 FROM resolution_batches rb
        WHERE rb.org_id = ds.org_id AND rb.synthesis_id = ds.superseding_id
          AND rb.undone_at IS NOT NULL
    )`

// GetDecisionOutcomeSignals uses the same visibility and revision rules as a page.
func (db *DB) GetDecisionOutcomeSignals(ctx context.Context, id, orgID uuid.UUID) (model.OutcomeSignals, error) {
	result, err := db.GetDecisionOutcomeSignalsBatch(ctx, []uuid.UUID{id}, orgID, nil)
	return result[id], err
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

	// Read both counts at the same snapshot. Keep the aggregates separate
	// so multiple successors cannot multiply the citation count.
	rows, err := db.pool.Query(ctx, `
 SELECT d.id,
   (SELECT EXTRACT(EPOCH FROM (MIN(s.valid_from) - d.valid_from)) / 3600`+effectiveSuccessors+`
    WHERE ds.org_id=d.org_id AND ds.superseded_id=d.id
      AND ($3::text[] IS NULL OR s.agent_id=ANY($3))),
   (SELECT count(*)::int FROM decisions c
    WHERE c.org_id=d.org_id AND c.precedent_ref=d.id AND c.valid_to IS NULL
      AND ($3::text[] IS NULL OR c.agent_id=ANY($3))
      AND NOT EXISTS (SELECT 1 FROM decision_erasures e WHERE e.org_id=c.org_id AND e.decision_id=c.id))
 FROM decisions d WHERE d.org_id=$2 AND d.id=ANY($1)`, ids, orgID, grantedAgentIDs(granted))
	if err != nil {
		return nil, fmt.Errorf("storage: decision signals: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var sig model.OutcomeSignals
		if err := rows.Scan(&id, &sig.SupersessionVelocityHours, &sig.PrecedentCitationCount); err != nil {
			return nil, fmt.Errorf("storage: scan decision signals: %w", err)
		}
		result[id] = sig
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: decision signals: %w", err)
	}

	if granted != nil {
		return result, nil
	}

	conflicts, err := db.GetConflictSignalsBatchScoped(ctx, ids, orgID, nil)
	if err != nil {
		return nil, fmt.Errorf("storage: batch conflict fate: %w", err)
	}
	for id, conflict := range conflicts {
		s := result[id]
		s.ConflictFate = conflict.Fate
		s.ConflictCount = conflict.Open
		result[id] = s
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

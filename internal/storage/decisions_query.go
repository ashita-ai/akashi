//go:build !lite

package storage

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ashita-ai/akashi/internal/model"
)

// QueryDecisions executes a structured query with filters, ordering, and pagination.
// Only returns active decisions (valid_to IS NULL). Use QueryDecisionsTemporal for
// point-in-time queries that include superseded decisions.
func (db *DB) QueryDecisions(ctx context.Context, orgID uuid.UUID, req model.QueryRequest) ([]model.Decision, int, error) {
	where, args := buildDecisionWhereClause(orgID, req.Filters, 1, true)

	// Filter by OTEL trace_id via agent_runs join.
	if req.TraceID != nil {
		args = append(args, *req.TraceID)
		where += fmt.Sprintf(" AND run_id IN (SELECT id FROM agent_runs WHERE trace_id = $%d AND org_id = $1)", len(args))
	}

	// Build order clause.
	orderBy := "valid_from"
	if req.OrderBy != "" {
		switch req.OrderBy {
		case "confidence", "valid_from", "decision_type", "outcome", "completeness_score", "outcome_score", "quality_score", "agent_id", "project":
			// quality_score accepted as deprecated alias; maps to the renamed column.
			if req.OrderBy == "quality_score" {
				orderBy = "completeness_score"
			} else {
				orderBy = req.OrderBy
			}
		}
	}
	orderDir := "DESC"
	if strings.EqualFold(req.OrderDir, "asc") {
		orderDir = "ASC"
	}

	order := orderBy + " " + orderDir
	columns := decisionCols + ", COUNT(*) OVER()"
	from := "decisions"
	withBinding := req.DeclaredBindingKey != ""
	if withBinding {
		columns += DeclaredBindingColumns
		from += DeclaredBindingJoin
		args = append(args, req.DeclaredBindingKey)
		where += fmt.Sprintf(" AND b.parameter_key = $%d", len(args))
	}
	if req.EvidencePath != "" {
		// A decision can cite the same document more than once.
		args = append(args, req.EvidencePath)
		where += fmt.Sprintf(` AND EXISTS (SELECT 1 FROM evidence e
			WHERE e.org_id = decisions.org_id AND e.decision_id = decisions.id
			AND e.source_type = 'document' AND e.source_uri = $%d)`, len(args))
	}
	if req.TaskReference != "" {
		// Search only the public decision text and known attribution fields.
		// A separator on both sides keeps ABC-12 distinct from ABC-123.
		args = append(args, "(^|[^a-zA-Z0-9])"+regexp.QuoteMeta(req.TaskReference)+"([^a-zA-Z0-9]|$)")
		where += fmt.Sprintf(` AND concat_ws(' ', outcome, reasoning,
            CASE WHEN jsonb_typeof(agent_context #> '{client,task}') = 'string' THEN agent_context #>> '{client,task}' END,
            CASE WHEN jsonb_typeof(agent_context #> '{task}') = 'string' THEN agent_context #>> '{task}' END,
            CASE WHEN jsonb_typeof(agent_context #> '{client,git_branch}') = 'string' THEN agent_context #>> '{client,git_branch}' END,
            CASE WHEN jsonb_typeof(agent_context #> '{server,git_branch}') = 'string' THEN agent_context #>> '{server,git_branch}' END,
            CASE WHEN jsonb_typeof(agent_context #> '{git_branch}') = 'string' THEN agent_context #>> '{git_branch}' END) ~* $%d`, len(args))
	}
	if withBinding || req.EvidencePath != "" || req.TaskReference != "" {
		args = append(args, model.ErasedSentinel)
		where += fmt.Sprintf(` AND outcome <> $%d
			AND NOT EXISTS (SELECT 1 FROM decision_erasures e
				WHERE e.org_id = decisions.org_id AND e.decision_id = decisions.id)`, len(args))
		order += ", id"
	}
	limit, offset := clampPagination(req.Limit, req.Offset, 50, 1000)

	// Use COUNT(*) OVER() window function to get the total count alongside data
	// rows in a single query, eliminating a separate COUNT(*) table scan.
	limitIdx := len(args) + 1
	offsetIdx := len(args) + 2
	selectArgs := append(append([]any(nil), args...), limit, offset)
	selectQuery := fmt.Sprintf(
		`SELECT %s FROM %s%s ORDER BY %s LIMIT $%d OFFSET $%d`,
		columns, from, where, order, limitIdx, offsetIdx,
	)

	rows, err := db.pool.Query(ctx, selectQuery, selectArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("storage: query decisions: %w", err)
	}

	decisions, total, err := scanDecisionsWithTotal(rows, withBinding)
	rows.Close()
	if err != nil {
		return nil, 0, err
	}

	// COUNT(*) OVER() yields zero rows (so total == 0) when offset >= total.
	// Run a lightweight fallback COUNT(*) only for empty non-zero-offset pages.
	if len(decisions) == 0 && offset > 0 {
		countQuery := "SELECT COUNT(*) FROM " + from + where
		if err := db.pool.QueryRow(ctx, countQuery, args...).Scan(&total); err != nil {
			return nil, 0, fmt.Errorf("storage: count decisions fallback: %w", err)
		}
	}

	// Optionally load related data in batch (avoids N+1 queries).
	includeAlts := containsStr(req.Include, "alternatives")
	includeEvidence := containsStr(req.Include, "evidence")
	if (includeAlts || includeEvidence) && len(decisions) > 0 {
		ids := make([]uuid.UUID, len(decisions))
		for i := range decisions {
			ids[i] = decisions[i].ID
		}

		if includeAlts {
			altsMap, err := db.GetAlternativesByDecisions(ctx, ids, orgID)
			if err != nil {
				return nil, 0, err
			}
			for i := range decisions {
				decisions[i].Alternatives = altsMap[decisions[i].ID]
			}
		}
		if includeEvidence {
			evsMap, err := db.GetEvidenceByDecisions(ctx, ids, orgID)
			if err != nil {
				return nil, 0, err
			}
			for i := range decisions {
				decisions[i].Evidence = evsMap[decisions[i].ID]
			}
		}
	}

	return decisions, total, nil
}

// QueryDecisionsTemporal executes a bi-temporal point-in-time query.
func (db *DB) QueryDecisionsTemporal(ctx context.Context, orgID uuid.UUID, req model.TemporalQueryRequest) ([]model.Decision, error) {
	where, args := buildDecisionWhereClause(orgID, req.Filters, 1, false)

	// Add temporal conditions.
	argIdx := len(args) + 1
	where += fmt.Sprintf(
		" AND transaction_time <= $%d AND valid_from <= $%d AND (valid_to IS NULL OR valid_to > $%d)",
		argIdx, argIdx+1, argIdx+2,
	)
	args = append(args, req.AsOf, req.AsOf, req.AsOf)

	// Enforce a result cap to prevent unbounded memory allocation.
	limit := req.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	argIdx = len(args) + 1
	limitClause := fmt.Sprintf(" LIMIT $%d", argIdx)
	args = append(args, limit)

	query := `SELECT ` + decisionCols + ` FROM decisions` + where + ` ORDER BY valid_from DESC` + limitClause

	rows, err := db.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: temporal query: %w", err)
	}
	defer rows.Close()

	return scanDecisions(rows)
}

// SearchDecisionsByText performs full-text search over decision outcome, reasoning,
// and decision_type using PostgreSQL tsvector/tsquery (migration 022).
// Used as fallback when semantic search is disabled or the embedding provider is noop.
// Only returns active decisions (valid_to IS NULL) for consistency with the Qdrant search path.
//
// Search strategy:
//  1. websearch_to_tsquery: handles stemming, stop word removal, and supports
//     "quoted phrases", OR, and -exclusion. Most queries resolve here.
//  2. ILIKE fallback (OR-any-term): if FTS returns nothing (e.g. all stop words,
//     partial words, or terms absent from the English dictionary), try lenient
//     substring matching where any single term hitting any field is a match.
func (db *DB) SearchDecisionsByText(ctx context.Context, orgID uuid.UUID, query string, filters model.QueryFilters, limit int) ([]model.SearchResult, error) {
	if limit <= 0 {
		limit = 10
	}
	if limit > 1000 {
		limit = 1000
	}

	// Primary: PostgreSQL full-text search with ts_rank.
	// On FTS failure (e.g. websearch_to_tsquery parse error from malformed query),
	// fall back to ILIKE instead of returning 500.
	results, err := db.searchByFTS(ctx, orgID, query, filters, limit)
	if filters.FullTextOnly {
		return results, err
	}
	if err != nil {
		db.logger.Warn("storage: FTS search failed, falling back to ILIKE",
			"org_id", orgID,
			"query", query,
			"error", err,
		)
		return db.searchByILIKE(ctx, orgID, query, filters, limit)
	}
	if len(results) > 0 {
		return results, nil
	}

	// Fallback: OR-based ILIKE for cases FTS misses (typos, partial words,
	// all stop words, non-English terms).
	return db.searchByILIKE(ctx, orgID, query, filters, limit)
}

// HasDecisionsWithNullSearchVector returns true if any active decision has
// search_vector IS NULL (e.g. from a dropped trigger or incomplete backfill).
// Used for monitoring; FTS excludes such rows from results.
// SECURITY: Intentionally global — system health monitoring check, not
// user-facing. Result is a boolean logged by the maintenance goroutine.
func (db *DB) HasDecisionsWithNullSearchVector(ctx context.Context) (bool, error) {
	var exists bool
	err := db.pool.QueryRow(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM decisions
			WHERE search_vector IS NULL AND valid_to IS NULL
		)`,
	).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("storage: check null search_vector: %w", err)
	}
	return exists, nil
}

// Rank each scoped hit before LIMIT. The cached outcome_score includes
// automatic assessments. Only each reviewer's most recent direct observation
// can move a match above or below neutral. Keep a positive floor even for a
// rejected decision and never give a future date a recency bonus.
const textRelevance = `(0.5 + 0.3 * COALESCE((
	SELECT AVG(CASE outcome WHEN 'correct' THEN 1.0 WHEN 'incorrect' THEN 0.0 ELSE 0.5 END)
	FROM (
		SELECT DISTINCT ON (a.assessor_agent_id) a.outcome
		FROM decision_assessments a
		WHERE a.org_id = decisions.org_id AND a.decision_id = decisions.id AND a.source = 'manual'
		  AND decisions.outcome <> '` + model.ErasedSentinel + `'
		  AND NOT EXISTS (SELECT 1 FROM decision_erasures e
		                  WHERE e.org_id = a.org_id AND e.decision_id = a.decision_id)
		ORDER BY a.assessor_agent_id, a.created_at DESC, a.id DESC
	) latest
), 0.5)) / (1.0 + GREATEST(0, EXTRACT(EPOCH FROM (NOW() - valid_from))) / 86400.0 / 90.0)`

// searchByFTS uses PostgreSQL websearch_to_tsquery for full-text search with
// stemming, stop word removal, and weighted ranking (outcome > type > reasoning).
func (db *DB) searchByFTS(ctx context.Context, orgID uuid.UUID, query string, filters model.QueryFilters, limit int) ([]model.SearchResult, error) {
	where, args := buildDecisionWhereClause(orgID, filters, 1, true)

	args = append(args, query)
	qp := len(args)
	where += fmt.Sprintf(` AND search_vector @@ websearch_to_tsquery('english', $%d)`, qp)

	args = append(args, limit)
	limitIdx := len(args)
	sql := fmt.Sprintf(
		`SELECT id, run_id, agent_id, org_id, decision_type, outcome, confidence, reasoning,
		 metadata, completeness_score, outcome_score, precedent_ref, precedent_reason, supersedes_id, content_hash,
		 valid_from, valid_to, transaction_time, created_at, session_id, agent_context,
		 api_key_id, tool, model, project,
		 ts_rank(search_vector, websearch_to_tsquery('english', $%d))
		   * `+textRelevance+` AS relevance
		 FROM decisions%s
		 ORDER BY relevance DESC, valid_from DESC, id
		 LIMIT $%d`, qp, where, limitIdx,
	)

	return db.execSearchQuery(ctx, sql, args, true)
}

// searchByILIKE uses OR-any-term ILIKE matching as a fallback when FTS returns nothing.
// A result matches if any single query term appears in any searchable field.
func (db *DB) searchByILIKE(ctx context.Context, orgID uuid.UUID, query string, filters model.QueryFilters, limit int) ([]model.SearchResult, error) {
	where, args := buildDecisionWhereClause(orgID, filters, 1, true)

	words := strings.Fields(query)
	if len(words) > 20 {
		words = words[:20]
	}
	if len(words) == 0 {
		return nil, nil
	}

	// OR across all terms: any word matching any field qualifies the row.
	// Uses ILIKE instead of LOWER()+LIKE so PostgreSQL can use pg_trgm GIN indexes.
	var termClauses []string
	for _, word := range words {
		escaped := strings.NewReplacer("%", `\%`, "_", `\_`).Replace(word)
		args = append(args, "%"+escaped+"%")
		p := len(args)
		termClauses = append(termClauses, fmt.Sprintf(
			`(outcome ILIKE $%d OR COALESCE(reasoning, '') ILIKE $%d OR decision_type ILIKE $%d)`,
			p, p, p))
	}
	where += " AND (" + strings.Join(termClauses, " OR ") + ")"

	args = append(args, limit)
	limitIdx := len(args)
	sql := fmt.Sprintf(
		`SELECT id, run_id, agent_id, org_id, decision_type, outcome, confidence, reasoning,
		 metadata, completeness_score, outcome_score, precedent_ref, precedent_reason, supersedes_id, content_hash,
		 valid_from, valid_to, transaction_time, created_at, session_id, agent_context,
		 api_key_id, tool, model, project,
		 `+textRelevance+` AS relevance
		 FROM decisions%s
		 ORDER BY relevance DESC, valid_from DESC, id
		 LIMIT $%d`, where, limitIdx,
	)

	return db.execSearchQuery(ctx, sql, args, false)
}

// execSearchQuery runs a search SQL and scans results into SearchResult structs.
func (db *DB) execSearchQuery(ctx context.Context, sql string, args []any, fullTextMatch bool) ([]model.SearchResult, error) {
	rows, err := db.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: text search decisions: %w", err)
	}
	defer rows.Close()

	results := make([]model.SearchResult, 0)
	for rows.Next() {
		var d model.Decision
		var relevance float32
		if err := rows.Scan(
			&d.ID, &d.RunID, &d.AgentID, &d.OrgID, &d.DecisionType, &d.Outcome, &d.Confidence,
			&d.Reasoning, &d.Metadata, &d.CompletenessScore, &d.OutcomeScore, &d.PrecedentRef,
			&d.PrecedentReason, &d.SupersedesID, &d.ContentHash,
			&d.ValidFrom, &d.ValidTo, &d.TransactionTime, &d.CreatedAt,
			&d.SessionID, &d.AgentContext, &d.APIKeyID,
			&d.Tool, &d.Model, &d.Project,
			&relevance,
		); err != nil {
			return nil, fmt.Errorf("storage: scan text search result: %w", err)
		}
		results = append(results, model.SearchResult{Decision: d, SimilarityScore: relevance, FullTextMatch: fullTextMatch})
	}
	return results, rows.Err()
}

// GetDecisionsByAgent returns active decisions for a given agent within an org with pagination.
// Only returns decisions with valid_to IS NULL (not revised/invalidated).
func (db *DB) GetDecisionsByAgent(ctx context.Context, orgID uuid.UUID, agentID string, limit, offset int, from, to *time.Time) ([]model.Decision, int, error) {
	limit, offset = clampPagination(limit, offset, 50, 1000)

	filters := model.QueryFilters{
		AgentIDs: []string{agentID},
	}
	if from != nil || to != nil {
		filters.TimeRange = &model.TimeRange{From: from, To: to}
	}

	where, args := buildDecisionWhereClause(orgID, filters, 1, true)

	// Use COUNT(*) OVER() window function to get the total count alongside data
	// rows in a single query, eliminating a separate COUNT(*) table scan.
	limitIdx := len(args) + 1
	offsetIdx := len(args) + 2
	selectArgs := append(append([]any(nil), args...), limit, offset)
	query := fmt.Sprintf(
		`SELECT %s, COUNT(*) OVER() FROM decisions%s ORDER BY valid_from DESC LIMIT $%d OFFSET $%d`,
		decisionCols, where, limitIdx, offsetIdx,
	)

	rows, err := db.pool.Query(ctx, query, selectArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("storage: get agent decisions: %w", err)
	}

	decisions, total, err := scanDecisionsWithTotal(rows, false)
	rows.Close()
	if err != nil {
		return nil, 0, err
	}

	if len(decisions) == 0 && offset > 0 {
		countQuery := "SELECT COUNT(*) FROM decisions" + where
		if err := db.pool.QueryRow(ctx, countQuery, args...).Scan(&total); err != nil {
			return nil, 0, fmt.Errorf("storage: count agent decisions fallback: %w", err)
		}
	}

	return decisions, total, nil
}

func buildDecisionWhereClause(orgID uuid.UUID, f model.QueryFilters, startArgIdx int, currentOnly bool) (string, []any) {
	var conditions []string
	var args []any
	idx := startArgIdx

	// Org isolation is always the first condition.
	conditions = append(conditions, fmt.Sprintf("org_id = $%d", idx))
	args = append(args, orgID)
	idx++

	if currentOnly {
		conditions = append(conditions, "valid_to IS NULL")
	}

	if len(f.AgentIDs) > 0 {
		conditions = append(conditions, fmt.Sprintf("agent_id = ANY($%d)", idx))
		args = append(args, f.AgentIDs)
		idx++
	}
	if f.RunID != nil {
		conditions = append(conditions, fmt.Sprintf("run_id = $%d", idx))
		args = append(args, *f.RunID)
		idx++
	}
	if f.DecisionType != nil {
		conditions = append(conditions, fmt.Sprintf("decision_type = $%d", idx))
		args = append(args, *f.DecisionType)
		idx++
	}
	if f.ConfidenceMin != nil {
		conditions = append(conditions, fmt.Sprintf("confidence >= $%d", idx))
		args = append(args, *f.ConfidenceMin)
		idx++
	}
	if f.Outcome != nil {
		conditions = append(conditions, fmt.Sprintf("outcome = $%d", idx))
		args = append(args, *f.Outcome)
		idx++
	}
	if f.TimeRange != nil {
		if f.TimeRange.From != nil {
			conditions = append(conditions, fmt.Sprintf("valid_from >= $%d", idx))
			args = append(args, *f.TimeRange.From)
			idx++
		}
		if f.TimeRange.To != nil {
			conditions = append(conditions, fmt.Sprintf("valid_from <= $%d", idx))
			args = append(args, *f.TimeRange.To)
			idx++
		}
	}
	if f.SessionID != nil {
		conditions = append(conditions, fmt.Sprintf("session_id = $%d", idx))
		args = append(args, *f.SessionID)
		idx++
	}
	if f.Tool != nil {
		conditions = append(conditions, fmt.Sprintf("tool = $%d", idx))
		args = append(args, *f.Tool)
		idx++
	}
	if f.Model != nil {
		conditions = append(conditions, fmt.Sprintf("model = $%d", idx))
		args = append(args, *f.Model)
		idx++
	}
	if f.Project != nil {
		conditions = append(conditions, fmt.Sprintf("project = $%d", idx))
		args = append(args, *f.Project)
		idx++ //nolint:ineffassign // keep idx consistent so future additions don't miscount
	}

	return " WHERE " + strings.Join(conditions, " AND "), args
}

// ExportDecisionsCursor returns a page of decisions using keyset pagination on
// (valid_from, id). This avoids the O(offset) scan cost of OFFSET-based pagination,
// making it suitable for streaming large exports. Pass a nil cursor for the first page.
func (db *DB) ExportDecisionsCursor(ctx context.Context, orgID uuid.UUID, filters model.QueryFilters, cursor *ExportCursor, limit int) ([]model.Decision, error) {
	where, args := buildDecisionWhereClause(orgID, filters, 1, true)

	if cursor != nil {
		idx := len(args) + 1
		where += fmt.Sprintf(" AND (valid_from, id) > ($%d, $%d)", idx, idx+1)
		args = append(args, cursor.ValidFrom, cursor.ID)
	}

	args = append(args, limit)
	limitIdx := len(args)
	query := fmt.Sprintf(
		`SELECT %s FROM decisions%s ORDER BY valid_from ASC, id ASC LIMIT $%d`,
		decisionCols, where, limitIdx,
	)

	rows, err := db.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: export decisions cursor: %w", err)
	}
	defer rows.Close()

	decisions, err := scanDecisions(rows)
	if err != nil {
		return nil, err
	}

	// Batch-load alternatives and evidence.
	if len(decisions) > 0 {
		ids := make([]uuid.UUID, len(decisions))
		for i := range decisions {
			ids[i] = decisions[i].ID
		}

		altsMap, err := db.GetAlternativesByDecisions(ctx, ids, orgID)
		if err != nil {
			return nil, err
		}
		evsMap, err := db.GetEvidenceByDecisions(ctx, ids, orgID)
		if err != nil {
			return nil, err
		}
		for i := range decisions {
			decisions[i].Alternatives = altsMap[decisions[i].ID]
			decisions[i].Evidence = evsMap[decisions[i].ID]
		}
	}

	return decisions, nil
}

// ExportCursor holds the keyset cursor position for cursor-based export pagination.
type ExportCursor struct {
	ValidFrom time.Time
	ID        uuid.UUID
}

// GetDecisionTimeline returns decisions aggregated into time buckets for the
// timeline summary view. It performs two queries:
//  1. Aggregate counts, avg confidence, and type/agent breakdowns per bucket.
//  2. Top N decisions per bucket (by confidence DESC) for the executive summary.
//
// Conflicts are counted from scored_conflicts.
func (db *DB) GetDecisionTimeline(ctx context.Context, orgID uuid.UUID, granularity string, agentID, project *string, from, to time.Time, topN int) ([]model.TimelineBucket, error) {
	return db.GetDecisionTimelineScoped(ctx, orgID, granularity, agentID, project, from, to, topN, nil)
}

// GetDecisionTimelineScoped is like GetDecisionTimeline, optionally restricting
// decisions and conflict counts to agents in allowedAgents when non-empty.
func (db *DB) GetDecisionTimelineScoped(ctx context.Context, orgID uuid.UUID, granularity string, agentID, project *string, from, to time.Time, topN int, allowedAgents []string) ([]model.TimelineBucket, error) {
	truncFn := "day"
	if granularity == "week" {
		truncFn = "week"
	}

	// Build WHERE clause for filters.
	conditions := []string{"org_id = $1", "valid_to IS NULL"}
	args := []any{orgID}
	idx := 2

	conditions = append(conditions, fmt.Sprintf("valid_from >= $%d", idx))
	args = append(args, from)
	idx++
	conditions = append(conditions, fmt.Sprintf("valid_from < $%d", idx))
	args = append(args, to)
	idx++

	if agentID != nil && *agentID != "" {
		conditions = append(conditions, fmt.Sprintf("agent_id = $%d", idx))
		args = append(args, *agentID)
		idx++
	}
	if len(allowedAgents) > 0 {
		conditions = append(conditions, fmt.Sprintf("agent_id = ANY($%d)", idx))
		args = append(args, allowedAgents)
		idx++
	}
	if project != nil && *project != "" {
		conditions = append(conditions, fmt.Sprintf("project = $%d", idx))
		args = append(args, *project)
		idx++ //nolint:ineffassign
	}

	where := " WHERE " + strings.Join(conditions, " AND ")

	// Get matching decisions with minimal columns, aggregate in Go.
	// Safety limit prevents unbounded memory consumption on very large ranges.
	const maxTimelineDecisions = 50000
	args = append(args, maxTimelineDecisions)
	limitIdx := len(args)
	selectQuery := fmt.Sprintf(
		`SELECT id, agent_id, decision_type, outcome, confidence, project, valid_from
		 FROM decisions%s
		 ORDER BY valid_from DESC
		 LIMIT $%d`,
		where, limitIdx,
	)

	rows, err := db.pool.Query(ctx, selectQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: decision timeline: %w", err)
	}
	defer rows.Close()

	type lightDecision struct {
		ID           uuid.UUID
		AgentID      string
		DecisionType string
		Outcome      string
		Confidence   float32
		Project      *string
		ValidFrom    time.Time
	}

	var allDecisions []lightDecision
	for rows.Next() {
		var d lightDecision
		if err := rows.Scan(&d.ID, &d.AgentID, &d.DecisionType, &d.Outcome, &d.Confidence, &d.Project, &d.ValidFrom); err != nil {
			return nil, fmt.Errorf("storage: scan timeline decision: %w", err)
		}
		allDecisions = append(allDecisions, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: timeline rows: %w", err)
	}

	// Group by bucket.
	bucketMap := make(map[string]*model.TimelineBucket)
	var bucketOrder []string

	for _, d := range allDecisions {
		var bucketKey string
		if truncFn == "week" {
			y, w := d.ValidFrom.UTC().ISOWeek()
			// Find the Monday of this ISO week.
			monday := isoWeekStart(y, w)
			bucketKey = monday.Format("2006-01-02")
		} else {
			bucketKey = d.ValidFrom.UTC().Format("2006-01-02")
		}

		b, ok := bucketMap[bucketKey]
		if !ok {
			b = &model.TimelineBucket{
				Bucket:        bucketKey,
				DecisionTypes: make(map[string]int),
				Agents:        make(map[string]int),
			}
			bucketMap[bucketKey] = b
			bucketOrder = append(bucketOrder, bucketKey)
		}

		b.DecisionCount++
		b.AvgConfidence += float64(d.Confidence)
		b.DecisionTypes[d.DecisionType]++
		b.Agents[d.AgentID]++

		// Keep top N by confidence for each bucket.
		if topN > 0 {
			td := model.TimelineDecision{
				ID:           d.ID,
				AgentID:      d.AgentID,
				DecisionType: d.DecisionType,
				Outcome:      d.Outcome,
				Confidence:   d.Confidence,
				Project:      d.Project,
				CreatedAt:    d.ValidFrom,
			}
			if len(b.TopDecisions) < topN {
				b.TopDecisions = append(b.TopDecisions, td)
				// Sort to keep highest confidence first.
				sort.Slice(b.TopDecisions, func(i, j int) bool {
					return b.TopDecisions[i].Confidence > b.TopDecisions[j].Confidence
				})
			} else if d.Confidence > b.TopDecisions[topN-1].Confidence {
				b.TopDecisions[topN-1] = td
				sort.Slice(b.TopDecisions, func(i, j int) bool {
					return b.TopDecisions[i].Confidence > b.TopDecisions[j].Confidence
				})
			}
		}
	}

	// Finalize averages and truncate outcomes (rune-safe).
	const maxOutcomeLen = 200
	for _, key := range bucketOrder {
		b := bucketMap[key]
		if b.DecisionCount > 0 {
			b.AvgConfidence /= float64(b.DecisionCount)
		}
		for i := range b.TopDecisions {
			truncated := TruncateOutcome(b.TopDecisions[i].Outcome, maxOutcomeLen)
			if len(truncated) < len(b.TopDecisions[i].Outcome) {
				b.TopDecisions[i].Outcome = truncated + "..."
			}
		}
	}

	// Count conflicts per bucket, respecting agent/project filters.
	conflictConditions := []string{"sc.org_id = $1", "sc.detected_at >= $2", "sc.detected_at < $3"}
	conflictArgs := []any{orgID, from, to}
	conflictIdx := 4

	if agentID != nil && *agentID != "" {
		conflictConditions = append(conflictConditions,
			fmt.Sprintf("(sc.agent_a = $%d OR sc.agent_b = $%d)", conflictIdx, conflictIdx))
		conflictArgs = append(conflictArgs, *agentID)
		conflictIdx++
	}
	if len(allowedAgents) > 0 {
		conflictConditions = append(conflictConditions,
			fmt.Sprintf("(sc.agent_a = ANY($%d) AND sc.agent_b = ANY($%d))", conflictIdx, conflictIdx))
		conflictArgs = append(conflictArgs, allowedAgents)
		conflictIdx++
	}
	if project != nil && *project != "" {
		// scored_conflicts has no project column; join through decisions.
		conflictConditions = append(conflictConditions,
			fmt.Sprintf(`EXISTS (
				SELECT 1 FROM decisions d
				WHERE d.id IN (sc.decision_a_id, sc.decision_b_id)
				  AND d.project = $%d AND d.org_id = sc.org_id
			)`, conflictIdx))
		conflictArgs = append(conflictArgs, *project)
		conflictIdx++ //nolint:ineffassign
	}

	conflictQuery := fmt.Sprintf(
		`SELECT date_trunc('%s', sc.detected_at) AS bucket, COUNT(*)
		 FROM scored_conflicts sc
		 WHERE %s
		 GROUP BY bucket`,
		truncFn, strings.Join(conflictConditions, " AND "),
	)
	conflictRows, err := db.pool.Query(ctx, conflictQuery, conflictArgs...)
	if err != nil {
		return nil, fmt.Errorf("storage: timeline conflicts: %w", err)
	}
	defer conflictRows.Close()

	for conflictRows.Next() {
		var bucketTime time.Time
		var count int
		if err := conflictRows.Scan(&bucketTime, &count); err != nil {
			return nil, fmt.Errorf("storage: scan timeline conflict: %w", err)
		}
		var bucketKey string
		if truncFn == "week" {
			y, w := bucketTime.UTC().ISOWeek()
			monday := isoWeekStart(y, w)
			bucketKey = monday.Format("2006-01-02")
		} else {
			bucketKey = bucketTime.UTC().Format("2006-01-02")
		}
		if b, ok := bucketMap[bucketKey]; ok {
			b.ConflictCount = count
		}
	}
	if err := conflictRows.Err(); err != nil {
		return nil, fmt.Errorf("storage: timeline conflict rows: %w", err)
	}

	// Build result slice in order.
	result := make([]model.TimelineBucket, 0, len(bucketOrder))
	for _, key := range bucketOrder {
		result = append(result, *bucketMap[key])
	}
	return result, nil
}

// isoWeekStart returns the Monday of the given ISO week.
func isoWeekStart(isoYear, isoWeek int) time.Time {
	// Jan 4 is always in ISO week 1.
	jan4 := time.Date(isoYear, time.January, 4, 0, 0, 0, 0, time.UTC)
	// Find the Monday of week 1.
	weekday := jan4.Weekday()
	if weekday == time.Sunday {
		weekday = 7
	}
	week1Monday := jan4.AddDate(0, 0, -int(weekday-time.Monday))
	return week1Monday.AddDate(0, 0, (isoWeek-1)*7)
}

func scanDecisions(rows pgx.Rows) ([]model.Decision, error) {
	decisions := make([]model.Decision, 0)
	for rows.Next() {
		d, err := scanOneDecision(rows)
		if err != nil {
			return nil, err
		}
		decisions = append(decisions, d)
	}
	return decisions, rows.Err()
}

// scanDecisionsWithTotal reads the decision columns followed by the total
// and, for exact binding checks only, a single declared binding.
// This avoids a separate COUNT query (double table scan) on paginated endpoints.
func scanDecisionsWithTotal(rows pgx.Rows, withBinding bool) ([]model.Decision, int, error) {
	decisions := make([]model.Decision, 0)
	var total int
	for rows.Next() {
		var d model.Decision
		dest := []any{
			&d.ID, &d.RunID, &d.AgentID, &d.OrgID, &d.DecisionType, &d.Outcome, &d.Confidence,
			&d.Reasoning, &d.Metadata, &d.CompletenessScore, &d.OutcomeScore, &d.PrecedentRef,
			&d.PrecedentReason, &d.SupersedesID, &d.ContentHash,
			&d.ValidFrom, &d.ValidTo, &d.TransactionTime, &d.CreatedAt,
			&d.SessionID, &d.AgentContext, &d.APIKeyID,
			&d.Tool, &d.Model, &d.Project,
			&total,
		}
		if withBinding {
			dest = AppendDeclaredBindingDest(dest, &d)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, 0, fmt.Errorf("storage: scan decision with total: %w", err)
		}
		decisions = append(decisions, d)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return decisions, total, nil
}

// PrecedentExists checks citation eligibility. A superseded decision can still
// explain the reasoning behind a later decision.
func (db *DB) PrecedentExists(ctx context.Context, orgID, id uuid.UUID, granted map[string]bool) (bool, error) {
	var exists bool
	err := db.pool.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM decisions d
		WHERE d.org_id = $1 AND d.id = $2 AND d.outcome <> $3
		  AND ($4::text[] IS NULL OR d.agent_id = ANY($4))
		  AND NOT EXISTS (SELECT 1 FROM decision_erasures e WHERE e.org_id = d.org_id AND e.decision_id = d.id)
	)`, orgID, id, model.ErasedSentinel, grantedAgentIDs(granted)).Scan(&exists)
	return exists, err
}

// GetDecisionsByIDs returns active decisions for the given IDs within an org.
// Only returns decisions with valid_to IS NULL (not revised/invalidated).
// Used to hydrate search results from Qdrant back to full Decision objects.
func (db *DB) GetDecisionsByIDs(ctx context.Context, orgID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]model.Decision, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	rows, err := db.pool.Query(ctx,
		`SELECT `+decisionCols+` FROM decisions
		 WHERE org_id = $1 AND id = ANY($2) AND valid_to IS NULL`,
		orgID, ids,
	)
	if err != nil {
		return nil, fmt.Errorf("storage: get decisions by IDs: %w", err)
	}
	defer rows.Close()

	decisions, err := scanDecisions(rows)
	if err != nil {
		return nil, err
	}

	result := make(map[uuid.UUID]model.Decision, len(decisions))
	for _, d := range decisions {
		result[d.ID] = d
	}
	return result, nil
}

func containsStr(slice []string, s string) bool {
	for _, v := range slice {
		if v == s {
			return true
		}
	}
	return false
}

// GetDecisionQualityStats returns aggregate quality metrics for current decisions in an org.
// When from/to are non-nil, only decisions with valid_from in [from, to) are included.
func (db *DB) GetDecisionQualityStats(ctx context.Context, orgID uuid.UUID, from, to *time.Time) (DecisionQualityStats, error) {
	var s DecisionQualityStats
	q := `
		SELECT count(*),
		       COALESCE(avg(completeness_score), 0),
		       count(*) FILTER (WHERE completeness_score < 0.5),
		       count(*) FILTER (WHERE completeness_score < 0.33),
		       count(*) FILTER (WHERE reasoning IS NOT NULL AND reasoning != ''),
		       count(*) FILTER (WHERE EXISTS (
		           SELECT 1 FROM alternatives a WHERE a.decision_id = decisions.id
		       ))
		FROM decisions
		WHERE org_id = $1 AND valid_to IS NULL`
	args := []any{orgID}
	if from != nil {
		args = append(args, *from)
		q += fmt.Sprintf(" AND valid_from >= $%d", len(args))
	}
	if to != nil {
		args = append(args, *to)
		q += fmt.Sprintf(" AND valid_from < $%d", len(args))
	}
	err := db.pool.QueryRow(ctx, q, args...).Scan(
		&s.Total, &s.AvgCompleteness, &s.BelowHalf, &s.BelowThird, &s.WithReasoning, &s.WithAlternatives)
	if err != nil {
		return s, fmt.Errorf("storage: decision quality stats: %w", err)
	}
	return s, nil
}

// GetDecisionTypeDistribution returns the count of current decisions grouped by
// decision_type, ordered by count descending. Only active decisions (valid_to IS NULL)
// are included. When from/to are non-nil, only decisions with valid_from in [from, to) are included.
func (db *DB) GetDecisionTypeDistribution(ctx context.Context, orgID uuid.UUID, from, to *time.Time) ([]DecisionTypeCount, error) {
	q := `SELECT decision_type, count(*)
		 FROM decisions
		 WHERE org_id = $1 AND valid_to IS NULL`
	args := []any{orgID}
	if from != nil {
		args = append(args, *from)
		q += fmt.Sprintf(" AND valid_from >= $%d", len(args))
	}
	if to != nil {
		args = append(args, *to)
		q += fmt.Sprintf(" AND valid_from < $%d", len(args))
	}
	q += ` GROUP BY decision_type ORDER BY count(*) DESC`

	rows, err := db.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: decision type distribution: %w", err)
	}
	defer rows.Close()

	var result []DecisionTypeCount
	for rows.Next() {
		var dt DecisionTypeCount
		if err := rows.Scan(&dt.DecisionType, &dt.Count); err != nil {
			return nil, fmt.Errorf("storage: scan decision type count: %w", err)
		}
		result = append(result, dt)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: iterate decision type distribution: %w", err)
	}
	return result, nil
}

// GetCompletenessByDecisionType returns per-type average completeness for current
// decisions in an org. Results are ordered by average completeness ascending so
// the weakest decision types surface first. When from/to are non-nil, only
// decisions with valid_from in [from, to) are included.
func (db *DB) GetCompletenessByDecisionType(ctx context.Context, orgID uuid.UUID, from, to *time.Time) ([]DecisionTypeCompleteness, error) {
	q := `SELECT decision_type, count(*), COALESCE(avg(completeness_score), 0)
		 FROM decisions
		 WHERE org_id = $1 AND valid_to IS NULL`
	args := []any{orgID}
	if from != nil {
		args = append(args, *from)
		q += fmt.Sprintf(" AND valid_from >= $%d", len(args))
	}
	if to != nil {
		args = append(args, *to)
		q += fmt.Sprintf(" AND valid_from < $%d", len(args))
	}
	q += " GROUP BY decision_type ORDER BY COALESCE(avg(completeness_score), 0) ASC"

	rows, err := db.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: completeness by decision type: %w", err)
	}
	defer rows.Close()

	var result []DecisionTypeCompleteness
	for rows.Next() {
		var dtc DecisionTypeCompleteness
		if err := rows.Scan(&dtc.DecisionType, &dtc.Count, &dtc.AvgCompleteness); err != nil {
			return nil, fmt.Errorf("storage: scan completeness by type: %w", err)
		}
		result = append(result, dtc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: iterate completeness by type: %w", err)
	}
	return result, nil
}

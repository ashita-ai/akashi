//go:build !lite

package storage

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ashita-ai/akashi/internal/model"
)

// GetConflictStatusCounts returns the number of conflicts per resolution status for an org,
// including both individual scored_conflicts counts and deduplicated conflict_group counts.
// When from/to are non-nil, only conflicts with detected_at in [from, to) are included.
func (db *DB) GetConflictStatusCounts(ctx context.Context, orgID uuid.UUID, from, to *time.Time) (ConflictStatusCounts, error) {
	var c ConflictStatusCounts

	// Individual scored_conflicts counts.
	q := `
		SELECT count(*),
		       count(*) FILTER (WHERE status = 'open'),
		       count(*) FILTER (WHERE status = 'resolved'),
		       count(*) FILTER (WHERE status = 'false_positive')
		FROM scored_conflicts
		WHERE org_id = $1`
	args := []any{orgID}
	if from != nil {
		args = append(args, *from)
		q += fmt.Sprintf(" AND detected_at >= $%d", len(args))
	}
	if to != nil {
		args = append(args, *to)
		q += fmt.Sprintf(" AND detected_at < $%d", len(args))
	}
	err := db.pool.QueryRow(ctx, q, args...).Scan(
		&c.Total, &c.Open, &c.Resolved, &c.FalsePositive)
	if err != nil {
		return c, fmt.Errorf("storage: conflict status counts: %w", err)
	}

	// Group-level counts — derived from scored_conflicts since conflict_groups
	// has no denormalized open_count column.
	gq := `
		SELECT count(*),
		       count(*) FILTER (WHERE EXISTS (
		           SELECT 1 FROM scored_conflicts sc2
		           WHERE sc2.group_id = cg.id AND sc2.org_id = cg.org_id AND sc2.status = 'open'
		       ))
		FROM conflict_groups cg
		WHERE cg.org_id = $1
		  AND EXISTS (
		      SELECT 1 FROM scored_conflicts sc
		      WHERE sc.group_id = cg.id AND sc.org_id = cg.org_id
		  )`
	gArgs := []any{orgID}
	if from != nil {
		gArgs = append(gArgs, *from)
		gq += fmt.Sprintf(" AND cg.last_detected_at >= $%d", len(gArgs))
	}
	if to != nil {
		gArgs = append(gArgs, *to)
		gq += fmt.Sprintf(" AND cg.first_detected_at < $%d", len(gArgs))
	}
	err = db.pool.QueryRow(ctx, gq, gArgs...).Scan(&c.TotalGroups, &c.OpenGroups)
	if err != nil {
		return c, fmt.Errorf("storage: conflict group counts: %w", err)
	}

	return c, nil
}

// GetResolvedConflictsByType returns recently resolved conflicts with a declared
// winner that is still current. Either side may match the requested type
// and optional project, just as for open conflicts in akashi_check.
func (db *DB) GetResolvedConflictsByType(ctx context.Context, orgID uuid.UUID, decisionType, project string, limit int) ([]model.ConflictResolution, error) {
	return db.ListCheckResolutions(ctx, orgID, ResolutionScope{DecisionType: decisionType, Project: project}, limit)
}

// ListCheckResolutions filters on the actual owners and either matched side.
func (db *DB) ListCheckResolutions(ctx context.Context, orgID uuid.UUID, scope ResolutionScope, limit int) ([]model.ConflictResolution, error) {
	if limit <= 0 {
		limit = 5
	}
	rows, err := db.pool.Query(ctx, `
		SELECT
			sc.id,
			CASE WHEN LOWER(TRIM(sc.decision_type_a)) = LOWER(TRIM($2)) THEN sc.decision_type_a ELSE sc.decision_type_b END,
			sc.winning_decision_id,
			CASE WHEN sc.winning_decision_id = sc.decision_a_id THEN sc.outcome_a ELSE sc.outcome_b END AS winning_outcome,
			CASE WHEN sc.winning_decision_id = sc.decision_a_id THEN sc.outcome_b ELSE sc.outcome_a END AS losing_outcome,
			winner.agent_id AS winning_agent,
			loser.agent_id AS losing_agent,
			sc.explanation,
			sc.resolution_note,
			sc.resolved_at
		FROM scored_conflicts sc
		JOIN decisions winner ON winner.id = sc.winning_decision_id AND winner.org_id = sc.org_id
		JOIN decisions loser ON loser.org_id = sc.org_id AND loser.id = CASE
		    WHEN sc.winning_decision_id = sc.decision_a_id THEN sc.decision_b_id
		    WHEN sc.winning_decision_id = sc.decision_b_id THEN sc.decision_a_id END
		WHERE sc.org_id = $1 AND winner.valid_to IS NULL
		  AND sc.status = 'resolved' AND sc.decision_a_id <> sc.decision_b_id
		  AND NOT EXISTS (SELECT 1 FROM decision_erasures e WHERE e.org_id = sc.org_id
		                  AND e.decision_id IN (sc.decision_a_id, sc.decision_b_id))
		  AND LOWER(TRIM($2)) IN (LOWER(TRIM(sc.decision_type_a)), LOWER(TRIM(sc.decision_type_b)))
		  AND ($3 = '' OR sc.project_a = $3 OR sc.project_b = $3)
		  AND ($5::text[] IS NULL OR (winner.agent_id = ANY($5) AND loser.agent_id = ANY($5)))
          AND ($6::uuid[] IS NULL OR winner.id = ANY($6) OR loser.id = ANY($6))
          AND ($7::text = '' OR $7 IN (winner.agent_id,loser.agent_id))
        ORDER BY sc.resolved_at DESC NULLS LAST, sc.id
        LIMIT $4`,
		orgID, scope.DecisionType, scope.Project, limit, scope.Agents(), scope.DecisionIDs, scope.AgentID,
	)
	if err != nil {
		return nil, fmt.Errorf("storage: get resolved conflicts by type: %w", err)
	}
	defer rows.Close()

	results := make([]model.ConflictResolution, 0)
	for rows.Next() {
		var r model.ConflictResolution
		if err := rows.Scan(
			&r.ID, &r.DecisionType, &r.WinningDecisionID,
			&r.WinningOutcome, &r.LosingOutcome,
			&r.WinningAgent, &r.LosingAgent,
			&r.Explanation, &r.ResolutionNote,
			&r.ResolvedAt,
		); err != nil {
			return nil, fmt.Errorf("storage: scan resolved conflict: %w", err)
		}
		results = append(results, r)
	}
	return results, rows.Err()
}

// AgentWinRate holds an agent's historical resolution win rate for a decision type.
type AgentWinRate struct {
	AgentID  string
	WinRate  float64
	WinCount int
	Total    int
}

// GetAgentWinRates counts independent reviews per agent and decision type.
// A group resolution stamps every pair with the same reviewer and transaction
// timestamp. Count that choice once, retaining separate votes for later reviews
// and for legacy rows without enough information to identify a group review.
// Exclude automatic picks and self-conflicts to avoid reinforcing recommendations.
// Agents with no history are absent from the map.
func (db *DB) GetAgentWinRates(ctx context.Context, orgID uuid.UUID, agentIDs []string, decisionType string) (map[string]AgentWinRate, error) {
	if len(agentIDs) == 0 {
		return map[string]AgentWinRate{}, nil
	}

	rows, err := db.pool.Query(ctx, `
		WITH reviews AS (
			SELECT DISTINCT sc.group_id, sc.resolved_by, sc.resolved_at,
				CASE WHEN sc.group_id IS NULL OR sc.resolved_by IS NULL OR sc.resolved_at IS NULL
				     THEN sc.id END AS individual_id,
				side.agent_id, side.decision_id = sc.winning_decision_id AS won
			FROM scored_conflicts sc
			-- Legacy rows sorted agent names and decision IDs independently.
			-- Use historical ownership even if a decision has since been revised.
			JOIN decisions a ON a.org_id = sc.org_id AND a.id = sc.decision_a_id
			JOIN decisions b ON b.org_id = sc.org_id AND b.id = sc.decision_b_id
			CROSS JOIN LATERAL (VALUES (a.id, a.agent_id), (b.id, b.agent_id)) AS side(decision_id, agent_id)
			WHERE sc.org_id = $1
			  AND sc.status = 'resolved'
			  AND sc.winning_decision_id IN (a.id, b.id)
			  AND a.agent_id <> b.agent_id
			  AND (a.agent_id, b.agent_id) IN ((sc.agent_a, sc.agent_b), (sc.agent_b, sc.agent_a))
			  AND sc.resolved_by IS DISTINCT FROM 'cascade'
			  AND sc.resolved_by IS DISTINCT FROM 'system:auto_resolve'
			  AND (sc.decision_type_a = $3 OR sc.decision_type_b = $3)
			  AND (sc.agent_a = ANY($2) OR sc.agent_b = ANY($2))
			  AND side.agent_id = ANY($2)
			  AND NOT EXISTS (
			      SELECT 1 FROM decision_erasures e
			      WHERE e.org_id = sc.org_id AND e.decision_id IN (sc.decision_a_id, sc.decision_b_id)
			  )
		)
		SELECT agent_id, COUNT(*)::int AS total, COUNT(*) FILTER (WHERE won)::int AS wins
		FROM reviews
		GROUP BY agent_id`,
		orgID, agentIDs, decisionType,
	)
	if err != nil {
		return nil, fmt.Errorf("storage: get agent win rates: %w", err)
	}
	defer rows.Close()

	result := make(map[string]AgentWinRate)
	for rows.Next() {
		var r AgentWinRate
		if err := rows.Scan(&r.AgentID, &r.Total, &r.WinCount); err != nil {
			return nil, fmt.Errorf("storage: scan agent win rate: %w", err)
		}
		if r.Total > 0 {
			r.WinRate = float64(r.WinCount) / float64(r.Total)
		}
		result[r.AgentID] = r
	}
	return result, rows.Err()
}

// ConflictAnalyticsFilters holds the time range and optional filters
// for the conflict analytics aggregation queries.
type ConflictAnalyticsFilters struct {
	From          time.Time
	To            time.Time
	AgentID       *string
	AllowedAgents []string
	DecisionType  *string
	ConflictKind  *string
}

// analyticsWhere appends WHERE conditions for analytics filters.
// argOffset is the next positional parameter ($N) to use.
func analyticsWhere(f ConflictAnalyticsFilters, argOffset int) (string, []any) {
	var clause string
	var args []any
	if f.AgentID != nil {
		clause += fmt.Sprintf(" AND (sc.agent_a = $%d OR sc.agent_b = $%d)", argOffset, argOffset)
		args = append(args, *f.AgentID)
		argOffset++
	}
	if len(f.AllowedAgents) > 0 {
		clause += fmt.Sprintf(" AND sc.agent_a = ANY($%d) AND sc.agent_b = ANY($%d)", argOffset, argOffset)
		args = append(args, f.AllowedAgents)
		argOffset++
	}
	if f.DecisionType != nil {
		clause += fmt.Sprintf(" AND (LOWER(TRIM(sc.decision_type_a)) = LOWER(TRIM($%d)) OR LOWER(TRIM(sc.decision_type_b)) = LOWER(TRIM($%d)))", argOffset, argOffset)
		args = append(args, *f.DecisionType)
		argOffset++
	}
	if f.ConflictKind != nil {
		clause += fmt.Sprintf(" AND sc.conflict_kind = $%d", argOffset)
		args = append(args, *f.ConflictKind)
		argOffset++ //nolint:ineffassign
	}
	return clause, args
}

// GetConflictAnalytics computes aggregate conflict metrics for the given
// org and time window. It returns summary stats, breakdowns by agent pair /
// decision type / severity, and a daily detected-vs-resolved trend.
func (db *DB) GetConflictAnalytics(ctx context.Context, orgID uuid.UUID, filters ConflictAnalyticsFilters) (model.ConflictAnalytics, error) {
	var result model.ConflictAnalytics
	result.Period = model.TimePeriod{Start: filters.From, End: filters.To}

	// Summary, breakdowns and dates must describe the same set even while
	// scoring and review workers are writing.
	tx, err := db.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return result, fmt.Errorf("storage: start conflict analytics snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	baseWhere := "sc.org_id = $1 AND sc.detected_at >= $2 AND sc.detected_at < $3"
	extraClause, extraArgs := analyticsWhere(filters, 4)
	where := baseWhere + extraClause

	// Build args slice without mutating a shared base (gocritic: appendAssign).
	args := make([]any, 0, 3+len(extraArgs))
	args = append(args, orgID, filters.From, filters.To)
	args = append(args, extraArgs...)

	// 1. Summary: total detected, resolved, MTTR, false-positive rate.
	summaryQuery := fmt.Sprintf(`
		SELECT
			count(*),
			count(*) FILTER (WHERE sc.status IN ('resolved', 'false_positive')),
			avg(EXTRACT(EPOCH FROM (sc.resolved_at - sc.detected_at)) / 3600)
				FILTER (WHERE sc.resolved_at IS NOT NULL),
			COALESCE(
				count(*) FILTER (WHERE sc.status = 'false_positive')::double precision
				/ NULLIF(count(*) FILTER (WHERE sc.status IN ('resolved', 'false_positive')), 0),
				0
			)
		FROM scored_conflicts sc
		WHERE %s`, where)

	if err := tx.QueryRow(ctx, summaryQuery, args...).Scan(
		&result.Summary.TotalDetected,
		&result.Summary.TotalResolved,
		&result.Summary.MeanTimeToResolutionHours,
		&result.Summary.FalsePositiveRate,
	); err != nil {
		return result, fmt.Errorf("storage: conflict analytics summary: %w", err)
	}

	// 2. By agent pair (top 50).
	pairQuery := fmt.Sprintf(`
		SELECT sc.agent_a, sc.agent_b,
			count(*),
			count(*) FILTER (WHERE sc.status = 'open'),
			count(*) FILTER (WHERE sc.status IN ('resolved', 'false_positive'))
		FROM scored_conflicts sc
		WHERE %s
		GROUP BY sc.agent_a, sc.agent_b
		ORDER BY count(*) DESC
		LIMIT 50`, where)

	pairRows, err := tx.Query(ctx, pairQuery, args...)
	if err != nil {
		return result, fmt.Errorf("storage: conflict analytics by agent pair: %w", err)
	}
	defer pairRows.Close()

	result.ByAgentPair = []model.AgentPairConflictStats{}
	for pairRows.Next() {
		var s model.AgentPairConflictStats
		if err := pairRows.Scan(&s.AgentA, &s.AgentB, &s.Count, &s.Open, &s.Resolved); err != nil {
			return result, fmt.Errorf("storage: scan conflict analytics agent pair: %w", err)
		}
		result.ByAgentPair = append(result.ByAgentPair, s)
	}
	if err := pairRows.Err(); err != nil {
		return result, fmt.Errorf("storage: conflict analytics agent pair rows: %w", err)
	}

	// 3. By decision type (top 50, using decision_type_a as canonical).
	typeQuery := fmt.Sprintf(`
		SELECT sc.decision_type_a,
			count(*),
			COALESCE(avg(sc.significance), 0)
		FROM scored_conflicts sc
		WHERE %s
		GROUP BY sc.decision_type_a
		ORDER BY count(*) DESC
		LIMIT 50`, where)

	typeRows, err := tx.Query(ctx, typeQuery, args...)
	if err != nil {
		return result, fmt.Errorf("storage: conflict analytics by decision type: %w", err)
	}
	defer typeRows.Close()

	result.ByDecisionType = []model.DecisionTypeConflictStats{}
	for typeRows.Next() {
		var s model.DecisionTypeConflictStats
		if err := typeRows.Scan(&s.DecisionType, &s.Count, &s.AvgSignificance); err != nil {
			return result, fmt.Errorf("storage: scan conflict analytics decision type: %w", err)
		}
		result.ByDecisionType = append(result.ByDecisionType, s)
	}
	if err := typeRows.Err(); err != nil {
		return result, fmt.Errorf("storage: conflict analytics decision type rows: %w", err)
	}

	// 4. By severity (ordered by rank).
	sevQuery := fmt.Sprintf(`
		SELECT sc.severity, count(*)
		FROM scored_conflicts sc
		WHERE %s AND sc.severity IS NOT NULL
		GROUP BY sc.severity
		ORDER BY CASE sc.severity
			WHEN 'critical' THEN 1
			WHEN 'high'     THEN 2
			WHEN 'medium'   THEN 3
			WHEN 'low'      THEN 4
		END`, where)

	sevRows, err := tx.Query(ctx, sevQuery, args...)
	if err != nil {
		return result, fmt.Errorf("storage: conflict analytics by severity: %w", err)
	}
	defer sevRows.Close()

	result.BySeverity = []model.SeverityConflictStats{}
	for sevRows.Next() {
		var s model.SeverityConflictStats
		if err := sevRows.Scan(&s.Severity, &s.Count); err != nil {
			return result, fmt.Errorf("storage: scan conflict analytics severity: %w", err)
		}
		result.BySeverity = append(result.BySeverity, s)
	}
	if err := sevRows.Err(); err != nil {
		return result, fmt.Errorf("storage: conflict analytics severity rows: %w", err)
	}

	// 5. Daily trend: detected and resolved counts per day.
	// Uses generate_series to produce a row for every day in the range,
	// then left-joins detected (by detected_at) and resolved (by resolved_at).
	// The resolved subquery matches on resolved_at within the period,
	// regardless of when the conflict was detected.
	resolvedWhere := "sc.org_id = $1 AND sc.resolved_at >= $2 AND sc.resolved_at < $3"
	resolvedWhere += extraClause // same agent/type/kind filters apply
	// Generate UTC midnights intersecting [from, to). A rolling seven-day
	// window normally covers eight dates. A midnight end excludes that date.
	trendQuery := fmt.Sprintf(`
		WITH days AS (
			SELECT d::date AS date
			FROM generate_series(
				date_trunc('day', $2::timestamptz AT TIME ZONE 'UTC'),
				$3::timestamptz AT TIME ZONE 'UTC', interval '1 day'
			) d
			WHERE d < ($3::timestamptz AT TIME ZONE 'UTC') AND $2 < $3
		),
		detected AS (
			SELECT (sc.detected_at AT TIME ZONE 'UTC')::date AS date, count(*) AS cnt
			FROM scored_conflicts sc
			WHERE %s
			GROUP BY 1
		),
		resolved AS (
			SELECT (sc.resolved_at AT TIME ZONE 'UTC')::date AS date, count(*) AS cnt
			FROM scored_conflicts sc
			WHERE %s
			GROUP BY 1
		)
		SELECT days.date, COALESCE(det.cnt, 0), COALESCE(res.cnt, 0)
		FROM days
		LEFT JOIN detected det ON days.date = det.date
		LEFT JOIN resolved res ON days.date = res.date
		ORDER BY days.date`,
		where, resolvedWhere)

	trendRows, err := tx.Query(ctx, trendQuery, args...)
	if err != nil {
		return result, fmt.Errorf("storage: conflict analytics trend: %w", err)
	}
	defer trendRows.Close()

	result.Trend = []model.ConflictTrendPoint{}
	for trendRows.Next() {
		var s model.ConflictTrendPoint
		var d time.Time
		if err := trendRows.Scan(&d, &s.Detected, &s.Resolved); err != nil {
			return result, fmt.Errorf("storage: scan conflict analytics trend: %w", err)
		}
		s.Date = d.Format("2006-01-02")
		result.Trend = append(result.Trend, s)
	}
	if err := trendRows.Err(); err != nil {
		return result, fmt.Errorf("storage: conflict analytics trend rows: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return result, fmt.Errorf("storage: finish conflict analytics snapshot: %w", err)
	}
	return result, nil
}

// GetGlobalOpenConflictCount returns the total number of open
// conflicts across all organizations. Used by the OpenTelemetry observable
// gauge callback (runs every ~15s).
// SECURITY: Intentionally global — aggregate metric with no tenant data exposed.
func (db *DB) GetGlobalOpenConflictCount(ctx context.Context) (int64, error) {
	var count int64
	err := db.pool.QueryRow(ctx,
		`SELECT count(*) FROM scored_conflicts WHERE status = 'open'`).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("storage: global open conflict count: %w", err)
	}
	return count, nil
}

// GetFalsePositiveRate computes the false-positive rate for an org over the
// last 30 days: false_positive / (resolved + false_positive). Only conflicts
// with a resolved_at timestamp in the window are counted; open conflicts
// are excluded because they haven't been triaged yet.
func (db *DB) GetFalsePositiveRate(ctx context.Context, orgID uuid.UUID) (FalsePositiveRate, error) {
	var r FalsePositiveRate
	err := db.pool.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE status = 'resolved'),
			count(*) FILTER (WHERE status = 'false_positive'),
			COALESCE(
				count(*) FILTER (WHERE status = 'false_positive')::double precision
				/ NULLIF(count(*) FILTER (WHERE status IN ('resolved', 'false_positive')), 0),
				0
			)
		FROM scored_conflicts
		WHERE org_id = $1
		  AND status IN ('resolved', 'false_positive')
		  AND resolved_at >= now() - interval '30 days'`,
		orgID).Scan(&r.Resolved, &r.FalsePositive, &r.Rate)
	if err != nil {
		return r, fmt.Errorf("storage: false positive rate: %w", err)
	}
	return r, nil
}

// GetGlobalFalsePositiveRate computes the global false-positive rate across
// all orgs over the last 30 days. Used by the OpenTelemetry observable gauge.
// SECURITY: Intentionally global — aggregate metric with no tenant data exposed.
func (db *DB) GetGlobalFalsePositiveRate(ctx context.Context) (float64, error) {
	var rate float64
	err := db.pool.QueryRow(ctx, `
		SELECT COALESCE(
			count(*) FILTER (WHERE status = 'false_positive')::double precision
			/ NULLIF(count(*) FILTER (WHERE status IN ('resolved', 'false_positive')), 0),
			0
		)
		FROM scored_conflicts
		WHERE status IN ('resolved', 'false_positive')
		  AND resolved_at >= now() - interval '30 days'`).Scan(&rate)
	if err != nil {
		return 0, fmt.Errorf("storage: global false positive rate: %w", err)
	}
	return rate, nil
}

// GetTypePairFPRate measures false positives per independent review of an
// unordered type pair. ResolveConflictGroup stamps every member and its label
// with the same reviewer and transaction time. Collapse only matching stamps
// so standalone annotations count individually, even on auto-resolved pairs.
// The scorer ignores rates based on fewer than five reviews.
func (db *DB) GetTypePairFPRate(ctx context.Context, orgID uuid.UUID, typeA, typeB string) (rate float64, sampleSize int, err error) {
	var fpCount, total int
	err = db.pool.QueryRow(ctx, `
		WITH reviews AS (
			SELECT DISTINCT sc.group_id, cl.labeled_by, cl.labeled_at, cl.label,
				CASE WHEN sc.group_id IS NOT NULL
				          AND sc.resolved_by = cl.labeled_by AND sc.resolved_at = cl.labeled_at
				     THEN NULL ELSE sc.id END AS individual_id
			FROM scored_conflicts sc
			JOIN conflict_labels cl ON cl.scored_conflict_id = sc.id AND cl.org_id = sc.org_id
			WHERE sc.org_id = $1
			  AND sc.detected_at > now() - interval '90 days'
			  AND (LOWER(TRIM(sc.decision_type_a)), LOWER(TRIM(sc.decision_type_b))) IN (
			      (LOWER(TRIM($2)), LOWER(TRIM($3))),
			      (LOWER(TRIM($3)), LOWER(TRIM($2)))
			  )
			  AND cl.labeled_by NOT IN ('cascade', 'system')
			  AND cl.labeled_by NOT LIKE 'system:%'
			  AND NOT EXISTS (
			      SELECT 1 FROM decision_erasures e
			      WHERE e.org_id = sc.org_id AND e.decision_id IN (sc.decision_a_id, sc.decision_b_id)
			  )
		)
		SELECT count(*) FILTER (WHERE label IN ('related_not_contradicting', 'unrelated_false_positive')),
		       count(*)
		FROM reviews`,
		orgID, typeA, typeB).Scan(&fpCount, &total)
	if err != nil {
		return 0, 0, fmt.Errorf("storage: get type pair fp rate: %w", err)
	}
	if total == 0 {
		return 0, 0, nil
	}
	return float64(fpCount) / float64(total), total, nil
}

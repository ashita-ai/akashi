package sqlite

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/storage"
)

// statsWindow adds a half-open UTC interval to a tenant query. Use only
// constant column names. Both legacy SQLite datetimes and UTC RFC3339Nano
// sort correctly once whole seconds precede their fractional parts.
func statsWindow(orgID uuid.UUID, from, to *time.Time, start, end string) (string, []any) {
	var clause string
	args := []any{uuidStr(orgID)}
	if from != nil {
		clause += " AND " + storage.SQLiteTime(start) + " >= rtrim(?,'Z')"
		args = append(args, timeStr(*from))
	}
	if to != nil {
		clause += " AND " + storage.SQLiteTime(end) + " < rtrim(?,'Z')"
		args = append(args, timeStr(*to))
	}
	return clause, args
}

// GetDecisionQualityStats returns aggregate quality metrics for an org's decisions.
// When from/to are non-nil, only decisions with valid_from in [from, to) are included.
func (l *LiteDB) GetDecisionQualityStats(ctx context.Context, orgID uuid.UUID, from, to *time.Time) (storage.DecisionQualityStats, error) {
	var qs storage.DecisionQualityStats
	q := `SELECT
		     COUNT(*),
		     COALESCE(AVG(completeness_score), 0),
		     COALESCE(SUM(CASE WHEN completeness_score < 0.5 THEN 1 ELSE 0 END), 0),
		     COALESCE(SUM(CASE WHEN completeness_score < 0.33 THEN 1 ELSE 0 END), 0),
		     COALESCE(SUM(CASE WHEN reasoning IS NOT NULL AND reasoning != '' THEN 1 ELSE 0 END), 0),
		     COALESCE(SUM(CASE WHEN EXISTS (SELECT 1 FROM alternatives a WHERE a.decision_id = decisions.id) THEN 1 ELSE 0 END), 0)
		 FROM decisions WHERE org_id = ? AND valid_to IS NULL`
	window, args := statsWindow(orgID, from, to, "valid_from", "valid_from")
	q += window
	err := l.db.QueryRowContext(ctx, q, args...).Scan(
		&qs.Total, &qs.AvgCompleteness, &qs.BelowHalf, &qs.BelowThird, &qs.WithReasoning, &qs.WithAlternatives)
	if err != nil {
		return storage.DecisionQualityStats{}, fmt.Errorf("sqlite: quality stats: %w", err)
	}
	return qs, nil
}

// GetEvidenceCoverageStats returns evidence coverage metrics for an org.
// When from/to are non-nil, only decisions with valid_from in [from, to) are included.
func (l *LiteDB) GetEvidenceCoverageStats(ctx context.Context, orgID uuid.UUID, from, to *time.Time) (storage.EvidenceCoverageStats, error) {
	var (
		totalDecisions int
		withEvidence   int
		totalRecords   int
	)
	q := `SELECT COUNT(DISTINCT d.id), COUNT(DISTINCT e.decision_id), COUNT(e.id)
		 FROM decisions d
		 LEFT JOIN evidence e ON d.id = e.decision_id AND e.org_id = d.org_id
		 WHERE d.org_id = ? AND d.valid_to IS NULL`
	window, args := statsWindow(orgID, from, to, "d.valid_from", "d.valid_from")
	q += window
	err := l.db.QueryRowContext(ctx, q, args...).Scan(&totalDecisions, &withEvidence, &totalRecords)
	if err != nil {
		return storage.EvidenceCoverageStats{}, fmt.Errorf("sqlite: evidence coverage: %w", err)
	}

	without := totalDecisions - withEvidence
	var coveragePct float64
	var avgPerDecision float64
	if totalDecisions > 0 {
		coveragePct = float64(withEvidence) / float64(totalDecisions) * 100
		avgPerDecision = float64(totalRecords) / float64(totalDecisions)
	}

	return storage.EvidenceCoverageStats{
		TotalDecisions:       totalDecisions,
		WithEvidence:         withEvidence,
		WithoutEvidenceCount: without,
		CoveragePercent:      coveragePct,
		TotalRecords:         totalRecords,
		AvgPerDecision:       avgPerDecision,
	}, nil
}

// GetConflictStatusCounts returns conflict status breakdown for an org,
// including both individual scored_conflicts counts and deduplicated conflict_group counts.
// When from/to are non-nil, only conflicts with detected_at in [from, to) are included.
func (l *LiteDB) GetConflictStatusCounts(ctx context.Context, orgID uuid.UUID, from, to *time.Time) (storage.ConflictStatusCounts, error) {
	var cc storage.ConflictStatusCounts

	// Individual scored_conflicts counts.
	q := `SELECT
		     COUNT(*),
		     COALESCE(SUM(CASE WHEN status = 'open' THEN 1 ELSE 0 END), 0),
		     COALESCE(SUM(CASE WHEN status = 'resolved' THEN 1 ELSE 0 END), 0),
		     COALESCE(SUM(CASE WHEN status = 'false_positive' THEN 1 ELSE 0 END), 0)
		 FROM scored_conflicts WHERE org_id = ?`
	window, args := statsWindow(orgID, from, to, "detected_at", "detected_at")
	q += window
	err := l.db.QueryRowContext(ctx, q, args...).Scan(
		&cc.Total, &cc.Open, &cc.Resolved, &cc.FalsePositive)
	if err != nil {
		return storage.ConflictStatusCounts{}, fmt.Errorf("sqlite: conflict status counts: %w", err)
	}

	// Count each group once even when several members are open.
	gq := `SELECT COUNT(DISTINCT cg.id),
             COUNT(DISTINCT cg.id) FILTER (WHERE sc.status='open')
      FROM conflict_groups cg
      JOIN scored_conflicts sc ON sc.org_id=cg.org_id AND sc.group_id=cg.id
      WHERE cg.org_id=?`
	window, gArgs := statsWindow(orgID, from, to, "cg.last_detected_at", "cg.first_detected_at")
	gq += window
	err = l.db.QueryRowContext(ctx, gq, gArgs...).Scan(&cc.TotalGroups, &cc.OpenGroups)
	if err != nil {
		return storage.ConflictStatusCounts{}, fmt.Errorf("sqlite: conflict group counts: %w", err)
	}

	return cc, nil
}

// GetFalsePositiveRate computes the false-positive rate for an org over the
// last 30 days. Rate = FalsePositive / (Resolved + FalsePositive).
func (l *LiteDB) GetFalsePositiveRate(ctx context.Context, orgID uuid.UUID) (storage.FalsePositiveRate, error) {
	var r storage.FalsePositiveRate
	cutoff := timeStr(time.Now().UTC().AddDate(0, 0, -30))
	err := l.db.QueryRowContext(ctx,
		`SELECT
		     COALESCE(SUM(CASE WHEN status = 'resolved' THEN 1 ELSE 0 END), 0),
		     COALESCE(SUM(CASE WHEN status = 'false_positive' THEN 1 ELSE 0 END), 0)
		 FROM scored_conflicts
		 WHERE org_id = ?
		   AND status IN ('resolved', 'false_positive')
		   AND resolved_at IS NOT NULL
		   AND `+storage.SQLiteTime("resolved_at")+` >= rtrim(?,'Z')`,
		uuidStr(orgID), cutoff,
	).Scan(&r.Resolved, &r.FalsePositive)
	if err != nil {
		return r, fmt.Errorf("sqlite: false positive rate: %w", err)
	}
	denom := r.Resolved + r.FalsePositive
	if denom > 0 {
		r.Rate = float64(r.FalsePositive) / float64(denom)
	}
	return r, nil
}

// Collapse successors before joining so one decision contributes once.
// The report window applies to the original decision, not its successor.
const firstRevisionJoin = `
    LEFT JOIN (
        SELECT ds.org_id, ds.superseded_id, MIN(julianday(s.valid_from)) AS revised_at` + storage.ConfirmedSuccessors + `
        WHERE ds.org_id = ?1
        GROUP BY ds.org_id, ds.superseded_id
    ) rev ON rev.org_id = d.org_id AND rev.superseded_id = d.id`

// A backdated revision has a signed velocity, but is outside this window.
const revisedWithin48h = `rev.revised_at >= julianday(d.valid_from) AND rev.revised_at < julianday(d.valid_from) + 2`

// GetOutcomeSignalsSummary returns aggregate outcome signal metrics for an org.
// The window uses valid_from for decisions and resolved_at for pairs.
func (l *LiteDB) GetOutcomeSignalsSummary(ctx context.Context, orgID uuid.UUID, from, to *time.Time) (storage.OutcomeSignalsSummary, error) {
	var os storage.OutcomeSignalsSummary
	// Materialize the cited IDs once. A correlated EXISTS can scan every
	// current decision for each row of the history on an unanalyzed database.
	q := `SELECT
		     COUNT(*),
		     COALESCE(SUM(CASE WHEN rev.revised_at IS NULL THEN 1 ELSE 0 END), 0),
		     COALESCE(SUM(CASE WHEN ` + revisedWithin48h + ` THEN 1 ELSE 0 END), 0),
             COUNT(*) FILTER (WHERE d.id IN (
                 SELECT precedent_ref FROM decisions
                 WHERE org_id = ?1 AND valid_to IS NULL AND precedent_ref IS NOT NULL
             ))
		 FROM decisions d` + firstRevisionJoin + ` WHERE d.org_id = ?1`
	window, args := statsWindow(orgID, from, to, "d.valid_from", "d.valid_from")
	q += window
	err := l.db.QueryRowContext(ctx, q, args...).Scan(
		&os.DecisionsTotal, &os.NeverSuperseded, &os.RevisedWithin48h,
		&os.CitedAtLeastOnce,
	)
	if err != nil {
		return storage.OutcomeSignalsSummary{}, fmt.Errorf("sqlite: outcome signals summary: %w", err)
	}
	os.NeverCited = os.DecisionsTotal - os.CitedAtLeastOnce
	query, reviewArgs := storage.ReviewOutcomeQuery(orgID, from, to, true)
	if err := os.ScanReviewOutcomes(l.db.QueryRowContext(ctx, query, reviewArgs...)); err != nil {
		return storage.OutcomeSignalsSummary{}, fmt.Errorf("sqlite: review outcomes: %w", err)
	}
	return os, nil
}

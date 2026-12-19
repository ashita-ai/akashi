//go:build !lite

package storage

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ashita-ai/akashi/internal/model"
)

// HistoryScores streams one organization at one statement snapshot. Include
// retired decisions, omit erasures and use the same verdicts as calibration.
func HistoryScores(ctx context.Context, conn *pgx.Conn, org uuid.UUID, emit func(HistoryScore) error) error {
	rows, err := conn.Query(ctx, `
  SELECT d.id, d.run_id, d.agent_id, d.valid_to IS NULL, d.decision_type,
         d.outcome, d.reasoning, d.confidence, d.valid_from, COALESCE(d.content_hash,''),
         d.metadata, r.metadata, feedback.score::real
  FROM decisions d
  -- A run can also contain erased or superseded decisions. Count them before filtering.
  LEFT JOIN agent_runs r ON r.id=d.run_id AND r.org_id=d.org_id AND r.agent_id=d.agent_id
    AND d.run_id IN (
      SELECT run_id FROM decisions WHERE org_id=$1 GROUP BY run_id HAVING count(*)=1
    )`+directAssessmentJoin+`
  WHERE d.org_id=$1 AND d.outcome<>$2
    AND NOT EXISTS (SELECT 1 FROM decision_erasures e WHERE e.org_id=d.org_id AND e.decision_id=d.id)
  ORDER BY d.id`, org, model.ErasedSentinel)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var d model.Decision
		var runMetadata map[string]any
		var current bool
		var manual *float32
		if err = rows.Scan(&d.ID, &d.RunID, &d.AgentID, &current, &d.DecisionType,
			&d.Outcome, &d.Reasoning, &d.Confidence, &d.ValidFrom, &d.ContentHash,
			&d.Metadata, &runMetadata, &manual); err != nil {
			return fmt.Errorf("scan history: %w", err)
		}
		d.OrgID = org
		if err := emit(ScoreHistoryDecision(d, current, runMetadata, manual)); err != nil {
			return err
		}
	}
	return rows.Err()
}

// LegacyReportedConfidence checks the entire run before attributing old
// metadata to the one decision visible in a run detail response.
func (db *DB) LegacyReportedConfidence(ctx context.Context, run model.AgentRun, d model.Decision) (*float32, error) {
	value := run.LegacyReportedConfidence(d)
	if value == nil {
		return nil, nil
	}
	var single bool
	err := db.pool.QueryRow(ctx, `
        SELECT count(*)=1 FROM decisions WHERE org_id=$1 AND run_id=$2`,
		run.OrgID, run.ID).Scan(&single)
	if err != nil || !single {
		return nil, err
	}
	return value, nil
}

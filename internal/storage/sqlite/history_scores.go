package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// HistoryScores reads one snapshot. Only the latest manual assessment per
// reviewer contributes, even when the cached outcome includes other signals.
// SQLite has no separate decision_erasures table, so erased rows are excluded
// via d.outcome <> ErasedSentinel.
func (l *LiteDB) HistoryScores(ctx context.Context, org uuid.UUID, emit func(storage.HistoryScore) error) error {
	const query = `
 SELECT d.id,d.run_id,d.agent_id,d.valid_to IS NULL,d.decision_type,
        d.outcome,d.reasoning,d.confidence,d.valid_from,coalesce(d.content_hash,''),
        d.metadata, r.metadata, feedback.score
 FROM decisions d
  -- A run can also contain erased or superseded decisions. Count them before filtering.
 LEFT JOIN agent_runs r ON r.id=d.run_id AND r.org_id=d.org_id AND r.agent_id=d.agent_id
    AND d.run_id IN (
      SELECT run_id FROM decisions WHERE org_id=?1 GROUP BY run_id HAVING count(*)=1
    )
 LEFT JOIN (
   SELECT org_id,decision_id,avg(CASE outcome
       WHEN 'correct' THEN 1.0 WHEN 'partially_correct' THEN 0.5 WHEN 'incorrect' THEN 0.0 END) AS score
   FROM (
     SELECT org_id,decision_id,outcome,row_number() OVER
         (PARTITION BY decision_id, assessor_agent_id ORDER BY ` + storage.SQLiteAssessmentOrder + `) AS rn
     FROM decision_assessments a WHERE a.org_id=?1 AND a.source='manual'
   ) WHERE rn=1 GROUP BY org_id,decision_id
 ) feedback ON feedback.org_id=d.org_id AND feedback.decision_id=d.id
 WHERE d.org_id=?1 AND d.outcome<>?2 ORDER BY d.id`
	rows, err := l.db.QueryContext(ctx, query, org.String(), model.ErasedSentinel)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var d model.Decision
		var valid string
		var current bool
		var metadata, run []byte
		var manualNull sql.NullFloat64
		var confidence float64
		if err := rows.Scan(&d.ID, &d.RunID, &d.AgentID, &current, &d.DecisionType, &d.Outcome, &d.Reasoning, &confidence, &valid, &d.ContentHash, &metadata, &run, &manualNull); err != nil {
			return fmt.Errorf("scan local history: %w", err)
		}
		var manual *float32
		if manualNull.Valid {
			v := float32(manualNull.Float64)
			manual = &v
		}
		d.Confidence = float32(confidence)
		d.OrgID = org
		d.ValidFrom = parseTime(valid)
		var runMetadata map[string]any
		metaTrimmed := bytes.TrimSpace(metadata)
		runTrimmed := bytes.TrimSpace(run)
		if d.ValidFrom.IsZero() ||
			(len(metaTrimmed) > 0 && json.Unmarshal(metaTrimmed, &d.Metadata) != nil) ||
			(len(runTrimmed) > 0 && json.Unmarshal(runTrimmed, &runMetadata) != nil) {
			return fmt.Errorf("invalid historical timestamp or metadata for decision %s", d.ID)
		}
		if err := emit(storage.ScoreHistoryDecision(d, current, runMetadata, manual)); err != nil {
			return err
		}
	}
	return rows.Err()
}

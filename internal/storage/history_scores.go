package storage

import (
	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/integrity"
	"github.com/ashita-ai/akashi/internal/model"
)

// HistoryScore keeps three different quantities separate. Only the first
// confidence is covered by the decision hash. No feedback gives a null score.
type HistoryScore struct {
	DecisionID               uuid.UUID               `json:"decision_id"`
	Current                  bool                    `json:"current"`
	StoredConfidence         float32                 `json:"stored_confidence"`
	LegacyReportedConfidence *float32                `json:"legacy_reported_confidence,omitempty"`
	ManualOutcomeScore       *float32                `json:"manual_outcome_score"`
	Integrity                integrity.DecisionCheck `json:"integrity"`
}

// ScoreHistoryDecision evaluates a decision with metadata from its uniquely
// matched run. Keep historical estimates separate from the hashed fields.
func ScoreHistoryDecision(d model.Decision, current bool, runMetadata map[string]any, manual *float32) HistoryScore {
	run := model.AgentRun{OrgID: d.OrgID, ID: d.RunID, AgentID: d.AgentID, Metadata: runMetadata}
	return HistoryScore{
		DecisionID: d.ID, Current: current, StoredConfidence: d.Confidence,
		LegacyReportedConfidence: run.LegacyReportedConfidence(d),
		ManualOutcomeScore:       manual, Integrity: integrity.CheckDecision(d),
	}
}

package storage_test

import (
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/compact"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func TestSQLiteAssessmentEvidence(t *testing.T) {
	db, err := sqlite.New(t.Context(), ":memory:", slog.Default())
	require.NoError(t, err)
	defer db.Close(t.Context())
	require.NoError(t, db.EnsureDefaultOrg(t.Context()))
	checkAssessmentEvidence(t, db, uuid.Nil)
}

// A historical citation could trigger a synthetic "correct" assessment. The audit
// trail should preserve it, while a direct report of failure must still
// prevent a recommendation.
func checkAssessmentEvidence(t *testing.T, db storage.Store, org uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	_, err := db.CreateAgent(ctx, model.Agent{AgentID: "author", Name: "author", OrgID: org, Role: model.RoleAgent})
	require.NoError(t, err)
	_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{OrgID: org, AgentID: "author", Decision: model.Decision{DecisionType: "design", Outcome: "Preload the catalog.", Confidence: 0.7}})
	require.NoError(t, err)
	ids := []uuid.UUID{d.ID}
	for _, src := range []string{model.AssessmentSourceCitation, model.AssessmentSourceConflict} {
		_, err = db.CreateAssessment(ctx, org, model.DecisionAssessment{DecisionID: d.ID, AssessorAgentID: "system:" + src, Outcome: model.AssessmentCorrect, Source: src})
		require.NoError(t, err)
	}
	feedback, err := db.GetDecisionFeedbackBatch(ctx, org, ids)
	require.NoError(t, err)
	assert.Empty(t, feedback)
	_, err = db.CreateAssessment(ctx, org, model.DecisionAssessment{DecisionID: d.ID, AssessorAgentID: "author", Outcome: model.AssessmentIncorrect})
	require.NoError(t, err)
	feedback, err = db.GetDecisionFeedbackBatch(ctx, org, ids)
	require.NoError(t, err)
	direct := feedback[d.ID].AssessmentSummary
	require.NotNil(t, feedback[d.ID].StoredScore)
	assert.InDelta(t, 2.0/3, *feedback[d.ID].StoredScore, 1e-6)
	require.Equal(t, model.AssessmentSummary{Total: 1, Incorrect: 1}, direct)
	d.AssessmentSummary = &direct
	assert.NotContains(t, compact.CheckResult(model.CheckResponse{HasPrecedent: true, Decisions: []model.Decision{d}}, true), "precedent_ref_hint")
	all, err := db.GetAssessmentSummary(ctx, org, d.ID)
	require.NoError(t, err)
	assert.Equal(t, model.AssessmentSummary{Total: 3, Correct: 2, Incorrect: 1}, all)
	hidden, err := db.GetDecisionFeedbackBatch(ctx, uuid.New(), ids)
	require.NoError(t, err)
	assert.Empty(t, hidden)
}

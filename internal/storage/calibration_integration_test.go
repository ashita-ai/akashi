//go:build !lite && integration

package storage_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestPostgresDirectCalibration(t *testing.T) {
	checkDirectCalibration(t, testDB, isolatedTestOrg(t), isolatedTestOrg(t), func(d model.Decision) {
		_, err := testDB.EraseDecision(t.Context(), d.OrgID, d.ID, "test", "operator", nil)
		require.NoError(t, err)
	})
}

func TestPostgresCalibrationIgnoresTombstoneAndForeignAssessment(t *testing.T) {
	ctx := t.Context()
	org, other := isolatedTestOrg(t), isolatedTestOrg(t)
	_, d, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{
		OrgID: org, AgentID: "planner",
		Decision: model.Decision{DecisionType: "architecture", Outcome: "Use a local cache", Confidence: 0.9},
	})
	require.NoError(t, err)
	// The database has independent foreign keys for decision and organization.
	_, err = testDB.Pool().Exec(ctx, `INSERT INTO decision_assessments(decision_id,org_id,assessor_agent_id,outcome)
		VALUES($1,$2,'reviewer','correct')`, d.ID, other)
	require.NoError(t, err)
	cal, err := testDB.GetConfidenceCalibration(ctx, org, nil, nil)
	require.NoError(t, err)
	require.False(t, cal.HasOutcomeData)

	_, err = testDB.CreateAssessment(ctx, org, model.DecisionAssessment{
		DecisionID: d.ID, AssessorAgentID: "reviewer", Outcome: model.AssessmentCorrect,
	})
	require.NoError(t, err)
	// Simulate a legacy tombstone with the original outcome still present.
	_, err = testDB.Pool().Exec(ctx, `INSERT INTO decision_erasures(decision_id,org_id,erased_by,original_hash,erased_hash)
		VALUES($1,$2,'operator','old','erased')`, d.ID, org)
	require.NoError(t, err)
	_, err = testDB.CreateAssessment(ctx, org, model.DecisionAssessment{
		DecisionID: d.ID, AssessorAgentID: "reviewer", Outcome: model.AssessmentIncorrect,
	})
	require.ErrorIs(t, err, storage.ErrNotFound)
	cal, err = testDB.GetConfidenceCalibration(ctx, org, nil, nil)
	require.NoError(t, err)
	require.False(t, cal.HasOutcomeData)
}

func TestHistoryScores(t *testing.T) {
	ctx, org := t.Context(), isolatedTestOrg(t)
	add := func(tenant uuid.UUID, ref *uuid.UUID) model.Decision {
		_, d, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{OrgID: tenant, AgentID: "writer",
			Metadata: map[string]any{"original_confidence": .9, "confidence_adjustment_reasons": []string{"confidence >= 0.8 with no evidence: reduced by 0.15"}},
			Decision: model.Decision{DecisionType: "design", Outcome: "Use versioned keys", Confidence: .75, SupersedesID: ref},
		})
		require.NoError(t, err)
		return d
	}
	first := add(org, nil)
	assess := func(source string, outcome model.AssessmentOutcome) {
		_, err := testDB.CreateAssessment(ctx, org, model.DecisionAssessment{DecisionID: first.ID, AssessorAgentID: "reviewer", Source: source, Outcome: outcome})
		require.NoError(t, err)
	}
	assess(model.AssessmentSourceManual, model.AssessmentCorrect)
	assess(model.AssessmentSourceManual, model.AssessmentIncorrect)
	assess(model.AssessmentSourceCitation, model.AssessmentCorrect)
	second := add(org, &first.ID)
	add(isolatedTestOrg(t), nil)
	erased, err := testDB.CreateDecision(ctx, model.Decision{RunID: first.RunID, AgentID: first.AgentID, OrgID: org, DecisionType: "design", Outcome: "Later erased", Confidence: .75})
	require.NoError(t, err)
	_, err = testDB.EraseDecision(ctx, org, erased.ID, "test", "operator", nil)
	require.NoError(t, err)
	conn, err := testDB.Pool().Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	items := map[uuid.UUID]storage.HistoryScore{}
	err = storage.HistoryScores(ctx, conn.Conn(), org, func(s storage.HistoryScore) error {
		items[s.DecisionID] = s
		return nil
	})
	require.NoError(t, err)
	require.Len(t, items, 2)
	before, after := items[first.ID], items[second.ID]
	assert.False(t, before.Current)
	assert.Nil(t, before.LegacyReportedConfidence)
	assert.True(t, after.Current)
	require.NotNil(t, before.ManualOutcomeScore)
	assert.Zero(t, *before.ManualOutcomeScore)
	assert.Nil(t, after.ManualOutcomeScore)
	require.NotNil(t, after.LegacyReportedConfidence)
	assert.InDelta(t, .9, *after.LegacyReportedConfidence, 1e-6)
	assert.Equal(t, float32(.75), after.StoredConfidence)
	assert.Equal(t, "verified", after.Integrity.Status)
	assert.Equal(t, second.ContentHash, after.Integrity.ContentHash)
	for _, d := range []model.Decision{first, second} {
		run, err := testDB.GetRun(ctx, org, d.RunID)
		require.NoError(t, err)
		require.NotNil(t, run.LegacyReportedConfidence(d))
		value, err := testDB.LegacyReportedConfidence(ctx, run, d)
		require.NoError(t, err)
		assert.Equal(t, items[d.ID].LegacyReportedConfidence, value)
	}
}

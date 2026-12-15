//go:build !lite && integration

package storage_test

import (
	"testing"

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

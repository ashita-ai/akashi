//go:build !lite && integration

package storage_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestPostgresAssessmentScore(t *testing.T) {
	checkAssessmentScore(t, testDB, testDB, isolatedTestOrg(t))
}

func TestPostgresAssessmentScoreClockSkew(t *testing.T) {
	ctx := t.Context()
	org := isolatedTestOrg(t)
	_, d, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{
		OrgID: org, AgentID: "planner",
		Decision: model.Decision{DecisionType: "design", Outcome: "Batch writes", Confidence: 0.7},
	})
	require.NoError(t, err)
	// Simulate a transaction starting before a different writer commits.
	var prior time.Time
	err = testDB.Pool().QueryRow(ctx, `INSERT INTO decision_assessments(decision_id, org_id, assessor_agent_id, outcome, created_at)
		VALUES ($1, $2, 'reviewer', 'correct', clock_timestamp() + interval '1 minute') RETURNING created_at`,
		d.ID, org).Scan(&prior)
	require.NoError(t, err)
	revision, err := testDB.CreateAssessment(ctx, org, model.DecisionAssessment{
		DecisionID: d.ID, AssessorAgentID: "reviewer", Outcome: model.AssessmentIncorrect,
	})
	require.NoError(t, err)
	require.True(t, revision.CreatedAt.After(prior))
	got, err := testDB.GetDecision(ctx, org, d.ID, storage.GetDecisionOpts{})
	require.NoError(t, err)
	require.NotNil(t, got.OutcomeScore)
	require.Zero(t, *got.OutcomeScore)
}

func TestPostgresPendingAssessmentsSkipErased(t *testing.T) {
	checkPendingAssessmentsSkipErased(t, testDB, isolatedTestOrg(t), func(d model.Decision) {
		_, err := testDB.Pool().Exec(t.Context(), `INSERT INTO decision_erasures(decision_id, org_id, erased_by, original_hash, erased_hash)
			VALUES ($1, $2, 'operator', 'old', 'erased')`, d.ID, d.OrgID)
		require.NoError(t, err)
	})
}

// Either erasure marker alone should hide a note that might quote the decision.
func TestPostgresAssessmentNotesAfterLegacyErasure(t *testing.T) {
	ctx := t.Context()
	org := isolatedTestOrg(t)
	for _, outcome := range []string{"Cache invoices", model.ErasedSentinel} {
		_, d, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: org, AgentID: "planner",
			Decision: model.Decision{DecisionType: "design", Outcome: outcome, Confidence: 0.7},
		})
		require.NoError(t, err)
		// Seed the historical review directly. New reviews on erased
		// decisions are rejected by CreateAssessment.
		_, err = testDB.Pool().Exec(ctx, `INSERT INTO decision_assessments(decision_id, org_id, assessor_agent_id, outcome, notes)
			VALUES ($1, $2, 'reviewer', 'incorrect', 'Cache invoices')`, d.ID, org)
		require.NoError(t, err)
		if outcome != model.ErasedSentinel {
			_, err = testDB.Pool().Exec(ctx, `INSERT INTO decision_erasures(decision_id, org_id, erased_by, original_hash, erased_hash)
				VALUES ($1, $2, 'operator', 'old', 'erased')`, d.ID, org)
			require.NoError(t, err)
		}
		history, err := testDB.ListAssessments(ctx, org, d.ID)
		require.NoError(t, err)
		require.Len(t, history, 1)
		require.Nil(t, history[0].Notes)
		require.Equal(t, model.AssessmentIncorrect, history[0].Outcome)
	}
}

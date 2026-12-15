//go:build !lite && integration

package storage_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestCitationsAfterReview(t *testing.T) {
	ctx, org := t.Context(), isolatedTestOrg(t)
	trace := func(agent string, ref *uuid.UUID) uuid.UUID {
		t.Helper()
		_, d, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: org, AgentID: agent,
			Decision: model.Decision{DecisionType: "policy", Outcome: "Policy from " + agent, Confidence: 0.8, PrecedentRef: ref},
		})
		require.NoError(t, err)
		return d.ID
	}
	a, b, c := trace("a", nil), trace("b", nil), trace("c", nil)
	trace("before", &a)
	rule := func(winner, loser uuid.UUID) uuid.UUID {
		t.Helper()
		id, err := testDB.InsertScoredConflict(ctx, model.DecisionConflict{
			OrgID: org, DecisionAID: winner, DecisionBID: loser,
			ConflictKind: model.ConflictKindCrossAgent, ScoringMethod: "text",
			AgentA: "reviewer-a", AgentB: "reviewer-b", DecisionTypeA: "policy", DecisionTypeB: "policy",
			OutcomeA: "Policy A", OutcomeB: "Policy B",
		})
		require.NoError(t, err)
		_, err = testDB.Pool().Exec(ctx, `UPDATE scored_conflicts SET status='resolved',winning_decision_id=$3,resolved_at=now() WHERE org_id=$1 AND id=$2`, org, id, winner)
		require.NoError(t, err)
		return id
	}
	ab := rule(a, b)
	rule(a, c)
	// Two wins by A still count only once for each later citation.
	trace("a", &a)
	citing := trace("reader", &a)
	trace("reader", &b)
	check := func(want storage.ReviewedCitations) {
		t.Helper()
		got, err := testDB.GetOutcomeSignalsSummary(ctx, org, nil, nil)
		require.NoError(t, err)
		require.Equal(t, want, got.ReviewedCitations)
	}
	check(storage.ReviewedCitations{Selected: 2, Overridden: 1, OtherAgent: 2, DistinctTargets: 2})
	// B's new win changes the interpretation of future citations only.
	rule(b, c)
	start := time.Date(2022, 3, 1, 0, 0, 0, 0, time.UTC)
	_, _, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{
		OrgID: org, AgentID: "reader",
		Decision: model.Decision{DecisionType: "policy", Outcome: "Follow the earlier rule", Confidence: 0.9, PrecedentRef: &b, ValidFrom: start},
	})
	require.NoError(t, err)
	check(storage.ReviewedCitations{Selected: 2, Overridden: 1, Mixed: 1, OtherAgent: 3, DistinctTargets: 2})

	// Use transaction time for ordering, effective time for report filtering.
	end := start.Add(time.Hour)
	report, err := testDB.GetOutcomeSignalsSummary(ctx, org, &start, &end)
	require.NoError(t, err)
	require.Equal(t, storage.ReviewedCitations{Mixed: 1, OtherAgent: 1, DistinctTargets: 1}, report.ReviewedCitations)
	report, err = testDB.GetOutcomeSignalsSummary(ctx, org, nil, &start)
	require.NoError(t, err)
	require.Zero(t, report.ReviewedCitations)
	_, err = testDB.Pool().Exec(ctx, `UPDATE scored_conflicts SET status='false_positive' WHERE org_id=$1 AND id=$2`, org, ab)
	require.NoError(t, err)
	want := storage.ReviewedCitations{Selected: 3, OtherAgent: 2, DistinctTargets: 2}
	assess := func(id uuid.UUID, assessor, source string, verdict model.AssessmentOutcome) {
		t.Helper()
		_, err := testDB.CreateAssessment(ctx, org, model.DecisionAssessment{
			DecisionID: id, AssessorAgentID: assessor, Source: source, Outcome: verdict,
		})
		require.NoError(t, err)
	}
	// Feedback about the original decision and automatic assessments
	// say nothing about the outcome of the decision that cited it.
	assess(a, "editor", model.AssessmentSourceManual, model.AssessmentCorrect)
	assess(citing, "auto", model.AssessmentSourceCitation, model.AssessmentCorrect)
	check(want)
	assess(citing, "observer", model.AssessmentSourceManual, model.AssessmentCorrect)
	want.Assessed, want.MajorityCorrect = 1, 1
	check(want)
	assess(citing, "editor", model.AssessmentSourceManual, model.AssessmentPartiallyCorrect)
	want.MajorityCorrect = 0
	check(want)
	assess(citing, "editor", model.AssessmentSourceManual, model.AssessmentCorrect)
	want.MajorityCorrect = 1
	check(want)
	assess(citing, "observer", model.AssessmentSourceManual, model.AssessmentIncorrect)
	want.MajorityCorrect = 0
	check(want)
	// An erasure of either member removes that review from the evidence.
	_, err = testDB.Pool().Exec(ctx, `INSERT INTO decision_erasures (org_id,decision_id,erased_by,original_hash,erased_hash)
 VALUES ($1,$2,'admin','prior','removed')`, org, c)
	require.NoError(t, err)
	check(storage.ReviewedCitations{})
}

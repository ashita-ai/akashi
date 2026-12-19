//go:build !lite && integration

package storage_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestRestoredDecisionSupersessionVelocity(t *testing.T) {
	ctx, org := t.Context(), isolatedTestOrg(t)
	base := time.Now().UTC().Truncate(time.Second).Add(-2 * time.Hour)
	trace := func(owner, outcome string) uuid.UUID {
		t.Helper()
		_, d, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{OrgID: org, AgentID: owner,
			Decision: model.Decision{DecisionType: "policy", Outcome: outcome, Confidence: .9, ValidFrom: base}})
		require.NoError(t, err)
		return d.ID
	}
	a, b := trace("first", "Use a queue"), trace("second", "Use a stream")
	until := base.Add(time.Minute)
	checkHealth := func(revised int) {
		t.Helper()
		// Scope to the original decisions. The successor is recorded outside this window.
		summary, err := testDB.GetOutcomeSignalsSummary(ctx, org, &base, &until)
		require.NoError(t, err)
		assert.Equal(t, 2-revised, summary.NeverSuperseded)
		assert.Equal(t, revised, summary.RevisedWithin48h)
		high, err := testDB.GetHighConfOutcomeSignals(ctx, org, &base, &until)
		require.NoError(t, err)
		assert.Equal(t, revised, high.RevisedWithin48h)
		cal, err := testDB.GetConfidenceCalibration(ctx, org, &base, &until)
		require.NoError(t, err)
		require.Len(t, cal.Tiers, 1)
		assert.Equal(t, 50*float64(revised), cal.Tiers[0].RevisionRate)
		require.Len(t, cal.ByAgent, 2)
		for _, agent := range cal.ByAgent {
			expected := 0.0
			if revised == 2 || (revised == 1 && agent.AgentID == "first") {
				expected = 100
			}
			assert.Equal(t, expected, agent.RevisionRate)
		}
	}
	_, err := testDB.InsertSupersedesSuggestion(ctx, storage.SupersedesSuggestionInsert{
		OrgID: org, SupersedingID: b, SupersededID: a, SuggestedBy: "detector:llm_supersession",
	})
	require.NoError(t, err)
	checkHealth(0)
	pending, err := testDB.GetDecisionOutcomeSignals(ctx, a, org)
	require.NoError(t, err)
	assert.Nil(t, pending.SupersessionVelocityHours)
	id, err := testDB.InsertScoredConflict(ctx, model.DecisionConflict{
		OrgID: org, ConflictKind: model.ConflictKindCrossAgent,
		DecisionAID: a, DecisionBID: b, AgentA: "first", AgentB: "second",
		DecisionTypeA: "policy", DecisionTypeB: "policy", OutcomeA: "Use a queue", OutcomeB: "Use a stream",
	})
	require.NoError(t, err)
	review := &storage.ResolutionReview{ID: uuid.New(), Replace: true}
	preview, err := testDB.PreviewResolution(ctx, org, id, nil, review)
	require.NoError(t, err)
	review.Token = preview.Token
	audit := storage.MutationAuditEntry{OrgID: org, ActorAgentID: "reviewer", ActorRole: "admin", Operation: "adjudicate_conflict", ResourceType: "conflict", ResourceID: id.String()}
	_, _, err = testDB.CreateTraceAndAdjudicateConflictTx(ctx, storage.CreateTraceParams{
		OrgID: org, AgentID: "reviewer", Decision: model.Decision{DecisionType: "policy", Outcome: "Adopt a durable queue", Confidence: .8, ValidFrom: base.Add(time.Hour)},
	}, storage.AdjudicateConflictInTraceParams{
		ConflictID: id, ResolvedBy: "reviewer", Review: review, Audit: audit,
		SupersedesIDs: []uuid.UUID{a, b}, Relationship: "reconciles",
	})
	require.NoError(t, err)
	checkHealth(2)
	both, err := testDB.GetDecisionOutcomeSignalsBatch(ctx, []uuid.UUID{a, b}, org, map[string]bool{"reviewer": true})
	require.NoError(t, err)
	restricted, err := testDB.GetDecisionOutcomeSignalsBatch(ctx, []uuid.UUID{a, b}, org, map[string]bool{"first": true, "second": true})
	require.NoError(t, err)
	for _, id := range []uuid.UUID{a, b} {
		before, err := testDB.GetDecisionOutcomeSignals(ctx, id, org)
		require.NoError(t, err)
		require.NotNil(t, before.SupersessionVelocityHours)
		assert.Equal(t, 1.0, *before.SupersessionVelocityHours)
		assert.Equal(t, before.SupersessionVelocityHours, both[id].SupersessionVelocityHours)
		assert.Nil(t, restricted[id].SupersessionVelocityHours)
	}
	audit.Operation = "undo_review"
	_, err = testDB.UndoReview(ctx, org, review.ID, "reviewer", nil, audit)
	require.NoError(t, err)
	checkHealth(0)
	after, err := testDB.GetDecisionOutcomeSignals(ctx, a, org)
	require.NoError(t, err)
	assert.Nil(t, after.SupersessionVelocityHours)
	for _, granted := range []map[string]bool{nil, {"reviewer": true}} {
		batch, err := testDB.GetDecisionOutcomeSignalsBatch(ctx, []uuid.UUID{a, b}, org, granted)
		require.NoError(t, err)
		assert.Nil(t, batch[a].SupersessionVelocityHours)
		assert.Nil(t, batch[b].SupersessionVelocityHours)
	}

	// A real revision made later must still count, even if it too is
	// superseded. Only the undone synthesis should be ignored.
	revise := func(id uuid.UUID) uuid.UUID {
		t.Helper()
		_, d, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: org, AgentID: "first",
			Decision: model.Decision{DecisionType: "policy", Outcome: "Revised queue policy", Confidence: .8, SupersedesID: &id},
		})
		require.NoError(t, err)
		return d.ID
	}
	first := revise(a)
	last := revise(first)
	checkHealth(1)
	// Ending A's validity a second time must not resurrect the undone
	// reconciliation in the digest. Include both real revisions.
	now := time.Now().UTC()
	day, err := testDB.ListChanges(ctx, org, now.Add(-time.Hour), now.Add(time.Hour), "", nil)
	require.NoError(t, err)
	var successors []uuid.UUID
	for _, change := range day.Changes {
		if change.Kind == "reconciles" || change.Kind == "supersedes" {
			successors = append(successors, change.Decision.ID)
		}
	}
	assert.ElementsMatch(t, []uuid.UUID{first, last}, successors)

	batch, err := testDB.GetDecisionOutcomeSignalsBatch(ctx, []uuid.UUID{a}, org, map[string]bool{"first": true})
	require.NoError(t, err)
	require.NotNil(t, batch[a].SupersessionVelocityHours)
	visible, err := testDB.GetDecisionOutcomeSignals(ctx, a, org)
	require.NoError(t, err)
	assert.Equal(t, batch[a].SupersessionVelocityHours, visible.SupersessionVelocityHours)
	hidden, err := testDB.GetDecisionOutcomeSignalsBatch(ctx, []uuid.UUID{a}, org, map[string]bool{"reviewer": true})
	require.NoError(t, err)
	assert.Nil(t, hidden[a].SupersessionVelocityHours)
}

func TestPostgresRevisionTimeBounds(t *testing.T) {
	ctx, org := t.Context(), isolatedTestOrg(t)
	checkRevisionTimeBounds(t, testDB, org)
	high, err := testDB.GetHighConfOutcomeSignals(ctx, org, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, high.RevisedWithin48h)
	cal, err := testDB.GetConfidenceCalibration(ctx, org, nil, nil)
	require.NoError(t, err)
	require.Len(t, cal.Tiers, 1)
	assert.Equal(t, 25.0, cal.Tiers[0].RevisionRate)
	require.Len(t, cal.ByAgent, 1)
	assert.Equal(t, 25.0, cal.ByAgent[0].RevisionRate)
}

func TestPostgresCitationCoverage(t *testing.T) {
	checkCitationCoverage(t, testDB, isolatedTestOrg(t))
}

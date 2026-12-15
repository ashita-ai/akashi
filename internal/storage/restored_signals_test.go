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

func TestRestoredDecisionSupersessionVelocity(t *testing.T) {
	ctx, org := t.Context(), isolatedTestOrg(t)
	trace := func(owner, outcome string) uuid.UUID {
		t.Helper()
		_, d, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{OrgID: org, AgentID: owner,
			Decision: model.Decision{DecisionType: "policy", Outcome: outcome, Confidence: .8}})
		require.NoError(t, err)
		return d.ID
	}
	a, b := trace("first", "Use a queue"), trace("second", "Use a stream")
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
		OrgID: org, AgentID: "reviewer", Decision: model.Decision{DecisionType: "policy", Outcome: "Adopt a durable queue", Confidence: .9},
	}, storage.AdjudicateConflictInTraceParams{
		ConflictID: id, ResolvedBy: "reviewer", Review: review, Audit: audit,
		SupersedesIDs: []uuid.UUID{a, b}, Relationship: "reconciles",
	})
	require.NoError(t, err)
	before, err := testDB.GetDecisionOutcomeSignals(ctx, a, org)
	require.NoError(t, err)
	require.NotNil(t, before.SupersessionVelocityHours)
	audit.Operation = "undo_review"
	_, err = testDB.UndoReview(ctx, org, review.ID, "reviewer", nil, audit)
	require.NoError(t, err)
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
	revise(revise(a))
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

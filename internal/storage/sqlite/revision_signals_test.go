package sqlite_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestReconciliationSignals(t *testing.T) {
	db, ctx, org := newTestDB(t), t.Context(), uuid.Nil
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	base := time.Date(2026, 5, 2, 8, 0, 0, 0, time.UTC)
	trace := func(agent string, at time.Time) storage.CreateTraceParams {
		return storage.CreateTraceParams{OrgID: org, AgentID: agent, Decision: model.Decision{
			DecisionType: "policy", Outcome: "rule from " + agent, Confidence: .95, ValidFrom: at,
		}}
	}
	_, a, err := db.CreateTraceTx(ctx, trace("agent-a", base))
	require.NoError(t, err)
	_, b, err := db.CreateTraceTx(ctx, trace("agent-b", base.Add(time.Hour)))
	require.NoError(t, err)
	ids := []uuid.UUID{a.ID, b.ID}
	mustInsertSuggestion(t, db, ctx, storage.SupersedesSuggestionInsert{
		OrgID: org, SupersedingID: b.ID, SupersededID: a.ID, SuggestedBy: "detector:llm_supersession",
	})
	pending, err := db.GetDecisionOutcomeSignalsBatch(ctx, ids, org, nil)
	require.NoError(t, err)
	assert.Nil(t, pending[a.ID].SupersessionVelocityHours)
	conflict := insertConflict(t, db, org, a.ID, b.ID, nil)
	_, _, err = db.CreateTraceAndAdjudicateConflictTx(ctx, trace("reviewer", base.Add(3*time.Hour)), storage.AdjudicateConflictInTraceParams{
		ConflictID: conflict, ResolvedBy: "reviewer", SupersedesIDs: ids, Relationship: "reconciles",
		Audit: storage.MutationAuditEntry{OrgID: org, ActorAgentID: "reviewer", ActorRole: "admin", Operation: "adjudicate", ResourceType: "conflict"},
	})
	require.NoError(t, err)
	for _, grants := range []map[string]bool{nil, {"reviewer": true}, {"agent-a": true, "agent-b": true}} {
		signals, err := db.GetDecisionOutcomeSignalsBatch(ctx, ids, org, grants)
		require.NoError(t, err)
		for i, id := range ids {
			hours := signals[id].SupersessionVelocityHours
			if grants != nil && !grants["reviewer"] {
				assert.Nil(t, hours)
				continue
			}
			require.NotNil(t, hours)
			assert.InDelta(t, float64(3-i), *hours, 1e-6)
		}
	}
	until := base.Add(2 * time.Hour)
	summary, err := db.GetOutcomeSignalsSummary(ctx, org, &base, &until)
	require.NoError(t, err)
	assert.Zero(t, summary.NeverSuperseded)
	assert.Equal(t, 2, summary.RevisedWithin48h)
	high, err := db.GetHighConfOutcomeSignals(ctx, org, &base, &until)
	require.NoError(t, err)
	assert.Equal(t, 2, high.RevisedWithin48h)
	cal, err := db.GetConfidenceCalibration(ctx, org, &base, &until)
	require.NoError(t, err)
	require.Len(t, cal.Tiers, 1)
	assert.Equal(t, 100.0, cal.Tiers[0].RevisionRate)
	require.Len(t, cal.ByAgent, 2)
	for _, agent := range cal.ByAgent {
		assert.Equal(t, 100.0, agent.RevisionRate)
	}
}

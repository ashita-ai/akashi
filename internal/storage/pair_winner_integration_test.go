//go:build integration && !lite

package storage_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
)

func TestPairWinnerPostgres(t *testing.T) {
	ctx, org := t.Context(), isolatedTestOrg(t)
	a, b, c := winnerInputs(t, testDB, org)
	id, err := testDB.InsertScoredConflict(ctx, model.DecisionConflict{
		OrgID: org, DecisionAID: a, DecisionBID: b, AgentA: "alpha", AgentB: "beta", ConflictKind: model.ConflictKindCrossAgent,
		DecisionTypeA: "policy", DecisionTypeB: "policy", ScoringMethod: "text",
	})
	require.NoError(t, err)
	checkPairWinner(t, testDB, org, id, a, b, c, func(t *testing.T, tc pairWinnerCase) {
		t.Helper()
		_, err := testDB.Pool().Exec(ctx, `UPDATE scored_conflicts
			SET status=$3, winning_decision_id=$4, resolved_at='2026-01-01 00:00:00+00'
			WHERE org_id=$1 AND id=$2`, org, id, tc.status, tc.recorded)
		require.NoError(t, err)
		high, err := testDB.GetHighConfOutcomeSignals(ctx, org, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, tc.fate.Won+tc.fate.Lost, high.ConflictsLost)
		single, err := testDB.GetDecisionOutcomeSignals(ctx, a, org)
		require.NoError(t, err)
		assert.Equal(t, tc.fate, single.ConflictFate)
		prior, err := testDB.GetConflictResolution(ctx, id, org)
		require.NoError(t, err)
		if tc.winner == nil {
			assert.Nil(t, prior)
		} else {
			require.NotNil(t, prior)
			assert.Equal(t, *tc.winner, prior.WinningDecisionID)
		}
	})
	// An unrelated winner with a matching embedding must not establish a precedent.
	first, second, _ := winnerInputs(t, testDB, org)
	old, other := makeEmbeddingAtDim(3, 1), makeEmbeddingAtDim(4, 1)
	for _, member := range []uuid.UUID{a, b} {
		require.NoError(t, testDB.BackfillOutcomeEmbedding(ctx, member, org, old))
	}
	require.NoError(t, testDB.BackfillOutcomeEmbedding(ctx, c, org, other))
	_, err = testDB.Pool().Exec(ctx, `UPDATE scored_conflicts SET status='resolved', winning_decision_id=$3 WHERE org_id=$1 AND id=$2`, org, id, c)
	require.NoError(t, err)
	match, err := testDB.FindReopenedResolution(ctx, org, first, second, old, other, 0.9)
	require.NoError(t, err)
	assert.Nil(t, match)
}

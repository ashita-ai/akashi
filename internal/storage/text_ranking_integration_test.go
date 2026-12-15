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

func TestPostgresTextRanking(t *testing.T) {
	org, other := isolatedTestOrg(t), isolatedTestOrg(t)
	// A substring of a single token misses websearch_to_tsquery and matches ILIKE.
	checkTextRanking(t, testDB, org, other, "ardsti", func(id uuid.UUID) {
		_, err := testDB.Pool().Exec(t.Context(), `INSERT INTO decision_assessments
			(decision_id, org_id, assessor_agent_id, outcome) VALUES ($1, $2, 'foreign', 'incorrect')`,
			id, other)
		require.NoError(t, err)
	})
}

func TestPostgresTextRankingFutureDecision(t *testing.T) {
	ctx := t.Context()
	org := isolatedTestOrg(t)
	for _, days := range []int{0, 100} {
		_, _, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: org, AgentID: "planner",
			Decision: model.Decision{DecisionType: "design", Confidence: 0.7,
				Outcome: "Invoice yardstick", ValidFrom: time.Now().UTC().AddDate(0, 0, days)},
		})
		require.NoError(t, err)
	}
	for _, query := range []string{"yardstick", "ardsti"} {
		got, err := testDB.SearchDecisionsByText(ctx, org, query, model.QueryFilters{}, 2)
		require.NoError(t, err)
		require.Len(t, got, 2)
		assert.Positive(t, got[0].SimilarityScore)
		assert.InDelta(t, got[0].SimilarityScore, got[1].SimilarityScore, 0.0001)
	}
}

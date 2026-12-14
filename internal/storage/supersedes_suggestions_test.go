//go:build !lite && integration

package storage_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestConfirmSupersedesSuggestion_RequiresTwoCurrentDecisions(t *testing.T) {
	ctx := context.Background()
	org := uuid.Nil
	for _, stale := range []string{"successor", "predecessor"} {
		t.Run(stale, func(t *testing.T) {
			trace := func(outcome string) uuid.UUID {
				_, d, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{
					AgentID: "stale-" + uuid.NewString()[:8], OrgID: org,
					Decision: model.Decision{DecisionType: "implementation", Outcome: outcome, Confidence: 0.9},
				})
				require.NoError(t, err)
				return d.ID
			}
			old, next := trace("old"), trace("next")
			_, err := testDB.InsertSupersedesSuggestion(ctx, storage.SupersedesSuggestionInsert{
				OrgID: org, SupersedingID: next, SupersededID: old, SuggestedBy: "detector:llm_supersession",
			})
			require.NoError(t, err)
			retire, active := next, old
			if stale == "predecessor" {
				retire, active = old, next
			}
			require.NoError(t, testDB.RetractDecision(ctx, org, retire, "withdrawn", "reviewer", nil))
			require.ErrorIs(t, testDB.ConfirmSupersedesSuggestion(ctx, org, next, old), storage.ErrNotFound)
			d, err := testDB.GetDecisionForScoring(ctx, active, org)
			require.NoError(t, err)
			assert.Nil(t, d.SupersedesID)
			require.NoError(t, testDB.DismissSupersedesSuggestion(ctx, org, next, old))
		})
	}
}

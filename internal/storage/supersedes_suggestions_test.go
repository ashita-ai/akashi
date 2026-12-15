//go:build !lite && integration

package storage_test

import (
	"context"
	"sync"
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

func TestSupersedesSuggestionCannotRetireLiveDecisionAfterErasure(t *testing.T) {
	ctx := t.Context()
	pair := createScoringPair(t)
	input := storage.SupersedesSuggestionInsert{OrgID: pair.OrgID, SupersedingID: pair.SourceID, SupersededID: pair.CandidateID, SuggestedBy: "detector:llm_supersession"}
	_, err := testDB.InsertSupersedesSuggestion(ctx, input)
	require.NoError(t, err)
	older := []uuid.UUID{pair.CandidateID}
	outgoing, err := testDB.ListSupersedesSuggestionsForDecisions(ctx, pair.OrgID, older)
	require.NoError(t, err)
	require.Empty(t, outgoing)
	incoming, err := testDB.ListSupersedesSuggestionsForCheck(ctx, pair.OrgID, older)
	require.NoError(t, err)
	require.Len(t, incoming, 1)
	require.Equal(t, pair.SourceID, incoming[0].SupersedingID)
	both, err := testDB.ListSupersedesSuggestionsForCheck(ctx, pair.OrgID, []uuid.UUID{pair.SourceID, pair.CandidateID})
	require.NoError(t, err)
	require.Equal(t, incoming, both)
	otherOrg, err := testDB.ListSupersedesSuggestionsForCheck(ctx, uuid.New(), older)
	require.NoError(t, err)
	require.Empty(t, otherOrg)

	_, err = testDB.EraseDecision(ctx, pair.OrgID, pair.SourceID, "test", "admin", nil)
	require.NoError(t, err)
	got, err := testDB.ListSupersedesSuggestionsForDecisions(ctx, pair.OrgID, []uuid.UUID{pair.SourceID})
	require.NoError(t, err)
	require.Empty(t, got)
	got, err = testDB.ListSupersedesSuggestionsForCheck(ctx, pair.OrgID, older)
	require.NoError(t, err)
	require.Empty(t, got)
	require.ErrorIs(t, testDB.ConfirmSupersedesSuggestion(ctx, pair.OrgID, pair.SourceID, pair.CandidateID), storage.ErrNotFound)
	_, err = testDB.GetDecisionForScoring(ctx, pair.CandidateID, pair.OrgID)
	require.NoError(t, err, "the other original must remain active")
}

func TestSupersedesSuggestionConcurrentOpposites(t *testing.T) {
	ctx := t.Context()
	pair := createScoringPair(t)
	const workers = 8
	var wg sync.WaitGroup
	ready := make(chan struct{})
	var inverses [workers]bool
	var errs [workers]error
	for i := range workers {
		wg.Go(func() {
			<-ready
			a, b := pair.SourceID, pair.CandidateID
			if i%2 == 0 {
				a, b = b, a
			}
			inverses[i], errs[i] = testDB.InsertSupersedesSuggestion(ctx, storage.SupersedesSuggestionInsert{
				OrgID: pair.OrgID, SupersedingID: a, SupersededID: b, SuggestedBy: "detector:llm_supersession",
			})
		})
	}
	close(ready)
	wg.Wait()
	for i := range workers {
		require.NoError(t, errs[i])
		if i%2 == 0 {
			require.Equal(t, inverses[0], inverses[i])
		} else {
			require.NotEqual(t, inverses[0], inverses[i])
		}
	}
	got, err := testDB.ListSupersedesSuggestionsForDecisions(ctx, pair.OrgID, []uuid.UUID{pair.SourceID, pair.CandidateID})
	require.NoError(t, err)
	require.Len(t, got, 1)
}

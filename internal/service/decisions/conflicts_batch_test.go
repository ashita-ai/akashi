//go:build !lite

package decisions

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

type batchConflictCheckStore struct {
	checkStore
	batchByDecision map[uuid.UUID][]model.DecisionConflict
	batchCalls      atomic.Int32
	listCalls       atomic.Int32
}

func (m *batchConflictCheckStore) ListConflicts(ctx context.Context, orgID uuid.UUID, filters storage.ConflictFilters, limit, offset int) ([]model.DecisionConflict, error) {
	m.listCalls.Add(1)
	res, err := m.checkStore.ListConflicts(ctx, orgID, filters, limit, offset)
	if err != nil {
		return nil, err
	}
	if filters.DecisionID != nil {
		var filtered []model.DecisionConflict
		for _, c := range res {
			if c.DecisionAID == *filters.DecisionID || c.DecisionBID == *filters.DecisionID {
				filtered = append(filtered, c)
			}
		}
		res = filtered
	}
	return res, nil
}

func (m *batchConflictCheckStore) ListConflictsByDecisionIDs(_ context.Context, _ uuid.UUID, decisionIDs []uuid.UUID, _ int) (storage.BatchConflictsResult, error) {
	m.batchCalls.Add(1)
	if m.conflictsErr != nil {
		return storage.BatchConflictsResult{}, m.conflictsErr
	}
	out := make(map[uuid.UUID][]model.DecisionConflict, len(decisionIDs))
	for _, id := range decisionIDs {
		if cs, ok := m.batchByDecision[id]; ok {
			out[id] = cs
		}
	}
	return storage.BatchConflictsResult{ByDecision: out}, nil
}

func TestCheck_QueryScopedConflicts_BatchLister(t *testing.T) {
	t.Parallel()
	matchedID := uuid.New()
	otherID := uuid.New()
	unrelatedA := uuid.New()
	unrelatedB := uuid.New()

	proj := "akashi"
	relevantConflict := model.DecisionConflict{
		ID:            uuid.New(),
		DecisionAID:   matchedID,
		DecisionBID:   otherID,
		Status:        "open",
		DecisionType:  "architecture",
		DecisionTypeA: "architecture",
		ProjectA:      &proj,
		DetectedAt:    time.Now(),
	}
	resolvedConflict := model.DecisionConflict{
		ID:            uuid.New(),
		DecisionAID:   matchedID,
		DecisionBID:   otherID,
		Status:        "resolved",
		DecisionType:  "architecture",
		DecisionTypeA: "architecture",
		ProjectA:      &proj,
		DetectedAt:    time.Now(),
	}
	unrelatedConflict := model.DecisionConflict{
		ID:            uuid.New(),
		DecisionAID:   unrelatedA,
		DecisionBID:   unrelatedB,
		Status:        "open",
		DecisionType:  "architecture",
		DecisionTypeA: "architecture",
		ProjectA:      &proj,
		DetectedAt:    time.Now(),
	}

	ms := &batchConflictCheckStore{
		checkStore: checkStore{
			searchResults: []model.SearchResult{
				{Decision: model.Decision{ID: matchedID, Outcome: "use Redis"}, SimilarityScore: 0.9},
			},
			conflicts: []model.DecisionConflict{relevantConflict, unrelatedConflict},
		},
		batchByDecision: map[uuid.UUID][]model.DecisionConflict{
			matchedID:  {relevantConflict, resolvedConflict},
			unrelatedA: {unrelatedConflict},
		},
	}

	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)
	resp, err := svc.Check(context.Background(), uuid.Nil, CheckInput{
		Query:   "caching strategy",
		Project: proj,
		Limit:   5,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(1), ms.batchCalls.Load(), "should use batch conflict lookup when supported")
	assert.Equal(t, int32(0), ms.listCalls.Load(), "should not fall back to project-wide ListConflicts")
	require.Len(t, resp.Conflicts, 1)
	assert.Equal(t, relevantConflict.ID, resp.Conflicts[0].ID)
}

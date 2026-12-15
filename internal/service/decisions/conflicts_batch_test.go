package decisions

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

type batchConflictCheckStore struct {
	checkStore
	listCalls int
	filters   storage.ConflictFilters
	limit     int
}

func (m *batchConflictCheckStore) ListConflicts(ctx context.Context, orgID uuid.UUID, filters storage.ConflictFilters, limit, offset int) ([]model.DecisionConflict, error) {
	m.listCalls++
	m.filters, m.limit = filters, limit
	return m.checkStore.ListConflicts(ctx, orgID, filters, limit, offset)
}

func TestCheck_QueryScopedConflicts_SingleLookup(t *testing.T) {
	t.Parallel()
	a, b := uuid.New(), uuid.New()
	ms := &batchConflictCheckStore{checkStore: checkStore{searchResults: []model.SearchResult{
		{Decision: model.Decision{ID: a}, FullTextMatch: true},
		{Decision: model.Decision{ID: b}, FullTextMatch: true},
	}}}
	svc := New(ms, fakeEmbedder{dims: 3}, nil, testLogger(), nil)
	input := CheckInput{
		Query: "caching strategy", Project: "checkout", AgentID: "author", DecisionType: "policy",
		Granted: map[string]bool{"author": true, "reviewer": true}, Limit: 2,
	}
	_, err := svc.Check(t.Context(), uuid.Nil, input)
	require.NoError(t, err)
	require.Equal(t, 1, ms.listCalls)
	require.Equal(t, input.Limit, ms.limit)
	require.Equal(t, storage.ConflictFilters{
		DecisionIDs: []uuid.UUID{a, b}, StatusIn: []string{"open"}, Granted: input.Granted,
		AgentID: &input.AgentID, DecisionType: &input.DecisionType, Project: &input.Project,
	}, ms.filters)
}

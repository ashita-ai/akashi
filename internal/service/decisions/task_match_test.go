package decisions

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/compact"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/search"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestTaskTerms(t *testing.T) {
	const prompt = "What should we use for Redis session replication"
	for _, suffix := range []string{" -legacy", " NOT legacy", " without downtime", " \"read only\"", " after 10 minutes", " prod.session", " session_id", " v2", " no backup", strings.Repeat("x", 2048)} {
		assert.Empty(t, taskTerms(prompt+suffix), suffix)
	}
	assert.Empty(t, taskTerms("Redis replication"))
	assert.Equal(t, []string{"redis", "session", "replication"}, taskTerms(prompt+" for Redis?"))
}

func TestCheckTaskMatches(t *testing.T) {
	ctx := t.Context()
	org := uuid.New()
	input := CheckInput{Project: "store", DecisionType: "policy", Granted: map[string]bool{"owner": true}, Query: "How should we handle Redis session replication during failover?", Limit: 1}
	hit := func(outcome string) model.SearchResult {
		return model.SearchResult{Decision: model.Decision{ID: uuid.New(), Outcome: outcome, AgentID: "owner"}, FullTextMatch: true}
	}
	best := hit("Keep Redis session replication enabled for failover.")
	store := &taskStore{candidates: []model.SearchResult{hit("Redis Redis Redis"), hit("session replication and failover"), best}}
	svc := New(store, fakeEmbedder{dims: 3}, nil, testLogger(), nil)
	got, err := svc.Check(ctx, org, input)
	require.NoError(t, err)
	require.Len(t, store.textLookups, 2)
	for _, lookup := range store.textLookups {
		assert.Equal(t, org, lookup.orgID)
		assert.Equal(t, []string{"owner"}, lookup.filters.AgentIDs)
		assert.Equal(t, &input.Project, lookup.filters.Project)
		assert.Equal(t, &input.DecisionType, lookup.filters.DecisionType)
		assert.True(t, lookup.filters.FullTextOnly)
	}
	assert.Equal(t, 20, store.textLookups[1].limit)
	require.Len(t, got.Decisions, 1)
	assert.Equal(t, best.Decision.ID, got.Decisions[0].ID)
	assert.True(t, got.PartialMatch)
	concise := compact.CheckResult(got, true)
	assert.Equal(t, true, concise["partial_match"])
	assert.Contains(t, concise["summary"], "Partial text match")
	assert.NotContains(t, concise, "precedent_ref_hint")
	assert.Empty(t, got.PriorResolutions)
}

type taskStore struct {
	checkStore
	candidates []model.SearchResult
}

func (m *taskStore) SearchDecisionsByText(ctx context.Context, org uuid.UUID, q string, f model.QueryFilters, limit int) ([]model.SearchResult, error) {
	m.textLookups = append(m.textLookups, textLookup{org, q, f, limit})
	if strings.Contains(q, " OR ") {
		return m.candidates, nil
	}
	return nil, nil
}

func TestCheckNoRecencyCitation(t *testing.T) {
	store := &checkStore{queryDecisions: []model.Decision{{ID: uuid.New(), Outcome: "Use Redis"}}}
	svc := New(store, fakeEmbedder{dims: 3}, nil, testLogger(), nil)
	got, err := svc.Check(t.Context(), uuid.Nil, CheckInput{Project: "store"})
	require.NoError(t, err)
	require.Len(t, got.Decisions, 1)
	concise := compact.CheckResult(got, true)
	assert.Contains(t, concise["summary"], "recency")
	assert.NotContains(t, concise, "precedent_ref_hint")
}

type restrictedIndexStore struct{ hydrateStore }

func (m *restrictedIndexStore) GetConflictSignalsBatchScoped(_ context.Context, _ []uuid.UUID, _ uuid.UUID, _ map[string]bool) (map[uuid.UUID]storage.ConflictSignals, error) {
	return map[uuid.UUID]storage.ConflictSignals{}, nil
}

func TestScopedSearchStaleOwnerAndHiddenSignals(t *testing.T) {
	owner, hidden := uuid.New(), uuid.New()
	index := &mockSearcherForHydrate{results: []search.Result{{DecisionID: hidden, Score: 1}, {DecisionID: owner, Score: 0.9}}}
	db := &restrictedIndexStore{hydrateStore{decisions: map[uuid.UUID]model.Decision{
		owner: {ID: owner, AgentID: "owner", ValidFrom: time.Now()}, hidden: {ID: hidden, AgentID: "peer", ValidFrom: time.Now()},
	}, signals: map[uuid.UUID]model.OutcomeSignals{owner: {AgreementCount: 4, ConflictCount: 1, ConflictFate: model.ConflictFate{Won: 1}}}}}
	svc := New(db, &mockEmbedder{dims: 3}, index, testLogger(), nil)
	got, err := svc.SearchScoped(t.Context(), uuid.Nil, "session", true, model.QueryFilters{}, 1, map[string]bool{"owner": true})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, owner, got[0].Decision.ID)
	assert.Zero(t, got[0].Decision.ConflictCount)
	assert.Zero(t, got[0].Decision.AgreementCount)
	assert.Zero(t, got[0].Decision.ConflictFate)
}

func TestTaskMatchesDiscountSharedTemplate(t *testing.T) {
	// The same rollout instructions occur in every decision.
	var candidates []model.SearchResult
	for _, topic := range []string{"invoice cache replication", "invoice cache eviction", "invoice cache statistics", "audit log rotation", "worker queue scheduling"} {
		d := model.Decision{ID: uuid.New(), Outcome: "Check " + topic + " during the regional migration."}
		candidates = append(candidates, model.SearchResult{Decision: d, FullTextMatch: true})
	}
	query := func(task string) []model.Decision {
		return taskMatches(candidates, taskTerms("How should we manage "+task+" during the regional migration?"), 2)
	}
	assert.Empty(t, query("invoice cache codecs"))
	require.Equal(t, []model.Decision{candidates[1].Decision}, query("invoice cache eviction"))
	// The strongest match may arrive last. Keep same-rank ties in backend order.
	candidates = append(candidates, model.SearchResult{Decision: model.Decision{ID: uuid.New(), Outcome: "Disable invoice cache eviction on Friday during the regional migration."}, FullTextMatch: true})
	assert.Equal(t, []model.Decision{candidates[5].Decision}, query("Friday invoice cache eviction"))
	assert.Equal(t, []model.Decision{candidates[1].Decision, candidates[5].Decision}, query("invoice cache eviction"))
}

func TestTaskMatchesRetainSharedTopic(t *testing.T) {
	// Every entry mentions the project-wide topic. The two qualifiers
	// still pick out the single relevant decision in the candidate set.
	var candidates []model.SearchResult
	for _, topic := range []string{"customer session", "customer warehouse", "checkout invoice", "checkout session", "delivery transfer", "delivery session"} {
		d := model.Decision{ID: uuid.New(), Outcome: "Enable " + topic + " audit during recovery."}
		candidates = append(candidates, model.SearchResult{Decision: d, FullTextMatch: true})
	}
	terms := taskTerms("How should we configure customer session audit when planning a failover?")
	assert.Equal(t, []model.Decision{candidates[0].Decision}, taskMatches(candidates, terms, 2))
}

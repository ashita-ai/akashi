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

func TestTaskReferenceLookup(t *testing.T) {
	for _, q := range []string{" A2-341 ", "BOOK-001", "QA-1"} {
		fields := CheckInput{Query: q, Project: "desk", Limit: 3}.exactLookups(model.QueryFilters{})
		require.Len(t, fields, 1)
		assert.Equal(t, strings.TrimSpace(q), fields[0].TaskReference)
	}
	for _, q := range []string{"", "LIB-", "X-1", "lower-11", "2A-1", "BOOK-42 policy", "LIB-3*", "LIB-4.3", "LIB-12345678901", "LIB-42'"} {
		for _, lookup := range (CheckInput{Query: q, Project: "desk"}).exactLookups(model.QueryFilters{}) {
			assert.Empty(t, lookup.TaskReference, q)
		}
	}
}

func TestReferenceFallback(t *testing.T) {
	for _, tc := range []struct{ query, near, exact string }{
		{"BOOK-42", "BOOK-421", "(book-42)"},
		{"BOOK-42", "NOTEBOOK-42", "BOOK-42."},
		{"src/a.go", "old/src/a.go", "See src/a.go:70"},
		{"src/a.go", "src/a.go.bak", "Open src/a.go. Next, read it."},
		{"lib/[id].ts", "lib/[id].ts-test", "lib/[id].ts"},
		{"目录/测试.md", "目录/测试.md2", "See 目录/测试.md"},
	} {
		valid := model.Decision{Outcome: tc.near, Reasoning: &tc.exact}
		rows := []model.Decision{{Outcome: tc.near}, valid}
		assert.Equal(t, []model.Decision{valid}, referenceFallback(tc.query, rows))
	}
}

func TestTaskReferenceMissKeepsTechnicalSearch(t *testing.T) {
	for _, query := range []string{"UTF-8", "SHA-256"} {
		store := &checkStore{searchResults: []model.SearchResult{{
			Decision:        model.Decision{ID: uuid.New(), Outcome: "Use the standard encoding."},
			SimilarityScore: 0.95,
		}}}
		svc := New(store, fakeEmbedder{dims: 3}, nil, testLogger(), nil)
		got, err := svc.Check(t.Context(), uuid.Nil, CheckInput{Project: "desk", Query: query})
		require.NoError(t, err)
		require.Len(t, got.Decisions, 1)
		assert.True(t, got.PartialMatch)
		assert.False(t, got.TaskReferenceMatch)
		assert.NotContains(t, compact.CheckResult(got, true), "precedent_ref_hint")
	}
}

func TestExactLookupsKeepSettingPrecedence(t *testing.T) {
	input := CheckInput{Query: "src/read.go", Limit: 2}
	assert.Empty(t, input.exactLookups(model.QueryFilters{}))
	input.Project = "*"
	assert.Empty(t, input.exactLookups(model.QueryFilters{}))
	input.Project = "library"
	filters := model.QueryFilters{Project: &input.Project, AgentIDs: []string{"reviewer"}}
	assert.Equal(t, []model.QueryRequest{
		{Filters: filters, Limit: 2, DeclaredBindingKey: "src.read.go"},
		{Filters: filters, Limit: 2, EvidencePath: "src/read.go"},
	}, input.exactLookups(filters))
	input.Query = "S3API-42"
	assert.Equal(t, []model.QueryRequest{
		{Filters: filters, Limit: 2, DeclaredBindingKey: "s3.api.42"},
		{Filters: filters, Limit: 2, TaskReference: "S3API-42"},
	}, input.exactLookups(filters))
}

func TestRepositoryPath(t *testing.T) {
	for _, name := range []string{"src/read.go", "docs/API Guide.md", "lib/my_file.ts", ".github/workflows/build.yml", "docs/設計.md"} {
		assert.Equal(t, name, repositoryPath(" "+name+" "))
	}
	for _, query := range []string{"How do we handle read/write access", "Should we enable CI/CD?", "cache.ttl", "README.md", "/src/file", "../src/file", "src/../file", "a//b", "https://example.invalid/x", "src/*.go", "src/a?b", "src/test\nfile", `C:\src/file`, "a/" + strings.Repeat("x", 1024)} {
		assert.Empty(t, repositoryPath(query), query)
	}
}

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

func (m *restrictedIndexStore) GetConflictSignalsBatchScoped(_ context.Context, ids []uuid.UUID, _ uuid.UUID, _ map[string]bool) (map[uuid.UUID]storage.ConflictSignals, error) {
	return map[uuid.UUID]storage.ConflictSignals{ids[0]: {BlockCitation: true}}, nil
}

func TestScopedSearchStaleOwnerAndHiddenSignals(t *testing.T) {
	owner, hidden := uuid.New(), uuid.New()
	index := &mockSearcherForHydrate{results: []search.Result{{DecisionID: hidden, Score: 1}, {DecisionID: owner, Score: 0.9}}}
	db := &restrictedIndexStore{hydrateStore{decisions: map[uuid.UUID]model.Decision{
		owner: {ID: owner, AgentID: "owner", ValidFrom: time.Now()}, hidden: {ID: hidden, AgentID: "peer", ValidFrom: time.Now()},
	}, signals: map[uuid.UUID]model.OutcomeSignals{owner: {PrecedentCitationCount: 3, AgreementCount: 4, ConflictCount: 1, ConflictFate: model.ConflictFate{Won: 1}}}}}
	svc := New(db, &mockEmbedder{dims: 3}, index, testLogger(), nil)
	got, err := svc.SearchScoped(t.Context(), uuid.Nil, "session", true, model.QueryFilters{}, 1, map[string]bool{"owner": true})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, owner, got[0].Decision.ID)
	assert.Zero(t, got[0].Decision.ConflictCount)
	assert.Zero(t, got[0].Decision.AgreementCount)
	assert.Zero(t, got[0].Decision.ConflictFate)
	assert.True(t, got[0].Decision.ConflictCitationBlocked)
	assert.NotContains(t, compact.SearchResult(got[0]), "context_note")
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

type staleProjectStore struct {
	hydrateStore
	fallback  []textLookup
	signalIDs []uuid.UUID
}

func (m *staleProjectStore) SearchDecisionsByText(_ context.Context, org uuid.UUID, q string, f model.QueryFilters, limit int) ([]model.SearchResult, error) {
	m.fallback = append(m.fallback, textLookup{org, q, f, limit})
	return nil, nil
}

func (m *staleProjectStore) GetDecisionOutcomeSignalsBatch(_ context.Context, ids []uuid.UUID, _ uuid.UUID, _ map[string]bool) (map[uuid.UUID]model.OutcomeSignals, error) {
	m.signalIDs = ids
	return nil, nil
}

func TestSearchMovedProject(t *testing.T) {
	billing, shipping := "billing", "shipping"
	moved, keep := uuid.New(), uuid.New()
	org := uuid.New()
	for _, allStale := range []bool{false, true} {
		index := &mockSearcherForHydrate{results: []search.Result{{DecisionID: moved, Score: 1}}}
		db := &staleProjectStore{hydrateStore: hydrateStore{decisions: map[uuid.UUID]model.Decision{
			moved: {ID: moved, OrgID: org, AgentID: "owner", Project: &shipping, ValidFrom: time.Now()},
		}}}
		if !allStale {
			index.results = append(index.results, search.Result{DecisionID: keep, Score: 0.8})
			db.decisions[keep] = model.Decision{ID: keep, OrgID: org, AgentID: "owner", Project: &billing, ValidFrom: time.Now()}
		}
		svc := New(db, &mockEmbedder{dims: 3}, index, testLogger(), nil)
		f := model.QueryFilters{Project: &billing}
		got, err := svc.Search(t.Context(), org, "retention", true, f, 1)
		require.NoError(t, err)
		if allStale {
			assert.Empty(t, got)
			assert.Empty(t, db.signalIDs)
			assert.Equal(t, []textLookup{{org, "retention", f, 1}}, db.fallback)
			continue
		}
		require.Len(t, got, 1)
		assert.Equal(t, keep, got[0].Decision.ID)
		assert.Equal(t, []uuid.UUID{keep}, db.signalIDs)
		assert.Empty(t, db.fallback)
	}
}

func TestCurrentRowSearchFilters(t *testing.T) {
	now := time.Now()
	tool, engine, project := "editor", "tiny", "billing"
	session := uuid.New()
	row := model.Decision{AgentID: "author", DecisionType: "policy", Confidence: 0.75, RunID: uuid.New(), Outcome: "Keep for 30 days.", Tool: &tool, Model: &engine, Project: &project, SessionID: &session, ValidFrom: now}
	f := model.QueryFilters{
		AgentIDs: []string{row.AgentID}, DecisionType: &row.DecisionType, ConfidenceMin: &row.Confidence, RunID: &row.RunID,
		Outcome: &row.Outcome, Tool: &tool, Model: &engine, Project: &project, SessionID: &session, TimeRange: &model.TimeRange{From: &now, To: &now},
	}
	assert.True(t, matchesSearchFilters(row, f), "both time boundaries and the minimum are inclusive")
	assert.True(t, matchesSearchFilters(model.Decision{}, model.QueryFilters{}))
	for field, change := range map[string]func(*model.Decision){
		"author":     func(d *model.Decision) { d.AgentID = "outside" },
		"kind":       func(d *model.Decision) { d.DecisionType = "other" },
		"confidence": func(d *model.Decision) { d.Confidence = 0.74 },
		"run":        func(d *model.Decision) { d.RunID = uuid.New() },
		"outcome":    func(d *model.Decision) { d.Outcome += " extra" },
		"tool":       func(d *model.Decision) { d.Tool = nil },
		"model":      func(d *model.Decision) { d.Model = nil },
		"project":    func(d *model.Decision) { d.Project = nil },
		"session":    func(d *model.Decision) { d.SessionID = nil },
		"before":     func(d *model.Decision) { d.ValidFrom = now.Add(-time.Microsecond) },
		"after":      func(d *model.Decision) { d.ValidFrom = now.Add(time.Microsecond) },
	} {
		d := row
		change(&d)
		assert.False(t, matchesSearchFilters(d, f), field)
	}
}

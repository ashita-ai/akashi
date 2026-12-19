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
	for _, q := range []string{"", "LIB-", "X-1", "lower-11", "2A-1", "BOOK-42 without retries", "LIB-3*", "LIB-4.3", "LIB-12345678901", "LIB-42'"} {
		for _, lookup := range (CheckInput{Query: q, Project: "desk"}).exactLookups(model.QueryFilters{}) {
			assert.Empty(t, lookup.TaskReference, q)
		}
	}
}

func TestIssueReference(t *testing.T) {
	for _, tc := range []struct{ query, want string }{
		{"#42", "#42"}, {"PR #42: retest queue", "#42"}, {"Verify issue-42 migration", "ISSUE-42"},
		{"review (#42)", "#42"}, {"What changed in #42?", "#42"},
	} {
		assert.Equal(t, tc.want, workReference(tc.query))
		lookups := CheckInput{Query: tc.query, Project: "catalog", Limit: 2}.exactLookups(model.QueryFilters{})
		require.NotEmpty(t, lookups)
		assert.Equal(t, tc.want, lookups[len(lookups)-1].TaskReference)
		assert.Empty(t, CheckInput{Query: tc.query}.exactLookups(model.QueryFilters{}))
	}
	for _, q := range []string{"#0", "#040", "#42a", "##42", "#42.1", "repo#42", "other/repo #42", "production #42 #44", "exclude #42", "issue-42 OR issue-43", "issue-42 -draft", "status #42 v2", "#42*", "docs/#42", "issue-12345678901", "query #42 not closed", "update cache.ttl #42"} {
		assert.Empty(t, workReference(q), q)
	}
}

func TestSingleWorkItem(t *testing.T) {
	for _, query := range []string{"Why did BOOK-42 change?", "BOOK-42: layout", "Review (BOOK-42)."} {
		assert.Equal(t, "BOOK-42", workReference(query), query)
	}
	for _, query := range []string{"BOOK-42 and BOOK-43", "BOOK-42 #9", "not BOOK-42", "BOOK-42 OR layout",
		"BOOK-42.1", "BOOK-42-book", "org/BOOK-42", "BOOK-42 before v2", "book-42 title", "BOOK-42_legacy",
		"BOOK-42 excluding 3", "BOOK-42 without changes", "BOOK-42 " + strings.Repeat("x", 512)} {
		assert.Empty(t, workReference(query), query)
	}
}

func TestWorkKeyPrecedesTopicSearch(t *testing.T) {
	for _, q := range []string{"BOOK-42 policy", "Review (BOOK-42)."} {
		input := CheckInput{Query: q, Project: "library", Limit: 3}
		lookups := input.exactLookups(model.QueryFilters{})
		require.GreaterOrEqual(t, len(lookups), 2)
		assert.Equal(t, q, lookups[len(lookups)-2].TaskTitle)
		assert.Equal(t, "BOOK-42", lookups[len(lookups)-1].TaskReference)

		// A loose text or semantic match for a similar issue cannot stand
		// in for a missing ticket, even when no exact result is visible.
		store := &checkStore{searchResults: []model.SearchResult{{Decision: model.Decision{ID: uuid.New(), Outcome: "BOOK-421 policy"}, SimilarityScore: 0.9}}}
		svc := New(store, fakeEmbedder{dims: 3}, nil, testLogger(), nil)
		got, err := svc.Check(t.Context(), uuid.New(), input)
		require.NoError(t, err)
		assert.Empty(t, got.Decisions)
		assert.Empty(t, store.textLookups)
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

func TestFileInQuestion(t *testing.T) {
	const path = "src/order.go"
	paths := func(s string) []string {
		var out []string
		for _, req := range (CheckInput{Project: "library", Query: s}).exactLookups(model.QueryFilters{}) {
			if req.EvidencePath != "" {
				out = append(out, req.EvidencePath)
			}
		}
		return out
	}
	for _, query := range []string{"What changed in src/order.go?", "Why modify `src/order.go#L16-L19`?", "Review ./src/order.go:42.", "Explain src/order.go for me"} {
		assert.Contains(t, paths(query), path, query)
	}
	for _, query := range []string{"review ../src/order.go", "review /src/order.go", "review https://host/src/order.go", "why src/order.go.bak?", "compare src/order.go and src/user.go", "not src/order.go", "src/other.go without src/order.go?", "BOOK-42 review src/order.go", "where do we record read/write access?", "how about cache.ttl?", "review src/order.go#L0", "check src/order.go before v2"} {
		assert.NotContains(t, paths(query), path, query)
	}
	// A path need not have an extension. Only exact document hits can
	// override ordinary topic search on a phrase like "read/write".
	assert.Contains(t, paths("Why did tools/Makefile change?"), "tools/Makefile")
	assert.Contains(t, paths("What changed in bin/install?"), "bin/install")
	assert.Empty(t, paths("What changed in a/b and c/d?"))
	assert.Empty(t, paths("Why was cache.ttl changed?"))
}

func TestRepositoryPath(t *testing.T) {
	for _, name := range []string{"src/read.go", "docs/API Guide.md", "lib/my_file.ts", ".github/workflows/build.yml", "docs/設計.md"} {
		for _, ref := range []string{name, "./" + name, name + ":24:3", name + "#L8-L11"} {
			got, explicit := repositoryPath(" " + ref + " ")
			assert.Equal(t, name, got)
			assert.True(t, explicit)
		}
	}
	for _, query := range []string{"How do we handle read/write access", "Should we enable CI/CD?", "/src/file", "./../src/a.go:3", "src/a.go:0", "src/a.go:1abc", "src/a.go:5:0", "x://a.go:9", "../src/file", "src/../file", "a//b", "https://example.invalid/x", "src/*.go", "src/a?b", "src/test\nfile", `C:\src/file`, "a/" + strings.Repeat("x", 1024)} {
		got, explicit := repositoryPath(query)
		assert.Empty(t, got, query)
		assert.False(t, explicit, query)
	}
	for _, ambiguous := range []string{"cache.ttl", "README.md", "v1.2.3"} {
		got, explicit := repositoryPath(ambiguous)
		assert.Equal(t, ambiguous, got)
		assert.False(t, explicit)
	}
}

func TestTaskTerms(t *testing.T) {
	const prompt = "What should we use for Redis session replication"
	for _, suffix := range []string{" -legacy", " NOT legacy", " without downtime", " \"read only\"", " after 10 minutes", " prod.session", " session_id", " v2", " no backup", strings.Repeat("x", 2048)} {
		assert.Empty(t, taskTerms(prompt+suffix), suffix)
	}
	assert.Equal(t, []string{"redis", "replication"}, taskTerms("Redis replication"))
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

func TestCheckSemanticLeadDoesNotRecommendIncidentalMention(t *testing.T) {
	id := uuid.New()
	index := &mockSearcherForHydrate{results: []search.Result{{DecisionID: id, Score: 1}}}
	db := &hydrateStore{decisions: map[uuid.UUID]model.Decision{
		id: {ID: id, Outcome: "Show a Qdrant performance graph on the website.", ValidFrom: time.Now()},
	}}
	svc := New(db, &mockEmbedder{dims: 3}, index, testLogger(), nil)
	got, err := svc.Check(t.Context(), uuid.Nil, CheckInput{Query: "Qdrant pgvector", Limit: 1})
	require.NoError(t, err)
	require.Len(t, got.Decisions, 1)
	assert.Equal(t, id, got.Decisions[0].ID)
	assert.True(t, got.PartialMatch)
	assert.NotContains(t, compact.CheckResult(got, true), "precedent_ref_hint")
	assert.Empty(t, db.textLookups)
	for q, wantPartial := range map[string]bool{"Qdrant": false, "pgvector": true, "graph_id": true, "Why pgvector?": true} {
		check, err := svc.Check(t.Context(), uuid.Nil, CheckInput{Query: q, Limit: 1})
		require.NoError(t, err)
		require.Len(t, check.Decisions, 1)
		assert.Equal(t, wantPartial, check.PartialMatch, q)
	}
}

func TestTopicOrder(t *testing.T) {
	// Rationale-only mentions are leads. Two direct outcomes keep their
	// relative order even when the second places a keyword earlier.
	rows := []model.Decision{
		{Outcome: "Update the documentation."},
		{Outcome: "Keep the existing fast invoice queue."},
		{Outcome: "Invoice queue migration."},
	}
	partial := promoteTopic(rows, []string{"invoice", "queue"})
	assert.False(t, partial)
	assert.Equal(t, "Keep the existing fast invoice queue.", rows[0].Outcome)
	assert.Equal(t, "Update the documentation.", rows[1].Outcome)
	assert.Equal(t, "Invoice queue migration.", rows[2].Outcome)
}

func TestTaskMatchesUseOnlyRecordedTitles(t *testing.T) {
	item := func(outcome string, fields map[string]any) model.SearchResult {
		return model.SearchResult{FullTextMatch: true, Decision: model.Decision{ID: uuid.New(), Outcome: outcome, AgentContext: fields}}
	}
	direct := item("Keep nightly archive export workers separate.", nil)
	old := item("Disable archive streaming.", map[string]any{"task": "nightly export"})
	client := item("Queue archive jobs.", map[string]any{"client": map[string]any{"task": "nightly export"}})
	hidden := item("Review archive policy.", map[string]any{"private": "nightly export workers"})
	unrelated := item("Check archive imports.", map[string]any{"task": "nightly export", "client": map[string]any{"task": "index audit"}})
	candidates := []model.SearchResult{old, hidden, unrelated, direct, client}
	terms := taskTerms("Reviewing nightly archive export workers")
	assert.Equal(t, []model.Decision{direct.Decision, old.Decision, client.Decision}, taskMatches(candidates, terms, 5))
	assert.Equal(t, []model.Decision{direct.Decision}, taskMatches(candidates, terms, 1))
}

func TestConstrainedCheckRequiresVerification(t *testing.T) {
	id := uuid.New()
	row := model.Decision{ID: id, Outcome: "Keep Redis sessions for 60 minutes.", ValidFrom: time.Now()}
	for _, q := range []string{"Redis without sessions", "Redis 30 minutes", "Redis session_ttl", "Redis OR sqlite", "#42"} {
		t.Run(q, func(t *testing.T) {
			index := &mockSearcherForHydrate{results: []search.Result{{DecisionID: id, Score: 1}}}
			vectors := &hydrateStore{decisions: map[uuid.UUID]model.Decision{id: row}}
			text := &checkStore{searchResults: []model.SearchResult{{Decision: row, FullTextMatch: true}}}
			for _, svc := range []*Service{New(vectors, &mockEmbedder{dims: 3}, index, testLogger(), nil), New(text, fakeEmbedder{dims: 3}, nil, testLogger(), nil)} {
				resp, err := svc.Check(t.Context(), uuid.Nil, CheckInput{Query: q})
				require.NoError(t, err)
				require.Len(t, resp.Decisions, 1)
				assert.True(t, resp.PartialMatch)
				assert.NotContains(t, compact.CheckResult(resp, true), "precedent_ref_hint")
			}
		})
	}
}

package storage_test

import (
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func TestQueryEvidencePathIsInternal(t *testing.T) {
	data, err := json.Marshal(model.QueryRequest{EvidencePath: "docs/cache.md", TaskReference: "BOOK-42"})
	require.NoError(t, err)
	assert.NotContains(t, string(data), "docs/cache.md")
	assert.NotContains(t, string(data), "BOOK-42")
	var public model.QueryRequest
	require.NoError(t, json.Unmarshal([]byte(`{"EvidencePath":"docs/cache.md","evidence_path":"docs/cache.md","TaskReference":"BOOK-42","task_reference":"BOOK-42"}`), &public))
	assert.Empty(t, public.EvidencePath)
	assert.Empty(t, public.TaskReference)
}

func TestSQLiteQueryEvidencePath(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.New(ctx, ":memory:", slog.Default())
	require.NoError(t, err)
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	other := uuid.New()
	_, err = db.RawDB().ExecContext(ctx, "INSERT INTO organizations(id,name,slug) VALUES(?, 'other', 'other')", other.String())
	require.NoError(t, err)
	checkReferenceQueries(t, db, uuid.Nil, other)
}

func checkReferenceQueries(t *testing.T, db storage.Store, org, other uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	project, kind, trace := "payments", "architecture", uuid.NewString()
	for _, tenant := range []uuid.UUID{org, other} {
		for _, author := range []string{"visible", "hidden"} {
			_, err := db.CreateAgent(ctx, model.Agent{OrgID: tenant, AgentID: author, Name: author, Role: model.RoleAgent})
			require.NoError(t, err)
		}
	}
	path := "docs/cache_policy%.md"
	makeTrace := func(uri string) storage.CreateTraceParams {
		return storage.CreateTraceParams{OrgID: org, AgentID: "visible", TraceID: &trace,
			AgentContext: map[string]any{"project": project},
			Decision:     model.Decision{DecisionType: kind, Outcome: "Follow " + path, Confidence: 0.9},
			Evidence:     []model.Evidence{{SourceType: model.SourceDocument, SourceURI: &uri, Content: path}},
		}
	}
	add := func(p storage.CreateTraceParams) model.Decision {
		t.Helper()
		_, d, err := db.CreateTraceTx(ctx, p)
		require.NoError(t, err)
		return d
	}
	old := add(makeTrace(path))
	revision := makeTrace(path)
	revision.Decision.SupersedesID = &old.ID
	revision.Decision.ValidFrom = old.ValidFrom.Truncate(time.Microsecond).Add(time.Second)
	revision.Evidence = append(revision.Evidence, revision.Evidence[0])
	first := add(revision)
	peer := makeTrace(path)
	peer.Decision.ValidFrom = first.ValidFrom
	second := add(peer)
	want := []uuid.UUID{first.ID, second.ID}
	if first.ID.String() > second.ID.String() {
		want[0], want[1] = want[1], want[0]
	}

	// Newer nonmatches must affect neither pagination nor totals.
	for _, uri := range []string{"docs/Cache_policy%.md", "docs/cacheXpolicy2.md", "other/" + path, path + ".bak"} {
		p := makeTrace(uri)
		p.Decision.ValidFrom = first.ValidFrom.Add(time.Second)
		add(p)
	}
	for _, alter := range []func(*storage.CreateTraceParams){
		func(p *storage.CreateTraceParams) { p.OrgID = other },
		func(p *storage.CreateTraceParams) { p.AgentID = "hidden" },
		func(p *storage.CreateTraceParams) { p.AgentContext["project"] = "catalog" },
		func(p *storage.CreateTraceParams) { p.Decision.DecisionType = "policy" },
		func(p *storage.CreateTraceParams) { p.TraceID = nil },
		func(p *storage.CreateTraceParams) { p.Decision.Outcome = model.ErasedSentinel },
		func(p *storage.CreateTraceParams) { p.Evidence[0].SourceType = model.SourceAPIResponse },
		func(p *storage.CreateTraceParams) { p.Evidence[0].SourceURI = nil },
	} {
		p := makeTrace(path)
		p.Decision.ValidFrom = first.ValidFrom.Add(time.Second)
		alter(&p)
		add(p)
	}

	req := model.QueryRequest{EvidencePath: path, TraceID: &trace, Limit: 1, Filters: model.QueryFilters{
		Project: &project, DecisionType: &kind, AgentIDs: []string{"visible"},
	}}
	for i, id := range want {
		req.Offset = i
		got, total, err := db.QueryDecisions(ctx, org, req)
		require.NoError(t, err)
		require.Equal(t, 2, total)
		require.Len(t, got, 1)
		assert.Equal(t, id, got[0].ID)
		assert.Empty(t, got[0].Evidence)
	}
	req.Offset = 2
	got, total, err := db.QueryDecisions(ctx, org, req)
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Equal(t, 2, total)

	t.Run("TaskReference", func(t *testing.T) { checkTaskReference(t, db, org, other) })
}

func checkTaskReference(t *testing.T, db storage.Store, org, other uuid.UUID) {
	t.Helper()
	project := "catalog"
	var want []uuid.UUID
	for _, row := range []struct {
		context map[string]any
		outcome string
		matched bool
	}{
		{map[string]any{"task": "BOOK-42: review"}, "A", true},
		{map[string]any{"client": map[string]any{"task": "See book-42"}}, "B", true},
		{map[string]any{"server": map[string]any{"git_branch": "repo/book-42-pricing"}}, "C", true},
		{map[string]any{"client": map[string]any{"git_branch": "BOOK-42"}}, "D", true},
		{map[string]any{}, "(BOOK-42)", true},
		{map[string]any{"unrelated": "BOOK-42"}, "longbook-42 BOOK-420 BOOK-42a", false},
		{map[string]any{"task": map[string]any{"unrelated": "BOOK-42"}}, "Object", false},
		{map[string]any{"client": map[string]any{"git_branch": []string{"BOOK-42"}}}, "Array", false},
		{map[string]any{"task": "BOOK-43", "git_branch": "notbook-42"}, "E", false},
	} {
		row.context["project"] = project
		for _, tenant := range []uuid.UUID{org, other} {
			for _, agent := range []string{"visible", "hidden"} {
				_, decision, err := db.CreateTraceTx(t.Context(), storage.CreateTraceParams{
					OrgID: tenant, AgentID: agent, AgentContext: row.context,
					Decision: model.Decision{DecisionType: "task", Outcome: row.outcome, Confidence: 0.75},
				})
				require.NoError(t, err)
				if tenant == org && agent == "visible" && row.matched {
					want = append(want, decision.ID)
				}
			}
		}
	}
	got, count, err := db.QueryDecisions(t.Context(), org, model.QueryRequest{
		TaskReference: "BOOK-42", Filters: model.QueryFilters{Project: &project, AgentIDs: []string{"visible"}},
	})
	require.NoError(t, err)
	assert.Equal(t, len(want), count)
	var ids []uuid.UUID
	for _, d := range got {
		ids = append(ids, d.ID)
	}
	assert.ElementsMatch(t, want, ids)
}

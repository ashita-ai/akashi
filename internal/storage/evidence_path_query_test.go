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
	data, err := json.Marshal(model.QueryRequest{EvidencePath: "docs/cache.md", TaskReference: "BOOK-42", TaskTitle: "exact title"})
	require.NoError(t, err)
	assert.NotContains(t, string(data), "docs/cache.md")
	assert.NotContains(t, string(data), "BOOK-42")
	assert.NotContains(t, string(data), "exact title")
	var public model.QueryRequest
	require.NoError(t, json.Unmarshal([]byte(`{"EvidencePath":"docs/cache.md","evidence_path":"docs/cache.md","TaskReference":"BOOK-42","task_reference":"BOOK-42","task_title":"exact title","TaskTitle":"exact title"}`), &public))
	assert.Empty(t, public.EvidencePath)
	assert.Empty(t, public.TaskReference)
	assert.Empty(t, public.TaskTitle)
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

	// Older JSON writers may have escaped otherwise literal characters.
	org := uuid.Nil
	_, row, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
		OrgID: org, AgentID: "visible", AgentContext: map[string]any{"project": "catalog"},
		Decision: model.Decision{DecisionType: "task", Outcome: "Keep the previous index.", Confidence: .8},
	})
	require.NoError(t, err)
	_, err = db.RawDB().ExecContext(ctx, `UPDATE decisions SET agent_context=? WHERE org_id=? AND id=?`,
		`{"client":{"task":"Review #\u0037\u0036"}}`, org.String(), row.ID.String())
	require.NoError(t, err)
	project := "catalog"
	for _, req := range []model.QueryRequest{{TaskReference: "#76"}, {TaskTitle: "Review #76"}} {
		req.Filters.Project = &project
		rows, _, err := db.QueryDecisions(ctx, org, req)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, row.ID, rows[0].ID)
	}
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
	t.Run("SearchAndQueryAgree", func(t *testing.T) {
		p := makeTrace(path)
		session := uuid.New()
		p.SessionID = &session
		p.AgentContext["client"] = map[string]any{"task": "index catalog", "model": "local"}
		p.Decision.Outcome = "Select quartzledger for the catalog."
		why := "Keep the historical record available."
		p.Decision.Reasoning = &why
		p.Decision.Metadata = map[string]any{"scope": "retail"}
		id := add(p).ID
		scope := model.QueryFilters{Project: &project, SessionID: &session}
		page, count, err := db.QueryDecisions(ctx, org, model.QueryRequest{Filters: scope, Limit: 1})
		require.NoError(t, err)
		require.Equal(t, 1, count)
		require.Len(t, page, 1)
		assert.Equal(t, id, page[0].ID)
		assert.Equal(t, &why, page[0].Reasoning)
		assert.Equal(t, &session, page[0].SessionID)
		hits, err := db.SearchDecisionsByText(ctx, org, "quartzledger", scope, 1)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		assert.True(t, hits[0].FullTextMatch)
		assert.Equal(t, page[0], hits[0].Decision)
		byID, err := db.GetDecisionsByIDs(ctx, org, []uuid.UUID{id})
		require.NoError(t, err)
		assert.Equal(t, page[0], byID[id])
	})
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
		{map[string]any{"task": "Review notes #42."}, "Issue", false},
		{map[string]any{"task": "##42 other/repo#42 #420 #42.1"}, "Lookalikes", false},
		{map[string]any{"task": "Errors & warnings"}, "Escapes", false},
		{map[string]any{"task": "Same title", "client": map[string]any{"task": "Same title"}}, "Once", false},
		{map[string]any{"task": "Old title", "client": map[string]any{"task": "New title"}}, "Either", false},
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
	issues, total, err := db.QueryDecisions(t.Context(), org, model.QueryRequest{TaskReference: "#42", Filters: model.QueryFilters{Project: &project, AgentIDs: []string{"visible"}}})
	require.NoError(t, err)
	require.Len(t, issues, 1)
	assert.Equal(t, 1, total)
	assert.Equal(t, "Issue", issues[0].Outcome)
	for title, wantOutcome := range map[string]string{"Same title": "Once", "Old title": "Either", "New title": "Either", "Errors & warnings": "Escapes", "BOOK-42: review": "A", "See book-42": "B", "See book": "", "BOOK-42*": "", "repo/book-42-pricing": ""} {
		rows, total, err := db.QueryDecisions(t.Context(), org, model.QueryRequest{TaskTitle: title, Filters: model.QueryFilters{Project: &project, AgentIDs: []string{"visible"}}})
		require.NoError(t, err)
		if wantOutcome == "" {
			assert.Empty(t, rows)
			assert.Zero(t, total)
			continue
		}
		require.Len(t, rows, 1)
		assert.Equal(t, 1, total)
		assert.Equal(t, wantOutcome, rows[0].Outcome)
	}
}

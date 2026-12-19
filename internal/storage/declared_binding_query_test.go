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

func TestSQLiteQueryDeclaredBinding(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.New(ctx, ":memory:", slog.Default())
	require.NoError(t, err)
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	other := uuid.New()
	_, err = db.RawDB().ExecContext(ctx, "INSERT INTO organizations(id,name,slug) VALUES(?, 'other', 'other')", other.String())
	require.NoError(t, err)
	checkDeclaredBindingQuery(t, db, uuid.Nil, other)
}

// Both stores must match the same active decision owners before paginating.
// Neither spelling in the outcome nor an extracted value is a declaration.
func checkDeclaredBindingQuery(t *testing.T, db storage.Store, org, other uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	project, kind, trace := "payments", "architecture", uuid.NewString()
	for _, tenant := range []uuid.UUID{org, other} {
		for _, author := range []string{"visible", "hidden"} {
			_, err := db.CreateAgent(ctx, model.Agent{OrgID: tenant, AgentID: author, Name: author, Role: model.RoleAgent})
			require.NoError(t, err)
		}
	}
	makeTrace := func(value string) storage.CreateTraceParams {
		t.Helper()
		bindings, err := model.CanonicalizeBindings([]model.Binding{
			{Parameter: "cacheTTL", Value: value},
			{Parameter: "other.setting", Value: "private"},
		})
		require.NoError(t, err)
		return storage.CreateTraceParams{OrgID: org, AgentID: "visible", TraceID: &trace,
			AgentContext: map[string]any{"project": project}, Bindings: bindings,
			Decision: model.Decision{DecisionType: kind, Outcome: "Use the agreed settings", Confidence: 0.9}}
	}
	add := func(p storage.CreateTraceParams) model.Decision {
		t.Helper()
		_, d, err := db.CreateTraceTx(ctx, p)
		require.NoError(t, err)
		return d
	}
	old := add(makeTrace("retired"))
	revision := makeTrace("-1")
	revision.Decision.SupersedesID = &old.ID
	revision.Decision.ValidFrom = old.ValidFrom.Truncate(time.Microsecond).Add(time.Second)
	first := add(revision)
	secondTrace := makeTrace("1")
	secondTrace.Decision.ValidFrom = first.ValidFrom
	second := add(secondTrace)
	want := []model.Decision{first, second}
	values := []string{"-1", "1"}
	if first.ID.String() > second.ID.String() {
		want[0], want[1] = want[1], want[0]
		values[0], values[1] = values[1], values[0]
	}
	for _, alter := range []func(*storage.CreateTraceParams){
		func(p *storage.CreateTraceParams) { p.OrgID = other },
		func(p *storage.CreateTraceParams) { p.AgentID = "hidden" },
		func(p *storage.CreateTraceParams) { p.AgentContext["project"] = "catalog" },
		func(p *storage.CreateTraceParams) { p.Decision.DecisionType = "policy" },
		func(p *storage.CreateTraceParams) { p.TraceID = nil },
		func(p *storage.CreateTraceParams) { p.Bindings[0].Provenance = model.BindingProvenanceExtracted },
		func(p *storage.CreateTraceParams) { p.Decision.Outcome = model.ErasedSentinel },
		func(p *storage.CreateTraceParams) { p.Decision.Outcome = "cache.ttl"; p.Bindings = p.Bindings[1:] },
	} {
		p := makeTrace("unrelated")
		p.Decision.ValidFrom = first.ValidFrom.Add(time.Second)
		alter(&p)
		add(p)
	}
	req := model.QueryRequest{DeclaredBindingKey: "cache.ttl", TraceID: &trace, Limit: 1, Filters: model.QueryFilters{
		Project: &project, DecisionType: &kind, AgentIDs: []string{"visible"},
	}}
	for i, d := range want {
		req.Offset = i
		got, total, err := db.QueryDecisions(ctx, org, req)
		require.NoError(t, err)
		require.Equal(t, 2, total)
		require.Len(t, got, 1)
		assert.Equal(t, d.ID, got[0].ID)
		require.Len(t, got[0].Bindings, 1)
		b := got[0].Bindings[0]
		assert.NotEqual(t, uuid.Nil, b.ID)
		assert.Equal(t, org, b.OrgID)
		assert.Equal(t, d.ID, b.DecisionID)
		assert.Equal(t, "cache.ttl", b.ParameterKey)
		assert.Equal(t, "1", b.ValueKey)
		assert.Equal(t, values[i], b.ComparisonValueKey())
		assert.Equal(t, "cacheTTL", b.Parameter)
		assert.Equal(t, values[i], b.Value)
		assert.Equal(t, model.BindingProvenanceDeclared, b.Provenance)
	}
	req.Offset = 2
	got, total, err := db.QueryDecisions(ctx, org, req)
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Equal(t, 2, total)
	req.Offset = 0
	req.DeclaredParameter = "cache ttl"
	got, total, err = db.QueryDecisions(ctx, org, req)
	require.NoError(t, err)
	assert.Empty(t, got, "a free-form label must match its spelling")
	assert.Zero(t, total)
	req.DeclaredParameter = "cacheTTL"
	got, total, err = db.QueryDecisions(ctx, org, req)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, 2, total)
	req.DeclaredBindingKey = "cache.tt%"
	got, total, err = db.QueryDecisions(ctx, org, req)
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Zero(t, total)

	// A public query cannot opt into the internal projection by JSON or Include.
	req.DeclaredBindingKey = "cache.ttl"
	data, err := json.Marshal(req)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "cache.ttl")
	assert.NotContains(t, string(data), "cacheTTL")
	var public model.QueryRequest
	require.NoError(t, json.Unmarshal([]byte(`{"DeclaredBindingKey":"cache.ttl","DeclaredParameter":"cacheTTL","declared_binding_key":"cache.ttl","include":["bindings","all"]}`), &public))
	assert.Empty(t, public.DeclaredBindingKey)
	assert.Empty(t, public.DeclaredParameter)
	got, _, err = db.QueryDecisions(ctx, org, public)
	require.NoError(t, err)
	require.NotEmpty(t, got)
	for _, d := range got {
		assert.Empty(t, d.Bindings)
	}
}

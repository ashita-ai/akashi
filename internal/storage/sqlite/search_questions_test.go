package sqlite_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestSearchDecisionQuestions(t *testing.T) {
	ctx := t.Context()
	db := newTestDB(t)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	add := func(outcome, reasoning string) uuid.UUID {
		t.Helper()
		_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: uuid.Nil, AgentID: "author",
			Decision: model.Decision{DecisionType: "architecture", Outcome: outcome, Reasoning: &reasoning, Confidence: 0.8},
		})
		require.NoError(t, err)
		return d.ID
	}
	redis := add("Store user sessions in Redis.", "")
	partial := add("Store credentials in Redis.", "")
	add("Store user sessions in Redisson.", "")
	dotted := add("Use short sessions.", "The mobile service reads cache.ttl.")
	underscored := add("Set cache_ttl for sessions.", "")
	add("Set staging.cache.ttl for sessions.", "")
	add("Use the cache TTL for sessions.", "")
	add("Set cache.ttl.backup for sessions.", "")
	negative := add("We are not caching exports.", "")
	add("We are caching exports.", "")
	add("We are caching invoices.", "")
	minus := add("Use an offset of -1.", "")
	positive := add("Use an offset of 1.", "")
	fraction := add("Use an offset of .5.", "")
	add("Use an offset of -.5.", "")
	add("Use an offset of 5.", "")
	add("Use an offset of −1.", "")
	add("Use an offset of +1.", "")
	add("Use an offset of -1%.", "")
	add("Set offset -10.", "")
	add("Use an offset of -1.5.", "")

	for _, tc := range []struct {
		query string
		want  []uuid.UUID
	}{
		{"What did we decide about Redis sessions?", []uuid.UUID{redis}},
		{"What did we decide on Redis sessions", []uuid.UUID{redis}},
		{"Redis, sessions?", []uuid.UUID{redis}},
		{"What is our policy for cache.ttl sessions?", []uuid.UUID{dotted}},
		{"cache.ttl sessions?", []uuid.UUID{dotted}},
		{"cache.ttl?", []uuid.UUID{dotted}},
		{"cache_ttl?", []uuid.UUID{underscored}},
		{"offset -1?", []uuid.UUID{minus}},
		{"offset 1?", []uuid.UUID{positive}},
		{"offset -11?", nil},
		{"What was the decision on cache_ttl sessions？", []uuid.UUID{underscored}},
		{"What did we decide about the `cache.ttl` sessions?", []uuid.UUID{dotted}},
		{"What did we decide about not caching invoices?", nil},
		{"What did we decide about not caching exports?", []uuid.UUID{negative}},
		{"What did we decide about offset -1?", []uuid.UUID{minus}},
		{"What did we decide about offset 1?", []uuid.UUID{positive}},
		{"What did we decide about offset .5?", []uuid.UUID{fraction}},
		{"What did we decide about offset -5?", nil},
		{"What did we decide about offset 0.5?", nil},
		{"What did we decide about Redis sessions missingterm?", nil},
		{"What did we decide about Redis sessions without TLS?", nil},
		{"What did we decide about Redis OR nonexistent?", nil},
		{"What did we decide about offset != 1?", nil},
		{"What did we decide about cache%?", nil},
		{"What did we decide about Redis*?", nil},
		{`What did we decide about "Redis sessions"?`, nil},
		{"What did we decide about?", nil},
		{"Redis NOT sessions?", []uuid.UUID{partial}},
		{"Redis OR missingterm?", []uuid.UUID{redis, partial}},
		{"\"Redis sessions\"?", nil},
	} {
		t.Run(tc.query, func(t *testing.T) {
			got, err := db.SearchDecisionsByText(ctx, uuid.Nil, tc.query, model.QueryFilters{}, 10)
			require.NoError(t, err)
			var ids []uuid.UUID
			for _, hit := range got {
				ids = append(ids, hit.Decision.ID)
			}
			require.ElementsMatch(t, tc.want, ids)
			for _, hit := range got {
				require.True(t, hit.FullTextMatch)
			}
		})
	}
	// A more frequent, shorter prose match cannot consume the only slot.
	best, err := db.SearchDecisionsByText(ctx, uuid.Nil, "cache.ttl sessions?", model.QueryFilters{}, 1)
	require.NoError(t, err)
	require.Len(t, best, 1)
	require.Equal(t, dotted, best[0].Decision.ID)
}

func TestSearchQuestionScope(t *testing.T) {
	ctx := t.Context()
	db := newTestDB(t)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	session := uuid.New()
	tool, mdl := "review", "test"
	add := func(org uuid.UUID, project, outcome string) model.Decision {
		t.Helper()
		_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: org, AgentID: "author", SessionID: &session,
			Decision: model.Decision{DecisionType: "policy", Outcome: outcome, Project: &project, Tool: &tool, Model: &mdl, Confidence: 0.8},
		})
		require.NoError(t, err)
		return d
	}
	project := "shop"
	target := add(uuid.Nil, project, "Store sessions in Redis.")
	add(uuid.Nil, "other", "Redis sessions")
	otherOrg := uuid.New()
	_, err := db.RawDB().ExecContext(ctx, "INSERT INTO organizations(id,name,slug) VALUES(?,?,?)", otherOrg.String(), "other", "other")
	require.NoError(t, err)
	add(otherOrg, project, "Redis sessions")
	retired := add(uuid.Nil, project, "Redis sessions")
	_, err = db.RawDB().ExecContext(ctx, "UPDATE decisions SET valid_to=datetime('now') WHERE id=?", retired.ID.String())
	require.NoError(t, err)

	const question = "What did we decide about Redis sessions?"
	got, err := db.SearchDecisionsByText(ctx, uuid.Nil, question, model.QueryFilters{Project: &project}, 10)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, target.ID, got[0].Decision.ID)

	// Valid and mismatched filters cover both raw search paths and the retry.
	full := model.QueryFilters{
		AgentIDs: []string{"author"}, DecisionType: &target.DecisionType, Project: &project,
		SessionID: &session, RunID: &target.RunID, Outcome: &target.Outcome, Tool: &tool, Model: &mdl,
	}
	for _, query := range []string{question, "Redis", "Redis."} {
		got, err := db.SearchDecisionsByText(ctx, uuid.Nil, query, full, 1)
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Equal(t, target.ID, got[0].Decision.ID)
	}
	other, wrong, minConfidence := uuid.New(), "wrong", float32(0.95)
	for _, f := range []model.QueryFilters{
		{AgentIDs: []string{wrong}}, {DecisionType: &wrong}, {ConfidenceMin: &minConfidence},
		{SessionID: &other}, {RunID: &other}, {Outcome: &wrong}, {Tool: &wrong}, {Model: &wrong},
	} {
		for _, query := range []string{question, "Redis", "Redis."} {
			got, err := db.SearchDecisionsByText(ctx, uuid.Nil, query, f, 1)
			require.NoError(t, err)
			require.Empty(t, got, "query=%s filter=%+v", query, f)
		}
	}
}

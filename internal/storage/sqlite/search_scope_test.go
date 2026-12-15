package sqlite_test

import (
	"fmt"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func TestSearchScopeTies(t *testing.T) {
	ctx := t.Context()
	db := newTestDB(t)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	add := func(project, agent string, day int) string {
		t.Helper()
		_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
			AgentID: agent, OrgID: uuid.Nil,
			Decision: model.Decision{DecisionType: "policy", Project: &project, Confidence: 0.8,
				Outcome: "Archive invoice records daily.", ValidFrom: time.Date(2026, 1, day, 0, 0, 0, 0, time.UTC)},
		})
		require.NoError(t, err)
		return d.ID.String()
	}
	project := "billing"
	add(project, "owner", 1)
	want := []string{add(project, "owner", 2), add(project, "owner", 2)}
	slices.Sort(want)
	add(project, "hidden", 3)
	add("other", "owner", 4)
	got, err := db.SearchDecisionsByText(ctx, uuid.Nil, "invoice", model.QueryFilters{Project: &project, AgentIDs: []string{"owner"}}, 2)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, want, []string{got[0].Decision.ID.String(), got[1].Decision.ID.String()})
	assert.Equal(t, got[0].SimilarityScore, got[1].SimilarityScore)
}

// Measure FTS term lookup with and without a selective project index.
// A row-first join repeats MATCH for every visible decision.
func BenchmarkScopedFTS(b *testing.B) {
	ctx := b.Context()
	db, err := sqlite.New(ctx, ":memory:", slog.Default())
	require.NoError(b, err)
	defer db.Close(ctx)
	require.NoError(b, db.EnsureDefaultOrg(ctx))
	project := "billing"
	for i := range 1000 {
		_, _, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
			AgentID: "owner", OrgID: uuid.Nil, Decision: model.Decision{
				Project: &project, DecisionType: "policy", Confidence: 0.8,
				Outcome: fmt.Sprintf("Archive invoice group%d after settlement.", i),
			},
		})
		require.NoError(b, err)
	}
	for _, query := range []string{"group17", "invoice OR settlement"} {
		b.Run(query, func(b *testing.B) {
			for b.Loop() {
				rows, err := db.SearchDecisionsByText(ctx, uuid.Nil, query, model.QueryFilters{Project: &project}, 5)
				if err != nil || len(rows) == 0 {
					b.Fatalf("search failed (%v), got %d hits", err, len(rows))
				}
			}
		})
	}
}

package decisions_test

import (
	"context"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/service/embedding"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func TestCheck_LiteFullTextMatchSurvivesSmallBM25Score(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.New(ctx, ":memory:", slog.Default())
	require.NoError(t, err)
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
		OrgID: uuid.Nil, AgentID: "author",
		Decision: model.Decision{DecisionType: "architecture", Outcome: "use Redis for sessions", Confidence: 0.9},
	})
	require.NoError(t, err)
	svc := decisions.New(db, embedding.NewNoopProvider(1024), nil, slog.Default(), nil)
	got, err := svc.Check(ctx, uuid.Nil, decisions.CheckInput{Query: "Redis"})
	require.NoError(t, err)
	require.Len(t, got.Decisions, 1, "SQLite BM25 for an exact match in a small corpus is near zero")
	assert.Equal(t, d.ID, got.Decisions[0].ID)
}

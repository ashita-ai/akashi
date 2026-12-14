package decisions_test

import (
	"context"
	"fmt"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/search"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/service/embedding"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func TestConsensusScores_ProjectIsolation(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.New(ctx, ":memory:", slog.Default())
	require.NoError(t, err)
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))

	first, second := "project-one", "project-two"
	vector := pgvector.NewVector([]float32{1, 0, 0})
	var inputs []model.Decision
	for i, project := range []*string{&first, &first, &second, nil, nil, nil} {
		_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: uuid.Nil, AgentID: fmt.Sprintf("author-%d", i),
			Decision: model.Decision{DecisionType: "architecture", Outcome: "use Redis", Confidence: 0.9, Project: project, Embedding: &vector, OutcomeEmbedding: &vector},
		})
		require.NoError(t, err)
		inputs = append(inputs, d)
	}
	svc := decisions.New(db, embedding.NewNoopProvider(3), search.NewLocalSearcher(db.RawDB()), slog.Default(), nil)
	scores, err := svc.ConsensusScoresBatch(ctx, inputs, uuid.Nil)
	require.NoError(t, err)
	for i, want := range []int{1, 1, 0, 2, 2, 2} {
		got, _, err := svc.ConsensusScores(ctx, inputs[i], uuid.Nil)
		require.NoError(t, err)
		assert.Equal(t, want, got, "single decision %d", i)
		assert.Equal(t, want, scores[inputs[i].ID][0], "batch decision %d", i)
	}
}

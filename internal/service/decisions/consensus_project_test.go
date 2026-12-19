package decisions_test

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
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
	page := model.CheckResponse{Decisions: slices.Clone(inputs)}
	svc.EnrichCheck(ctx, uuid.Nil, &page, nil)
	assert.False(t, page.ConflictsUnavailable)
	require.NoError(t, svc.EnrichScopedConsensus(ctx, uuid.Nil, inputs, nil))
	for i, want := range []int{1, 1, 0, 2, 2, 2} {
		one := []model.Decision{inputs[i]}
		require.NoError(t, svc.EnrichScopedConsensus(ctx, uuid.Nil, one, nil))
		assert.Equal(t, want, one[0].AgreementCount, "single decision %d", i)
		assert.Equal(t, want, inputs[i].AgreementCount, "batch decision %d", i)
		assert.Equal(t, want, page.Decisions[i].AgreementCount, "check decision %d", i)
	}

	// Same-project neighbors from other agents require a grant, even
	// when already present in the vector index.
	restricted := []model.Decision{inputs[0], inputs[3]}
	granted := map[string]bool{"author-0": true, "author-3": true, "author-5": true}
	require.NoError(t, svc.EnrichScopedConsensus(ctx, uuid.Nil, restricted, granted))
	assert.Zero(t, restricted[0].AgreementCount)
	assert.Equal(t, 1, restricted[1].AgreementCount)
}

func TestRestrictedCheckClearsCachedSignalsOnLookupFailure(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.New(ctx, ":memory:", slog.Default())
	require.NoError(t, err)
	svc := decisions.New(db, embedding.NewNoopProvider(3), nil, slog.Default(), nil)
	db.Close(ctx)

	r := model.CheckResponse{Decisions: []model.Decision{{
		ID: uuid.New(), AgentID: "owner", AgreementCount: 4, ConflictCount: 2,
		ConsensusWeight: model.ComputeConsensusWeight(4, 2),
		ConflictFate:    model.ConflictFate{Lost: 1, OverriddenBy: uuid.New()},
	}}}
	svc.EnrichCheck(ctx, uuid.Nil, &r, map[string]bool{"owner": true})
	assert.True(t, r.ConflictsUnavailable)
	assert.Zero(t, r.Decisions[0].ConflictCount)
	assert.Zero(t, r.Decisions[0].AgreementCount)
	assert.Nil(t, r.Decisions[0].ConsensusWeight)
	assert.Zero(t, r.Decisions[0].ConflictFate)
}

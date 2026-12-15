package storage_test

import (
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func TestSQLiteConsensusNeighbors(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.New(ctx, ":memory:", slog.Default())
	require.NoError(t, err)
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	checkConsensusNeighbors(t, db, uuid.Nil, func(id uuid.UUID) {
		_, err := db.RawDB().ExecContext(ctx, `UPDATE decisions SET outcome = ? WHERE id = ? AND org_id = ?`,
			model.ErasedSentinel, id.String(), uuid.Nil.String())
		require.NoError(t, err)
	})
}

// A search index can still contain an old ID after supersession or erasure.
func checkConsensusNeighbors(t *testing.T, db storage.Store, org uuid.UUID, erase func(uuid.UUID)) {
	t.Helper()
	ctx := t.Context()
	topic, outcome := pgvector.NewVector(make([]float32, 1024)), pgvector.NewVector(make([]float32, 1024))
	topic.Slice()[0], outcome.Slice()[1] = 1, 1
	add := func(d model.Decision) uuid.UUID {
		t.Helper()
		_, got, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: org, AgentID: "planner", AgentContext: map[string]any{"project": "payments"}, Decision: d,
		})
		require.NoError(t, err)
		return got.ID
	}
	d := model.Decision{DecisionType: "design", Outcome: "Batch writes", Confidence: 0.9,
		Embedding: &topic, OutcomeEmbedding: &outcome}
	erased := add(d)
	erase(erased)
	old := add(d)
	replacement := d
	replacement.SupersedesID = &old
	replacement.ValidFrom = time.Now().UTC().Add(time.Second)
	current := add(replacement)
	d.OutcomeEmbedding = nil
	missing := add(d)

	ids := []uuid.UUID{uuid.New(), old, current, erased, missing, current}
	got, err := db.GetConsensusNeighbors(ctx, ids, org)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, storage.ConsensusNeighbor{AgentID: "planner", Project: "payments", OutcomeEmbedding: outcome}, got[current])
	got, err = db.GetConsensusNeighbors(ctx, ids, uuid.New())
	require.NoError(t, err)
	assert.Empty(t, got)
	got, err = db.GetConsensusNeighbors(ctx, nil, org)
	require.NoError(t, err)
	assert.Empty(t, got)
}

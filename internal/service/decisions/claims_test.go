package decisions

import (
	"context"
	"math"
	"path/filepath"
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

func TestClaimBackfillAdvancesPastEmptyPage(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "claims.db")
	db, err := sqlite.New(ctx, path, testLogger())
	require.NoError(t, err)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	vector := pgvector.NewVector([]float32{1, 2, 3})
	var ids []uuid.UUID
	for i, outcome := range []string{"OK", "LGTM", "Use the billing cache for invoice lookups."} {
		_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
			AgentID: "claims", Decision: model.Decision{
				DecisionType: "design", Outcome: outcome, Confidence: 0.9, Embedding: &vector,
				ValidFrom: time.Unix(int64(i+1), 0).UTC(),
			},
		})
		require.NoError(t, err)
		ids = append(ids, d.ID)
	}
	// Simulate a v2 database created before the nullable marker existed.
	_, err = db.RawDB().ExecContext(ctx, "ALTER TABLE decisions DROP COLUMN empty_claims_version")
	require.NoError(t, err)
	db.Close(ctx)

	db, err = sqlite.New(ctx, path, testLogger())
	require.NoError(t, err)
	require.ErrorIs(t, db.MarkClaimExtractionEmpty(ctx, ids[0], uuid.New(), "regex-v1"), storage.ErrNotFound)
	emb := &batchCountingEmbedder{dims: 3}
	svc := New(db, emb, nil, testLogger(), nil)
	count, err := svc.BackfillClaims(ctx, 2)
	require.NoError(t, err)
	assert.Equal(t, 2, count)
	assert.Zero(t, emb.batchCalls.Load(), "no embeddings for empty extractions")
	db.Close(ctx)

	db, err = sqlite.New(ctx, path, testLogger())
	require.NoError(t, err)
	defer db.Close(ctx)
	svc = New(db, emb, nil, testLogger(), nil)
	for _, want := range []int{1, 0} {
		count, err = svc.BackfillClaims(ctx, 2)
		require.NoError(t, err)
		assert.Equal(t, want, count)
	}
	for i, id := range ids {
		has, err := db.HasClaimsForDecision(ctx, id, uuid.Nil)
		require.NoError(t, err)
		assert.Equal(t, i == 2, has, "no placeholder claims")
	}
	assert.EqualValues(t, 1, emb.batchCalls.Load())

	// A changed extraction mode can reconsider regex abstentions once.
	svc.SetClaimExtractor(stubClaimExtractor{})
	for _, want := range []int{2, 0} {
		count, err = svc.BackfillClaims(ctx, 2)
		require.NoError(t, err)
		assert.Equal(t, want, count)
	}
	assert.EqualValues(t, 1, emb.batchCalls.Load())
}

func TestClaimBackfillFailedExtractionIsRetried(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.New(ctx, ":memory:", testLogger())
	require.NoError(t, err)
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	vector := pgvector.NewVector([]float32{1, 2, 3})
	_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
		AgentID: "claims", Decision: model.Decision{DecisionType: "design", Outcome: "short", Confidence: 0.9, Embedding: &vector},
	})
	require.NoError(t, err)
	scorer := &mockConflictScorer{}
	svc := New(db, fakeEmbedder{dims: 3}, nil, testLogger(), scorer)
	svc.SetClaimExtractor(failingClaimExtractor{})
	count, err := svc.BackfillClaims(ctx, 10)
	require.NoError(t, err)
	require.Zero(t, count)
	missing, err := db.FindDecisionIDsMissingClaims(ctx, 10, svc.claimExtractionVersion())
	require.NoError(t, err)
	assert.Empty(t, missing, "normal backfill must respect retry delays")
	for attempt := 1; attempt <= 2; attempt++ {
		_, err = db.RawDB().ExecContext(ctx, "UPDATE decisions SET claim_embeddings_failed_at = datetime('now', '-1 day') WHERE id = ? AND org_id = ? AND claim_embeddings_failed_at IS NOT NULL", d.ID.String(), d.OrgID.String())
		require.NoError(t, err)
		due, err := db.FindRetriableClaimFailures(ctx, 3, 10)
		require.NoError(t, err)
		require.Len(t, due, 1)
		assert.Equal(t, attempt, due[0].Attempts)
		if attempt == 2 {
			svc.SetClaimExtractor(successfulClaimExtractor{})
		}
		count, err = svc.RetryFailedClaimEmbeddings(ctx, 10, 3)
		require.NoError(t, err)
		assert.Equal(t, attempt-1, count)
		assert.Len(t, scorer.calls, attempt-1)
	}
	has, err := db.HasClaimsForDecision(ctx, d.ID, d.OrgID)
	require.NoError(t, err)
	assert.True(t, has)
	var cleared bool
	require.NoError(t, db.RawDB().QueryRowContext(ctx, "SELECT claim_embeddings_failed_at IS NULL AND claim_embedding_attempts = 0 FROM decisions WHERE id = ? AND org_id = ?", d.ID.String(), d.OrgID.String()).Scan(&cleared))
	assert.True(t, cleared)
}

type mixedClaimVectors struct {
	fakeEmbedder
	bad []float32
}

func (m mixedClaimVectors) EmbedBatch(ctx context.Context, texts []string) ([]pgvector.Vector, error) {
	vecs, err := m.fakeEmbedder.EmbedBatch(ctx, texts)
	vecs[len(vecs)-1] = pgvector.NewVector(m.bad)
	return vecs, err
}

func TestClaimBackfillRejectsPartialVectors(t *testing.T) {
	for _, bad := range [][]float32{{1}, {0, 0, 0}, {1, 2, float32(math.NaN())}, {1, 2, float32(math.Inf(-1))}} {
		id := uuid.New()
		ms := &backfillClaimsStore{findMissingClaims: []storage.DecisionRef{{ID: id}}}
		svc := New(ms, mixedClaimVectors{fakeEmbedder{dims: 3}, bad}, nil, testLogger(), nil)
		svc.SetClaimExtractor(successfulClaimExtractor{})
		count, err := svc.BackfillClaims(t.Context(), 1)
		require.NoError(t, err)
		assert.Zero(t, count)
		assert.Zero(t, ms.insertClaimsCalls)
		assert.Equal(t, []uuid.UUID{id}, ms.markFailedCalls)
	}
}

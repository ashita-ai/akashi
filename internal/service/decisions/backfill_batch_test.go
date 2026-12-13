//go:build !lite

package decisions

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/storage"
)

// batchCapableBackfillStore extends backfillBatchStore with the optional
// batched DB write methods implemented by PostgreSQL *storage.DB.
type batchCapableBackfillStore struct {
	backfillBatchStore
	mu                 sync.Mutex
	embBatchSizes      []int
	outcomeBatchSizes  []int
	embBatchItems      []storage.EmbeddingBackfillItem
	outcomeBatchItems  []storage.EmbeddingBackfillItem
	batchErr           error
	overrideUpdatedCnt *int
}

func (m *batchCapableBackfillStore) BackfillEmbeddingsBatch(_ context.Context, items []storage.EmbeddingBackfillItem) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.embBatchSizes = append(m.embBatchSizes, len(items))
	m.embBatchItems = append(m.embBatchItems, items...)
	if m.batchErr != nil {
		return 0, m.batchErr
	}
	if m.overrideUpdatedCnt != nil {
		return *m.overrideUpdatedCnt, nil
	}
	return len(items), nil
}

func (m *batchCapableBackfillStore) BackfillOutcomeEmbeddingsBatch(_ context.Context, items []storage.EmbeddingBackfillItem) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.outcomeBatchSizes = append(m.outcomeBatchSizes, len(items))
	m.outcomeBatchItems = append(m.outcomeBatchItems, items...)
	if m.batchErr != nil {
		return 0, m.batchErr
	}
	if m.overrideUpdatedCnt != nil {
		return *m.overrideUpdatedCnt, nil
	}
	return len(items), nil
}

func TestBackfillEmbeddings_UsesBatchWriterOneCallPerChunk(t *testing.T) {
	t.Parallel()
	const total = 150
	decs := make([]storage.UnembeddedDecision, total)
	for i := range total {
		decs[i] = storage.UnembeddedDecision{
			ID:           uuid.New(),
			OrgID:        uuid.New(),
			DecisionType: "architecture",
			Outcome:      fmt.Sprintf("decision %d", i),
		}
	}
	ms := &batchCapableBackfillStore{
		backfillBatchStore: backfillBatchStore{findUnembedded: decs},
	}
	emb := &batchCountingEmbedder{dims: 3}
	svc := New(ms, emb, nil, testLogger(), nil)

	n, err := svc.BackfillEmbeddings(context.Background(), total)
	require.NoError(t, err)
	assert.Equal(t, total, n)
	assert.Equal(t, []int{64, 64, 22}, ms.embBatchSizes, "expected 1 DB batch call per 64-item chunk")
	assert.Equal(t, 0, ms.backfillCalls, "per-row BackfillEmbedding must not be called when batch interface is supported")
	require.Len(t, ms.embBatchItems, total)
	assert.Equal(t, decs[0].ID, ms.embBatchItems[0].DecisionID)
	assert.Equal(t, decs[0].OrgID, ms.embBatchItems[0].OrgID)
	assert.Equal(t, decs[total-1].ID, ms.embBatchItems[total-1].DecisionID)
}

func TestBackfillOutcomeEmbeddings_UsesBatchWriterOneCallPerChunk(t *testing.T) {
	t.Parallel()
	const total = 70
	decs := make([]storage.UnembeddedDecision, total)
	for i := range total {
		decs[i] = storage.UnembeddedDecision{
			ID:           uuid.New(),
			OrgID:        uuid.New(),
			DecisionType: "security",
			Outcome:      fmt.Sprintf("outcome %d", i),
		}
	}
	ms := &batchCapableBackfillStore{
		backfillBatchStore: backfillBatchStore{findUnembedded: decs},
	}
	emb := &batchCountingEmbedder{dims: 3}
	svc := New(ms, emb, nil, testLogger(), nil)

	n, err := svc.BackfillOutcomeEmbeddings(context.Background(), total)
	require.NoError(t, err)
	assert.Equal(t, total, n)
	assert.Equal(t, []int{64, 6}, ms.outcomeBatchSizes, "expected 1 DB batch call per 64-item chunk")
	assert.Equal(t, 0, ms.backfillCalls, "per-row BackfillOutcomeEmbedding must not be called when batch interface is supported")
	assert.Empty(t, ms.embBatchSizes, "outcome backfill must not invoke full-embedding batch writer")
}

func TestBackfillEmbeddings_BatchSkipsDimensionMismatchAndBatchErrorIsNonFatal(t *testing.T) {
	t.Parallel()
	decs := []storage.UnembeddedDecision{
		{ID: uuid.New(), OrgID: uuid.Nil, DecisionType: "arch", Outcome: "one"},
		{ID: uuid.New(), OrgID: uuid.Nil, DecisionType: "arch", Outcome: "two"},
	}

	t.Run("dimension mismatch skips batch write", func(t *testing.T) {
		t.Parallel()
		ms := &batchCapableBackfillStore{
			backfillBatchStore: backfillBatchStore{findUnembedded: decs},
		}
		svc := New(ms, &wrongDimsBatchEmbedder{dims: 3, batchDims: 5}, nil, testLogger(), nil)
		n, err := svc.BackfillEmbeddings(context.Background(), 10)
		require.NoError(t, err)
		assert.Equal(t, 0, n)
		assert.Empty(t, ms.embBatchSizes, "all-invalid chunk must not call batch writer")
	})

	t.Run("batch write error logs and continues", func(t *testing.T) {
		t.Parallel()
		ms := &batchCapableBackfillStore{
			backfillBatchStore: backfillBatchStore{findUnembedded: decs},
			batchErr:           errors.New("transient tx failure"),
		}
		svc := New(ms, &batchCountingEmbedder{dims: 3}, nil, testLogger(), nil)
		n, err := svc.BackfillEmbeddings(context.Background(), 10)
		require.NoError(t, err)
		assert.Equal(t, 0, n)
		assert.Equal(t, []int{2}, ms.embBatchSizes)
	})
}

//go:build !lite

package decisions

import (
	"context"

	"github.com/ashita-ai/akashi/internal/storage"
)

// batchEmbeddingBackfiller is an optional storage capability (implemented by
// PostgreSQL *storage.DB) that updates decision embeddings and queues
// search_outbox entries for an entire chunk in a single transaction.
type batchEmbeddingBackfiller interface {
	BackfillEmbeddingsBatch(ctx context.Context, items []storage.EmbeddingBackfillItem) (int, error)
}

// batchOutcomeEmbeddingBackfiller is an optional storage capability (implemented
// by PostgreSQL *storage.DB) that updates outcome embeddings for an entire chunk
// in a single transaction.
type batchOutcomeEmbeddingBackfiller interface {
	BackfillOutcomeEmbeddingsBatch(ctx context.Context, items []storage.EmbeddingBackfillItem) (int, error)
}

func (s *Service) backfillEmbeddingsBatchWriter() backfillBatchWriter {
	batchDB, ok := s.db.(batchEmbeddingBackfiller)
	if !ok {
		return nil
	}
	return func(ctx context.Context, items []backfillItem) (int, error) {
		return batchDB.BackfillEmbeddingsBatch(ctx, toStorageBackfillItems(items))
	}
}

func (s *Service) backfillOutcomeEmbeddingsBatchWriter() backfillBatchWriter {
	batchDB, ok := s.db.(batchOutcomeEmbeddingBackfiller)
	if !ok {
		return nil
	}
	return func(ctx context.Context, items []backfillItem) (int, error) {
		return batchDB.BackfillOutcomeEmbeddingsBatch(ctx, toStorageBackfillItems(items))
	}
}

func toStorageBackfillItems(items []backfillItem) []storage.EmbeddingBackfillItem {
	out := make([]storage.EmbeddingBackfillItem, len(items))
	for i, item := range items {
		out[i] = storage.EmbeddingBackfillItem{
			DecisionID: item.decisionID,
			OrgID:      item.orgID,
			Embedding:  item.embedding,
		}
	}
	return out
}

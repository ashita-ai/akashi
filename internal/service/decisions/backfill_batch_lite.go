//go:build lite

package decisions

func (s *Service) backfillEmbeddingsBatchWriter() backfillBatchWriter        { return nil }
func (s *Service) backfillOutcomeEmbeddingsBatchWriter() backfillBatchWriter { return nil }

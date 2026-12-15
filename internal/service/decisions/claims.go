package decisions

import (
	"context"
	"fmt"
	"math"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/conflicts"
	"github.com/ashita-ai/akashi/internal/storage"
)

// Bump the version if extraction rules change enough to revisit empty results.
// Enabling structured extraction reconsiders earlier regex abstentions.
func (s *Service) claimExtractionVersion() string {
	if s.claimExtractor != nil {
		return "llm-v1"
	}
	return "regex-v1"
}

// generateClaims extracts claims from an outcome, embeds each, and stores them
// in the decision_claims table. When an LLM extractor is configured, claims are
// extracted with categories (finding, recommendation, assessment, status).
// Otherwise falls back to regex-based SplitClaims (uncategorized).
// Returns the number of claims inserted. Empty extractions are durable too.
func (s *Service) generateClaims(ctx context.Context, decisionID, orgID uuid.UUID, outcome string) (int, error) {
	// Skip if claims already exist for this decision.
	exists, err := s.db.HasClaimsForDecision(ctx, decisionID, orgID)
	if err != nil {
		return 0, fmt.Errorf("claims: check existing: %w", err)
	}
	if exists {
		return 0, nil
	}

	type textAndCategory struct {
		text     string
		category *string // nil for regex-extracted claims
	}

	var extracted []textAndCategory
	var extractionErr error

	if s.claimExtractor != nil {
		llmClaims, err := s.claimExtractor.ExtractClaims(ctx, outcome)
		if err != nil {
			// Fall back to regex on LLM failure.
			extractionErr = err
			s.logger.Warn("claims: LLM extraction failed, falling back to regex",
				"decision_id", decisionID, "error", err)
		} else {
			for _, c := range llmClaims {
				cat := c.Category
				extracted = append(extracted, textAndCategory{text: c.Text, category: &cat})
			}
		}
	}

	// Fallback: regex-based extraction (no categories).
	if len(extracted) == 0 {
		for _, text := range conflicts.SplitClaims(outcome) {
			extracted = append(extracted, textAndCategory{text: text, category: nil})
		}
	}

	if len(extracted) == 0 {
		if extractionErr != nil {
			return 0, fmt.Errorf("claims: extraction failed and fallback was empty: %w", extractionErr)
		}
		return 0, s.db.MarkClaimExtractionEmpty(ctx, decisionID, orgID, s.claimExtractionVersion())
	}

	// Embed claims in bounded batch chunks (at most maxEmbedBatchSize per call).
	claims := make([]storage.Claim, 0, len(extracted))
	for start := 0; start < len(extracted); start += maxEmbedBatchSize {
		end := min(start+maxEmbedBatchSize, len(extracted))
		chunk := extracted[start:end]

		texts := make([]string, len(chunk))
		for i, e := range chunk {
			texts[i] = e.text
		}
		vecs, err := s.embedder.EmbedBatch(ctx, texts)
		if err != nil {
			return 0, fmt.Errorf("claims: embed batch: %w", err)
		}
		if len(vecs) != len(chunk) {
			return 0, fmt.Errorf("claims: embed batch returned %d vectors for %d inputs", len(vecs), len(chunk))
		}

		for i, e := range chunk {
			claimIdx := start + i
			// Partial inserts would hide missing claims from every subsequent retry.
			emb := vecs[i]
			if err := s.validateEmbeddingDims(emb); err != nil {
				return 0, fmt.Errorf("claims: vector %d: %w", claimIdx, err)
			}
			if isZeroVector(emb) {
				return 0, fmt.Errorf("claims: zero vector at index %d", claimIdx)
			}
			for _, value := range emb.Slice() {
				if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
					return 0, fmt.Errorf("claims: non-finite vector at index %d", claimIdx)
				}
			}
			claims = append(claims, storage.Claim{
				DecisionID: decisionID,
				OrgID:      orgID,
				ClaimIdx:   claimIdx,
				ClaimText:  e.text,
				Category:   e.category,
				Embedding:  &emb,
			})
		}
	}

	if err := s.db.InsertClaims(ctx, claims); err != nil {
		// A concurrent trace or backfill may have completed first.
		if s.isDuplicateKey(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("claims: insert: %w", err)
	}
	method := "regex"
	if s.claimExtractor != nil && extracted[0].category != nil {
		method = "llm"
	}
	s.logger.Debug("claims: generated", "decision_id", decisionID, "count", len(claims), "method", method)
	return len(claims), nil
}

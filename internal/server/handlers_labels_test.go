package server

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/ashita-ai/akashi/internal/storage"
)

func TestSummarizeScorerLabels(t *testing.T) {
	empty := summarizeScorerLabels(nil)
	assert.Zero(t, empty.TotalLabeled)
	assert.NotEmpty(t, empty.Message)
	assert.Empty(t, empty.ByScoringMethod)

	result := summarizeScorerLabels(map[string]storage.ConflictLabelCounts{
		"binding_v1":           {Genuine: 3, Total: 3},
		"binding_extracted_v1": {RelatedNotContradicting: 1, UnrelatedFalsePositive: 1, Total: 2},
	})
	assert.Empty(t, result.Message)
	assert.Equal(t, scorerMetrics{Precision: 0.6, TruePositives: 3, FalsePositives: 2, TotalLabeled: 5}, result.scorerMetrics)
	assert.Equal(t, scorerMetrics{Precision: 1, TruePositives: 3, TotalLabeled: 3}, result.ByScoringMethod["binding_v1"])
	assert.Equal(t, scorerMetrics{FalsePositives: 2, TotalLabeled: 2}, result.ByScoringMethod["binding_extracted_v1"])
}

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/conflicts"
)

// TestLiteADRProseBaseline guards order symmetry and zero false positives on
// real architectural prose derived from adrs/ADR-001 through ADR-019.
func TestLiteADRProseBaseline(t *testing.T) {
	path := filepath.Join("testdata", "adr-prose-pairs.jsonl")
	f, err := os.Open(path) // #nosec G304 -- static fixture path in testdata
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	pairs, err := readLitePairs(t.Context(), f)
	require.NoError(t, err)
	require.Len(t, pairs, 38)

	forward := conflicts.EvaluateLite(pairs)
	m := conflicts.ComputeMetrics(forward)

	// Self-contained mode must stay high-precision on real architectural prose
	// rather than spamming false positives on complementary decisions.
	assert.Equal(t, 0, m.FalsePositives, "unexpected false positive on real ADR prose")
	assert.Equal(t, 19, m.TrueNegatives)

	// Reversing every pair must produce identical alerts.
	reversed := make([]conflicts.EvalPair, len(pairs))
	for i, p := range pairs {
		p.Input = reverseInput(p.Input)
		reversed[i] = p
	}
	back := conflicts.EvaluateLite(reversed)
	for i := range forward {
		assert.Equal(t, forward[i].ConflictActual, back[i].ConflictActual,
			"order asymmetry on %s", pairs[i].Label)
	}
}

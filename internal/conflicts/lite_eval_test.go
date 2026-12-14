//go:build !lite

package conflicts

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEvaluateLite(t *testing.T) {
	base := ValidateInput{OutcomeA: "Enable TLS.", OutcomeB: "Disable TLS.", TypeA: "policy", TypeB: "policy", ProjectA: "billing", ProjectB: "billing"}
	otherProject, otherType := base, base
	otherProject.ProjectB = "analytics"
	otherType.TypeB = "security"
	results := EvaluateLite([]EvalPair{
		{Input: base, ExpectedRelationship: "contradiction"},
		{Input: otherType, ExpectedRelationship: "contradiction"},
		{Input: otherProject, ExpectedRelationship: "unrelated"},
		{Input: base, ExpectedRelationship: "supersession"},
	})
	require.Len(t, results, 4)
	assert.True(t, results[0].Correct)
	assert.False(t, results[1].ConflictActual)
	assert.False(t, results[2].ConflictActual)
	assert.False(t, results[3].ConflictExpected)
	m := ComputeMetrics(results)
	assert.Equal(t, 1, m.TruePositives)
	assert.Equal(t, 1, m.FalsePositives)
	assert.Equal(t, 1, m.TrueNegatives)
	assert.Equal(t, 1, m.FalseNegatives)
}

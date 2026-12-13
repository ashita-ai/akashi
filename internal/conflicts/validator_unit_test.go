package conflicts

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestIsWorkflowPair_TemporalAndNoArchitecture(t *testing.T) {
	earlier := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	later := earlier.Add(time.Hour)

	tests := []struct {
		name     string
		typeA    string
		typeB    string
		createdA time.Time
		createdB time.Time
		want     bool
	}{
		{"review then bug_fix", "code_review", "bug_fix", earlier, later, true},
		{"investigation then fix", "investigation", "fix", earlier, later, true},
		{"planning then implementation", "planning", "implementation", earlier, later, true},
		{"reversed args but review is earlier", "bug_fix", "code_review", later, earlier, true},
		{"reverse temporal order (fix then review) is false", "bug_fix", "code_review", earlier, later, false},
		{"reverse temporal order (impl then planning) is false", "implementation", "planning", earlier, later, false},
		// ADR-019: architecture × code_review is the #1 contradiction cell (4.62x lift).
		{"code_review then architecture is false (ADR-019)", "code_review", "architecture", earlier, later, false},
		{"assessment then architecture is false (ADR-019)", "assessment", "architecture", earlier, later, false},
		{"analysis then architecture is false (ADR-019)", "analysis", "architecture", earlier, later, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isWorkflowPair(tc.typeA, tc.typeB, tc.createdA, tc.createdB))
		})
	}
}

func TestFormatPrompt_NoHighOutcomeSimilarityAndDirectionalWorkflow(t *testing.T) {
	earlier := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	later := earlier.Add(time.Hour)

	// ADR-017: HIGH OUTCOME SIMILARITY must never appear even at 0.95 similarity.
	prompt := formatPrompt(ValidateInput{
		OutcomeA:          "Use Redis for caching",
		OutcomeB:          "Do not use Redis for caching",
		TypeA:             "architecture",
		TypeB:             "architecture",
		AgentA:            "agent-a",
		AgentB:            "agent-b",
		CreatedA:          earlier,
		CreatedB:          later,
		OutcomeSimilarity: 0.95,
	})
	assert.NotContains(t, prompt, "HIGH OUTCOME SIMILARITY")

	// Reverse workflow order (bug_fix before code_review) must NOT emit WORKFLOW PATTERN.
	revPrompt := formatPrompt(ValidateInput{
		OutcomeA: "Fixed auth bug",
		OutcomeB: "Code review rejects auth fix",
		TypeA:    "bug_fix",
		TypeB:    "code_review",
		AgentA:   "coder",
		AgentB:   "reviewer",
		CreatedA: earlier,
		CreatedB: later,
	})
	assert.NotContains(t, revPrompt, "WORKFLOW PATTERN")

	// Forward workflow order (code_review before bug_fix) emits WORKFLOW PATTERN.
	fwdPrompt := formatPrompt(ValidateInput{
		OutcomeA: "Found auth bug",
		OutcomeB: "Fixed auth bug",
		TypeA:    "code_review",
		TypeB:    "bug_fix",
		AgentA:   "reviewer",
		AgentB:   "coder",
		CreatedA: earlier,
		CreatedB: later,
	})
	assert.Contains(t, fwdPrompt, "WORKFLOW PATTERN")
}

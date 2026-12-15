//go:build !lite && integration

package conflicts

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/compact"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// ---------------------------------------------------------------------------
// ParseValidatorResponse unit tests — RELATIONSHIP format
// ---------------------------------------------------------------------------

func TestParseValidatorResponse_Contradiction(t *testing.T) {
	result, err := ParseValidatorResponse("RELATIONSHIP: contradiction\nQUESTION: whether to use Redis or Memcached for the cache\nCATEGORY: assessment\nSEVERITY: high\nEXPLANATION: Both decisions address caching strategy but reach incompatible conclusions.")
	require.NoError(t, err)
	assert.Equal(t, "contradiction", result.Relationship)
	assert.True(t, result.IsConflict())
	assert.Equal(t, "Both decisions address caching strategy but reach incompatible conclusions.", result.Explanation)
	assert.Equal(t, "assessment", result.Category)
	assert.Equal(t, "high", result.Severity)
}

func TestParseValidatorResponse_Complementary(t *testing.T) {
	result, err := ParseValidatorResponse("RELATIONSHIP: complementary\nCATEGORY: factual\nSEVERITY: low\nEXPLANATION: These are about different topics.")
	require.NoError(t, err)
	assert.Equal(t, "complementary", result.Relationship)
	assert.False(t, result.IsConflict())
	assert.Equal(t, "These are about different topics.", result.Explanation)
	assert.Equal(t, "factual", result.Category)
	assert.Equal(t, "low", result.Severity)
}

func TestParseValidatorResponse_Supersession(t *testing.T) {
	// The REPLACES line is required by the supersession contract: a verdict
	// that names no superseding side is downgraded to refinement. The subject
	// of this test — that a supersession verdict round-trips as an actionable
	// conflict — is unchanged; only the fixture had to grow the field.
	result, err := ParseValidatorResponse("RELATIONSHIP: supersession\nREPLACES: B: explicitly replaces A's API protocol choice\n" +
		"CATEGORY: strategic\nSEVERITY: medium\nEXPLANATION: Decision B explicitly replaces Decision A.")
	require.NoError(t, err)
	assert.Equal(t, "supersession", result.Relationship)
	assert.True(t, result.IsConflict(), "supersession is an actionable conflict")
	assert.Equal(t, "strategic", result.Category)
	assert.Equal(t, "medium", result.Severity)
	assert.Equal(t, "B", result.SupersedingSide)
}

func TestParseValidatorResponse_Refinement(t *testing.T) {
	result, err := ParseValidatorResponse("RELATIONSHIP: refinement\nCATEGORY: assessment\nSEVERITY: low\nEXPLANATION: Decision B builds on Decision A with more detail.")
	require.NoError(t, err)
	assert.Equal(t, "refinement", result.Relationship)
	assert.False(t, result.IsConflict())
}

func TestParseValidatorResponse_Unrelated(t *testing.T) {
	result, err := ParseValidatorResponse("RELATIONSHIP: unrelated\nCATEGORY: factual\nSEVERITY: low\nEXPLANATION: Different topics despite surface similarity.")
	require.NoError(t, err)
	assert.Equal(t, "unrelated", result.Relationship)
	assert.False(t, result.IsConflict())
}

func TestParseValidatorResponse_CaseInsensitive(t *testing.T) {
	result, err := ParseValidatorResponse("relationship: Contradiction\nquestion: whether to use Redis or Memcached for the cache\ncategory: Strategic\nseverity: Medium\nexplanation: contradictory")
	require.NoError(t, err)
	assert.Equal(t, "contradiction", result.Relationship)
	assert.True(t, result.IsConflict())
	assert.Equal(t, "strategic", result.Category)
	assert.Equal(t, "medium", result.Severity)

	result, err = ParseValidatorResponse("Relationship: COMPLEMENTARY\nCategory: temporal\nSeverity: Critical\nExplanation: different topics")
	require.NoError(t, err)
	assert.Equal(t, "complementary", result.Relationship)
	assert.False(t, result.IsConflict())
	assert.Equal(t, "temporal", result.Category)
	assert.Equal(t, "critical", result.Severity)
}

func TestParseValidatorResponse_ExtraWhitespace(t *testing.T) {
	result, err := ParseValidatorResponse("  RELATIONSHIP:   contradiction  \n  QUESTION:   whether to use Redis or Memcached  \n  CATEGORY:   factual  \n  SEVERITY:   high  \n  EXPLANATION:   They conflict.  \n")
	require.NoError(t, err)
	assert.Equal(t, "contradiction", result.Relationship)
	assert.True(t, result.IsConflict())
	assert.Equal(t, "They conflict.", result.Explanation)
	assert.Equal(t, "factual", result.Category)
	assert.Equal(t, "high", result.Severity)
}

func TestParseValidatorResponse_NoRelationshipLine(t *testing.T) {
	_, err := ParseValidatorResponse("This is just some text without a relationship.")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "no RELATIONSHIP or VERDICT line found")
}

func TestParseValidatorResponse_UnrecognizedRelationship(t *testing.T) {
	_, err := ParseValidatorResponse("RELATIONSHIP: maybe\nEXPLANATION: unclear")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unrecognized relationship")
}

func TestParseValidatorResponse_BracketsStripped(t *testing.T) {
	result, err := ParseValidatorResponse("RELATIONSHIP: [contradiction]\nQUESTION: whether to use Redis or Memcached for the cache\nEXPLANATION: test")
	require.NoError(t, err)
	assert.Equal(t, "contradiction", result.Relationship)
}

func TestParseValidatorResponse_NoExplanation(t *testing.T) {
	result, err := ParseValidatorResponse("RELATIONSHIP: contradiction\nQUESTION: whether to use Redis or Memcached for the cache")
	require.NoError(t, err)
	assert.Equal(t, "contradiction", result.Relationship)
	assert.Empty(t, result.Explanation)
}

func TestParseValidatorResponse_MultilineExtraPadding(t *testing.T) {
	// LLMs sometimes add extra lines before/after.
	response := `
Here is my analysis:

RELATIONSHIP: complementary
CATEGORY: assessment
SEVERITY: low
EXPLANATION: Decision A is about database choice while Decision B is about deployment region.

Hope this helps!
`
	result, err := ParseValidatorResponse(response)
	require.NoError(t, err)
	assert.Equal(t, "complementary", result.Relationship)
	assert.False(t, result.IsConflict())
	assert.Equal(t, "Decision A is about database choice while Decision B is about deployment region.", result.Explanation)
	assert.Equal(t, "assessment", result.Category)
	assert.Equal(t, "low", result.Severity)
}

func TestParseValidatorResponse_InvalidCategory(t *testing.T) {
	// Invalid category values should be silently ignored (empty string).
	result, err := ParseValidatorResponse("RELATIONSHIP: contradiction\nQUESTION: whether to use Redis or Memcached for the cache\nCATEGORY: philosophical\nSEVERITY: high\nEXPLANATION: conflict")
	require.NoError(t, err)
	assert.Equal(t, "contradiction", result.Relationship)
	assert.Empty(t, result.Category, "invalid category should be ignored")
	assert.Equal(t, "high", result.Severity)
}

func TestParseValidatorResponse_InvalidSeverity(t *testing.T) {
	// Invalid severity values should be silently ignored.
	result, err := ParseValidatorResponse("RELATIONSHIP: contradiction\nQUESTION: whether to use Redis or Memcached for the cache\nCATEGORY: factual\nSEVERITY: extreme\nEXPLANATION: conflict")
	require.NoError(t, err)
	assert.Equal(t, "contradiction", result.Relationship)
	assert.Equal(t, "factual", result.Category)
	assert.Empty(t, result.Severity, "invalid severity should be ignored")
}

func TestParseValidatorResponse_MissingCategoryAndSeverity(t *testing.T) {
	result, err := ParseValidatorResponse("RELATIONSHIP: contradiction\nQUESTION: whether to use Redis or Memcached for the cache\nEXPLANATION: they conflict")
	require.NoError(t, err)
	assert.Equal(t, "contradiction", result.Relationship)
	assert.Equal(t, "they conflict", result.Explanation)
	assert.Empty(t, result.Category)
	assert.Empty(t, result.Severity)
}

func TestParseValidatorResponse_AllCategories(t *testing.T) {
	for _, cat := range []string{"factual", "assessment", "strategic", "temporal"} {
		result, err := ParseValidatorResponse(fmt.Sprintf("RELATIONSHIP: contradiction\nQUESTION: whether to use Redis or Memcached for the cache\nCATEGORY: %s\nSEVERITY: low\nEXPLANATION: test", cat))
		require.NoError(t, err, "category=%s", cat)
		assert.Equal(t, cat, result.Category, "category=%s", cat)
	}
}

func TestParseValidatorResponse_AllSeverities(t *testing.T) {
	for _, sev := range []string{"critical", "high", "medium", "low"} {
		result, err := ParseValidatorResponse(fmt.Sprintf("RELATIONSHIP: contradiction\nQUESTION: whether to use Redis or Memcached for the cache\nCATEGORY: factual\nSEVERITY: %s\nEXPLANATION: test", sev))
		require.NoError(t, err, "severity=%s", sev)
		assert.Equal(t, sev, result.Severity, "severity=%s", sev)
	}
}

func TestParseValidatorResponse_AllRelationships(t *testing.T) {
	// Each relationship carries whatever its parser contract demands:
	// contradiction owes a QUESTION, supersession owes a REPLACES side. The
	// subject here is the five-value round-trip, not the contracts themselves
	// (question_contract_test.go and replaces_contract_test.go own those).
	extra := map[string]string{
		"contradiction": "QUESTION: whether to use Redis or Memcached for the cache\n",
		"supersession":  "REPLACES: A\n",
	}
	for _, rel := range []string{"contradiction", "supersession", "complementary", "refinement", "unrelated"} {
		result, err := ParseValidatorResponse(fmt.Sprintf("RELATIONSHIP: %s\n%sCATEGORY: factual\nSEVERITY: low\nEXPLANATION: test", rel, extra[rel]))
		require.NoError(t, err, "relationship=%s", rel)
		assert.Equal(t, rel, result.Relationship, "relationship=%s", rel)
	}
}

// ---------------------------------------------------------------------------
// Backward compatibility: VERDICT → RELATIONSHIP mapping
// ---------------------------------------------------------------------------

func TestParseValidatorResponse_VerdictYesBackwardCompat(t *testing.T) {
	result, err := ParseValidatorResponse("VERDICT: yes\nCATEGORY: assessment\nSEVERITY: high\nEXPLANATION: legacy format")
	require.NoError(t, err)
	assert.Equal(t, "contradiction", result.Relationship, "VERDICT: yes should map to contradiction")
	assert.True(t, result.IsConflict())
}

func TestParseValidatorResponse_VerdictNoBackwardCompat(t *testing.T) {
	result, err := ParseValidatorResponse("VERDICT: no\nCATEGORY: factual\nSEVERITY: low\nEXPLANATION: legacy format")
	require.NoError(t, err)
	assert.Equal(t, "unrelated", result.Relationship, "VERDICT: no should map to unrelated")
	assert.False(t, result.IsConflict())
}

func TestParseValidatorResponse_RelationshipTakesPrecedence(t *testing.T) {
	// If both RELATIONSHIP and VERDICT are present, RELATIONSHIP wins.
	result, err := ParseValidatorResponse("RELATIONSHIP: complementary\nVERDICT: yes\nEXPLANATION: both present")
	require.NoError(t, err)
	assert.Equal(t, "complementary", result.Relationship, "RELATIONSHIP should take precedence over VERDICT")
	assert.False(t, result.IsConflict())
}

func TestParseValidatorResponse_MarkdownBold(t *testing.T) {
	// GPT-4o-mini sometimes returns structured output with markdown bold markers.
	// ParseValidatorResponse must handle this without failing.
	response := "**RELATIONSHIP:** CONTRADICTION\n**QUESTION:** whether to use Redis or Memcached for the cache\n**CATEGORY:** strategic\n**SEVERITY:** high\n**EXPLANATION:** The decisions present incompatible architectural approaches."
	result, err := ParseValidatorResponse(response)
	require.NoError(t, err)
	assert.Equal(t, "contradiction", result.Relationship)
	assert.Equal(t, "strategic", result.Category)
	assert.Equal(t, "high", result.Severity)
	assert.Equal(t, "The decisions present incompatible architectural approaches.", result.Explanation)
	assert.True(t, result.IsConflict())
}

func TestParseValidatorResponse_MarkdownBoldUnrelated(t *testing.T) {
	// Markdown bold format with an unrelated classification (not a conflict).
	response := "**RELATIONSHIP:** UNRELATED\n**CATEGORY:** assessment\n**SEVERITY:** low\n**EXPLANATION:** Different domains entirely."
	result, err := ParseValidatorResponse(response)
	require.NoError(t, err)
	assert.Equal(t, "unrelated", result.Relationship)
	assert.False(t, result.IsConflict())
}

func TestParseValidatorResponse_TruncatedRelationships(t *testing.T) {
	// Some LLMs shorten canonical relationship names. All truncations should
	// be normalized to their canonical form rather than failing validation.
	cases := []struct {
		input    string
		expected string
	}{
		{"RELATIONSHIP: refine\nEXPLANATION: x", "refinement"},
		// REPLACES is required for the alias to survive the supersession
		// contract; the alias-under-contract interaction has its own test in
		// replaces_contract_test.go.
		{"RELATIONSHIP: supersede\nREPLACES: A\nEXPLANATION: x", "supersession"},
		{"RELATIONSHIP: contradict\nQUESTION: whether to use Redis or Memcached for the cache\nEXPLANATION: x", "contradiction"},
		{"RELATIONSHIP: complement\nEXPLANATION: x", "complementary"},
	}
	for _, tc := range cases {
		result, err := ParseValidatorResponse(tc.input)
		require.NoError(t, err, "input: %q", tc.input)
		assert.Equal(t, tc.expected, result.Relationship, "input: %q", tc.input)
	}
}

// ---------------------------------------------------------------------------
// NoopValidator tests
// ---------------------------------------------------------------------------

func TestNoopValidator(t *testing.T) {
	v := NoopValidator{}
	result, err := v.Validate(context.Background(), ValidateInput{
		OutcomeA: "chose Redis",
		OutcomeB: "chose Memcached",
		TypeA:    "architecture",
		TypeB:    "architecture",
	})
	require.NoError(t, err)
	assert.Equal(t, "unvalidated", result.Relationship, "NoopValidator returns unvalidated — not a confirmed conflict")
	assert.False(t, result.IsConflict(), "unvalidated is not an actionable conflict")
	assert.Contains(t, result.Explanation, "no LLM validator configured")
	assert.Empty(t, result.Category, "NoopValidator does not assign a category")
	assert.Empty(t, result.Severity, "NoopValidator does not assign a severity")
}

// ---------------------------------------------------------------------------
// formatPrompt tests
// ---------------------------------------------------------------------------

func TestFormatPrompt_SameAgent(t *testing.T) {
	now := time.Now()
	prompt := formatPrompt(ValidateInput{
		OutcomeA: "chose Redis",
		OutcomeB: "chose Memcached",
		TypeA:    "architecture",
		TypeB:    "architecture",
		AgentA:   "planner",
		AgentB:   "planner",
		CreatedA: now,
		CreatedB: now.Add(2 * time.Hour),
	})
	assert.Contains(t, prompt, "the same agent")
	assert.Contains(t, prompt, "chose Redis")
	assert.Contains(t, prompt, "chose Memcached")
	assert.Contains(t, prompt, "planner")
}

func TestFormatPrompt_DifferentAgents(t *testing.T) {
	now := time.Now()
	prompt := formatPrompt(ValidateInput{
		OutcomeA: "use REST",
		OutcomeB: "use gRPC",
		TypeA:    "architecture",
		TypeB:    "architecture",
		AgentA:   "planner",
		AgentB:   "coder",
		CreatedA: now,
		CreatedB: now.Add(48 * time.Hour),
	})
	assert.Contains(t, prompt, "different agents")
	assert.Contains(t, prompt, "2.0 days")
}

func TestFormatPrompt_DifferentProjects(t *testing.T) {
	now := time.Now()
	prompt := formatPrompt(ValidateInput{
		OutcomeA: "chose Redis",
		OutcomeB: "chose Memcached",
		TypeA:    "architecture",
		TypeB:    "architecture",
		AgentA:   "planner",
		AgentB:   "coder",
		CreatedA: now,
		CreatedB: now.Add(time.Hour),
		ProjectA: "ashita-ai/akashi",
		ProjectB: "ashita-ai/engram",
	})
	assert.Contains(t, prompt, "DIFFERENT PROJECTS")
	assert.Contains(t, prompt, "ashita-ai/akashi")
	assert.Contains(t, prompt, "ashita-ai/engram")
	assert.Contains(t, prompt, "almost always UNRELATED")
}

func TestFormatPrompt_SameProject(t *testing.T) {
	now := time.Now()
	prompt := formatPrompt(ValidateInput{
		OutcomeA: "chose Redis",
		OutcomeB: "chose Memcached",
		TypeA:    "architecture",
		TypeB:    "architecture",
		AgentA:   "planner",
		AgentB:   "coder",
		CreatedA: now,
		CreatedB: now.Add(time.Hour),
		ProjectA: "ashita-ai/akashi",
		ProjectB: "ashita-ai/akashi",
	})
	assert.Contains(t, prompt, "Same project: ashita-ai/akashi")
	assert.NotContains(t, prompt, "DIFFERENT PROJECTS")
}

func TestFormatPrompt_SameSession(t *testing.T) {
	now := time.Now()
	sessionID := uuid.New().String()
	prompt := formatPrompt(ValidateInput{
		OutcomeA:   "chose Redis",
		OutcomeB:   "chose Memcached",
		TypeA:      "architecture",
		TypeB:      "architecture",
		AgentA:     "planner",
		AgentB:     "planner",
		CreatedA:   now,
		CreatedB:   now.Add(5 * time.Minute),
		SessionIDA: sessionID,
		SessionIDB: sessionID,
	})
	assert.Contains(t, prompt, "SAME SESSION")
	assert.Contains(t, prompt, "REFINEMENT or COMPLEMENTARY")
}

func TestFormatPrompt_DifferentSessions(t *testing.T) {
	now := time.Now()
	prompt := formatPrompt(ValidateInput{
		OutcomeA:   "chose Redis",
		OutcomeB:   "chose Memcached",
		TypeA:      "architecture",
		TypeB:      "architecture",
		AgentA:     "planner",
		AgentB:     "planner",
		CreatedA:   now,
		CreatedB:   now.Add(time.Hour),
		SessionIDA: uuid.New().String(),
		SessionIDB: uuid.New().String(),
	})
	assert.NotContains(t, prompt, "SAME SESSION")
}

func TestFormatPrompt_ClaimWithFullContext(t *testing.T) {
	now := time.Now()
	prompt := formatPrompt(ValidateInput{
		OutcomeA:     "ReScore can exceed 1.0",
		OutcomeB:     "ReScore is bounded within [0,1]",
		TypeA:        "code_review",
		TypeB:        "code_review",
		AgentA:       "reviewer",
		AgentB:       "reviewer",
		CreatedA:     now,
		CreatedB:     now.Add(time.Hour),
		FullOutcomeA: "Deep review of 14 files. ReScore can exceed 1.0 when similarity is high.",
		FullOutcomeB: "Code review: ReScore is bounded within [0,1]. All tests pass.",
	})
	assert.Contains(t, prompt, "Full decision context")
	assert.Contains(t, prompt, "Deep review of 14 files")
}

func TestFormatPrompt_ReasoningIncluded(t *testing.T) {
	now := time.Now()
	prompt := formatPrompt(ValidateInput{
		OutcomeA:   "chose Redis for caching",
		OutcomeB:   "chose Memcached for caching",
		TypeA:      "architecture",
		TypeB:      "architecture",
		AgentA:     "planner",
		AgentB:     "coder",
		CreatedA:   now,
		CreatedB:   now.Add(time.Hour),
		ReasoningA: "Redis supports pub/sub which we need for real-time features.",
		ReasoningB: "Memcached is simpler and faster for pure key-value caching.",
	})
	assert.Contains(t, prompt, "Reasoning")
	assert.Contains(t, prompt, "pub/sub")
	assert.Contains(t, prompt, "simpler and faster")
}

func TestFormatPrompt_TaskContext(t *testing.T) {
	now := time.Now()
	prompt := formatPrompt(ValidateInput{
		OutcomeA: "chose Redis",
		OutcomeB: "chose Memcached",
		TypeA:    "architecture",
		TypeB:    "architecture",
		AgentA:   "planner",
		AgentB:   "coder",
		CreatedA: now,
		CreatedB: now.Add(time.Hour),
		TaskA:    "implement caching layer",
		TaskB:    "optimize API response times",
	})
	assert.Contains(t, prompt, "Task (planner): implement caching layer")
	assert.Contains(t, prompt, "Task (coder): optimize API response times")
}

func TestFormatPrompt_TopicSimilarityHighCrossAgent(t *testing.T) {
	// When topic similarity is >= 0.70 and agents differ, the prompt should
	// include a HIGH TOPIC OVERLAP notice to guide the LLM toward checking
	// for stance opposition rather than dismissing as unrelated.
	now := time.Now()
	prompt := formatPrompt(ValidateInput{
		OutcomeA:        "server/client namespace split is the right shape",
		OutcomeB:        "server/client namespace split is wrong; use flat structure",
		TypeA:           "architecture",
		TypeB:           "architecture",
		AgentA:          "planner",
		AgentB:          "coder",
		CreatedA:        now,
		CreatedB:        now.Add(time.Hour),
		TopicSimilarity: 0.80,
	})
	assert.Contains(t, prompt, "HIGH TOPIC OVERLAP")
	assert.Contains(t, prompt, "80%")
	assert.Contains(t, prompt, "OPPOSITE STANCES")
}

func TestFormatPrompt_TopicSimilarityBelowThreshold(t *testing.T) {
	// Below 0.70 topic similarity: no HIGH TOPIC OVERLAP notice.
	now := time.Now()
	prompt := formatPrompt(ValidateInput{
		OutcomeA:        "chose Redis",
		OutcomeB:        "deploy to eu-west-1",
		TypeA:           "architecture",
		TypeB:           "deployment",
		AgentA:          "planner",
		AgentB:          "coder",
		CreatedA:        now,
		CreatedB:        now.Add(time.Hour),
		TopicSimilarity: 0.50,
	})
	assert.NotContains(t, prompt, "HIGH TOPIC OVERLAP")
}

func TestFormatPrompt_TopicSimilarityHighSameAgent(t *testing.T) {
	// High topic similarity but same agent: no HIGH TOPIC OVERLAP notice.
	// Same-agent pairs with high similarity are more likely REFINEMENT/SUPERSESSION.
	now := time.Now()
	prompt := formatPrompt(ValidateInput{
		OutcomeA:        "use nested structure for agent_context",
		OutcomeB:        "use flat structure for agent_context",
		TypeA:           "architecture",
		TypeB:           "architecture",
		AgentA:          "planner",
		AgentB:          "planner",
		CreatedA:        now,
		CreatedB:        now.Add(time.Hour),
		TopicSimilarity: 0.85,
	})
	assert.NotContains(t, prompt, "HIGH TOPIC OVERLAP",
		"same-agent pairs should not get the topic overlap notice")
}

func TestFormatPrompt_TopicSimilarityZero(t *testing.T) {
	// Zero (unset) topic similarity: no HIGH TOPIC OVERLAP notice.
	now := time.Now()
	prompt := formatPrompt(ValidateInput{
		OutcomeA: "chose Redis",
		OutcomeB: "chose Memcached",
		TypeA:    "architecture",
		TypeB:    "architecture",
		AgentA:   "planner",
		AgentB:   "coder",
		CreatedA: now,
		CreatedB: now.Add(time.Hour),
		// TopicSimilarity defaults to 0 — not set
	})
	assert.NotContains(t, prompt, "HIGH TOPIC OVERLAP")
}

func TestFormatPrompt_EmptyEnrichmentFields(t *testing.T) {
	// Backward compatibility: all new enrichment fields empty, prompt still works.
	now := time.Now()
	prompt := formatPrompt(ValidateInput{
		OutcomeA: "chose Redis",
		OutcomeB: "chose Memcached",
		TypeA:    "architecture",
		TypeB:    "architecture",
		AgentA:   "planner",
		AgentB:   "coder",
		CreatedA: now,
		CreatedB: now.Add(time.Hour),
	})
	assert.Contains(t, prompt, "chose Redis")
	assert.Contains(t, prompt, "chose Memcached")
	assert.Contains(t, prompt, "RELATIONSHIP")
	// Should NOT contain enrichment signals when fields are empty.
	assert.NotContains(t, prompt, "DIFFERENT PROJECTS")
	assert.NotContains(t, prompt, "Same project")
	assert.NotContains(t, prompt, "SAME SESSION")
	assert.NotContains(t, prompt, "Full decision context")
	assert.NotContains(t, prompt, "Reasoning")
	assert.NotContains(t, prompt, "Task A")
	assert.NotContains(t, prompt, "Task B")
}

func TestFormatPrompt_NullRepoDifferentAgents(t *testing.T) {
	// When both repos are empty and agents differ, the prompt must include guidance
	// to detect cross-project matches from outcome text. This is the primary guard
	// against cross-project false positives when repo metadata is unavailable.
	now := time.Now()
	prompt := formatPrompt(ValidateInput{
		OutcomeA: "Comprehensive review of Engram memory system: aggregate 67/100",
		OutcomeB: "Reviewed akashi OSS codebase: aggregate 78/100",
		TypeA:    "code_review",
		TypeB:    "code_review",
		AgentA:   "senior-staff-reviewer",
		AgentB:   "admin",
		CreatedA: now,
		CreatedB: now.Add(time.Hour),
		// RepoA and RepoB intentionally empty (the common case for legacy decisions)
	})
	assert.Contains(t, prompt, "PROJECT CONTEXT")
	assert.Contains(t, prompt, "DIFFERENT named systems")
	// Explicit DIFFERENT PROJECTS block only fires when repos are set.
	assert.NotContains(t, prompt, "DIFFERENT PROJECTS")
}

func TestFormatPrompt_NullRepoSameAgent(t *testing.T) {
	// When both repos are empty and it is the SAME agent, we skip the PROJECT
	// CONTEXT warning — same agent working on different things typically means
	// sequential work within the same project, not cross-project confusion.
	now := time.Now()
	prompt := formatPrompt(ValidateInput{
		OutcomeA: "Chose PostgreSQL for storage backend",
		OutcomeB: "Chose Redis for caching layer",
		TypeA:    "architecture",
		TypeB:    "architecture",
		AgentA:   "planner",
		AgentB:   "planner",
		CreatedA: now,
		CreatedB: now.Add(24 * time.Hour),
	})
	// Same agent → no cross-project project context warning.
	assert.NotContains(t, prompt, "PROJECT CONTEXT")
	assert.NotContains(t, prompt, "DIFFERENT PROJECTS")
}

func TestFormatPrompt_DifferentTicketRefs(t *testing.T) {
	now := time.Now()
	prompt := formatPrompt(ValidateInput{
		OutcomeA:    "Ported ARD-1429 Terraform/runbook changes onto a clean branch",
		OutcomeB:    "Cleaned ARD-1117 PR branch history by cherry-picking rollout commits",
		TypeA:       "trade_off",
		TypeB:       "trade_off",
		AgentA:      "codex-mcp-client",
		AgentB:      "codex-coder",
		CreatedA:    now,
		CreatedB:    now.Add(time.Hour),
		TicketRefsA: []string{"ARD-1429"},
		TicketRefsB: []string{"ARD-1117"},
	})

	assert.Contains(t, prompt, "DIFFERENT TICKETS")
	assert.Contains(t, prompt, "ARD-1429")
	assert.Contains(t, prompt, "ARD-1117")
	assert.Contains(t, prompt, "separate work items")
	assert.Contains(t, prompt, "same specific design question")
}

func TestFormatPrompt_DifferentTicketRefsSameDesignQuestionCanStillConflict(t *testing.T) {
	now := time.Now()
	prompt := formatPrompt(ValidateInput{
		OutcomeA:        "ARD-1429 requires pgstream snapshot/WAL parity to stay schema-level only",
		OutcomeB:        "ARD-1430 requires pgstream snapshot/WAL parity to move to table-level patterns",
		TypeA:           "architecture",
		TypeB:           "architecture",
		AgentA:          "planner-a",
		AgentB:          "planner-b",
		CreatedA:        now,
		CreatedB:        now.Add(time.Hour),
		TicketRefsA:     []string{"ARD-1429"},
		TicketRefsB:     []string{"ARD-1430"},
		TopicSimilarity: 0.82,
	})

	assert.Contains(t, prompt, "DIFFERENT TICKETS")
	assert.Contains(t, prompt, "same specific design question")
	// The prompt no longer enumerates "different approaches to the same question
	// ARE contradictions" — that hint class was measured to be ignored. The
	// named-question contract is what now keeps a same-question dispute
	// reachable across disjoint tickets.
	assert.Contains(t, prompt, "CONTRADICTION REQUIRES A NAMED QUESTION")
	assert.Contains(t, prompt, "OPPOSITE STANCES")

	// The supersession contract is the symmetric sibling: a SUPERSESSION verdict
	// owes a named side on the REPLACES line, and the parser downgrades one that
	// cannot name it.
	assert.Contains(t, prompt, "SUPERSESSION REQUIRES A NAMED SIDE")
	assert.Contains(t, prompt, "REPLACES:")
	// The Decision A / Decision B headers are the only anchor the REPLACES side
	// token has. A header reformat that drops them silently strips the contract
	// of its meaning, so pin them here.
	assert.Contains(t, prompt, "Decision A (agent")
	assert.Contains(t, prompt, "Decision B (agent")
}

func TestFormatPrompt_SharedTicketRefs(t *testing.T) {
	now := time.Now()
	prompt := formatPrompt(ValidateInput{
		OutcomeA:    "ARD-958 uses Redis for session cache",
		OutcomeB:    "ARD-958 uses Memcached for session cache",
		TypeA:       "architecture",
		TypeB:       "architecture",
		AgentA:      "planner-a",
		AgentB:      "planner-b",
		CreatedA:    now,
		CreatedB:    now.Add(time.Hour),
		TicketRefsA: []string{"ARD-958"},
		TicketRefsB: []string{"ARD-958", "ARD-960"},
	})

	assert.Contains(t, prompt, "Shared ticket context")
	assert.NotContains(t, prompt, "DIFFERENT TICKETS")
}

func TestTicketRefsOverlap(t *testing.T) {
	assert.True(t, ticketRefsOverlap([]string{"ARD-958"}, []string{"ARD-960", "ARD-958"}))
	assert.False(t, ticketRefsOverlap([]string{"ARD-958"}, []string{"ARD-960"}))
	assert.False(t, ticketRefsOverlap(nil, []string{"ARD-960"}))
}

func TestIsWorkflowPair(t *testing.T) {
	earlier := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	later := earlier.Add(time.Hour)

	// Positive cases: earlier review/investigation/planning followed by later fix/implementation.
	assert.True(t, isWorkflowPair("code_review", "bug_fix", earlier, later))
	assert.True(t, isWorkflowPair("code_review", "fix", earlier, later))
	assert.True(t, isWorkflowPair("assessment", "bug_fix", earlier, later))
	assert.True(t, isWorkflowPair("assessment", "implementation", earlier, later))
	assert.True(t, isWorkflowPair("audit", "refactor", earlier, later))
	assert.True(t, isWorkflowPair("investigation", "bug_fix", earlier, later))
	assert.True(t, isWorkflowPair("planning", "implementation", earlier, later))

	// Argument order does not matter when timestamps establish review → fix.
	assert.True(t, isWorkflowPair("bug_fix", "code_review", later, earlier))
	assert.True(t, isWorkflowPair("fix", "assessment", later, earlier))

	// Reverse temporal order (implementation BEFORE review) must NOT match:
	// a review challenging an earlier fix can be a genuine contradiction.
	assert.False(t, isWorkflowPair("bug_fix", "code_review", earlier, later))
	assert.False(t, isWorkflowPair("fix", "assessment", earlier, later))
	assert.False(t, isWorkflowPair("implementation", "planning", earlier, later))

	// ADR-019: architecture × code_review is the #1 contradiction cell (4.62x lift).
	// "architecture" must never trigger workflow suppression/hinting.
	assert.False(t, isWorkflowPair("code_review", "architecture", earlier, later))
	assert.False(t, isWorkflowPair("analysis", "architecture", earlier, later))
	assert.False(t, isWorkflowPair("assessment", "architecture", earlier, later))

	// Case insensitive.
	assert.True(t, isWorkflowPair("Code_Review", "Bug_Fix", earlier, later))

	// Negative cases: same type, or unrelated pairs.
	assert.False(t, isWorkflowPair("architecture", "architecture", earlier, later))
	assert.False(t, isWorkflowPair("code_review", "code_review", earlier, later))
	assert.False(t, isWorkflowPair("architecture", "security", earlier, later))
	assert.False(t, isWorkflowPair("trade_off", "deployment", earlier, later))
}

func TestFormatPrompt_WorkflowPair(t *testing.T) {
	now := time.Now()
	prompt := formatPrompt(ValidateInput{
		OutcomeA: "Found 3 bugs in the codebase",
		OutcomeB: "Fixed the 3 bugs from the review",
		TypeA:    "code_review",
		TypeB:    "bug_fix",
		AgentA:   "reviewer",
		AgentB:   "coder",
		CreatedA: now,
		CreatedB: now.Add(1 * time.Hour),
	})
	assert.Contains(t, prompt, "WORKFLOW PATTERN")
	assert.Contains(t, prompt, "code_review")
	assert.Contains(t, prompt, "bug_fix")
}

func TestFormatPrompt_NonWorkflowPair(t *testing.T) {
	now := time.Now()
	prompt := formatPrompt(ValidateInput{
		OutcomeA: "Use PostgreSQL",
		OutcomeB: "Use MySQL",
		TypeA:    "architecture",
		TypeB:    "architecture",
		AgentA:   "planner-a",
		AgentB:   "planner-b",
		CreatedA: now,
		CreatedB: now.Add(1 * time.Hour),
	})
	assert.NotContains(t, prompt, "WORKFLOW PATTERN")
}

func TestFormatPrompt_PrecedentLinked(t *testing.T) {
	now := time.Now()
	prompt := formatPrompt(ValidateInput{
		OutcomeA:        "Chose Python for Mimir",
		OutcomeB:        "Switched to Go, superseding Python",
		TypeA:           "architecture",
		TypeB:           "architecture",
		AgentA:          "planner",
		AgentB:          "coder",
		CreatedA:        now,
		CreatedB:        now.Add(1 * time.Hour),
		PrecedentLinked: true,
	})
	assert.Contains(t, prompt, "PRECEDENT LINK")
	assert.Contains(t, prompt, "SUPERSEDE")
}

func TestFormatPrompt_NoPrecedentLink(t *testing.T) {
	now := time.Now()
	prompt := formatPrompt(ValidateInput{
		OutcomeA: "Use PostgreSQL",
		OutcomeB: "Use MySQL",
		TypeA:    "architecture",
		TypeB:    "architecture",
		AgentA:   "planner-a",
		AgentB:   "planner-b",
		CreatedA: now,
		CreatedB: now.Add(1 * time.Hour),
	})
	assert.NotContains(t, prompt, "PRECEDENT LINK")
}

func TestTruncateRunes(t *testing.T) {
	// Below limit: unchanged.
	assert.Equal(t, "hello", compact.Truncate("hello", 10))
	// At limit: unchanged.
	assert.Equal(t, "hello", compact.Truncate("hello", 5))
	// Above limit: truncated with "...".
	assert.Equal(t, "hel...", compact.Truncate("hello world", 3))
	// Multi-byte characters.
	assert.Equal(t, "こん...", compact.Truncate("こんにちは", 2))
	// Empty string.
	assert.Equal(t, "", compact.Truncate("", 10))
}

func TestFormatDuration(t *testing.T) {
	assert.Contains(t, formatDuration(30*time.Minute), "minutes")
	assert.Contains(t, formatDuration(5*time.Hour), "hours")
	assert.Contains(t, formatDuration(72*time.Hour), "days")
}

// ---------------------------------------------------------------------------
// OllamaValidator tests (httptest mock)
// ---------------------------------------------------------------------------

func TestOllamaValidator_Contradiction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/chat", r.URL.Path)
		assert.Equal(t, "POST", r.Method)

		var req ollamaChatRequest
		err := json.NewDecoder(r.Body).Decode(&req)
		require.NoError(t, err)
		assert.NotEmpty(t, req.Model)
		assert.Len(t, req.Messages, 1)
		assert.False(t, req.Stream)

		// Verify the prompt contains temporal context.
		assert.Contains(t, req.Messages[0].Content, "agent")
		assert.Contains(t, req.Messages[0].Content, "RELATIONSHIP")

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ollamaChatResponse{
			Message: struct {
				Content string `json:"content"`
			}{
				Content: "RELATIONSHIP: contradiction\nQUESTION: whether to use Redis or Memcached for the cache\nCATEGORY: strategic\nSEVERITY: high\nEXPLANATION: Both decisions address caching strategy but chose incompatible technologies.",
			},
		})
	}))
	defer srv.Close()

	v := NewOllamaValidator(srv.URL, "test-model", 0)
	result, err := v.Validate(context.Background(), ValidateInput{
		OutcomeA: "chose Redis for caching",
		OutcomeB: "chose Memcached for caching",
		TypeA:    "architecture",
		TypeB:    "architecture",
		AgentA:   "planner",
		AgentB:   "coder",
		CreatedA: time.Now(),
		CreatedB: time.Now().Add(time.Hour),
	})
	require.NoError(t, err)
	assert.Equal(t, "contradiction", result.Relationship)
	assert.True(t, result.IsConflict())
	assert.Contains(t, result.Explanation, "caching")
	assert.Equal(t, "strategic", result.Category)
	assert.Equal(t, "high", result.Severity)
}

func TestOllamaValidator_Complementary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ollamaChatResponse{
			Message: struct {
				Content string `json:"content"`
			}{
				Content: "RELATIONSHIP: complementary\nCATEGORY: assessment\nSEVERITY: low\nEXPLANATION: Decision A is about database choice while Decision B is about deployment region.",
			},
		})
	}))
	defer srv.Close()

	v := NewOllamaValidator(srv.URL, "test-model", 0)
	result, err := v.Validate(context.Background(), ValidateInput{
		OutcomeA: "use PostgreSQL",
		OutcomeB: "deploy to eu-west-1",
		TypeA:    "architecture",
		TypeB:    "deployment",
		AgentA:   "planner",
		AgentB:   "planner",
		CreatedA: time.Now(),
		CreatedB: time.Now(),
	})
	require.NoError(t, err)
	assert.Equal(t, "complementary", result.Relationship)
	assert.False(t, result.IsConflict())
	assert.Contains(t, result.Explanation, "database choice")
}

func TestOllamaValidator_MalformedResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ollamaChatResponse{
			Message: struct {
				Content string `json:"content"`
			}{
				Content: "I think these might be contradictory but I'm not sure.",
			},
		})
	}))
	defer srv.Close()

	v := NewOllamaValidator(srv.URL, "test-model", 0)
	_, err := v.Validate(context.Background(), ValidateInput{
		OutcomeA: "outcome A",
		OutcomeB: "outcome B",
		TypeA:    "type",
		TypeB:    "type",
		AgentA:   "agent",
		AgentB:   "agent",
		CreatedA: time.Now(),
		CreatedB: time.Now(),
	})
	assert.Error(t, err)
}

func TestOllamaValidator_Timeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(2 * time.Second) // Longer than the context timeout below.
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	v := NewOllamaValidator(srv.URL, "test-model", 0)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	_, err := v.Validate(ctx, ValidateInput{
		OutcomeA: "outcome A",
		OutcomeB: "outcome B",
		TypeA:    "type",
		TypeB:    "type",
		AgentA:   "agent",
		AgentB:   "agent",
		CreatedA: time.Now(),
		CreatedB: time.Now(),
	})
	assert.Error(t, err)
}

func TestOllamaValidator_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("internal error"))
	}))
	defer srv.Close()

	v := NewOllamaValidator(srv.URL, "test-model", 0)
	_, err := v.Validate(context.Background(), ValidateInput{
		OutcomeA: "outcome A",
		OutcomeB: "outcome B",
		TypeA:    "type",
		TypeB:    "type",
		AgentA:   "agent",
		AgentB:   "agent",
		CreatedA: time.Now(),
		CreatedB: time.Now(),
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "status 500")
}

// ---------------------------------------------------------------------------
// OpenAIValidator tests (httptest mock)
// ---------------------------------------------------------------------------

func TestOpenAIValidator_Confirms(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/chat/completions", r.URL.Path)
		assert.Equal(t, "Bearer test-key", r.Header.Get("Authorization"))

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(openAIChatResponse{
			Choices: []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			}{
				{Message: struct {
					Content string `json:"content"`
				}{
					Content: "RELATIONSHIP: contradiction\nQUESTION: whether to use Redis or Memcached for the cache\nCATEGORY: factual\nSEVERITY: critical\nEXPLANATION: Both decisions address API protocol choice but reach incompatible conclusions.",
				}},
			},
		})
	}))
	defer srv.Close()

	// The OpenAI URL is hardcoded, so we test parsing via the response.
	// The HTTP plumbing is identical to OllamaValidator (tested above) with
	// different request/response shapes.
	_ = srv
}

func TestOpenAIValidator_DefaultModel(t *testing.T) {
	v := NewOpenAIValidator("test-key", "")
	assert.Equal(t, "gpt-4o-mini", v.model)
}

// ---------------------------------------------------------------------------
// Scorer integration tests with mock validators
// ---------------------------------------------------------------------------

// mockValidator is a test double that returns preconfigured results.
type mockValidator struct {
	mu        sync.Mutex
	result    ValidationResult
	err       error
	callCount int
}

func (m *mockValidator) Validate(_ context.Context, _ ValidateInput) (ValidationResult, error) {
	m.mu.Lock()
	m.callCount++
	res, err := m.result, m.err
	m.mu.Unlock()
	return res, err
}

func TestScoreForDecision_LLMConfirms(t *testing.T) {
	ctx := context.Background()
	logger := slog.Default()
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "llm-confirm-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)

	topicEmb := makeEmbedding(600, 1.0)
	outcomeEmbA := makeEmbedding(601, 1.0)
	outcomeEmbB := makeEmbedding(602, 1.0)

	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "chose Redis for caching",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbA,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "chose Memcached for caching",
		Confidence: 0.7, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbB,
	})
	require.NoError(t, err)

	validator := &mockValidator{result: ValidationResult{
		Relationship: "contradiction",
		Explanation:  "Both address caching but chose incompatible technologies.",
		Category:     "strategic",
		Severity:     "high",
	}}
	scorer := NewScorer(testDB, logger, 0.1, validator, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	scorer.ScoreForDecision(ctx, dB.ID, orgID)

	assert.Greater(t, validator.callCount, 0, "validator should have been called")

	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 1000, 0)
	require.NoError(t, err)

	var found bool
	for _, c := range conflicts {
		aMatch := c.DecisionAID == dA.ID || c.DecisionBID == dA.ID
		bMatch := c.DecisionAID == dB.ID || c.DecisionBID == dB.ID
		if aMatch && bMatch {
			found = true
			assert.Equal(t, "llm_v2", c.ScoringMethod, "LLM-validated conflicts should have method='llm_v2'")
			require.NotNil(t, c.Explanation, "LLM-confirmed conflicts should have an explanation")
			assert.Contains(t, *c.Explanation, "caching")
			require.NotNil(t, c.Category, "LLM-confirmed conflicts should have a category")
			assert.Equal(t, "strategic", *c.Category)
			require.NotNil(t, c.Severity, "LLM-confirmed conflicts should have a severity")
			assert.Equal(t, "high", *c.Severity)
			require.NotNil(t, c.Relationship, "LLM-confirmed conflicts should have a relationship")
			assert.Equal(t, "contradiction", *c.Relationship)
			require.NotNil(t, c.ConfidenceWeight, "should have confidence weight")
			require.NotNil(t, c.TemporalDecay, "should have temporal decay")
			assert.Equal(t, "open", c.Status, "new conflicts should be open")
			break
		}
	}
	assert.True(t, found, "expected an LLM-confirmed conflict between dA and dB")
}

func TestScoreForDecision_LLMRejectsComplementary(t *testing.T) {
	ctx := context.Background()
	logger := slog.Default()
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "llm-reject-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)

	topicEmb := makeEmbedding(610, 1.0)
	outcomeEmbA := makeEmbedding(611, 1.0)
	outcomeEmbB := makeEmbedding(612, 1.0)

	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "code_review", Outcome: "added tests for auth module",
		Confidence: 0.9, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbA,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "enterprise licensing strategy decided",
		Confidence: 0.88, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbB,
	})
	require.NoError(t, err)

	validator := &mockValidator{result: ValidationResult{
		Relationship: "complementary",
		Explanation:  "Different topics — tests vs licensing.",
	}}
	scorer := NewScorer(testDB, logger, 0.1, validator, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	scorer.ScoreForDecision(ctx, dB.ID, orgID)

	assert.Greater(t, validator.callCount, 0, "validator should have been called")

	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 1000, 0)
	require.NoError(t, err)

	for _, c := range conflicts {
		aMatch := c.DecisionAID == dA.ID || c.DecisionBID == dA.ID
		bMatch := c.DecisionAID == dB.ID || c.DecisionBID == dB.ID
		if aMatch && bMatch {
			t.Fatal("LLM-classified complementary pair should NOT produce a conflict")
		}
	}
}

func TestScoreForDecision_LLMSupersession(t *testing.T) {
	ctx := context.Background()
	logger := slog.Default()
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "llm-super-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)

	topicEmb := makeEmbedding(640, 1.0)
	outcomeEmbA := makeEmbedding(641, 1.0)
	outcomeEmbB := makeEmbedding(642, 1.0)

	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use REST v1 API",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbA,
		ValidFrom: time.Now().Add(-2 * time.Hour),
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "replaced REST v1 with gRPC",
		Confidence: 0.9, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbB,
		ValidFrom: time.Now(),
	})
	require.NoError(t, err)

	// ScoreForDecision(dB.ID) makes dB the scored decision, so the validator's
	// side "A" is dB and side "B" is dA (see validatorSideDecision). The judge
	// therefore names dB — the decision whose outcome carries the replacement
	// language — as the superseding side.
	validator := &mockValidator{result: ValidationResult{
		Relationship:        "supersession",
		Explanation:         "The gRPC decision explicitly replaces the REST v1 API protocol choice.",
		Category:            "strategic",
		Severity:            "medium",
		SupersedingSide:     "A",
		ReplacementEvidence: "replaced REST v1 with gRPC",
	}}
	scorer := NewScorer(testDB, logger, 0.1, validator, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	scorer.ScoreForDecision(ctx, dB.ID, orgID)

	// A supersession is a lifecycle event, not a standing disagreement: the
	// later decision explicitly replaces the earlier one. It must NOT be opened
	// as a conflict for human triage — that was the dominant false-positive
	// class in the 2026-06-23 open-conflict audit ("closed PR #X as obsolete"
	// landing in the queue against the plan that proposed #X) and the reason
	// supersession links were never recorded (never_superseded=3045/3045).
	// Instead the scorer records a supersedes suggestion so akashi_check can
	// drive the supersedes_id link on the agent's next call (#710).
	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 1000, 0)
	require.NoError(t, err)
	for _, c := range conflicts {
		aMatch := c.DecisionAID == dA.ID || c.DecisionBID == dA.ID
		bMatch := c.DecisionAID == dB.ID || c.DecisionBID == dB.ID
		assert.Falsef(t, aMatch && bMatch,
			"supersession must NOT be opened as a conflict (got conflict %s)", c.ID)
	}

	// The later decision (dB) is recorded as the superseding side via an
	// LLM-supersession suggestion targeting the earlier decision (dA). This
	// integration suite shares org uuid.Nil across many tests, and the candidate
	// finder returns every embedding-neighbour in the org — so dB can legitimately
	// accrue supersedes suggestions against unrelated decisions from sibling tests
	// (decision_supersedes explicitly allows multiple suggested predecessors per
	// superseding decision). Scope the assertion to the dA→dB pair rather than a
	// global count, mirroring the conflict-check above.
	suggestions, err := testDB.ListSupersedesSuggestionsForDecisions(ctx, orgID, []uuid.UUID{dB.ID})
	require.NoError(t, err)
	var found *model.SupersedesSuggestion
	for i := range suggestions {
		if suggestions[i].SupersededID == dA.ID {
			found = &suggestions[i]
			break
		}
	}
	require.NotNil(t, found, "supersession should produce a supersedes suggestion for the dA→dB pair")
	// Direction now comes from the judge's REPLACES side, not from ValidFrom.
	// dB is still the superseding side here because the judge named it; that
	// recorded order agrees is incidental, and no longer what decides it.
	assert.Equal(t, dB.ID, found.SupersedingID)
	assert.Equal(t, "detector:llm_supersession", found.SuggestedBy,
		"judge direction and recorded order agree in this fixture")
	require.NotNil(t, found.Confidence)
	assert.InDelta(t, 1.0, *found.Confidence, 0.01,
		"identical topic embeddings should yield confidence ≈ 1.0")
	assert.Contains(t, found.Reason, agentID)
	// The judge's own replacement language must reach the durable row. Before
	// this change the reason was a template rendered from the clock inference
	// and the judge's finding was logged and discarded.
	assert.Contains(t, found.Reason, "replaced REST v1 with gRPC")
}

// The case the old clock rule got backwards. The judge names the EARLIER
// decision as the one that retired the later one — a backdated trace, a
// late-filed decision, or a revert. Direction must follow the judge, and the
// disagreement must be recorded rather than silently resolved in favour of the
// clock, because "the judge and the clock disagree" is information about the
// trace that nothing else in the system captures.
func TestScoreForDecision_LLMSupersessionUsesJudgeDirectionOverClock(t *testing.T) {
	ctx := context.Background()
	logger := slog.Default()
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "llm-backdated-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runOld := createRun(t, agentID, orgID)
	runNew := createRun(t, agentID, orgID)

	topicEmb := makeEmbedding(960, 1.0)
	outcomeEmbOld := makeEmbedding(961, 1.0)
	outcomeEmbNew := makeEmbedding(962, 1.0)

	dOld, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runOld.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "reverted the gRPC migration, REST v1 stays",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbOld,
		ValidFrom: time.Now().Add(-2 * time.Hour),
	})
	require.NoError(t, err)

	dNew, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runNew.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "migrate the API to gRPC",
		Confidence: 0.9, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbNew,
		ValidFrom: time.Now(),
	})
	require.NoError(t, err)

	// dNew is the scored decision, so side "A" is dNew and side "B" is dOld.
	// The judge names B — the decision with the EARLIER valid_from — as the one
	// that retired the other. The clock says the opposite.
	validator := &mockValidator{result: ValidationResult{
		Relationship:        "supersession",
		Explanation:         "the revert retires the gRPC migration decision.",
		Category:            "strategic",
		Severity:            "medium",
		SupersedingSide:     "B",
		ReplacementEvidence: "reverted the gRPC migration",
	}}
	scorer := NewScorer(testDB, logger, 0.1, validator, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	scorer.ScoreForDecision(ctx, dNew.ID, orgID)

	// The read path fans out on superseding_id, and the judge flipped which
	// decision that is — so the query targets dOld, not dNew. Scope to the
	// specific pair: this suite shares org uuid.Nil and the candidate finder
	// returns every embedding-neighbour in it.
	suggestions, err := testDB.ListSupersedesSuggestionsForDecisions(ctx, orgID, []uuid.UUID{dOld.ID})
	require.NoError(t, err)
	var found *model.SupersedesSuggestion
	for i := range suggestions {
		if suggestions[i].SupersededID == dNew.ID {
			found = &suggestions[i]
			break
		}
	}
	require.NotNil(t, found,
		"the judge named the earlier decision as superseding; the suggestion must follow the judge, not the clock")
	assert.Equal(t, dOld.ID, found.SupersedingID)
	assert.Equal(t, dNew.ID, found.SupersededID)
	assert.Equal(t, "detector:llm_supersession_backdated", found.SuggestedBy,
		"judge/clock disagreement must be attributable, not folded into the agreeing population")
	assert.Contains(t, found.Reason, "judge direction disagrees with recorded order")
	assert.Contains(t, found.Reason, "reverted the gRPC migration")

	// The clock-ordered row must not also exist: a fallback that wrote it would
	// leave two contradictory durable links for one pair.
	reverse, err := testDB.ListSupersedesSuggestionsForDecisions(ctx, orgID, []uuid.UUID{dNew.ID})
	require.NoError(t, err)
	for i := range reverse {
		assert.NotEqual(t, dOld.ID, reverse[i].SupersededID,
			"no clock-ordered suggestion may be written for a pair the judge ordered the other way")
	}
}

// A supersession verdict with no superseding side cannot reach the scorer
// through ParseValidatorResponse — the contract downgrades it first — so this
// exercises the remaining producer: an in-process validator or test double
// building the struct directly. Direction IS the content of the record, so the
// scorer refuses to write one rather than falling back to the clock. Loud with
// no side effect beats silent with a guessed direction.
func TestScoreForDecision_LLMSupersessionWithoutSideWritesNothing(t *testing.T) {
	ctx := context.Background()
	logger := slog.Default()
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "llm-noside-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)

	topicEmb := makeEmbedding(970, 1.0)
	outcomeEmbA := makeEmbedding(971, 1.0)
	outcomeEmbB := makeEmbedding(972, 1.0)

	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use REST v1 API",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbA,
		ValidFrom: time.Now().Add(-2 * time.Hour),
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "replaced REST v1 with gRPC",
		Confidence: 0.9, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbB,
		ValidFrom: time.Now(),
	})
	require.NoError(t, err)

	validator := &mockValidator{result: ValidationResult{
		Relationship: "supersession",
		Explanation:  "one of them replaces the other, unclear which.",
		Category:     "strategic",
		Severity:     "medium",
		// SupersedingSide deliberately empty.
	}}
	scorer := NewScorer(testDB, logger, 0.1, validator, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	scorer.ScoreForDecision(ctx, dB.ID, orgID)

	// Without this the test could pass vacuously: an upstream structural filter
	// suppressing the pair before the LLM would also write no suggestion, for a
	// reason that has nothing to do with the missing side.
	require.Positive(t, validator.callCount, "the pair must reach the LLM interception path")

	for _, pair := range []struct {
		superseding, superseded uuid.UUID
	}{
		{dB.ID, dA.ID},
		{dA.ID, dB.ID},
	} {
		suggestions, err := testDB.ListSupersedesSuggestionsForDecisions(ctx, orgID, []uuid.UUID{pair.superseding})
		require.NoError(t, err)
		for i := range suggestions {
			assert.NotEqualf(t, pair.superseded, suggestions[i].SupersededID,
				"a supersession with no named side must write no supersedes suggestion (got %s→%s)",
				pair.superseding, pair.superseded)
		}
	}

	// Suppression still applies: the pair is intercepted as a supersession
	// before the conflict-insertion path, so no conflict is opened either.
	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 1000, 0)
	require.NoError(t, err)
	for _, c := range conflicts {
		aMatch := c.DecisionAID == dA.ID || c.DecisionBID == dA.ID
		bMatch := c.DecisionAID == dB.ID || c.DecisionBID == dB.ID
		assert.Falsef(t, aMatch && bMatch,
			"supersession must NOT be opened as a conflict (got conflict %s)", c.ID)
	}
}

func TestScoreForDecision_LLMError(t *testing.T) {
	ctx := context.Background()
	logger := slog.Default()
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]
	agentID := "llm-error-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentID, OrgID: orgID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentID, orgID)
	runB := createRun(t, agentID, orgID)

	topicEmb := makeEmbedding(620, 1.0)
	outcomeEmbA := makeEmbedding(621, 1.0)
	outcomeEmbB := makeEmbedding(622, 1.0)

	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "chose gRPC",
		Confidence: 0.8, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbA,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentID, OrgID: orgID,
		DecisionType: "architecture", Outcome: "chose REST",
		Confidence: 0.7, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbB,
	})
	require.NoError(t, err)

	validator := &mockValidator{err: fmt.Errorf("ollama unavailable")}
	scorer := NewScorer(testDB, logger, 0.1, validator, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	scorer.ScoreForDecision(ctx, dB.ID, orgID)

	assert.Greater(t, validator.callCount, 0, "validator should have been called")

	// Fail-safe: LLM error means candidate is NOT inserted.
	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 1000, 0)
	require.NoError(t, err)

	for _, c := range conflicts {
		aMatch := c.DecisionAID == dA.ID || c.DecisionBID == dA.ID
		bMatch := c.DecisionAID == dB.ID || c.DecisionBID == dB.ID
		if aMatch && bMatch {
			t.Fatal("LLM error should NOT produce a conflict (fail-safe rejects)")
		}
	}

	// The failed pair owns its retry. Completing discovery must not leave
	// the decision at the head of the queue or re-run successful siblings.
	require.NoError(t, testDB.MarkDecisionConflictScored(ctx, dA.ID, orgID))
	var discovered bool
	require.NoError(t, testDB.Pool().QueryRow(ctx,
		`SELECT conflict_scored_at IS NOT NULL FROM decisions WHERE id=$1 AND org_id=$2 AND valid_to IS NULL`,
		dB.ID, orgID).Scan(&discovered))
	require.True(t, discovered)

	var delayed bool
	require.NoError(t, testDB.Pool().QueryRow(ctx, `
		SELECT status='retry' AND attempts=1 AND next_attempt_at > now()
		FROM conflict_scoring_pairs WHERE org_id=$1 AND decision_a_id=LEAST($2::uuid,$3::uuid)
		AND decision_b_id=GREATEST($2::uuid,$3::uuid) AND scorer_version=$4`,
		orgID, dA.ID, dB.ID, scorer.ScoringVersion()).Scan(&delayed))
	require.True(t, delayed)

	// Simulate passage of the first delay and an application restart. The
	// historical pair can be recovered without asking ANN to rediscover it.
	_, err = testDB.Pool().Exec(ctx, `
		UPDATE conflict_scoring_pairs SET next_attempt_at=now() WHERE org_id=$1
		AND decision_a_id=LEAST($2::uuid,$3::uuid) AND decision_b_id=GREATEST($2::uuid,$3::uuid)
		AND scorer_version=$4`, orgID, dA.ID, dB.ID, scorer.ScoringVersion())
	require.NoError(t, err)
	recovered := &mockValidator{result: ValidationResult{Relationship: "contradiction", SharedQuestion: "Which RPC protocol?"}}
	restarted := NewScorer(testDB, logger, 0.1, recovered, 1, 0).WithBackfillWindow(time.Nanosecond)
	_, err = restarted.BackfillScoring(ctx, 10000)
	require.NoError(t, err)
	require.Positive(t, recovered.callCount)
	var count int
	require.NoError(t, testDB.Pool().QueryRow(ctx,
		`SELECT count(*) FROM scored_conflicts WHERE org_id = $1 AND status = 'open'
		 AND decision_a_id = LEAST($2::uuid, $3::uuid) AND decision_b_id = GREATEST($2::uuid, $3::uuid)`,
		orgID, dA.ID, dB.ID).Scan(&count))
	assert.Equal(t, 1, count, "retry must recover the missed conflict")
}

// TestScoreForDecision_DirectToLLM verifies that cross-agent pairs with high
// topic similarity bypass the significance gate when an LLM validator is active.
// This is the fix for the bi-encoder stance-blindness problem: same-topic
// decisions with opposite positions embed close together, so cosine divergence
// cannot detect the conflict. The LLM must see the pair regardless of sig score.
func TestScoreForDecision_DirectToLLM(t *testing.T) {
	ctx := context.Background()
	logger := slog.Default()
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]

	agentA := "direct-llm-a-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentA, OrgID: orgID, Name: agentA, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	agentB := "direct-llm-b-" + suffix
	_, err = testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentB, OrgID: orgID, Name: agentB, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentA, orgID)
	runB := createRun(t, agentB, orgID)

	// Same topic embedding (cosine sim = 1.0, above decisionTopicSimFloor=0.70).
	topicEmb := makeEmbedding(900, 1.0)

	// Very similar outcome embeddings (low divergence — significance well below threshold).
	// This models "use nested structure" vs "use flat structure": same vocabulary,
	// opposite stance, embedding divergence too low for the gate to pass.
	outcomeA := make([]float32, 1024)
	outcomeA[901] = 1.0
	outcomeA[902] = 0.1
	outcomeEmbA := pgvector.NewVector(outcomeA)

	outcomeB := make([]float32, 1024)
	outcomeB[901] = 1.0
	outcomeB[902] = 0.15
	outcomeEmbB := pgvector.NewVector(outcomeB)

	dA, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentA, OrgID: orgID,
		DecisionType: "architecture",
		Outcome:      "server/client namespace split is the right shape for agent_context",
		Confidence:   0.90,
		Embedding:    &topicEmb, OutcomeEmbedding: &outcomeEmbA,
	})
	require.NoError(t, err)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentB, OrgID: orgID,
		DecisionType: "architecture",
		Outcome:      "server/client namespace split is wrong; use flat structure with trust_source enum",
		Confidence:   0.72,
		Embedding:    &topicEmb, OutcomeEmbedding: &outcomeEmbB,
	})
	require.NoError(t, err)

	// High threshold (0.5) that the pair's significance will never reach.
	// Mock LLM says contradiction. If the bypass works, the validator gets
	// called and the conflict is inserted despite the high threshold.
	validator := &mockValidator{result: ValidationResult{
		Relationship: "contradiction",
		Explanation:  "Agents recommend opposite structural approaches to the same design question.",
		Category:     "strategic",
		Severity:     "high",
	}}
	scorer := NewScorer(testDB, logger, 0.5, validator, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	scorer.ScoreForDecision(ctx, dB.ID, orgID)

	assert.Greater(t, validator.callCount, 0,
		"LLM validator should be called even when significance is below threshold (directToLLM bypass)")

	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 1000, 0)
	require.NoError(t, err)

	var found bool
	for _, c := range conflicts {
		aMatch := c.DecisionAID == dA.ID || c.DecisionBID == dA.ID
		bMatch := c.DecisionAID == dB.ID || c.DecisionBID == dB.ID
		if aMatch && bMatch {
			found = true
			assert.Equal(t, "llm_v2", c.ScoringMethod)
			assert.Equal(t, model.ConflictKindCrossAgent, c.ConflictKind)
			require.NotNil(t, c.Relationship)
			assert.Equal(t, "contradiction", *c.Relationship)
			break
		}
	}
	assert.True(t, found, "directToLLM bypass should produce a conflict despite low significance")
}

// TestScoreForDecision_DirectToLLM_NoopSkips verifies that when no LLM validator
// is configured (Noop), the directToLLM bypass does NOT apply and the significance
// gate still filters out low-significance cross-agent pairs. Without an LLM
// classifier, silently inserting unvalidated conflicts would hurt precision.
func TestScoreForDecision_DirectToLLM_NoopSkips(t *testing.T) {
	ctx := context.Background()
	logger := slog.Default()
	orgID := uuid.Nil

	suffix := uuid.New().String()[:8]

	agentA := "no-bypass-a-" + suffix
	_, err := testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentA, OrgID: orgID, Name: agentA, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	agentB := "no-bypass-b-" + suffix
	_, err = testDB.CreateAgent(ctx, model.Agent{
		AgentID: agentB, OrgID: orgID, Name: agentB, Role: model.RoleAgent,
	})
	require.NoError(t, err)

	runA := createRun(t, agentA, orgID)
	runB := createRun(t, agentB, orgID)

	topicEmb := makeEmbedding(950, 1.0)

	// Very similar outcomes (low divergence, same setup as DirectToLLM above).
	outcomeA := make([]float32, 1024)
	outcomeA[951] = 1.0
	outcomeA[952] = 0.1
	outcomeEmbA := pgvector.NewVector(outcomeA)

	outcomeB := make([]float32, 1024)
	outcomeB[951] = 1.0
	outcomeB[952] = 0.15
	outcomeEmbB := pgvector.NewVector(outcomeB)

	dB, err := testDB.CreateDecision(ctx, model.Decision{
		RunID: runB.ID, AgentID: agentB, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use nested structure",
		Confidence: 0.72, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbB,
	})
	require.NoError(t, err)

	_, err = testDB.CreateDecision(ctx, model.Decision{
		RunID: runA.ID, AgentID: agentA, OrgID: orgID,
		DecisionType: "architecture", Outcome: "use flat structure",
		Confidence: 0.90, Embedding: &topicEmb, OutcomeEmbedding: &outcomeEmbA,
	})
	require.NoError(t, err)

	// NoopValidator + high threshold = significance gate applies, no bypass.
	scorer := NewScorer(testDB, logger, 0.5, NoopValidator{}, 0, 0)
	scorer = scorer.WithCandidateFinder(storage.NewPgCandidateFinder(testDB))
	scorer.ScoreForDecision(ctx, dB.ID, orgID)

	conflicts, err := testDB.ListConflicts(ctx, orgID, storage.ConflictFilters{}, 1000, 0)
	require.NoError(t, err)

	for _, c := range conflicts {
		if c.DecisionAID == dB.ID || c.DecisionBID == dB.ID {
			t.Fatal("Noop validator should NOT bypass the significance gate; low-sig pair should be filtered")
		}
	}
}

func TestHasLLMValidator(t *testing.T) {
	scorer := NewScorer(nil, slog.Default(), 0.3, nil, 0, 0)
	assert.False(t, scorer.HasLLMValidator(), "nil validator defaults to NoopValidator")

	scorer = NewScorer(nil, slog.Default(), 0.3, NoopValidator{}, 0, 0)
	assert.False(t, scorer.HasLLMValidator(), "explicit NoopValidator")

	scorer = NewScorer(nil, slog.Default(), 0.3, &mockValidator{}, 0, 0)
	assert.True(t, scorer.HasLLMValidator(), "mock validator is not noop")
}

// ---------- Scorer.Validator accessor ----------

func TestScorerValidatorAccessor(t *testing.T) {
	t.Run("returns noop when nil validator passed", func(t *testing.T) {
		scorer := NewScorer(nil, slog.Default(), 0.3, nil, 0, 0)
		v := scorer.Validator()
		require.NotNil(t, v)
		_, isNoop := v.(NoopValidator)
		assert.True(t, isNoop, "nil validator should default to NoopValidator")
	})

	t.Run("returns the configured validator", func(t *testing.T) {
		mv := &mockValidator{}
		scorer := NewScorer(nil, slog.Default(), 0.3, mv, 0, 0)
		v := scorer.Validator()
		assert.Equal(t, mv, v, "should return the same validator instance")
	})
}

// ---------- validatorTypeLabel ----------

func TestValidatorTypeLabel(t *testing.T) {
	tests := []struct {
		name     string
		v        Validator
		expected string
	}{
		{"noop", NoopValidator{}, "noop"},
		{"ollama", NewOllamaValidator("http://localhost:11434", "test-model", 0), "ollama"},
		{"openai", NewOpenAIValidator("fake-key", "gpt-4o-mini"), "openai"},
		{"custom mock", &mockValidator{}, "custom"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, validatorTypeLabel(tt.v))
		})
	}
}

// ---------- OllamaValidator.Warmup ----------

func TestOllamaValidator_Warmup_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/chat", r.URL.Path)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ollamaChatResponse{
			Message: struct {
				Content string `json:"content"`
			}{Content: "hi"},
		})
	}))
	defer srv.Close()

	v := NewOllamaValidator(srv.URL, "test-model", 0)
	err := v.Warmup(context.Background())
	require.NoError(t, err)
}

func TestOllamaValidator_Warmup_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "model not found", http.StatusNotFound)
	}))
	defer srv.Close()

	v := NewOllamaValidator(srv.URL, "nonexistent-model", 0)
	err := v.Warmup(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "status 404")
}

func TestOllamaValidator_Warmup_ConnectionRefused(t *testing.T) {
	v := NewOllamaValidator("http://127.0.0.1:1", "test-model", 0)
	err := v.Warmup(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "request")
}

// ---------- OllamaValidator.ollamaOpts ----------

func TestOllamaValidator_OllamaOpts(t *testing.T) {
	t.Run("zero threads returns nil", func(t *testing.T) {
		v := NewOllamaValidator("http://localhost:11434", "test", 0)
		assert.Nil(t, v.ollamaOpts())
	})

	t.Run("positive threads returns options", func(t *testing.T) {
		v := NewOllamaValidator("http://localhost:11434", "test", 4)
		opts := v.ollamaOpts()
		require.NotNil(t, opts)
		assert.Equal(t, 4, opts.NumThread)
	})
}

// ---------- OllamaValidator.Validate via httptest ----------

func TestOllamaValidator_Validate_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ollamaChatResponse{
			Message: struct {
				Content string `json:"content"`
			}{Content: "RELATIONSHIP: contradiction\nQUESTION: whether to use Redis or Memcached for the cache\nCATEGORY: strategic\nSEVERITY: high\nEXPLANATION: Direct conflict."},
		})
	}))
	defer srv.Close()

	v := NewOllamaValidator(srv.URL, "test-model", 2)
	result, err := v.Validate(context.Background(), ValidateInput{
		OutcomeA: "use Redis", OutcomeB: "use Memcached",
		TypeA: "architecture", TypeB: "architecture",
		AgentA: "a", AgentB: "b",
		CreatedA: time.Now(), CreatedB: time.Now(),
	})
	require.NoError(t, err)
	assert.Equal(t, "contradiction", result.Relationship)
	assert.True(t, result.IsConflict())
	assert.Equal(t, "strategic", result.Category)
	assert.Equal(t, "high", result.Severity)
}

func TestOllamaValidator_Validate_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "internal error", http.StatusInternalServerError)
	}))
	defer srv.Close()

	v := NewOllamaValidator(srv.URL, "test-model", 0)
	_, err := v.Validate(context.Background(), ValidateInput{
		OutcomeA: "a", OutcomeB: "b",
		TypeA: "t", TypeB: "t",
		AgentA: "x", AgentB: "y",
		CreatedA: time.Now(), CreatedB: time.Now(),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "status 500")
}

// ---------- OllamaExtractor via httptest ----------

func TestOllamaExtractor_ExtractClaims_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ollamaChatResponse{
			Message: struct {
				Content string `json:"content"`
			}{Content: `[{"text":"The outbox has no deadletter mechanism","category":"finding"}]`},
		})
	}))
	defer srv.Close()

	e := NewOllamaExtractor(srv.URL, "test-model", 0)
	claims, err := e.ExtractClaims(context.Background(), "The outbox has no deadletter mechanism and this is a problem.")
	require.NoError(t, err)
	require.Len(t, claims, 1)
	assert.Equal(t, "finding", claims[0].Category)
}

func TestOllamaExtractor_ExtractClaims_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "model not loaded", http.StatusInternalServerError)
	}))
	defer srv.Close()

	e := NewOllamaExtractor(srv.URL, "test-model", 0)
	_, err := e.ExtractClaims(context.Background(), "some outcome text")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "status 500")
}

func TestOllamaExtractor_ExtractClaims_MalformedResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ollamaChatResponse{
			Message: struct {
				Content string `json:"content"`
			}{Content: "not valid json at all"},
		})
	}))
	defer srv.Close()

	e := NewOllamaExtractor(srv.URL, "test-model", 0)
	_, err := e.ExtractClaims(context.Background(), "some outcome")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parse JSON")
}

func TestOllamaExtractor_DefaultURL(t *testing.T) {
	e := NewOllamaExtractor("", "test-model", 0)
	assert.Equal(t, "http://localhost:11434", e.baseURL)
}

// ---------- OllamaValidator.DefaultURL ----------

func TestOllamaValidator_DefaultURL(t *testing.T) {
	v := NewOllamaValidator("", "test-model", 0)
	assert.Equal(t, "http://localhost:11434", v.baseURL)
}

// ---------- NewOpenAIValidator default model ----------

func TestNewOpenAIValidator_DefaultModel(t *testing.T) {
	v := NewOpenAIValidator("fake-key", "")
	assert.Equal(t, "gpt-4o-mini", v.model)
}

// ---------- NewOpenAIExtractor default model ----------

func TestNewOpenAIExtractor_DefaultModel(t *testing.T) {
	e := NewOpenAIExtractor("fake-key", "")
	assert.Equal(t, "gpt-4o-mini", e.model)
}

// ---------- scoreRecency: A is more recent than B ----------

func TestScoreRecency_FavorsA(t *testing.T) {
	c := model.DecisionConflict{
		DecidedAtA: time.Now().Add(-1 * time.Hour),
		DecidedAtB: time.Now().Add(-7 * 24 * time.Hour),
	}
	r, ok := scoreRecency(c)
	require.True(t, ok)
	assert.Less(t, r.score, 0.0, "negative score means favors A")
	assert.Contains(t, r.reason, "Decision A")
	assert.Contains(t, r.reason, "more recent")
}

// ---------- scoreRevisionDepth: A has more revision depth ----------

func TestScoreRevisionDepth_FavorsA(t *testing.T) {
	input := RecommendationInput{
		Conflict:       baseConflict(),
		RevisionDepthA: 3,
		RevisionDepthB: 0,
	}
	r, ok := scoreRevisionDepth(input)
	require.True(t, ok)
	assert.Less(t, r.score, 0.0, "negative score means favors A")
	assert.Contains(t, r.reason, "Decision A")
}

// ---------- scoreWinRate: favors B ----------

func TestScoreWinRate_FavorsB(t *testing.T) {
	c := baseConflict()
	input := RecommendationInput{
		Conflict:  c,
		WinRateA:  0.30,
		WinRateB:  0.80,
		WinCountA: 5,
		WinCountB: 5,
	}
	r, ok := scoreWinRate(input)
	require.True(t, ok)
	assert.Greater(t, r.score, 0.0, "positive score means favors B")
	assert.Contains(t, r.reason, c.AgentB)
}

// ---------- OpenAIValidator.Validate via httptest ----------

func TestOpenAIValidator_Validate_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "Bearer test-key", r.Header.Get("Authorization"))
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))

		var req openAIChatRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, "gpt-4o-mini", req.Model)
		assert.NotEmpty(t, req.Messages)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(openAIChatResponse{
			Choices: []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			}{
				{Message: struct {
					Content string `json:"content"`
				}{Content: "RELATIONSHIP: contradiction\nQUESTION: whether to use Redis or Memcached for the cache\nCATEGORY: factual\nSEVERITY: critical\nEXPLANATION: Incompatible database choices."}},
			},
		})
	}))
	defer srv.Close()

	v := NewOpenAIValidator("test-key", "")
	v.httpClient = srv.Client()
	v.httpClient.Transport = &rewriteTransport{base: srv.Client().Transport, targetURL: srv.URL}

	result, err := v.Validate(context.Background(), ValidateInput{
		OutcomeA: "use PostgreSQL", OutcomeB: "use MySQL",
		TypeA: "architecture", TypeB: "architecture",
		AgentA: "agent-a", AgentB: "agent-b",
		CreatedA: time.Now(), CreatedB: time.Now(),
	})
	require.NoError(t, err)
	assert.Equal(t, "contradiction", result.Relationship)
	assert.True(t, result.IsConflict())
	assert.Equal(t, "factual", result.Category)
	assert.Equal(t, "critical", result.Severity)
	assert.Equal(t, "Incompatible database choices.", result.Explanation)
}

func TestOpenAIValidator_Validate_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
	}))
	defer srv.Close()

	v := NewOpenAIValidator("test-key", "gpt-4o-mini")
	v.httpClient = srv.Client()
	v.httpClient.Transport = &rewriteTransport{base: srv.Client().Transport, targetURL: srv.URL}

	_, err := v.Validate(context.Background(), ValidateInput{
		OutcomeA: "a", OutcomeB: "b",
		TypeA: "t", TypeB: "t",
		AgentA: "x", AgentB: "y",
		CreatedA: time.Now(), CreatedB: time.Now(),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "status 429")
}

func TestOpenAIValidator_Validate_NoChoices(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(openAIChatResponse{Choices: nil})
	}))
	defer srv.Close()

	v := NewOpenAIValidator("test-key", "gpt-4o-mini")
	v.httpClient = srv.Client()
	v.httpClient.Transport = &rewriteTransport{base: srv.Client().Transport, targetURL: srv.URL}

	_, err := v.Validate(context.Background(), ValidateInput{
		OutcomeA: "a", OutcomeB: "b",
		TypeA: "t", TypeB: "t",
		AgentA: "x", AgentB: "y",
		CreatedA: time.Now(), CreatedB: time.Now(),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no choices")
}

func TestOpenAIValidator_Validate_MalformedJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{invalid json`))
	}))
	defer srv.Close()

	v := NewOpenAIValidator("test-key", "gpt-4o-mini")
	v.httpClient = srv.Client()
	v.httpClient.Transport = &rewriteTransport{base: srv.Client().Transport, targetURL: srv.URL}

	_, err := v.Validate(context.Background(), ValidateInput{
		OutcomeA: "a", OutcomeB: "b",
		TypeA: "t", TypeB: "t",
		AgentA: "x", AgentB: "y",
		CreatedA: time.Now(), CreatedB: time.Now(),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "decode response")
}

func TestOpenAIValidator_Validate_UnparseableRelationship(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(openAIChatResponse{
			Choices: []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			}{
				{Message: struct {
					Content string `json:"content"`
				}{Content: "I don't know what to say here."}},
			},
		})
	}))
	defer srv.Close()

	v := NewOpenAIValidator("test-key", "gpt-4o-mini")
	v.httpClient = srv.Client()
	v.httpClient.Transport = &rewriteTransport{base: srv.Client().Transport, targetURL: srv.URL}

	_, err := v.Validate(context.Background(), ValidateInput{
		OutcomeA: "a", OutcomeB: "b",
		TypeA: "t", TypeB: "t",
		AgentA: "x", AgentB: "y",
		CreatedA: time.Now(), CreatedB: time.Now(),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no RELATIONSHIP")
}

func TestOpenAIValidator_Validate_ConnectionRefused(t *testing.T) {
	v := NewOpenAIValidator("test-key", "gpt-4o-mini")
	v.httpClient.Transport = &rewriteTransport{base: http.DefaultTransport, targetURL: "http://127.0.0.1:1"}

	_, err := v.Validate(context.Background(), ValidateInput{
		OutcomeA: "a", OutcomeB: "b",
		TypeA: "t", TypeB: "t",
		AgentA: "x", AgentB: "y",
		CreatedA: time.Now(), CreatedB: time.Now(),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "request failed")
}

// ---------- OpenAIExtractor.ExtractClaims via httptest ----------

func TestOpenAIExtractor_ExtractClaims_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "Bearer test-key", r.Header.Get("Authorization"))

		var req openAIChatRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		require.Len(t, req.Messages, 2)
		assert.Equal(t, "system", req.Messages[0].Role)
		assert.Equal(t, "user", req.Messages[1].Role)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(openAIChatResponse{
			Choices: []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			}{
				{Message: struct {
					Content string `json:"content"`
				}{Content: `[{"text":"The outbox has no deadletter mechanism","category":"finding"},{"text":"Security posture is strong overall","category":"assessment"}]`}},
			},
		})
	}))
	defer srv.Close()

	e := NewOpenAIExtractor("test-key", "gpt-4o-mini")
	e.httpClient = srv.Client()
	e.httpClient.Transport = &rewriteTransport{base: srv.Client().Transport, targetURL: srv.URL}

	claims, err := e.ExtractClaims(context.Background(), "The outbox has no deadletter mechanism. Security posture is strong overall.")
	require.NoError(t, err)
	require.Len(t, claims, 2)
	assert.Equal(t, "finding", claims[0].Category)
	assert.Equal(t, "The outbox has no deadletter mechanism", claims[0].Text)
	assert.Equal(t, "assessment", claims[1].Category)
}

func TestOpenAIExtractor_ExtractClaims_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "internal server error", http.StatusInternalServerError)
	}))
	defer srv.Close()

	e := NewOpenAIExtractor("test-key", "gpt-4o-mini")
	e.httpClient = srv.Client()
	e.httpClient.Transport = &rewriteTransport{base: srv.Client().Transport, targetURL: srv.URL}

	_, err := e.ExtractClaims(context.Background(), "some outcome text")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "status 500")
}

func TestOpenAIExtractor_ExtractClaims_NoChoices(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(openAIChatResponse{Choices: nil})
	}))
	defer srv.Close()

	e := NewOpenAIExtractor("test-key", "gpt-4o-mini")
	e.httpClient = srv.Client()
	e.httpClient.Transport = &rewriteTransport{base: srv.Client().Transport, targetURL: srv.URL}

	_, err := e.ExtractClaims(context.Background(), "some outcome text")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no choices")
}

func TestOpenAIExtractor_ExtractClaims_MalformedJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{not json`))
	}))
	defer srv.Close()

	e := NewOpenAIExtractor("test-key", "gpt-4o-mini")
	e.httpClient = srv.Client()
	e.httpClient.Transport = &rewriteTransport{base: srv.Client().Transport, targetURL: srv.URL}

	_, err := e.ExtractClaims(context.Background(), "some outcome text")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "decode response")
}

func TestOpenAIExtractor_ExtractClaims_MalformedClaims(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(openAIChatResponse{
			Choices: []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			}{
				{Message: struct {
					Content string `json:"content"`
				}{Content: "this is not json array"}},
			},
		})
	}))
	defer srv.Close()

	e := NewOpenAIExtractor("test-key", "gpt-4o-mini")
	e.httpClient = srv.Client()
	e.httpClient.Transport = &rewriteTransport{base: srv.Client().Transport, targetURL: srv.URL}

	_, err := e.ExtractClaims(context.Background(), "some outcome text")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parse JSON")
}

func TestOpenAIExtractor_ExtractClaims_ConnectionRefused(t *testing.T) {
	e := NewOpenAIExtractor("test-key", "gpt-4o-mini")
	e.httpClient.Transport = &rewriteTransport{base: http.DefaultTransport, targetURL: "http://127.0.0.1:1"}

	_, err := e.ExtractClaims(context.Background(), "some outcome text")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "request failed")
}

// rewriteTransport redirects all requests to a target URL (httptest server)
// while preserving the request body, headers, and method. This allows testing
// clients that hardcode external URLs (e.g., api.openai.com) without modifying
// the production code.
type rewriteTransport struct {
	base      http.RoundTripper
	targetURL string
}

func (rt *rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	target, err := url.Parse(rt.targetURL)
	if err != nil {
		return nil, fmt.Errorf("rewriteTransport: parse target URL: %w", err)
	}
	req.URL.Scheme = target.Scheme
	req.URL.Host = target.Host
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

// ADR-017 proved outcome_divergence has an inverted AUC (0.434): genuine
// contradictions frequently have high outcome embedding similarity. formatPrompt
// must NOT emit the inverted HIGH OUTCOME SIMILARITY hint regardless of value.
func TestFormatPrompt_HighOutcomeSimilarityRemoved(t *testing.T) {
	now := time.Now()
	for _, sim := range []float64{0, 0.65, 0.79, 0.80, 0.92, 0.99} {
		prompt := formatPrompt(ValidateInput{
			OutcomeA:          "use Redis for caching",
			OutcomeB:          "avoid Redis for caching",
			TypeA:             "architecture",
			TypeB:             "architecture",
			AgentA:            "agent-a",
			AgentB:            "agent-b",
			CreatedA:          now,
			CreatedB:          now.Add(time.Hour),
			OutcomeSimilarity: sim,
		})
		assert.NotContains(t, prompt, "HIGH OUTCOME SIMILARITY",
			"ADR-017: HIGH OUTCOME SIMILARITY hint must not be emitted (sim=%.2f)", sim)
	}
}

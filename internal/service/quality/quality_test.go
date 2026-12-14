package quality

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
)

func strPtr(s string) *string { return &s }

// repeat returns a string of n copies of ch.
func repeat(ch byte, n int) string {
	return strings.Repeat(string(ch), n)
}

func TestScore_ZeroInput(t *testing.T) {
	d := model.TraceDecision{}
	assert.Equal(t, float32(0.0), Score(d, false), "empty decision should score 0")
}

func TestScore_MaximumScore(t *testing.T) {
	// Every factor at its maximum tier, including precedent_ref.
	d := model.TraceDecision{
		DecisionType: "architecture",
		Outcome:      "chose Redis for session caching now", // >20 chars → 0.10
		Confidence:   0.85,                                  // mid-range → 0.15
		Reasoning:    strPtr(repeat('x', 101)),              // >100 chars → 0.30
		Alternatives: []model.TraceAlternative{
			{Label: "a"},
			{Label: "b", RejectionReason: strPtr("not viable because of latency overhead issues")},
			{Label: "c", RejectionReason: strPtr("rejected due to licensing incompatibility")},
			{Label: "d", RejectionReason: strPtr("does not meet security requirements for production")},
		}, // >=3 substantive rejections → 0.20
		Evidence: []model.TraceEvidence{
			{SourceType: "document", Content: "evidence one"},
			{SourceType: "api_response", Content: "evidence two"},
		}, // >=2 evidence → 0.15
	}
	assert.InDelta(t, float32(1.0), Score(d, true), 0.001, "fully populated decision with precedent_ref should score 1.0")
}

func TestScore_MaximumScoreWithoutPrecedent(t *testing.T) {
	// Every content factor at maximum, but no precedent_ref → 0.90.
	d := model.TraceDecision{
		DecisionType: "architecture",
		Outcome:      "chose Redis for session caching now",
		Confidence:   0.85,
		Reasoning:    strPtr(repeat('x', 101)),
		Alternatives: []model.TraceAlternative{
			{Label: "a"},
			{Label: "b", RejectionReason: strPtr("not viable because of latency overhead issues")},
			{Label: "c", RejectionReason: strPtr("rejected due to licensing incompatibility")},
			{Label: "d", RejectionReason: strPtr("does not meet security requirements for production")},
		},
		Evidence: []model.TraceEvidence{
			{SourceType: "document", Content: "evidence one"},
			{SourceType: "api_response", Content: "evidence two"},
		},
	}
	assert.InDelta(t, float32(0.90), Score(d, false), 0.001, "fully populated decision without precedent_ref should score 0.90")
}

// ---------------------------------------------------------------------------
// Factor isolation tests: set only one factor at a time, verify its
// contribution in isolation.
// ---------------------------------------------------------------------------

func TestScore_Factor1_ConfidenceMidRange(t *testing.T) {
	d := model.TraceDecision{Confidence: 0.50}
	assert.InDelta(t, float32(0.15), Score(d, false), 0.001)
}

func TestScore_Factor1_ConfidenceEdge(t *testing.T) {
	// Values at the boundary of mid-range fall into the edge tier.
	d := model.TraceDecision{Confidence: 0.05}
	assert.InDelta(t, float32(0.10), Score(d, false), 0.001,
		"confidence == 0.05 is not > 0.05, so falls to edge tier")
}

func TestScore_Factor2_ReasoningLong(t *testing.T) {
	d := model.TraceDecision{Reasoning: strPtr(repeat('a', 101))}
	assert.InDelta(t, float32(0.30), Score(d, false), 0.001)
}

func TestScore_Factor3_SubstantiveRejections(t *testing.T) {
	// Three non-selected alternatives with substantive rejection reasons (>20 chars).
	d := model.TraceDecision{
		Alternatives: []model.TraceAlternative{
			{Label: "a"},
			{Label: "b", RejectionReason: strPtr("this option was rejected for good reason")},
			{Label: "c", RejectionReason: strPtr("too slow for production usage patterns")},
			{Label: "d", RejectionReason: strPtr("licensing issues prevent adoption here")},
		},
	}
	assert.InDelta(t, float32(0.20), Score(d, false), 0.001)
}

func TestScore_Factor3_AlternativesWithoutRejections_NoCredit(t *testing.T) {
	// Three alternatives but no rejection reasons → no credit (anti-gaming).
	d := model.TraceDecision{
		Alternatives: []model.TraceAlternative{
			{Label: "a"},
			{Label: "b"},
			{Label: "c"},
		},
	}
	assert.InDelta(t, float32(0.0), Score(d, false), 0.001,
		"alternatives without rejection reasons should not contribute to score")
}

func TestScore_Factor3_TwoSubstantiveRejections(t *testing.T) {
	// Both alternatives have substantive rejection reasons (>20 chars).
	d := model.TraceDecision{
		Alternatives: []model.TraceAlternative{
			{Label: "a", RejectionReason: strPtr("this option was rejected for reason one here")},
			{Label: "b", RejectionReason: strPtr("this option was rejected for good reason")},
		},
	}
	// 2 substantive rejections → 0.10 + 0.05 = 0.15
	assert.InDelta(t, float32(0.15), Score(d, false), 0.001)
}

func TestScore_Factor4_TwoEvidence(t *testing.T) {
	d := model.TraceDecision{
		Evidence: []model.TraceEvidence{
			{SourceType: "document", Content: "a"},
			{SourceType: "api_response", Content: "b"},
		},
	}
	assert.InDelta(t, float32(0.15), Score(d, false), 0.001)
}

func TestScore_StandardTypeNoBonus(t *testing.T) {
	// Standard and custom types score identically — no type bonus.
	standard := model.TraceDecision{DecisionType: "security"}
	custom := model.TraceDecision{DecisionType: "custom_workflow"}
	assert.Equal(t, Score(standard, false), Score(custom, false),
		"standard and custom types should score the same")
}

func TestScore_Factor5_SubstantiveOutcome(t *testing.T) {
	d := model.TraceDecision{Outcome: "chose Redis for session caching now"} // >20 chars
	assert.InDelta(t, float32(0.10), Score(d, false), 0.001)
}

func TestScore_Factor6_PrecedentRef(t *testing.T) {
	d := model.TraceDecision{}
	assert.InDelta(t, float32(0.10), Score(d, true), 0.001)
}

func TestScore_Factor6_NoPrecedentRef(t *testing.T) {
	d := model.TraceDecision{}
	assert.InDelta(t, float32(0.0), Score(d, false), 0.001)
}

// ---------------------------------------------------------------------------
// Confidence boundary tests
// ---------------------------------------------------------------------------

func TestScore_ConfidenceBoundaries(t *testing.T) {
	tests := []struct {
		name       string
		confidence float32
		want       float32
	}{
		{"exactly 0", 0.0, 0.0},          // not > 0 → no credit
		{"exactly 1", 1.0, 0.0},          // not < 1 → no credit
		{"exactly 0.05", 0.05, 0.10},     // > 0 && < 1 but not > 0.05 → edge tier
		{"exactly 0.95", 0.95, 0.10},     // > 0 && < 1 but not < 0.95 → edge tier
		{"just above 0.05", 0.06, 0.15},  // > 0.05 && < 0.95 → mid-range
		{"just below 0.95", 0.94, 0.15},  // > 0.05 && < 0.95 → mid-range
		{"just above 0", 0.01, 0.10},     // edge tier
		{"just below 1", 0.99, 0.10},     // edge tier
		{"mid-range center", 0.50, 0.15}, // mid-range
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := model.TraceDecision{Confidence: tt.confidence}
			assert.InDelta(t, tt.want, Score(d, false), 0.001)
		})
	}
}

// ---------------------------------------------------------------------------
// Reasoning length boundary tests
// ---------------------------------------------------------------------------

func TestScore_ReasoningBoundaries(t *testing.T) {
	tests := []struct {
		name string
		len  int
		want float32
	}{
		{"empty string", 0, 0.0},
		{"1 char", 1, 0.0},
		{"exactly 20 chars", 20, 0.0},    // not > 20
		{"21 chars", 21, 0.12},           // > 20, 0.30 * 0.40
		{"exactly 50 chars", 50, 0.12},   // not > 50
		{"51 chars", 51, 0.24},           // > 50, 0.30 * 0.80
		{"exactly 100 chars", 100, 0.24}, // not > 100
		{"101 chars", 101, 0.30},         // > 100, 0.30 * 1.00
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := repeat('x', tt.len)
			d := model.TraceDecision{Reasoning: &s}
			assert.InDelta(t, tt.want, Score(d, false), 0.001)
		})
	}
}

func TestScore_ReasoningNil(t *testing.T) {
	d := model.TraceDecision{Reasoning: nil}
	// No reasoning contribution.
	assert.InDelta(t, float32(0.0), Score(d, false), 0.001)
}

func TestScore_ReasoningWhitespaceOnly(t *testing.T) {
	// 30 spaces, but after TrimSpace the length is 0 → no credit.
	spaces := strings.Repeat(" ", 30)
	d := model.TraceDecision{Reasoning: &spaces}
	assert.InDelta(t, float32(0.0), Score(d, false), 0.001)
}

// ---------------------------------------------------------------------------
// Substantive rejection tests (replaces old alternatives count tests)
// ---------------------------------------------------------------------------

func TestScore_SubstantiveRejectionCount(t *testing.T) {
	makeAltsWithRejections := func(n int) []model.TraceAlternative {
		alts := []model.TraceAlternative{{Label: "selected"}}
		for i := range n {
			alts = append(alts, model.TraceAlternative{
				Label:           repeat('a'+byte(i%26), 1),
				RejectionReason: strPtr("this alternative was rejected because of reason " + repeat('x', 10)),
			})
		}
		return alts
	}

	tests := []struct {
		name  string
		count int
		want  float32
	}{
		{"0 substantive rejections", 0, 0.0},
		{"1 substantive rejection", 1, 0.10},
		{"2 substantive rejections", 2, 0.15},
		{"3 substantive rejections", 3, 0.20},
		{"5 substantive rejections", 5, 0.20},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := model.TraceDecision{Alternatives: makeAltsWithRejections(tt.count)}
			assert.InDelta(t, tt.want, Score(d, false), 0.001)
		})
	}
}

// ---------------------------------------------------------------------------
// Rejection reason edge cases
// ---------------------------------------------------------------------------

func TestScore_RejectionReasonTooShort(t *testing.T) {
	d := model.TraceDecision{
		Alternatives: []model.TraceAlternative{
			{Label: "a", RejectionReason: strPtr("too short")}, // 9 chars, not > 20
		},
	}
	// rejection too short → 0
	assert.InDelta(t, float32(0.0), Score(d, false), 0.001)
}

func TestScore_RejectionReasonExactly20(t *testing.T) {
	d := model.TraceDecision{
		Alternatives: []model.TraceAlternative{
			{Label: "a", RejectionReason: strPtr(repeat('x', 20))}, // 20 chars, not > 20
		},
	}
	assert.InDelta(t, float32(0.0), Score(d, false), 0.001)
}

func TestScore_RejectionReasonExactly21(t *testing.T) {
	d := model.TraceDecision{
		Alternatives: []model.TraceAlternative{
			{Label: "a", RejectionReason: strPtr(repeat('x', 21))}, // 21 chars, > 20 → credit
		},
	}
	// 1 substantive rejection → 0.10
	assert.InDelta(t, float32(0.10), Score(d, false), 0.001)
}

func TestScore_RejectionReasonNil(t *testing.T) {
	d := model.TraceDecision{
		Alternatives: []model.TraceAlternative{
			{Label: "a", RejectionReason: nil},
		},
	}
	assert.InDelta(t, float32(0.0), Score(d, false), 0.001)
}

func TestScore_RejectionReasonWhitespace(t *testing.T) {
	// 25 chars of whitespace trims to 0 → no credit.
	ws := strings.Repeat(" ", 25)
	d := model.TraceDecision{
		Alternatives: []model.TraceAlternative{
			{Label: "a", RejectionReason: &ws},
		},
	}
	assert.InDelta(t, float32(0.0), Score(d, false), 0.001)
}

func TestScore_RejectionReasonMixed(t *testing.T) {
	// Two non-selected alternatives: one without rejection, one with substantive rejection.
	d := model.TraceDecision{
		Alternatives: []model.TraceAlternative{
			{Label: "a", RejectionReason: nil},
			{Label: "b", RejectionReason: strPtr("this option was rejected for good reason")},
		},
	}
	// 1 substantive rejection → 0.10
	assert.InDelta(t, float32(0.10), Score(d, false), 0.001)
}

// ---------------------------------------------------------------------------
// Evidence count boundary tests
// ---------------------------------------------------------------------------

func TestScore_EvidenceCount(t *testing.T) {
	makeEvidence := func(n int) []model.TraceEvidence {
		ev := make([]model.TraceEvidence, n)
		for i := range ev {
			ev[i] = model.TraceEvidence{SourceType: "document", Content: "content"}
		}
		return ev
	}

	tests := []struct {
		name  string
		count int
		want  float32
	}{
		{"0 evidence", 0, 0.0},
		{"1 evidence", 1, 0.10},
		{"2 evidence", 2, 0.15},
		{"5 evidence", 5, 0.15},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := model.TraceDecision{Evidence: makeEvidence(tt.count)}
			assert.InDelta(t, tt.want, Score(d, false), 0.001)
		})
	}
}

// ---------------------------------------------------------------------------
// Decision type tests
// ---------------------------------------------------------------------------

func TestScore_NonStandardDecisionType(t *testing.T) {
	d := model.TraceDecision{DecisionType: "custom_workflow"}
	assert.InDelta(t, float32(0.0), Score(d, false), 0.001)
}

func TestScore_AllDefaultStandardDecisionTypes_NoBonus(t *testing.T) {
	// Standard types no longer get a scoring bonus.
	for dt := range DefaultStandardDecisionTypes {
		t.Run(dt, func(t *testing.T) {
			d := model.TraceDecision{DecisionType: dt}
			assert.InDelta(t, float32(0.0), Score(d, false), 0.001,
				"type-only decision should score 0 regardless of standard status")
		})
	}
}

// ---------------------------------------------------------------------------
// Outcome boundary tests
// ---------------------------------------------------------------------------

func TestScore_OutcomeBoundaries(t *testing.T) {
	tests := []struct {
		name    string
		outcome string
		want    float32
	}{
		{"empty", "", 0.0},
		{"exactly 20 chars", repeat('x', 20), 0.0},
		{"21 chars — concise decision", repeat('x', 21), 0.10},
		{"300 chars — upper bound of concise tier", repeat('x', 300), 0.10},
		{"301 chars — starts medium penalty", repeat('x', 301), 0.07},
		{"500 chars — upper bound of medium tier", repeat('x', 500), 0.07},
		{"501 chars — verbose, heavy penalty", repeat('x', 501), 0.04},
		{"whitespace padded to 25 but trimmed to 15", "   " + repeat('x', 15) + "       ", 0.0},
		{"whitespace padded to 30 with 21 content", "    " + repeat('x', 21) + "     ", 0.10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := model.TraceDecision{Outcome: tt.outcome}
			assert.InDelta(t, tt.want, Score(d, false), 0.001)
		})
	}
}

// ---------------------------------------------------------------------------
// Composite scoring: verify additive behavior of multiple factors.
// ---------------------------------------------------------------------------

func TestScore_TwoFactorsCombined(t *testing.T) {
	// Confidence mid-range (0.15) + outcome >20 chars (0.10) = 0.25
	d := model.TraceDecision{
		Outcome:    "chose latency over throughput for user-facing endpoint",
		Confidence: 0.70,
	}
	assert.InDelta(t, float32(0.25), Score(d, false), 0.001)
}

func TestScore_ThreeFactorsCombined(t *testing.T) {
	// Confidence mid-range (0.15) + reasoning >100 (0.30) + 2 evidence (0.15) = 0.60
	d := model.TraceDecision{
		Confidence: 0.60,
		Reasoning:  strPtr(repeat('r', 101)),
		Evidence: []model.TraceEvidence{
			{SourceType: "document", Content: "a"},
			{SourceType: "document", Content: "b"},
		},
	}
	assert.InDelta(t, float32(0.60), Score(d, false), 0.001)
}

// ---------------------------------------------------------------------------
// Uniform scoring: score is independent of decision type.
// This is a critical invariant — changing the formula per type would break
// aggregate comparability and create stored score discontinuities.
// ---------------------------------------------------------------------------

func TestScore_UniformAcrossTypes(t *testing.T) {
	// Same content, different types → same score.
	d := model.TraceDecision{
		Outcome:    "root cause is a race condition in the event buffer flush",
		Confidence: 0.70,
		Reasoning:  strPtr(repeat('r', 101)),
	}

	types := []string{"investigation", "security", "architecture", "planning", "code_review"}
	scores := make(map[string]float32)
	for _, dt := range types {
		d.DecisionType = dt
		scores[dt] = Score(d, false)
	}

	// Scoring is uniform — no type-specific bonus or penalty.
	first := scores[types[0]]
	for _, dt := range types[1:] {
		assert.InDelta(t, first, scores[dt], 0.001,
			"%s and %s should have the same score with identical content", types[0], dt)
	}
}

// ---------------------------------------------------------------------------
// DefaultStandardDecisionTypes map completeness
// ---------------------------------------------------------------------------

func TestDefaultStandardDecisionTypes_Contains(t *testing.T) {
	expected := []string{
		"model_selection", "architecture", "data_source", "error_handling",
		"feature_scope", "trade_off", "deployment", "security",
		"code_review", "investigation", "planning", "assessment",
	}
	assert.Equal(t, len(expected), len(DefaultStandardDecisionTypes),
		"DefaultStandardDecisionTypes should have exactly %d entries", len(expected))
	for _, dt := range expected {
		assert.True(t, DefaultStandardDecisionTypes[dt], "%q should be a standard decision type", dt)
	}
}

func TestDefaultStandardDecisionTypes_ExcludesUnknown(t *testing.T) {
	bogus := []string{"", "unknown", "custom", "MODEL_SELECTION", "Architecture"}
	for _, dt := range bogus {
		assert.False(t, DefaultStandardDecisionTypes[dt], "%q should not be a standard decision type", dt)
	}
}

// ---------------------------------------------------------------------------
// ComputeOutcomeScore tests
// ---------------------------------------------------------------------------

func TestComputeOutcomeScore_NoAssessments(t *testing.T) {
	s := model.AssessmentSummary{Total: 0}
	assert.Nil(t, ComputeOutcomeScore(s), "no assessments should return nil")
}

func TestComputeOutcomeScore_AllCorrect(t *testing.T) {
	s := model.AssessmentSummary{Total: 3, Correct: 3}
	score := ComputeOutcomeScore(s)
	assert.NotNil(t, score)
	assert.InDelta(t, float32(1.0), *score, 0.001)
}

func TestComputeOutcomeScore_AllIncorrect(t *testing.T) {
	s := model.AssessmentSummary{Total: 2, Incorrect: 2}
	score := ComputeOutcomeScore(s)
	assert.NotNil(t, score)
	assert.InDelta(t, float32(0.0), *score, 0.001)
}

func TestComputeOutcomeScore_Mixed(t *testing.T) {
	// 1 correct + 1 partial + 1 incorrect = (1 + 0.5) / 3 = 0.5
	s := model.AssessmentSummary{Total: 3, Correct: 1, PartiallyCorrect: 1, Incorrect: 1}
	score := ComputeOutcomeScore(s)
	assert.NotNil(t, score)
	assert.InDelta(t, float32(0.5), *score, 0.001)
}

func TestComputeOutcomeScore_AllPartial(t *testing.T) {
	// 4 partial = (0 + 0.5*4) / 4 = 0.5
	s := model.AssessmentSummary{Total: 4, PartiallyCorrect: 4}
	score := ComputeOutcomeScore(s)
	assert.NotNil(t, score)
	assert.InDelta(t, float32(0.5), *score, 0.001)
}

// ---------------------------------------------------------------------------
// Completeness profile tests (profiles drive tips, not scoring)
// ---------------------------------------------------------------------------

func TestProfileFor_DefaultOverride(t *testing.T) {
	overrides := map[string]CompletenessProfile{
		"architecture": {MinEvidence: 3, AlternativesExpected: true, MaxConfidenceNoEvidence: 0.70},
	}
	p := ProfileFor("architecture", overrides)
	assert.Equal(t, 3, p.MinEvidence, "override should take precedence")

	// Non-overridden type falls to built-in default.
	p2 := ProfileFor("investigation", overrides)
	assert.Equal(t, 0, p2.MinEvidence, "investigation should use built-in default")

	// Unknown type falls to DefaultProfile.
	p3 := ProfileFor("custom_thing", overrides)
	assert.Equal(t, DefaultProfile, p3)
}

func TestProfileFor_NilOverrides(t *testing.T) {
	p := ProfileFor("security", nil)
	assert.Equal(t, DefaultProfiles["security"], p)

	p2 := ProfileFor("unknown_type", nil)
	assert.Equal(t, DefaultProfile, p2)
}

// ---------------------------------------------------------------------------
// Type expectation tests
// ---------------------------------------------------------------------------

func TestExpectationFor_KnownTypes(t *testing.T) {
	tests := []struct {
		decisionType string
		wantMin      float64
	}{
		{"investigation", 0.30},
		{"planning", 0.30},
		{"assessment", 0.30},
		{"code_review", 0.45},
		{"architecture", 0.55},
		{"trade_off", 0.55},
		{"security", 0.60},
	}
	for _, tt := range tests {
		t.Run(tt.decisionType, func(t *testing.T) {
			e := ExpectationFor(tt.decisionType)
			assert.InDelta(t, tt.wantMin, e.ExpectedMin, 0.001)
		})
	}
}

func TestExpectationFor_UnknownType(t *testing.T) {
	e := ExpectationFor("custom_workflow")
	assert.InDelta(t, 0.40, e.ExpectedMin, 0.001, "unknown types should get default expectation of 0.40")
}

func TestExpectationFor_AllStandardTypesHaveExpectations(t *testing.T) {
	// Verify that every type with an expectation is a standard type.
	for dt := range DefaultExpectations {
		assert.True(t, DefaultStandardDecisionTypes[dt],
			"type %q has an expectation but is not a standard decision type", dt)
	}
}

// ---------------------------------------------------------------------------
// BuildStandardTypes tests
// ---------------------------------------------------------------------------

func TestBuildStandardTypes_NilReturnsDefaults(t *testing.T) {
	result := BuildStandardTypes(nil)
	assert.Equal(t, DefaultStandardDecisionTypes, result)
}

func TestBuildStandardTypes_EmptyReturnsDefaults(t *testing.T) {
	result := BuildStandardTypes([]string{})
	assert.Equal(t, DefaultStandardDecisionTypes, result)
}

func TestBuildStandardTypes_CustomList(t *testing.T) {
	result := BuildStandardTypes([]string{"data_pipeline", "Access_Control", "  security  "})
	assert.True(t, result["data_pipeline"])
	assert.True(t, result["access_control"], "should be lowercased")
	assert.True(t, result["security"], "should be trimmed")
	assert.False(t, result["architecture"], "should not include defaults")
	assert.Equal(t, 3, len(result))
}

func TestBuildStandardTypes_IgnoresEmpty(t *testing.T) {
	result := BuildStandardTypes([]string{"architecture", "", "  ", "security"})
	assert.Equal(t, 2, len(result))
	assert.True(t, result["architecture"])
	assert.True(t, result["security"])
}

// ---------------------------------------------------------------------------
// SuggestStandardType tests
// ---------------------------------------------------------------------------

func TestSuggestStandardType_ExactMatch(t *testing.T) {
	// Exact match returns empty — no suggestion needed.
	result := SuggestStandardType("architecture", DefaultStandardDecisionTypes, 3)
	assert.Equal(t, "", result, "exact match should not produce a suggestion")
}

func TestSuggestStandardType_Typo(t *testing.T) {
	result := SuggestStandardType("arhitecture", DefaultStandardDecisionTypes, 3)
	assert.Equal(t, "architecture", result)
}

func TestSuggestStandardType_DelimiterVariant(t *testing.T) {
	result := SuggestStandardType("trade-off", DefaultStandardDecisionTypes, 3)
	assert.Equal(t, "trade_off", result)
}

func TestSuggestStandardType_NoMatch(t *testing.T) {
	result := SuggestStandardType("completely_different_thing", DefaultStandardDecisionTypes, 3)
	assert.Equal(t, "", result, "distant types should not produce a suggestion")
}

func TestSuggestStandardType_MissingUnderscore(t *testing.T) {
	result := SuggestStandardType("tradeoff", DefaultStandardDecisionTypes, 3)
	assert.Equal(t, "trade_off", result)
}

func TestSuggestStandardType_ShortInputRejected(t *testing.T) {
	// "bug" (3 chars) with maxDist=2 would match "build" without the length guard.
	types := map[string]bool{"build": true, "test": true}
	assert.Equal(t, "", SuggestStandardType("bug", types, 2), "short input should not match")
	assert.Equal(t, "", SuggestStandardType("bu", types, 2), "very short input should not match")
	// "tset" (4 chars) with maxDist=2 has len >= maxDist+3 = 5? No, 4 < 5. Still rejected.
	assert.Equal(t, "", SuggestStandardType("tset", types, 2), "4-char input with maxDist=2 should be rejected")
	// "tests" (5 chars) with maxDist=2 should match "test" (distance 1).
	assert.Equal(t, "test", SuggestStandardType("tests", types, 2), "5-char input with maxDist=2 should match")
}

// ---------------------------------------------------------------------------
// levenshtein tests
// ---------------------------------------------------------------------------

func TestLevenshtein(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{"", "", 0},
		{"a", "", 1},
		{"", "a", 1},
		{"abc", "abc", 0},
		{"abc", "abd", 1},
		{"trade_off", "trade-off", 1},
		{"trade_off", "tradeoff", 1},
		{"architecture", "arhitecture", 1},
		{"kitten", "sitting", 3},
		// Multi-byte: each CJK character is one rune, not three bytes.
		{"日本語", "日本人", 1},
		{"café", "cafe", 1},
		{"日本", "", 2},
		{"", "日本", 2},
		{"über", "uber", 1},
	}
	for _, tt := range tests {
		t.Run(tt.a+"_"+tt.b, func(t *testing.T) {
			assert.Equal(t, tt.want, levenshtein(tt.a, tt.b))
		})
	}
}

// ---------- AdjustConfidence tests ----------

func TestAdjustConfidence_NoAdjustmentNeeded(t *testing.T) {
	// Moderate confidence with evidence and alternatives — no adjustment.
	adj := AdjustConfidence(0.75, 2, 3, 120)
	assert.False(t, adj.WasAdjusted)
	assert.Equal(t, float32(0.75), adj.Adjusted)
	assert.Empty(t, adj.Reasons)
}

func TestAdjustConfidence_HighConfNoEvidence(t *testing.T) {
	// conf 0.92 with 0 evidence → reduced by 0.15 = 0.77.
	adj := AdjustConfidence(0.92, 0, 3, 120)
	assert.True(t, adj.WasAdjusted)
	assert.InDelta(t, 0.77, adj.Adjusted, 0.001)
	assert.Equal(t, float32(0.92), adj.Original)
	assert.Len(t, adj.Reasons, 1)
}

func TestAdjustConfidence_HighConfNoAlternatives(t *testing.T) {
	// conf 0.88 with evidence but 0 alternatives → reduced by 0.10.
	adj := AdjustConfidence(0.88, 2, 0, 120)
	assert.True(t, adj.WasAdjusted)
	assert.InDelta(t, 0.78, adj.Adjusted, 0.001)
	assert.Len(t, adj.Reasons, 1)
}

func TestAdjustConfidence_HighConfShortReasoning(t *testing.T) {
	// conf 0.85 with evidence and alts but short reasoning → reduced by 0.10.
	adj := AdjustConfidence(0.85, 2, 3, 30)
	assert.True(t, adj.WasAdjusted)
	assert.InDelta(t, 0.75, adj.Adjusted, 0.001)
	assert.Len(t, adj.Reasons, 1)
}

func TestAdjustConfidence_StackAtDecimalThreshold(t *testing.T) {
	// Both reductions reach exactly 0.80. Short reasoning must then
	// trigger the next rule just as it would at an initial score of 0.80.
	for _, tc := range []struct {
		original float32
		evidence int
	}{
		{0.95, 0},
		{0.90, 1},
	} {
		at := AdjustConfidence(tc.original, tc.evidence, 0, 50)
		require.Equal(t, float32(0.8), at.Adjusted)
		require.Equal(t, tc.original, at.Original)
		require.Len(t, at.Reasons, 1)
		stacked := AdjustConfidence(tc.original, tc.evidence, 0, 49)
		require.Equal(t, float32(0.7), stacked.Adjusted)
		require.Len(t, stacked.Reasons, 2)
		below := AdjustConfidence(math.Nextafter32(tc.original, 0), tc.evidence, 0, 49)
		require.Less(t, below.Adjusted, float32(0.8))
		require.Len(t, below.Reasons, 1)
	}
}

func TestAdjustConfidence_EvidenceAndReasoningStack(t *testing.T) {
	// conf 0.96, 0 evidence, has alts, short reasoning → two rules stack:
	// Rule 1: 0.96 - 0.15 = 0.81. Rule 2: skipped (has alts).
	// Rule 3: 0.81 >= 0.8, reasoning < 50 → 0.81 - 0.10 = 0.71.
	adj := AdjustConfidence(0.96, 0, 3, 10)
	assert.True(t, adj.WasAdjusted)
	assert.InDelta(t, 0.71, adj.Adjusted, 0.01)
	assert.Len(t, adj.Reasons, 2)
}

func TestAdjustConfidence_TwoRulesStack(t *testing.T) {
	// conf 0.88, has evidence (so rule 1 doesn't fire), 0 alts, 10-char reasoning.
	// Rule 2: 0.88 >= 0.85, 0 alts → 0.78. Rule 3: 0.78 < 0.8, does NOT fire.
	adj := AdjustConfidence(0.88, 1, 0, 10)
	assert.True(t, adj.WasAdjusted)
	assert.InDelta(t, 0.78, adj.Adjusted, 0.001)
	assert.Len(t, adj.Reasons, 1)
}

func TestAdjustConfidence_FloorAt030(t *testing.T) {
	// conf 0.3, all weaknesses — but 0.3 < 0.8, so no rules fire.
	adj := AdjustConfidence(0.3, 0, 0, 0)
	assert.False(t, adj.WasAdjusted)
	assert.Equal(t, float32(0.3), adj.Adjusted)
}

func TestAdjustConfidence_FloorPreventsUnderflow(t *testing.T) {
	// conf 0.85, 0 evidence, 0 alts, short reasoning → all three rules try:
	// Rule 1: 0.85 - 0.15 = 0.70. Rule 2: 0.70 < 0.85, skip.
	// Rule 3: 0.70 < 0.8, skip. Final = 0.70.
	// Now test with higher conf to approach the floor:
	// conf 0.80, 0 evidence → 0.80 - 0.15 = 0.65. Rule 3: 0.65 < 0.8, skip.
	adj := AdjustConfidence(0.80, 0, 0, 10)
	assert.True(t, adj.WasAdjusted)
	assert.InDelta(t, 0.65, adj.Adjusted, 0.001)
}

func TestAdjustConfidence_BelowAllThresholds(t *testing.T) {
	// Low confidence — no rules fire regardless of missing fields.
	adj := AdjustConfidence(0.5, 0, 0, 0)
	assert.False(t, adj.WasAdjusted)
	assert.Equal(t, float32(0.5), adj.Adjusted)
}

func TestAdjustConfidence_ExactThresholdBoundaries(t *testing.T) {
	// Exactly 0.9 with 0 evidence → rule 1 fires: 0.9 - 0.15 = 0.75.
	adj := AdjustConfidence(0.9, 0, 2, 120)
	assert.True(t, adj.WasAdjusted)
	assert.InDelta(t, 0.75, adj.Adjusted, 0.001)

	// Exactly 0.85 with 0 alts → rule 2 fires.
	adj = AdjustConfidence(0.85, 1, 0, 120)
	assert.True(t, adj.WasAdjusted)
	assert.InDelta(t, 0.75, adj.Adjusted, 0.001)

	// Exactly 0.8 with short reasoning → rule 3 fires.
	adj = AdjustConfidence(0.8, 1, 1, 49)
	assert.True(t, adj.WasAdjusted)
	assert.InDelta(t, 0.7, adj.Adjusted, 0.001)
}

func TestAdjustConfidence_JustBelowThresholds(t *testing.T) {
	// 0.799 < 0.8 → rule 1 does not fire (no evidence).
	adj := AdjustConfidence(0.799, 0, 2, 120)
	assert.False(t, adj.WasAdjusted)

	// 0.849 < 0.85 → rule 2 does not fire (no alts).
	adj = AdjustConfidence(0.849, 1, 0, 120)
	assert.False(t, adj.WasAdjusted)

	// 0.799 < 0.8 → rule 3 does not fire (short reasoning).
	adj = AdjustConfidence(0.799, 1, 1, 10)
	assert.False(t, adj.WasAdjusted)
}

// ---------------------------------------------------------------------------
// ParseCompletenessProfiles tests (Issue #765)
// ---------------------------------------------------------------------------

func TestParseCompletenessProfiles_EmptyAndNull(t *testing.T) {
	for _, raw := range []string{"", "   ", "\t\n", "null"} {
		m, err := ParseCompletenessProfiles(raw)
		require.NoError(t, err, "input %q", raw)
		assert.Nil(t, m, "input %q should return nil map", raw)
	}
}

func TestParseCompletenessProfiles_ValidAndNormalized(t *testing.T) {
	raw := `{
		"Security": {"min_evidence": 3, "alternatives_expected": true, "max_confidence_no_evidence": 0.70},
		"  ARCHITECTURE  ": {"min_evidence": 4},
		"custom_type": {"min_evidence": 0, "alternatives_expected": false, "max_confidence_no_evidence": 0.0}
	}`
	m, err := ParseCompletenessProfiles(raw)
	require.NoError(t, err)
	require.Len(t, m, 3)

	// Full override on known type.
	assert.Equal(t, CompletenessProfile{
		MinEvidence:             3,
		AlternativesExpected:    true,
		MaxConfidenceNoEvidence: 0.70,
	}, m["security"])

	// Partial override on known type inherits built-in defaults for omitted fields.
	assert.Equal(t, CompletenessProfile{
		MinEvidence:             4,
		AlternativesExpected:    DefaultProfiles["architecture"].AlternativesExpected,
		MaxConfidenceNoEvidence: DefaultProfiles["architecture"].MaxConfidenceNoEvidence,
	}, m["architecture"])

	// Explicit zeros are preserved (not overwritten by DefaultProfile).
	assert.Equal(t, CompletenessProfile{
		MinEvidence:             0,
		AlternativesExpected:    false,
		MaxConfidenceNoEvidence: 0.0,
	}, m["custom_type"])

	// Partial override on unknown type inherits DefaultProfile for omitted fields.
	m2, err := ParseCompletenessProfiles(`{"brand_new": {"min_evidence": 2}}`)
	require.NoError(t, err)
	assert.Equal(t, CompletenessProfile{
		MinEvidence:             2,
		AlternativesExpected:    DefaultProfile.AlternativesExpected,
		MaxConfidenceNoEvidence: DefaultProfile.MaxConfidenceNoEvidence,
	}, m2["brand_new"])
}

func TestParseCompletenessProfiles_RejectsInvalid(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		errPart string
	}{
		{"invalid JSON", `{not json}`, "invalid completeness profiles JSON"},
		{"trailing garbage", `{"security":{}} trailing`, "trailing data"},
		{"unknown field", `{"security":{"min_evidnce":2}}`, "unknown field"},
		{"empty key", `{"": {"min_evidence": 1}}`, "empty decision_type key"},
		{"whitespace key", `{"   ": {"min_evidence": 1}}`, "empty decision_type key"},
		{"duplicate normalized key", `{"security": {"min_evidence": 1}, "Security": {"min_evidence": 2}}`, "duplicate decision_type key"},
		{"negative min_evidence", `{"security": {"min_evidence": -1}}`, "min_evidence"},
		{"max_confidence below 0", `{"security": {"max_confidence_no_evidence": -0.01}}`, "out of range"},
		{"max_confidence above 1", `{"security": {"max_confidence_no_evidence": 1.01}}`, "out of range"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, err := ParseCompletenessProfiles(tt.raw)
			require.Error(t, err)
			assert.Nil(t, m)
			assert.Contains(t, err.Error(), tt.errPart)
		})
	}
}

// ---------------------------------------------------------------------------
// Exact Gain Helper tests (Issue #766)
// Every gain helper MUST match Score(after) - Score(before) to float precision.
// ---------------------------------------------------------------------------

func TestReasoningMaxGain_MatchesScore(t *testing.T) {
	before := model.TraceDecision{}
	after := model.TraceDecision{Reasoning: strPtr(repeat('r', 101))}
	want := Score(after, false) - Score(before, false)
	assert.InDelta(t, float64(want), float64(ReasoningMaxGain()), 1e-6)
	assert.InDelta(t, 0.30, float64(ReasoningMaxGain()), 1e-6)
}

func TestReasoningGain_MatchesScoreDelta(t *testing.T) {
	fullReasoning := repeat('r', 101)
	tests := []struct {
		name      string
		reasoning string
	}{
		{"empty", ""},
		{"whitespace only", "          "},
		{"boundary 20 chars", repeat('r', 20)},
		{"tier 1 lower 21 chars", repeat('r', 21)},
		{"tier 1 upper 50 chars", repeat('r', 50)},
		{"tier 2 lower 51 chars", repeat('r', 51)},
		{"tier 2 upper 100 chars", repeat('r', 100)},
		{"max tier 101 chars", repeat('r', 101)},
		{"well above max 250 chars", repeat('r', 250)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := tt.reasoning
			before := model.TraceDecision{Reasoning: &r}
			after := model.TraceDecision{Reasoning: &fullReasoning}
			want := Score(after, false) - Score(before, false)
			got := ReasoningGain(tt.reasoning)
			assert.InDelta(t, float64(want), float64(got), 1e-6,
				"ReasoningGain(%d chars) must match Score(after)-Score(before)", len(tt.reasoning))
		})
	}
}

func TestAlternativesGain_MatchesScoreDelta(t *testing.T) {
	makeAlts := func(n int) []model.TraceAlternative {
		alts := make([]model.TraceAlternative, n)
		for i := range n {
			alts[i] = model.TraceAlternative{
				Label:           "alt",
				RejectionReason: strPtr("rejected because it fails latency SLO under peak load"),
			}
		}
		return alts
	}

	for current := 0; current <= 4; current++ {
		for target := current; target <= 4; target++ {
			t.Run(
				fmt.Sprintf("from_%d_to_%d", current, target),
				func(t *testing.T) {
					before := model.TraceDecision{Alternatives: makeAlts(current)}
					after := model.TraceDecision{Alternatives: makeAlts(target)}
					want := Score(after, false) - Score(before, false)
					got := AlternativesGain(current, target)
					assert.InDelta(t, float64(want), float64(got), 1e-6)
				},
			)
		}
	}

	// Regression check for issue #766: 0 -> 3 is +0.20 (+20%), NOT 3*5 = +15%.
	assert.InDelta(t, 0.20, float64(AlternativesGain(0, 3)), 1e-6)
	// Decreasing target returns 0, never negative.
	assert.Equal(t, float32(0), AlternativesGain(3, 1))
	// Exported CountSubstantiveRejections matches Score behavior.
	assert.Equal(t, 2, CountSubstantiveRejections(makeAlts(2)))
}

func TestEvidenceGain_MatchesScoreDelta(t *testing.T) {
	makeEv := func(n int) []model.TraceEvidence {
		ev := make([]model.TraceEvidence, n)
		for i := range n {
			ev[i] = model.TraceEvidence{SourceType: "document", Content: "fact"}
		}
		return ev
	}

	for current := 0; current <= 3; current++ {
		for target := current; target <= 3; target++ {
			t.Run(
				fmt.Sprintf("from_%d_to_%d", current, target),
				func(t *testing.T) {
					before := model.TraceDecision{Evidence: makeEv(current)}
					after := model.TraceDecision{Evidence: makeEv(target)}
					want := Score(after, false) - Score(before, false)
					got := EvidenceGain(current, target)
					assert.InDelta(t, float64(want), float64(got), 1e-6)
				},
			)
		}
	}

	assert.Equal(t, float32(0), EvidenceGain(2, 1))
}

func TestConfidenceGain_MatchesScoreDelta(t *testing.T) {
	tests := []struct {
		name       string
		confidence float32
	}{
		{"zero", 0.0},
		{"one", 1.0},
		{"edge low 0.01", 0.01},
		{"boundary 0.05", 0.05},
		{"mid 0.06", 0.06},
		{"mid 0.50", 0.50},
		{"mid 0.94", 0.94},
		{"boundary 0.95", 0.95},
		{"edge high 0.99", 0.99},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := model.TraceDecision{Confidence: tt.confidence}
			after := model.TraceDecision{Confidence: 0.70}
			want := Score(after, false) - Score(before, false)
			got := ConfidenceGain(tt.confidence)
			assert.InDelta(t, float64(want), float64(got), 1e-6)
		})
	}
}

func TestOutcomeGain_MatchesScoreDelta(t *testing.T) {
	concise := repeat('o', 50)
	tests := []struct {
		name    string
		outcome string
	}{
		{"empty", ""},
		{"too short 20", repeat('o', 20)},
		{"concise 21", repeat('o', 21)},
		{"concise 300", repeat('o', 300)},
		{"medium penalty 301", repeat('o', 301)},
		{"medium penalty 500", repeat('o', 500)},
		{"heavy penalty 501", repeat('o', 501)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := model.TraceDecision{Outcome: tt.outcome}
			after := model.TraceDecision{Outcome: concise}
			want := Score(after, false) - Score(before, false)
			got := OutcomeGain(tt.outcome)
			assert.InDelta(t, float64(want), float64(got), 1e-6)
		})
	}
}

func TestPrecedentGain_MatchesScoreDelta(t *testing.T) {
	d := model.TraceDecision{}
	assert.InDelta(t, float64(Score(d, true)-Score(d, false)), float64(PrecedentGain(false)), 1e-6)
	assert.InDelta(t, float64(Score(d, true)-Score(d, true)), float64(PrecedentGain(true)), 1e-6)
}

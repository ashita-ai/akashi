package suggest

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/ashita-ai/akashi/internal/service/quality"
)

func TestSuggestStandardType_ExactMatch(t *testing.T) {
	// Exact match returns empty — no suggestion needed.
	result := DecisionType("architecture", quality.DefaultStandardDecisionTypes, 3)
	assert.Equal(t, "", result, "exact match should not produce a suggestion")
}

func TestSuggestStandardTypeSkipsAmbiguousNames(t *testing.T) {
	types := quality.BuildStandardTypes([]string{"rollout", "rollout1"})
	assert.Empty(t, DecisionType("rollout2", types, 2))
	assert.Empty(t, DecisionType("rollout", types, 2))
	assert.Empty(t, DecisionType("日本語", quality.BuildStandardTypes([]string{"日本人"}), 2))
}

func TestSuggestStandardType_Typo(t *testing.T) {
	result := DecisionType("arhitecture", quality.DefaultStandardDecisionTypes, 3)
	assert.Equal(t, "architecture", result)
}

func TestSuggestStandardType_DelimiterVariant(t *testing.T) {
	result := DecisionType("trade-off", quality.DefaultStandardDecisionTypes, 3)
	assert.Equal(t, "trade_off", result)
}

func TestSuggestStandardType_NoMatch(t *testing.T) {
	result := DecisionType("completely_different_thing", quality.DefaultStandardDecisionTypes, 3)
	assert.Equal(t, "", result, "distant types should not produce a suggestion")
}

func TestSuggestStandardType_MissingUnderscore(t *testing.T) {
	result := DecisionType("tradeoff", quality.DefaultStandardDecisionTypes, 3)
	assert.Equal(t, "trade_off", result)
}

func TestSuggestStandardType_ShortInputRejected(t *testing.T) {
	// "bug" (3 chars) with maxDist=2 would match "build" without the length guard.
	types := map[string]bool{"build": true, "test": true}
	assert.Equal(t, "", DecisionType("bug", types, 2), "short input should not match")
	assert.Equal(t, "", DecisionType("bu", types, 2), "very short input should not match")
	// "tset" (4 chars) with maxDist=2 has len >= maxDist+3 = 5? No, 4 < 5. Still rejected.
	assert.Equal(t, "", DecisionType("tset", types, 2), "4-char input with maxDist=2 should be rejected")
	// "tests" (5 chars) with maxDist=2 should match "test" (distance 1).
	assert.Equal(t, "test", DecisionType("tests", types, 2), "5-char input with maxDist=2 should match")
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

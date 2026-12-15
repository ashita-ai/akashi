// Package quality provides decision trace completeness scoring.
// Completeness scores (0.0-1.0) measure trace completeness at write time —
// whether the agent provided reasoning, alternatives, evidence, etc.
// They do NOT measure whether the decision was correct or adopted.
//
// Scoring is UNIFORM across all decision types. A score of 0.55 means the
// same thing regardless of whether the decision is an investigation or a
// security call. This preserves cross-type comparability and avoids stored
// score discontinuities when profiles change.
//
// Per-type differentiation happens in two places:
//   - Tips (computeMissingFields in mcp/tools.go) are profile-aware: agents
//     only get tips relevant to their decision type.
//   - Health thresholds (TypeExpectation) define per-type acceptable levels.
//     The stats breakdown shows which types fall below their threshold.
package quality

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/ashita-ai/akashi/internal/model"
)

// DefaultStandardDecisionTypes are the canonical types from prompt templates.
// Using standard types improves discoverability and consistency.
var DefaultStandardDecisionTypes = map[string]bool{
	"model_selection": true,
	"architecture":    true,
	"data_source":     true,
	"error_handling":  true,
	"feature_scope":   true,
	"trade_off":       true,
	"deployment":      true,
	"security":        true,
	"code_review":     true,
	"investigation":   true,
	"planning":        true,
	"assessment":      true,
}

// BuildStandardTypes returns a standard types set from a custom list.
// If overrides is nil or empty, returns DefaultStandardDecisionTypes.
// Entries are normalized to lowercase and trimmed.
func BuildStandardTypes(overrides []string) map[string]bool {
	if len(overrides) == 0 {
		return DefaultStandardDecisionTypes
	}
	m := make(map[string]bool, len(overrides))
	for _, t := range overrides {
		t = strings.ToLower(strings.TrimSpace(t))
		if t != "" {
			m[t] = true
		}
	}
	return m
}

// SuggestStandardType returns the closest standard type if the edit distance
// is <= maxDist, or empty string if no close match exists. Exact matches
// (distance 0) are not returned since they need no suggestion.
func SuggestStandardType(input string, standardTypes map[string]bool, maxDist int) string {
	// Short inputs produce false matches: "bug" (3 chars) is within distance 2
	// of "build" (5 chars). Require the input to be long enough that a match
	// represents a plausible typo, not a coincidence.
	if len(input) < maxDist+3 {
		return ""
	}
	best := ""
	bestDist := maxDist + 1
	for std := range standardTypes {
		d := levenshtein(input, std)
		if d > 0 && d < bestDist {
			bestDist = d
			best = std
		}
	}
	return best
}

// levenshtein computes the Levenshtein edit distance between two strings.
// It operates on runes (Unicode code points) so that multi-byte characters
// such as CJK or accented text are counted as single edits.
func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}

	// Use single-row DP to minimize allocations.
	prev := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}

	for i := range len(ra) {
		curr := make([]int, len(rb)+1)
		curr[0] = i + 1
		for j := range len(rb) {
			cost := 1
			if ra[i] == rb[j] {
				cost = 0
			}
			curr[j+1] = min(
				curr[j]+1,    // insertion
				prev[j+1]+1,  // deletion
				prev[j]+cost, // substitution
			)
		}
		prev = curr
	}
	return prev[len(rb)]
}

// CompletenessProfile defines per-decision-type expectations for tip filtering.
// Profiles control which completeness tips are surfaced to agents — they do NOT
// affect the completeness score itself (scoring is uniform).
type CompletenessProfile struct {
	// MinEvidence is the minimum number of evidence items expected.
	// When 0, evidence tips are suppressed for this type.
	MinEvidence int `json:"min_evidence"`

	// AlternativesExpected controls whether alternatives tips are surfaced.
	// When false, agents for this type don't get "add alternatives" tips.
	AlternativesExpected bool `json:"alternatives_expected"`

	// MaxConfidenceNoEvidence is the confidence threshold above which a
	// tip warns that confidence seems high for a decision without evidence.
	// Set to 1.0 to disable the warning (default behavior).
	MaxConfidenceNoEvidence float32 `json:"max_confidence_no_evidence"`
}

// DefaultProfile is the fallback for decision types not in DefaultProfiles.
var DefaultProfile = CompletenessProfile{
	MinEvidence:             1,
	AlternativesExpected:    true,
	MaxConfidenceNoEvidence: 1.0,
}

// DefaultProfiles defines per-type expectations based on the nature of each
// decision type. These drive tip filtering, not scoring.
var DefaultProfiles = map[string]CompletenessProfile{
	"investigation": {MinEvidence: 0, AlternativesExpected: false, MaxConfidenceNoEvidence: 0.9},
	"planning":      {MinEvidence: 0, AlternativesExpected: false, MaxConfidenceNoEvidence: 0.85},
	"code_review":   {MinEvidence: 1, AlternativesExpected: true, MaxConfidenceNoEvidence: 0.85},
	"architecture":  {MinEvidence: 2, AlternativesExpected: true, MaxConfidenceNoEvidence: 0.80},
	"security":      {MinEvidence: 2, AlternativesExpected: true, MaxConfidenceNoEvidence: 0.75},
}

// ProfileFor returns the completeness profile for a decision type. It checks
// custom overrides first, then built-in defaults, then falls back to
// DefaultProfile. The overrides parameter may be nil.
func ProfileFor(decisionType string, overrides map[string]CompletenessProfile) CompletenessProfile {
	if overrides != nil {
		if p, ok := overrides[decisionType]; ok {
			return p
		}
	}
	if p, ok := DefaultProfiles[decisionType]; ok {
		return p
	}
	return DefaultProfile
}

// rawCompletenessProfile uses pointer fields so ParseCompletenessProfiles can
// distinguish omitted JSON keys (inherit defaults) from explicit zero values
// (e.g., min_evidence: 0 or alternatives_expected: false).
type rawCompletenessProfile struct {
	MinEvidence             *int     `json:"min_evidence"`
	AlternativesExpected    *bool    `json:"alternatives_expected"`
	MaxConfidenceNoEvidence *float64 `json:"max_confidence_no_evidence"`
}

// ParseCompletenessProfiles parses a JSON object mapping decision_type strings
// to CompletenessProfile overrides (AKASHI_COMPLETENESS_PROFILES). Returns nil
// for empty/whitespace input so callers can pass the result directly to
// ProfileFor. Keys are normalized to lowercase and trimmed; empty or duplicate
// normalized keys, unknown JSON fields, negative min_evidence, and
// max_confidence_no_evidence outside [0.0, 1.0] are rejected.
//
// Omitted fields in a profile entry inherit the built-in profile for that type
// (or DefaultProfile for custom types), so partial overrides are safe.
func ParseCompletenessProfiles(rawJSON string) (map[string]CompletenessProfile, error) {
	rawJSON = strings.TrimSpace(rawJSON)
	if rawJSON == "" {
		return nil, nil
	}

	dec := json.NewDecoder(strings.NewReader(rawJSON))
	dec.DisallowUnknownFields()

	var parsed map[string]rawCompletenessProfile
	if err := dec.Decode(&parsed); err != nil {
		return nil, fmt.Errorf("invalid completeness profiles JSON: %w", err)
	}
	// Reject trailing tokens after the top-level JSON value.
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("invalid completeness profiles JSON: unexpected trailing data")
	}
	if parsed == nil {
		return nil, nil
	}

	out := make(map[string]CompletenessProfile, len(parsed))
	for k, v := range parsed {
		key := strings.ToLower(strings.TrimSpace(k))
		if key == "" {
			return nil, errors.New("completeness profiles contain empty decision_type key")
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("completeness profiles contain duplicate decision_type key %q", key)
		}

		profile := ProfileFor(key, nil)
		if v.MinEvidence != nil {
			if *v.MinEvidence < 0 {
				return nil, fmt.Errorf("completeness profile %q: min_evidence=%d must be >= 0", k, *v.MinEvidence)
			}
			profile.MinEvidence = *v.MinEvidence
		}
		if v.AlternativesExpected != nil {
			profile.AlternativesExpected = *v.AlternativesExpected
		}
		if v.MaxConfidenceNoEvidence != nil {
			mc := *v.MaxConfidenceNoEvidence
			if math.IsNaN(mc) || math.IsInf(mc, 0) || mc < 0 || mc > 1 {
				return nil, fmt.Errorf("completeness profile %q: max_confidence_no_evidence=%.4f out of range [0.0, 1.0]", k, mc)
			}
			profile.MaxConfidenceNoEvidence = float32(mc)
		}
		out[key] = profile
	}
	return out, nil
}

// TypeExpectation defines the acceptable completeness level for a decision type.
// Used by the health stats enrichment to flag types that fall below expectations.
type TypeExpectation struct {
	// ExpectedMin is the minimum acceptable average completeness for this type.
	// When a type's actual average falls below this, its status is "needs_attention".
	ExpectedMin float64
}

// DefaultExpectations defines per-type health thresholds. These are applied to
// the completeness_by_type stats to surface which types are underperforming
// relative to what matters for that type.
//
// The thresholds reflect realistic expectations:
//   - investigation/planning: reasoning + type + outcome = 0.40 when all present;
//     0.30 acknowledges most traces won't have full reasoning.
//   - code_review: should include reasoning + some alts or evidence; 0.45.
//   - architecture/trade_off: should include reasoning + alts + evidence; 0.55.
//   - security: highest bar — should have all documentation; 0.60.
var DefaultExpectations = map[string]TypeExpectation{
	"investigation": {ExpectedMin: 0.30},
	"planning":      {ExpectedMin: 0.30},
	"assessment":    {ExpectedMin: 0.30},
	"code_review":   {ExpectedMin: 0.45},
	"architecture":  {ExpectedMin: 0.55},
	"trade_off":     {ExpectedMin: 0.55},
	"security":      {ExpectedMin: 0.60},
}

// ExpectationFor returns the type expectation for a decision type.
// Returns a default expectation of 0.40 for unknown types.
func ExpectationFor(decisionType string) TypeExpectation {
	if e, ok := DefaultExpectations[decisionType]; ok {
		return e
	}
	return TypeExpectation{ExpectedMin: 0.40}
}

// Maximum score contributions for each uniform scoring factor.
// Shared between Score and the exact gain helper functions below so tip
// estimates can never drift from actual scoring.
const (
	maxConfidenceWeight   float32 = 0.15
	maxReasoningWeight    float32 = 0.30
	maxAlternativesWeight float32 = 0.20
	maxEvidenceWeight     float32 = 0.15
	maxOutcomeWeight      float32 = 0.10
	maxPrecedentWeight    float32 = 0.10
)

// Score computes a completeness score (0.0-1.0) for a trace decision.
// Higher scores indicate more complete traces (more fields populated).
//
// Scoring is UNIFORM — every decision type uses the same weights. Per-type
// differentiation happens via tips (profile-aware) and health thresholds
// (TypeExpectation), not via the score itself.
//
// All weights below are uncalibrated — chosen by hand without empirical basis.
// See issue #252 (Tier 2) for the plan to fit weights against assessed data.
//
// Scoring factors:
//   - Confidence present and reasonable (0.05-0.95): 0.15
//   - Reasoning substantive (>50 chars): up to 0.30
//   - Alternatives with substantive rejection reasons: up to 0.20
//   - Evidence provided: up to 0.15
//   - Outcome substantive (>20 chars): 0.10
//   - Precedent reference set: 0.10
//
// The former "standard decision type" factor (0.10) was removed; its weight
// was redistributed to reasoning (+0.05) and outcome (+0.05).
func Score(d model.TraceDecision, hasPrecedentRef bool) float32 {
	var score float32

	// Factor 1: Confidence is present and reasonable (0.15).
	// Extreme values (exactly 0 or 1) are often defaults, so we reward mid-range.
	// Strict inequality: exactly 0.05 and 0.95 fall to edge tier (0.10).
	score += confidenceFactor(d.Confidence)

	// Factor 2: Reasoning is substantive (up to 0.30).
	score += reasoningFactor(d.Reasoning)

	// Factor 3: Alternatives with substantive rejection reasons (up to 0.20).
	score += alternativesFactor(d.Alternatives)

	// Factor 4: Evidence provided (up to 0.15).
	score += evidenceFactor(d.Evidence)

	// Factor 5: Outcome is substantive but concise (up to 0.10).
	// Concise decision statements (20-300 chars) get full credit.
	// Longer outcomes are penalized — they tend to be change logs, not decisions.
	score += outcomeFactor(d.Outcome)

	// Factor 6: Precedent reference links this decision to a prior one (0.10).
	if hasPrecedentRef {
		score += maxPrecedentWeight
	}

	return score
}

// ReasoningMaxGain returns the maximum completeness score contribution of the
// reasoning factor (0.30). Scoring is uniform across all decision types.
func ReasoningMaxGain() float32 {
	return maxReasoningWeight
}

// ReasoningGain returns the exact score increase gained by expanding reasoning
// to >100 trimmed characters (the maximum reasoning tier).
func ReasoningGain(reasoning string) float32 {
	return maxReasoningWeight - reasoningFactorStr(reasoning)
}

// AlternativesGain returns the exact score increase gained by raising the
// number of alternatives with substantive rejection reasons (>20 trimmed chars)
// from currentSubstantive to targetSubstantive. Returns 0 if currentSubstantive
// already meets or exceeds targetSubstantive's score tier.
func AlternativesGain(currentSubstantive, targetSubstantive int) float32 {
	gain := alternativesFactorCount(targetSubstantive) - alternativesFactorCount(currentSubstantive)
	if gain < 0 {
		return 0
	}
	return gain
}

// CountSubstantiveRejections returns the number of alternatives that have a
// rejection reason longer than 20 characters after trimming whitespace.
func CountSubstantiveRejections(alts []model.TraceAlternative) int {
	return countSubstantiveRejections(alts)
}

// EvidenceGain returns the exact score increase gained by increasing the
// evidence count from current to target. Returns 0 if current already meets
// or exceeds target's score tier.
func EvidenceGain(current, target int) float32 {
	gain := evidenceFactorCount(target) - evidenceFactorCount(current)
	if gain < 0 {
		return 0
	}
	return gain
}

// ConfidenceGain returns the exact score increase gained by adjusting current
// confidence into the mid-range tier (0.05 < c < 0.95).
func ConfidenceGain(current float32) float32 {
	return maxConfidenceWeight - confidenceFactor(current)
}

// OutcomeGain returns the exact score increase gained by rewriting outcome
// into the concise tier (21-300 trimmed chars).
func OutcomeGain(outcome string) float32 {
	return maxOutcomeWeight - outcomeFactor(outcome)
}

// PrecedentGain returns the exact score increase gained by attaching a
// precedent_ref (0.10 when absent, 0 when already present).
func PrecedentGain(hasPrecedentRef bool) float32 {
	if hasPrecedentRef {
		return 0
	}
	return maxPrecedentWeight
}

// confidenceFactor returns the confidence contribution (0, 0.10, or 0.15).
func confidenceFactor(confidence float32) float32 {
	if confidence > 0.05 && confidence < 0.95 {
		return maxConfidenceWeight
	}
	if confidence > 0 && confidence < 1 {
		return 0.10
	}
	return 0
}

// reasoningFactor returns the reasoning contribution (0, 0.12, 0.24, or 0.30).
// Tiers are 40%, 80%, and 100% of the 0.30 weight.
func reasoningFactor(reasoning *string) float32 {
	if reasoning == nil {
		return 0
	}
	return reasoningFactorStr(*reasoning)
}

func reasoningFactorStr(reasoning string) float32 {
	reasoningLen := len(strings.TrimSpace(reasoning))
	switch {
	case reasoningLen > 100:
		return maxReasoningWeight
	case reasoningLen > 50:
		return 0.24
	case reasoningLen > 20:
		return 0.12
	}
	return 0
}

// alternativesFactor returns the alternatives contribution (0, 0.10, 0.15, or 0.20).
func alternativesFactor(alts []model.TraceAlternative) float32 {
	return alternativesFactorCount(countSubstantiveRejections(alts))
}

func alternativesFactorCount(substantiveAlts int) float32 {
	switch {
	case substantiveAlts >= 3:
		return maxAlternativesWeight
	case substantiveAlts >= 2:
		return 0.15
	case substantiveAlts >= 1:
		return 0.10
	}
	return 0
}

// evidenceFactor returns the evidence contribution (0, 0.10, or 0.15).
func evidenceFactor(evidence []model.TraceEvidence) float32 {
	return evidenceFactorCount(len(evidence))
}

func evidenceFactorCount(count int) float32 {
	if count >= 2 {
		return maxEvidenceWeight
	}
	if count >= 1 {
		return 0.10
	}
	return 0
}

// outcomeFactor returns the outcome contribution (0, 0.04, 0.07, or 0.10).
// Concise decision statements (20-300 chars) get full credit. Longer outcomes
// are penalized because they tend to be commit-log rewrites rather than
// decision statements.
func outcomeFactor(outcome string) float32 {
	n := len(strings.TrimSpace(outcome))
	switch {
	case n <= 20:
		return 0
	case n <= 300:
		return maxOutcomeWeight
	case n <= 500:
		return 0.07
	default:
		return 0.04
	}
}

// countSubstantiveRejections counts alternatives that have a
// rejection reason longer than 20 characters (after trimming).
func countSubstantiveRejections(alts []model.TraceAlternative) int {
	count := 0
	for _, alt := range alts {
		if alt.RejectionReason != nil && len(strings.TrimSpace(*alt.RejectionReason)) > 20 {
			count++
		}
	}
	return count
}

// ConfidenceAdjustment holds the result of AdjustConfidence.
type ConfidenceAdjustment struct {
	Adjusted    float32
	Original    float32
	WasAdjusted bool
	Reasons     []string
}

// AdjustConfidence applies evidence-weighted deflation to self-reported confidence.
// Agents consistently over-report confidence (avg 0.867 across 824 decisions).
// Rather than relying on warnings that agents ignore, this adjusts the stored
// value and preserves the original for auditability.
//
// Rules apply in order. Each threshold uses the result of the previous rule:
//   - conf >= 0.8 with 0 evidence items → reduce by 0.15
//   - conf >= 0.85 with 0 alternatives → reduce by 0.10
//   - conf >= 0.8 with reasoning < 50 chars → reduce by 0.10
//
// The adjusted value is floored at 0.3 to avoid penalizing an otherwise
// reasonable decision into absurdly low confidence.
func AdjustConfidence(confidence float32, evidenceCount, altCount, reasoningLen int) ConfidenceAdjustment {
	original := confidence

	// Only adjust values in valid range. Out-of-range values should be
	// rejected by the HTTP/MCP validation layers; if they reach here,
	// pass them through unchanged so the DB CHECK constraint can catch them.
	if confidence < 0 || confidence > 1 {
		return ConfidenceAdjustment{
			Adjusted:    confidence,
			Original:    original,
			WasAdjusted: false,
		}
	}

	var reasons []string

	if confidence >= 0.8 && evidenceCount == 0 {
		confidence = subtractConfidence(confidence, 0.15)
		reasons = append(reasons, "confidence >= 0.8 with no evidence: reduced by 0.15")
	}
	if confidence >= 0.85 && altCount == 0 {
		confidence = subtractConfidence(confidence, 0.10)
		reasons = append(reasons, "confidence >= 0.85 with no alternatives: reduced by 0.10")
	}
	if confidence >= 0.8 && reasoningLen < 50 {
		confidence = subtractConfidence(confidence, 0.10)
		reasons = append(reasons, "confidence >= 0.8 with reasoning < 50 chars: reduced by 0.10")
	}

	if confidence < 0.3 {
		confidence = 0.3
	}

	return ConfidenceAdjustment{
		Adjusted:    confidence,
		Original:    original,
		WasAdjusted: confidence != original,
		Reasons:     reasons,
	}
}

// Subtract from the decimal value a JSON client sees. Direct float32
// subtraction gives 0.79999995 for 0.90 - 0.10, missing both the next
// rule and an inclusive confidence_min=0.8 query. Use the shortest
// round-tripping decimal so finer-grained scores retain their precision.
func subtractConfidence(score float32, penalty float64) float32 {
	text := strconv.FormatFloat(float64(score), 'f', -1, 32)
	decimal, _ := strconv.ParseFloat(text, 64) // FormatFloat always emits a valid number.
	return float32(decimal - penalty)
}

// ComputeOutcomeScore computes an outcome score (0.0-1.0) from assessment counts.
// Formula: (correct + 0.5 * partially_correct) / total.
// Returns nil when total == 0 (no assessments).
func ComputeOutcomeScore(summary model.AssessmentSummary) *float32 {
	if summary.Total == 0 {
		return nil
	}
	score := float32(float64(summary.Correct)+0.5*float64(summary.PartiallyCorrect)) / float32(summary.Total)
	return &score
}

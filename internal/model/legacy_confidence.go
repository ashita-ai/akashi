package model

import "math"

// LegacyReportedConfidence recovers an earlier value for display.
// Old trace writers put the submitted confidence and adjustments on the
// run. Treat them as untrusted display context, never a ranking or audit input.
func (run AgentRun) LegacyReportedConfidence(d Decision) *float32 {
	if d.RunID != run.ID || d.OrgID != run.OrgID || d.AgentID != run.AgentID || d.Outcome == ErasedSentinel {
		return nil
	}
	original, ok := run.Metadata["original_confidence"].(float64)
	reasons, hasReasons := run.Metadata["confidence_adjustment_reasons"].([]any)
	if !ok || !hasReasons || len(reasons) == 0 || len(reasons) > 3 || !(original >= .8 && original <= 1) {
		return nil
	}
	value := original
	last := 0
	for _, reason := range reasons {
		switch reason {
		case "confidence >= 0.9 with no evidence: capped at 0.75":
			if last != 0 || value < .9 {
				return nil
			}
			value = .75
			last = 1
		case "confidence >= 0.8 with no evidence: reduced by 0.15":
			if last != 0 {
				return nil
			}
			value -= .15
			last = 1
		case "confidence >= 0.85 with no alternatives: reduced by 0.10":
			if last >= 2 || value < .85 {
				return nil
			}
			value -= .10
			last = 2
		case "confidence >= 0.8 with reasoning < 50 chars: reduced by 0.10":
			if last >= 3 || value < .8 {
				return nil
			}
			value -= .10
			last = 3
		default:
			return nil
		}
	}
	// Earlier versions rounded after each float32 subtraction.
	if math.Abs(value-float64(d.Confidence)) > 1e-6 {
		return nil
	}
	score := float32(original)
	return &score
}

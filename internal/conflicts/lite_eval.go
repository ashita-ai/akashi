//go:build !lite

package conflicts

// EvaluateLite measures standing contradictions on labeled outcome pairs,
// including Lite's project and type restrictions. It assumes both decisions
// are live, unrelated by revision and in the recent candidate window. A
// supersession is a negative example for the open-conflict queue.
func EvaluateLite(pairs []EvalPair) []EvalResult {
	results := make([]EvalResult, 0, len(pairs))
	for _, pair := range pairs {
		i := pair.Input
		r := EvalResult{Label: pair.Label, ExpectedRelationship: pair.ExpectedRelationship,
			ConflictExpected: pair.ExpectedRelationship == "contradiction", ScoringMethod: "text_claims", ActualRelationship: "no_conflict"}
		switch {
		case i.ProjectA != i.ProjectB:
			r.Explanation = "different projects"
		case i.TypeA != i.TypeB:
			r.Explanation = "different decision types"
		default:
			a := prepareLiteOutcome(liteClaims(i.OutcomeA), i.OutcomeA)
			b := prepareLiteOutcome(liteClaims(i.OutcomeB), i.OutcomeB)
			e := scoreLiteOutcomes(a, b)
			r.Explanation = e.explanation
			r.ConflictActual = meetsLiteThreshold(e.topic, e.divergence)
			if r.ConflictActual {
				r.AlertBasis = e.basis
				r.ActualRelationship = "contradiction"
			}
		}
		r.Correct = r.ConflictExpected == r.ConflictActual
		results = append(results, r)
	}
	return results
}

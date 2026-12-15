package conflicts

import (
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
)

// Both stores retain the spelling and provenance of the colliding settings.
// The decision and agent metadata is common to every collision in a pair.
type bindingCollision struct {
	ParameterKey, Parameter, Value, OtherValue string
	Provenance, OtherProvenance                string
}

// scoringMethodBinding marks conflicts found by joining declared bindings
// rather than by scoring text. Keeping it distinct from the LLM methods and
// from automatically extracted bindings is what lets each channel be measured
// separately: a declared binding conflict has no extractor/judge
// false-positive rate to estimate, and averaging it into extracted or LLM
// numbers would flatter them.
const (
	scoringMethodBinding          = "binding_v1"
	scoringMethodBindingExtracted = "binding_extracted_v1"
)

// bindingConflictScoringMethod returns scoringMethodBinding when every
// colliding parameter pair has declared (non-extracted) provenance on both
// sides, and scoringMethodBindingExtracted whenever any colliding binding on
// either side was automatically extracted.
func bindingConflictScoringMethod(cols []bindingCollision) string {
	for _, col := range cols {
		if col.Provenance == model.BindingProvenanceExtracted ||
			col.OtherProvenance == model.BindingProvenanceExtracted {
			return scoringMethodBindingExtracted
		}
	}
	return scoringMethodBinding
}

func formatBindingCollisionText(agentA, agentB string, idA, idB uuid.UUID, cols []bindingCollision) (question, explanation string) {
	// Either UUID can sort first at persistence time. If both authors
	// and even the outcome texts match, only IDs distinguish the values.
	if agentA == agentB {
		agentA += " (" + idA.String() + ")"
		agentB += " (" + idB.String() + ")"
	}
	if len(cols) == 1 {
		col := cols[0]
		question = fmt.Sprintf("the value of %s", col.Parameter)
		explanation = fmt.Sprintf(
			"%s set %s to %q; %s set the same parameter to %q. Both decisions are current, so a reader has no way to know which value holds.",
			agentA, col.Parameter, col.Value, agentB, col.OtherValue)
		return question, explanation
	}

	params := make([]string, len(cols))
	clauses := make([]string, len(cols))
	for i, col := range cols {
		params[i] = col.Parameter
		clauses[i] = fmt.Sprintf("%s (%s: %q vs %s: %q)",
			col.Parameter, agentA, col.Value, agentB, col.OtherValue)
	}
	question = fmt.Sprintf("the values of %s", strings.Join(params, ", "))
	explanation = fmt.Sprintf(
		"Conflicting parameter bindings: %s. Both decisions are current, so a reader has no way to know which values hold.",
		strings.Join(clauses, "; "))
	return question, explanation
}

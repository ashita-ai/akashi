package compact

import (
	"reflect"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
)

// Group only what can be shown as a repeated statement in a concise topic
// reply. Run after authorization and enrichment. Keep history and the
// highest-ranked decision intact, including the ID used for citation.
func groupRepeatedStatements(resp model.CheckResponse) ([]model.Decision, map[uuid.UUID]int) {
	rows := resp.Decisions
	if len(rows) < 2 || resp.BrowseOnly || resp.PartialMatch || resp.EvidencePathMatch || resp.TaskReferenceMatch ||
		resp.DeclaredBindingKey != "" || resp.BindingMatchesIncomplete || resp.PrecedentSignalsUnavailable ||
		resp.ConflictsUnavailable || resp.ScoringWarning != "" || len(resp.Conflicts) > 0 ||
		len(resp.PriorResolutions) > 0 || len(resp.SupersedesSuggestions) > 0 {
		return rows, nil
	}

	type key struct{ author, kind, outcome string }
	first := make(map[key]int, len(rows))
	counts := map[uuid.UUID]int{}
	var kept []model.Decision
	for i := range rows {
		d := &rows[i]
		if canGroupStatement(d) {
			k := key{d.AgentID, d.DecisionType, d.Outcome}
			if j, ok := first[k]; !ok {
				first[k] = i
			} else if sameStatement(rows[j], *d) {
				if kept == nil {
					kept = make([]model.Decision, i, len(rows)-1)
					copy(kept, rows[:i])
				}
				counts[rows[j].ID]++
				continue
			}
		}
		if kept != nil {
			kept = append(kept, *d)
		}
	}
	if kept == nil {
		return rows, nil
	}
	return kept, counts
}

func canGroupStatement(d *model.Decision) bool {
	return d.ID != uuid.Nil && d.AgentID != "" && d.Outcome != "" && d.Outcome != model.ErasedSentinel &&
		d.ValidTo == nil && d.SupersedesID == nil && d.PrecedentRef == nil && d.SupersessionVelocityHours == nil &&
		d.PrecedentCitationCount == 0 && d.ConflictCount == 0 && d.ConflictFate == (model.ConflictFate{}) &&
		!d.PendingReplacement && !d.ConflictCitationBlocked && d.AssessmentSummary == nil &&
		d.OutcomeScore == nil && len(d.Bindings) == 0 && len(d.Evidence) == 0 && len(d.Alternatives) == 0
}

// Compare full statements before truncation. Ignore only the fields identifying
// a particular occurrence. New model fields participate in equality by default.
func sameStatement(a, b model.Decision) bool {
	a.ID, a.RunID, a.ContentHash = b.ID, b.RunID, b.ContentHash
	a.CreatedAt, a.ValidFrom, a.TransactionTime = b.CreatedAt, b.ValidFrom, b.TransactionTime
	return reflect.DeepEqual(a, b)
}

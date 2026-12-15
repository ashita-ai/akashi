package storage

import (
	"strings"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
)

// CurrentReplacementJoin keeps historical pairs visible even if their
// successor is no longer usable. Read its current owner in the same snapshot
// so callers can check grants without another query for each pair.
const CurrentReplacementJoin = `
    LEFT JOIN decisions replacement ON replacement.org_id = sc.org_id
        AND replacement.id = sc.resolution_decision_id AND replacement.valid_to IS NULL
        AND sc.status = 'resolved' AND replacement.outcome <> '` + ErasedSentinel + `'`

const postgresReplacementJoin = CurrentReplacementJoin + `
        AND NOT EXISTS (SELECT 1 FROM decision_erasures e
            WHERE e.org_id = replacement.org_id AND e.decision_id = replacement.id)`

// RevisionNote identifies the retired side. The replacement ID belongs only
// in resolution_decision_id, where visibility checks apply.
func RevisionNote(retired uuid.UUID) string {
	return "Auto-resolved: decision " + retired.String() + " superseded"
}

// NormalizeRevisionNote recognizes the old generated message on read.
// Reviewers can amend automatic notes, so leave any other text intact.
func NormalizeRevisionNote(c *model.DecisionConflict) {
	if c.ResolvedBy == nil || *c.ResolvedBy != "system:revision" || c.ResolutionNote == nil {
		return
	}
	for _, id := range []uuid.UUID{c.DecisionAID, c.DecisionBID} {
		note := RevisionNote(id)
		suffix, ok := strings.CutPrefix(*c.ResolutionNote, note+" by revision ")
		if ok && len(suffix) == 36 && uuid.Validate(suffix) == nil {
			c.ResolutionNote = &note
			return
		}
	}
}

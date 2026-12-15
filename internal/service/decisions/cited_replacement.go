package decisions

import (
	"context"
	"strings"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/storage"
)

// declaresReplacement recognizes a complete directional statement about a
// cited decision. Don't match a keyword embedded in rationale, a question,
// a possible future change, a partial replacement or a different ID.
func declaresReplacement(text string, cited uuid.UUID) bool {
	if strings.Contains(text, "?") {
		return false
	}
	clause, _, _ := strings.Cut(strings.ToLower(strings.Join(strings.Fields(text), " ")), ":")
	clause, _, _ = strings.Cut(clause, ".")
	for _, subject := range []string{"this decision ", "this policy ", "this "} {
		if rest, ok := strings.CutPrefix(clause, subject); ok {
			clause = rest
			break
		}
	}
	verb, target, _ := strings.Cut(clause, " ")
	if verb != "supersedes" && verb != "replaces" {
		return false
	}
	switch target {
	case "the previous decision", "the prior decision", "the cited decision", "the referenced decision", "the previous policy", "the prior policy":
		return true
	}
	return strings.TrimPrefix(target, "decision ") == cited.String()
}

func sameCitedProject(a, b *string) bool {
	return a != nil && b != nil && strings.TrimSpace(*a) != "" && *a == *b
}

// suggestCitedReplacement needs no search index or remote judge. The citation
// identifies a candidate, never permission to retire it. Leave normal scoring
// enabled so a pending hint cannot silently suppress a disagreement.
func (s *Service) suggestCitedReplacement(ctx context.Context, orgID, decisionID uuid.UUID, input TraceInput) {
	if input.PrecedentRef == nil || input.SupersedesID != nil || len(input.SupersedesIDs) > 0 {
		return
	}
	cited := *input.PrecedentRef
	if !declaresReplacement(input.Decision.Outcome, cited) &&
		(input.PrecedentReason == nil || !declaresReplacement(*input.PrecedentReason, cited)) {
		return
	}

	// Re-read the stored project (derived from context), checking that both
	// sides are still live. Failure must not fail an already committed trace.
	pair, err := s.db.GetDecisionsByIDs(ctx, orgID, []uuid.UUID{decisionID, cited})
	if err != nil {
		s.logger.Warn("trace: check cited replacement", "error", err)
		return
	}
	current, foundCurrent := pair[decisionID]
	prior, foundPrior := pair[cited]
	if !foundCurrent || !foundPrior || current.AgentID != prior.AgentID || current.DecisionType != prior.DecisionType ||
		!sameCitedProject(current.Project, prior.Project) {
		return
	}
	_, err = s.db.InsertSupersedesSuggestion(ctx, storage.SupersedesSuggestionInsert{
		OrgID: orgID, SupersedingID: decisionID, SupersededID: cited,
		SuggestedBy: storage.CitedReplacementSource,
		Reason:      "The same author cited this decision and described a replacement. Check that it covers the entire earlier decision.",
	})
	if err != nil {
		s.logger.Warn("trace: suggest cited replacement", "error", err)
	}
}

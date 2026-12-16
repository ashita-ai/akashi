//go:build !lite

package decisions

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/conflicts"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

type bindingConflictFinder interface {
	FindConflictingBindings(ctx context.Context, decisionID, orgID uuid.UUID, bindings []model.Binding) ([]storage.ConflictingBinding, error)
}

func (s *Service) detectBindingSupersessionWarnings(
	ctx context.Context,
	orgID uuid.UUID,
	decision model.Decision,
	binds []model.Binding,
	warnedIDs map[uuid.UUID]bool,
) []string {
	if len(binds) == 0 {
		return nil
	}
	finder, ok := s.db.(bindingConflictFinder)
	if !ok {
		return nil
	}
	raw, err := finder.FindConflictingBindings(ctx, decision.ID, orgID, binds)
	if err != nil {
		s.logger.Debug("trace: binding supersession warning lookup failed", "error", err, "decision_id", decision.ID)
		return nil
	}
	if len(raw) == 0 {
		return nil
	}

	own := make(map[string]model.Binding, len(binds))
	for _, b := range binds {
		own[b.ParameterKey] = b
	}

	var warnings []string
	for _, c := range raw {
		if len(warnings) >= maxBindingTraceWarnings {
			break
		}
		if warnedIDs[c.OtherDecisionID] {
			continue
		}
		probe := model.Binding{Parameter: c.Parameter, Value: "x"}
		if err := probe.Canonicalize(); err != nil {
			continue
		}
		mine, ok := own[probe.ParameterKey]
		if !ok {
			continue
		}
		if conflicts.IsNonContradictoryBindingMismatch(mine.ParameterKey, mine.Value, c.OtherValue, decision.Outcome, c.OtherOutcome) {
			continue
		}
		if c.OtherAgentID == decision.AgentID {
			warnings = append(warnings, fmt.Sprintf(
				"Binding %q (%q) differs from your earlier live decision %s (%q). If this replaces it, pass supersedes_id=%s so both do not stay open as a conflict.",
				mine.Parameter, mine.Value, c.OtherDecisionID, c.OtherValue, c.OtherDecisionID,
			))
			warnedIDs[c.OtherDecisionID] = true
			continue
		}
		// Respect grants before naming another agent's decision.
		visible, visErr := s.canCitePrecedent(ctx, orgID, c.OtherDecisionID)
		if visErr != nil || !visible {
			continue
		}
		warnings = append(warnings, fmt.Sprintf(
			"Binding %q (%q) differs from live decision %s by %s (%q). If intentionally replacing it, pass supersedes_id=%s; otherwise review in akashi_conflicts.",
			mine.Parameter, mine.Value, c.OtherDecisionID, c.OtherAgentID, c.OtherValue, c.OtherDecisionID,
		))
		warnedIDs[c.OtherDecisionID] = true
	}
	return warnings
}

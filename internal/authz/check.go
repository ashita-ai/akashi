package authz

import (
	"context"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// FilterCheckResponse applies the caller's grants to every part of a check
// before either transport builds summaries or renders the full response.
// A nil grant set grants unrestricted access, as returned by LoadGrantedSet.
func FilterCheckResponse(ctx context.Context, db storage.Store, orgID uuid.UUID, resp *model.CheckResponse, granted map[string]bool) {
	resp.HasPrecedent = len(resp.Decisions) > 0
	if granted == nil {
		return
	}

	allowedDecisionIDs := make(map[uuid.UUID]bool, len(resp.Decisions))
	filtered := make([]model.Decision, 0, len(resp.Decisions))
	for _, d := range resp.Decisions {
		allowedDecisionIDs[d.ID] = granted[d.AgentID]
		if granted[d.AgentID] {
			filtered = append(filtered, d)
		}
	}
	resp.Decisions = filtered
	resp.HasPrecedent = len(filtered) > 0

	if len(resp.RecentActivity) > 0 {
		filteredRecent := make([]model.Decision, 0, len(resp.RecentActivity))
		for _, d := range resp.RecentActivity {
			if granted[d.AgentID] {
				filteredRecent = append(filteredRecent, d)
			}
		}
		resp.RecentActivity = filteredRecent
	}

	filteredConflicts := make([]model.DecisionConflict, 0, len(resp.Conflicts))
	for _, c := range resp.Conflicts {
		if granted[c.AgentA] && granted[c.AgentB] {
			filteredConflicts = append(filteredConflicts, c)
		}
	}
	resp.Conflicts = filteredConflicts

	if len(resp.PriorResolutions) > 0 {
		filteredResolutions := make([]model.ConflictResolution, 0, len(resp.PriorResolutions))
		for _, pr := range resp.PriorResolutions {
			if granted[pr.WinningAgent] && granted[pr.LosingAgent] {
				filteredResolutions = append(filteredResolutions, pr)
			}
		}
		resp.PriorResolutions = filteredResolutions
	}

	if len(resp.SupersedesSuggestions) > 0 {
		// Suggestions may reference older decisions outside the result page.
		// Look up each unknown owner once and deny access on lookup failure.
		var missing []uuid.UUID
		for _, sug := range resp.SupersedesSuggestions {
			for _, id := range [2]uuid.UUID{sug.SupersedingID, sug.SupersededID} {
				if _, known := allowedDecisionIDs[id]; !known {
					allowedDecisionIDs[id] = false
					missing = append(missing, id)
				}
			}
		}
		if len(missing) > 0 {
			if extra, err := db.GetDecisionsByIDs(ctx, orgID, missing); err == nil {
				for id, d := range extra {
					allowedDecisionIDs[id] = granted[d.AgentID]
				}
			} else {
				resp.PrecedentSignalsUnavailable = true
			}
		}
		filteredSuggestions := make([]model.SupersedesSuggestion, 0, len(resp.SupersedesSuggestions))
		for _, sug := range resp.SupersedesSuggestions {
			if allowedDecisionIDs[sug.SupersedingID] && allowedDecisionIDs[sug.SupersededID] {
				filteredSuggestions = append(filteredSuggestions, sug)
			}
		}
		resp.SupersedesSuggestions = filteredSuggestions
	}
}

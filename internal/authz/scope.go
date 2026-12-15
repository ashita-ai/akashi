package authz

import (
	"slices"

	"github.com/ashita-ai/akashi/internal/model"
)

// ScopeAgents intersects a request with the caller's grants before ranking,
// counting or paging. A false result must short-circuit the lookup because
// storage treats an empty AgentIDs filter as unrestricted.
func ScopeAgents(filters *model.QueryFilters, granted map[string]bool) bool {
	if granted == nil {
		return true
	}
	var visible []string
	if len(filters.AgentIDs) == 0 {
		for id, allowed := range granted {
			if allowed && id != "" {
				visible = append(visible, id)
			}
		}
		slices.Sort(visible)
	} else {
		for _, id := range filters.AgentIDs {
			if id != "" && granted[id] {
				visible = append(visible, id)
			}
		}
	}
	filters.AgentIDs = visible
	return len(visible) > 0
}

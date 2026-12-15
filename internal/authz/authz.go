// Package authz provides authorization helpers for filtering data by access grants.
//
// This package exists to share access-control logic between the HTTP server
// and the MCP server without creating a circular dependency (both import this
// package; neither imports the other).
package authz

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// CanAccessAgent checks whether the authenticated caller may read data belonging
// to targetAgentID. The rules are:
//   - admin+: always allowed
//   - agent: allowed for own data (claims.AgentID == targetAgentID)
//   - tag overlap: allowed if caller and target share at least one tag
//   - grant: allowed if an explicit access grant exists
//   - reader: requires tag overlap or explicit access grant
func CanAccessAgent(ctx context.Context, db storage.Store, claims *auth.Claims, targetAgentID string) (bool, error) {
	if claims == nil {
		return false, nil
	}
	if model.RoleAtLeast(claims.Role, model.RoleAdmin) {
		return true, nil
	}

	if claims.AgentID != "" && claims.AgentID == targetAgentID {
		return true, nil
	}

	callerUUID, err := uuid.Parse(claims.Subject)
	if err != nil {
		slog.Warn("authz: malformed JWT subject, denying access",
			"error", err,
			"agent_id", claims.AgentID,
			"role", claims.Role)
		return false, nil
	}

	// Check tag-based access: if caller has tags, check if target shares any.
	// Distinguish "agent not found" (skip tags) from actual DB errors (propagate).
	if claims.AgentID != "" && targetAgentID != "" {
		caller, err := db.GetAgentByAgentID(ctx, claims.OrgID, claims.AgentID)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return false, fmt.Errorf("authz: get caller agent: %w", err)
		}
		if err == nil && len(caller.Tags) > 0 {
			target, err := db.GetAgentByAgentID(ctx, claims.OrgID, targetAgentID)
			if err != nil && !errors.Is(err, storage.ErrNotFound) {
				return false, fmt.Errorf("authz: get target agent: %w", err)
			}
			if err == nil && tagsOverlap(caller.Tags, target.Tags) {
				return true, nil
			}
		}
	}

	// Fall back to grant-based access.
	return db.HasAccess(ctx, claims.OrgID, callerUUID, string(model.ResourceAgentTraces), targetAgentID, string(model.PermissionRead))
}

// tagsOverlap returns true if the two slices share at least one element.
func tagsOverlap(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	set := make(map[string]struct{}, len(a))
	for _, t := range a {
		set[t] = struct{}{}
	}
	for _, t := range b {
		if _, ok := set[t]; ok {
			return true
		}
	}
	return false
}

// LoadGrantedSet returns the set of agent_ids the caller can access.
//
// Return value semantics (used by all Filter* functions):
//   - nil map → unrestricted access (admin+ roles or wildcard read grant).
//     Callers MUST return unfiltered results when granted is nil.
//   - empty non-nil map → no access at all (nil claims, or a valid agent
//     with no grants/tag overlap). Callers iterating the map will match
//     nothing, correctly denying access to every entry.
//   - populated map → access limited to the keys present.
//
// For admin+ (or callers holding a wildcard agent_traces read grant) this
// returns nil (meaning unrestricted). For nil claims it returns an empty map
// (meaning deny-all). For others it merges tag-based matches (agents sharing
// at least one tag) with per-agent grants.
//
// If cache is non-nil, results are cached by org_id:subject for the cache's TTL.
func LoadGrantedSet(ctx context.Context, db storage.Store, claims *auth.Claims, cache *GrantCache) (map[string]bool, error) {
	if claims == nil {
		return map[string]bool{}, nil
	}
	if model.RoleAtLeast(claims.Role, model.RoleAdmin) {
		return nil, nil // nil means unrestricted
	}

	// Check cache before hitting the DB.
	cacheKey := claims.OrgID.String() + ":" + claims.Subject
	if cache != nil {
		if granted, ok := cache.Get(cacheKey); ok {
			return granted, nil
		}
	}

	callerUUID, err := uuid.Parse(claims.Subject)
	if err != nil {
		slog.Warn("authz: malformed JWT subject, denying all access",
			"error", err,
			"agent_id", claims.AgentID,
			"role", claims.Role)
		return map[string]bool{}, nil // empty set = no access
	}

	// Wildcard grant check: a grant with resource_id IS NULL (or "*") on
	// agent_traces:read grants access to every agent in the org.
	hasWildcard, err := db.HasAccess(ctx, claims.OrgID, callerUUID, string(model.ResourceAgentTraces), "*", string(model.PermissionRead))
	if err != nil {
		return nil, fmt.Errorf("authz: check wildcard grant: %w", err)
	}
	if hasWildcard {
		if cache != nil {
			cache.Set(cacheKey, nil)
		}
		return nil, nil
	}

	// Start with self only when claims carry a non-empty agent_id so unattributed
	// callers never implicitly match decisions with agent_id == "".
	granted := map[string]bool{}
	if claims.AgentID != "" {
		granted[claims.AgentID] = true

		// Tag-based access: find agents sharing tags with caller.
		// Distinguish "agent not found" (skip tags) from actual DB errors (propagate).
		caller, err := db.GetAgentByAgentID(ctx, claims.OrgID, claims.AgentID)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return nil, fmt.Errorf("authz: get caller agent: %w", err)
		}
		if err == nil && len(caller.Tags) > 0 {
			tagMatches, tagErr := db.ListAgentIDsBySharedTags(ctx, claims.OrgID, caller.Tags)
			if tagErr != nil {
				return nil, fmt.Errorf("authz: list agents by shared tags: %w", tagErr)
			}
			for _, id := range tagMatches {
				if id != "" {
					granted[id] = true
				}
			}
		}
	}

	// Grant-based access: existing per-agent grants.
	grantMatches, err := db.ListGrantedAgentIDs(ctx, claims.OrgID, callerUUID, claims.AgentID)
	if err != nil {
		return nil, err
	}
	if grantMatches["*"] {
		if cache != nil {
			cache.Set(cacheKey, nil)
		}
		return nil, nil
	}
	for id, allowed := range grantMatches {
		if allowed && id != "" {
			granted[id] = true
		}
	}

	// Store in cache for future requests.
	if cache != nil {
		cache.Set(cacheKey, granted)
	}

	return granted, nil
}

// FilterDecisions removes decisions the caller is not authorized to see.
// cache may be nil to disable caching.
func FilterDecisions(ctx context.Context, db storage.Store, claims *auth.Claims, decisions []model.Decision, cache *GrantCache) ([]model.Decision, error) {
	granted, err := LoadGrantedSet(ctx, db, claims, cache)
	if err != nil {
		return nil, err
	}
	if granted == nil {
		return decisions, nil
	}

	allowed := make([]model.Decision, 0, len(decisions))
	for _, d := range decisions {
		if granted[d.AgentID] {
			allowed = append(allowed, d)
		}
	}
	return allowed, nil
}

// FilterSearchResults removes search results the caller is not authorized to see.
// cache may be nil to disable caching.
func FilterSearchResults(ctx context.Context, db storage.Store, claims *auth.Claims, results []model.SearchResult, cache *GrantCache) ([]model.SearchResult, error) {
	granted, err := LoadGrantedSet(ctx, db, claims, cache)
	if err != nil {
		return nil, err
	}
	if granted == nil {
		return results, nil
	}

	allowed := make([]model.SearchResult, 0, len(results))
	for _, r := range results {
		if granted[r.Decision.AgentID] {
			allowed = append(allowed, r)
		}
	}
	return allowed, nil
}

// FilterConflicts removes conflicts the caller cannot see.
// A caller must have access to BOTH agents involved in a conflict to see it.
// cache may be nil to disable caching.
func FilterConflicts(ctx context.Context, db storage.Store, claims *auth.Claims, conflicts []model.DecisionConflict, cache *GrantCache) ([]model.DecisionConflict, error) {
	granted, err := LoadGrantedSet(ctx, db, claims, cache)
	if err != nil {
		return nil, err
	}
	if granted == nil {
		return conflicts, nil
	}

	allowed := make([]model.DecisionConflict, 0, len(conflicts))
	for _, c := range conflicts {
		if granted[c.AgentA] && granted[c.AgentB] {
			// A third author can replace both decisions. Keep the pair
			// visible without pointing to a replacement the caller cannot read.
			if c.ResolutionDecisionID != nil && !granted[c.ResolutionAgent] {
				c.ResolutionDecisionID = nil
				c.ResolutionAgent = ""
			}
			allowed = append(allowed, c)
		}
	}
	return allowed, nil
}

// FilterConflictGroups removes conflict groups the caller cannot see.
// A caller must have access to BOTH agents in the group (same rule as conflicts).
// cache may be nil to disable caching.
func FilterConflictGroups(ctx context.Context, db storage.Store, claims *auth.Claims, groups []model.ConflictGroup, cache *GrantCache) ([]model.ConflictGroup, error) {
	granted, err := LoadGrantedSet(ctx, db, claims, cache)
	if err != nil {
		return nil, err
	}
	if granted == nil {
		return groups, nil
	}

	allowed := make([]model.ConflictGroup, 0, len(groups))
	for _, g := range groups {
		if granted[g.AgentA] && granted[g.AgentB] {
			allowed = append(allowed, g)
		}
	}
	return allowed, nil
}

// FilterLineage removes lineage entries the caller cannot see.
// PrecededBy is nilled out if its agent is not accessible; CitedBy entries
// are filtered to only those whose agent the caller can access.
// cache may be nil to disable caching.
func FilterLineage(ctx context.Context, db storage.Store, claims *auth.Claims, lineage storage.DecisionLineage, cache *GrantCache) (storage.DecisionLineage, error) {
	granted, err := LoadGrantedSet(ctx, db, claims, cache)
	if err != nil {
		return lineage, err
	}
	if granted == nil {
		return lineage, nil
	}

	if lineage.PrecededBy != nil && !granted[lineage.PrecededBy.AgentID] {
		lineage.PrecededBy = nil
	}

	allowed := make([]storage.LineageEntry, 0, len(lineage.CitedBy))
	for _, e := range lineage.CitedBy {
		if granted[e.AgentID] {
			allowed = append(allowed, e)
		}
	}
	// CitedByMore is computed in storage against the PRE-filter set
	// (decisions.go:2332) and was never recomputed here, so it published the
	// same oracle the enrichment totals did: a restricted caller could read
	// cited_by_has_more = true while seeing an unfilled list and learn that
	// citations exist which they may not read. Clearing it whenever filtering
	// removed anything is deliberately conservative — it can under-report — but
	// a truthful post-filter value cannot be published without re-opening the
	// disclosure. Admins short-circuit above and keep the accurate flag.
	if len(allowed) != len(lineage.CitedBy) {
		lineage.CitedByMore = false
	}
	lineage.CitedBy = allowed

	return lineage, nil
}

package server

import (
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/authz"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

const (
	defaultSupersedesSuggestionsLimit = 50
	maxSupersedesSuggestionsLimit     = 200
)

// supersedesSuggestionsLimit parses and bounds the ?limit= query parameter for
// GET /v1/supersedes-suggestions to [1, 200] with default 50.
func supersedesSuggestionsLimit(r *http.Request) int {
	limit := queryLimit(r, defaultSupersedesSuggestionsLimit)
	if limit > maxSupersedesSuggestionsLimit {
		return maxSupersedesSuggestionsLimit
	}
	return limit
}

// filterSupersedesSuggestionsByGrants filters pending supersedes suggestions
// for non-admin callers. A nil granted map means unrestricted access (admin+ or
// wildcard grant). Otherwise, a caller must have access to BOTH the superseding
// and superseded agents to see a suggestion. Always returns a non-nil slice.
func filterSupersedesSuggestionsByGrants(suggestions []model.SupersedesSuggestion, granted map[string]bool) []model.SupersedesSuggestion {
	if granted == nil {
		if suggestions == nil {
			return []model.SupersedesSuggestion{}
		}
		return suggestions
	}

	filtered := make([]model.SupersedesSuggestion, 0, len(suggestions))
	for _, s := range suggestions {
		if granted[s.SupersedingAgentID] && granted[s.SupersededAgentID] {
			filtered = append(filtered, s)
		}
	}
	return filtered
}

// HandleListSupersedesSuggestions handles GET /v1/supersedes-suggestions (reader+).
// Returns pending ('suggested') supersedes links for the caller's org, filtered
// by agent grants for non-admin callers.
func (h *Handlers) HandleListSupersedesSuggestions(w http.ResponseWriter, r *http.Request) {
	orgID := OrgIDFromContext(r.Context())
	claims := ClaimsFromContext(r.Context())
	limit := supersedesSuggestionsLimit(r)

	var successor, predecessor uuid.UUID
	if focus := r.URL.Query().Get("focus"); focus != "" {
		a, b, _ := strings.Cut(focus, ",")
		var aErr, bErr error
		successor, aErr = uuid.Parse(a)
		predecessor, bErr = uuid.Parse(b)
		if aErr != nil || bErr != nil {
			writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "focus must be a comma-separated superseding and superseded UUID pair")
			return
		}
	}

	granted, err := authz.LoadGrantedSet(r.Context(), h.db, claims, h.grantCache)
	if err != nil {
		h.writeInternalError(w, r, "authorization check failed", err)
		return
	}

	suggestions, err := h.db.ListPendingSupersedesSuggestionsScoped(r.Context(), orgID, limit, grantedAgentIDs(granted), successor, predecessor)
	if err != nil {
		h.writeInternalError(w, r, "failed to list supersedes suggestions", err)
		return
	}
	writeJSON(w, r, http.StatusOK, filterSupersedesSuggestionsByGrants(suggestions, granted))
}

// HandleConfirmSupersedesSuggestion handles POST /v1/supersedes-suggestions/{decision_id}/{superseded_id}/confirm (agent+).
// Promotes a pending suggestion to a confirmed 'supersedes' link and
// soft-invalidates the superseded decision.
func (h *Handlers) HandleConfirmSupersedesSuggestion(w http.ResponseWriter, r *http.Request) {
	orgID := OrgIDFromContext(r.Context())
	claims := ClaimsFromContext(r.Context())

	decisionID, err := parsePathUUID(r, "decision_id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid decision_id")
		return
	}
	supersededID, err := parsePathUUID(r, "superseded_id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid superseded_id")
		return
	}

	if !h.authorizeSupersedesPair(w, r, orgID, claims, decisionID, supersededID) {
		return
	}

	if err := h.db.ConfirmSupersedesSuggestion(r.Context(), orgID, decisionID, supersededID); err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "supersedes suggestion not found")
			return
		}
		h.writeInternalError(w, r, "failed to confirm supersedes suggestion", err)
		return
	}

	writeJSON(w, r, http.StatusOK, map[string]any{
		"status":         "confirmed",
		"superseding_id": decisionID,
		"superseded_id":  supersededID,
	})
}

// HandleDismissSupersedesSuggestion handles POST /v1/supersedes-suggestions/{decision_id}/{superseded_id}/dismiss (agent+).
// Deletes a pending suggestion without modifying either decision.
func (h *Handlers) HandleDismissSupersedesSuggestion(w http.ResponseWriter, r *http.Request) {
	orgID := OrgIDFromContext(r.Context())
	claims := ClaimsFromContext(r.Context())

	decisionID, err := parsePathUUID(r, "decision_id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid decision_id")
		return
	}
	supersededID, err := parsePathUUID(r, "superseded_id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid superseded_id")
		return
	}

	if !h.authorizeSupersedesPair(w, r, orgID, claims, decisionID, supersededID) {
		return
	}

	if err := h.db.DismissSupersedesSuggestion(r.Context(), orgID, decisionID, supersededID); err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "supersedes suggestion not found")
			return
		}
		h.writeInternalError(w, r, "failed to dismiss supersedes suggestion", err)
		return
	}

	writeJSON(w, r, http.StatusOK, map[string]any{
		"status":         "dismissed",
		"superseding_id": decisionID,
		"superseded_id":  supersededID,
	})
}

// authorizeSupersedesPair verifies that non-admin callers have access to both
// decisions referenced by a supersedes suggestion in orgID. Missing, cross-org,
// or inaccessible decisions return 404 (never 403) to avoid leaking existence.
func (h *Handlers) authorizeSupersedesPair(
	w http.ResponseWriter,
	r *http.Request,
	orgID uuid.UUID,
	claims *auth.Claims,
	decisionID, supersededID uuid.UUID,
) bool {
	if claims == nil {
		writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "supersedes suggestion not found")
		return false
	}
	if model.RoleAtLeast(claims.Role, model.RoleAdmin) {
		return true
	}

	dNew, err := h.db.GetDecision(r.Context(), orgID, decisionID, storage.GetDecisionOpts{})
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "supersedes suggestion not found")
			return false
		}
		h.writeInternalError(w, r, "failed to verify superseding decision access", err)
		return false
	}
	allowedNew, err := canAccessAgent(r.Context(), h.db, claims, dNew.AgentID)
	if err != nil {
		h.writeInternalError(w, r, "authorization check failed", err)
		return false
	}
	if !allowedNew {
		writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "supersedes suggestion not found")
		return false
	}

	dOld, err := h.db.GetDecision(r.Context(), orgID, supersededID, storage.GetDecisionOpts{})
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "supersedes suggestion not found")
			return false
		}
		h.writeInternalError(w, r, "failed to verify superseded decision access", err)
		return false
	}
	if dOld.AgentID != dNew.AgentID {
		allowedOld, err := canAccessAgent(r.Context(), h.db, claims, dOld.AgentID)
		if err != nil {
			h.writeInternalError(w, r, "authorization check failed", err)
			return false
		}
		if !allowedOld {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "supersedes suggestion not found")
			return false
		}
	}

	return true
}

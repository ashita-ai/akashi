package server

import (
	"net/http"
	"time"

	"github.com/ashita-ai/akashi/internal/authz"
	"github.com/ashita-ai/akashi/internal/model"
)

// HandleChanges accepts explicit local-day bounds, including DST transitions.
func (h *Handlers) HandleChanges(w http.ResponseWriter, r *http.Request) {
	from, fromErr := queryTime(r, "from")
	to, toErr := queryTime(r, "to")
	if fromErr != nil || toErr != nil || from == nil || to == nil || !from.Before(*to) || to.Sub(*from) > 26*time.Hour {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "provide RFC3339 from and to times spanning more than zero and at most 26 hours")
		return
	}
	ctx := r.Context()
	granted, err := authz.LoadGrantedSet(ctx, h.db, ClaimsFromContext(ctx), h.grantCache)
	if err != nil {
		h.writeInternalError(w, r, "authorization check failed", err)
		return
	}
	allowed := grantedAgentIDs(granted)
	changes, err := h.db.ListChanges(ctx, OrgIDFromContext(ctx), *from, *to, r.URL.Query().Get("project"), allowed)
	if err != nil {
		h.writeInternalError(w, r, "failed to load daily changes", err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, r, http.StatusOK, changes)
}

package server

import (
	"errors"
	"net/http"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/authz"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func (h *Handlers) reviewError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, storage.ErrReviewChanged):
		writeError(w, r, http.StatusConflict, model.ErrCodeConflict, "The conflict or its impact changed. Refresh and review again.")
	case errors.Is(err, storage.ErrReviewAccess):
		writeError(w, r, http.StatusForbidden, model.ErrCodeForbidden, "You need access to every affected conflict.")
	case errors.Is(err, storage.ErrWinningDecisionNotInConflict):
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "Choose a winning decision from this pair.")
	case isNotFoundError(err):
		writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "Review not found.")
	default:
		h.writeInternalError(w, r, "failed to process conflict review", err)
	}
}

// reviewOptions attaches the caller's grants on both preview and apply.
// Reviewed requests require explicit cascade consent even for older SDKs.
func (h *Handlers) reviewOptions(w http.ResponseWriter, r *http.Request, input *model.ReviewInput, cascade *bool, winner *uuid.UUID, replace bool) (*storage.ResolutionReview, bool) {
	if input == nil {
		return nil, true
	}
	propagate := cascade != nil && *cascade
	if input.ActiveMS < 0 || input.ActiveMS > 86400000 || (propagate && winner == nil) || (replace && winner != nil) {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "Invalid review duration or resolution scope.")
		return nil, false
	}
	granted, err := authz.LoadGrantedSet(r.Context(), h.db, ClaimsFromContext(r.Context()), h.grantCache)
	if err != nil {
		h.reviewError(w, r, err)
		return nil, false
	}
	return &storage.ResolutionReview{ID: uuid.New(), Token: input.PreviewToken, ActiveMS: input.ActiveMS, Cascade: propagate, Replace: replace, Granted: granted}, true
}

func (h *Handlers) HandlePreviewResolution(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathUUID(r, "id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "Invalid conflict ID.")
		return
	}
	var req struct {
		Winner  *uuid.UUID `json:"winning_decision_id,omitempty"`
		Replace bool       `json:"replace_both,omitempty"`
	}
	if err := decodeJSON(w, r, &req, h.maxRequestBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}
	cascade := !req.Replace
	review, ok := h.reviewOptions(w, r, &model.ReviewInput{}, &cascade, req.Winner, req.Replace)
	if !ok {
		return
	}
	preview, err := h.db.PreviewResolution(r.Context(), OrgIDFromContext(r.Context()), id, req.Winner, review)
	if err != nil {
		h.reviewError(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, preview)
}

func (h *Handlers) HandleUndoReview(w http.ResponseWriter, r *http.Request) {
	batch, err := parsePathUUID(r, "batch")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "Invalid batch ID.")
		return
	}
	claims := ClaimsFromContext(r.Context())
	granted, err := authz.LoadGrantedSet(r.Context(), h.db, claims, h.grantCache)
	if err != nil {
		h.reviewError(w, r, err)
		return
	}
	org := OrgIDFromContext(r.Context())
	audit := h.buildAuditEntry(r, org, "conflict_resolution_undone", "resolution_batch", batch.String(), nil, nil, nil)
	result, err := h.db.UndoReview(r.Context(), org, batch, claims.ActorID(), granted, audit)
	if err != nil {
		h.reviewError(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, result)
}

func (h *Handlers) HandleReviewHistory(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	granted, err := authz.LoadGrantedSet(r.Context(), h.db, claims, h.grantCache)
	if err != nil {
		h.reviewError(w, r, err)
		return
	}
	records, err := h.db.ReviewHistory(r.Context(), OrgIDFromContext(r.Context()), claims.ActorID(), granted)
	if err != nil {
		h.reviewError(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, records)
}

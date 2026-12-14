package server

import (
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

type upsertLabelRequest struct {
	Label string  `json:"label"`
	Notes *string `json:"notes,omitempty"`
}

type labelResponse struct {
	ScoredConflictID uuid.UUID `json:"scored_conflict_id"`
	OrgID            uuid.UUID `json:"org_id"`
	Label            string    `json:"label"`
	LabeledBy        string    `json:"labeled_by"`
	LabeledAt        string    `json:"labeled_at"`
	Notes            *string   `json:"notes,omitempty"`
}

func toLabelResponse(cl storage.ConflictLabel) labelResponse {
	return labelResponse{
		ScoredConflictID: cl.ScoredConflictID,
		OrgID:            cl.OrgID,
		Label:            cl.Label,
		LabeledBy:        cl.LabeledBy,
		LabeledAt:        cl.LabeledAt.Format(time.RFC3339),
		Notes:            cl.Notes,
	}
}

var validLabels = map[string]bool{
	"genuine":                   true,
	"related_not_contradicting": true,
	"unrelated_false_positive":  true,
}

// HandleUpsertConflictLabel handles PUT /v1/admin/conflicts/{id}/label.
func (h *Handlers) HandleUpsertConflictLabel(w http.ResponseWriter, r *http.Request) {
	orgID := OrgIDFromContext(r.Context())
	claims := ClaimsFromContext(r.Context())

	conflictID, err := parsePathUUID(r, "id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid conflict id")
		return
	}

	var req upsertLabelRequest
	if err := decodeJSON(w, r, &req, h.maxRequestBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}
	if !validLabels[req.Label] {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
			"label must be one of: genuine, related_not_contradicting, unrelated_false_positive")
		return
	}

	cl := storage.ConflictLabel{
		ScoredConflictID: conflictID,
		OrgID:            orgID,
		Label:            req.Label,
		LabeledBy:        claims.AgentID,
		LabeledAt:        time.Now(),
		Notes:            req.Notes,
	}
	if err := h.db.UpsertConflictLabel(r.Context(), cl); err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "conflict not found")
			return
		}
		h.writeInternalError(w, r, "failed to upsert conflict label", err)
		return
	}

	writeJSON(w, r, http.StatusOK, toLabelResponse(cl))
}

// HandleGetConflictLabel handles GET /v1/admin/conflicts/{id}/label.
func (h *Handlers) HandleGetConflictLabel(w http.ResponseWriter, r *http.Request) {
	orgID := OrgIDFromContext(r.Context())

	conflictID, err := parsePathUUID(r, "id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid conflict id")
		return
	}

	cl, err := h.db.GetConflictLabel(r.Context(), conflictID, orgID)
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "label not found")
			return
		}
		h.writeInternalError(w, r, "failed to get conflict label", err)
		return
	}

	writeJSON(w, r, http.StatusOK, toLabelResponse(cl))
}

// HandleDeleteConflictLabel handles DELETE /v1/admin/conflicts/{id}/label.
func (h *Handlers) HandleDeleteConflictLabel(w http.ResponseWriter, r *http.Request) {
	orgID := OrgIDFromContext(r.Context())

	conflictID, err := parsePathUUID(r, "id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid conflict id")
		return
	}

	if err := h.db.DeleteConflictLabel(r.Context(), conflictID, orgID); err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "label not found")
			return
		}
		h.writeInternalError(w, r, "failed to delete conflict label", err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

type listLabelsResponse struct {
	Labels []labelResponse             `json:"labels"`
	Counts storage.ConflictLabelCounts `json:"counts"`
}

// HandleListConflictLabels handles GET /v1/admin/conflict-labels.
func (h *Handlers) HandleListConflictLabels(w http.ResponseWriter, r *http.Request) {
	orgID := OrgIDFromContext(r.Context())

	labels, err := h.db.ListConflictLabels(r.Context(), orgID)
	if err != nil {
		h.writeInternalError(w, r, "failed to list conflict labels", err)
		return
	}

	counts, err := h.db.GetConflictLabelCounts(r.Context(), orgID)
	if err != nil {
		h.writeInternalError(w, r, "failed to get label counts", err)
		return
	}

	resp := listLabelsResponse{Counts: counts}
	resp.Labels = make([]labelResponse, 0, len(labels))
	for _, cl := range labels {
		resp.Labels = append(resp.Labels, toLabelResponse(cl))
	}

	writeJSON(w, r, http.StatusOK, resp)
}

type scorerMetrics struct {
	Precision      float64 `json:"precision"`
	TruePositives  int     `json:"true_positives"`
	FalsePositives int     `json:"false_positives"`
	TotalLabeled   int     `json:"total_labeled"`
}

type scorerEvalResponse struct {
	scorerMetrics
	ByScoringMethod map[string]scorerMetrics `json:"by_scoring_method,omitempty"`
	Message         string                   `json:"message,omitempty"`
}

func scorerPrecision(genuine, total int) scorerMetrics {
	metrics := scorerMetrics{TruePositives: genuine, FalsePositives: total - genuine, TotalLabeled: total}
	if total > 0 {
		metrics.Precision = float64(genuine) / float64(total)
	}
	return metrics
}

// Summing counts from a single snapshot keeps totals consistent with the
// method breakdown even as labels change. Weight each labeled pair equally.
func summarizeScorerLabels(counts map[string]storage.ConflictLabelCounts) scorerEvalResponse {
	result := scorerEvalResponse{ByScoringMethod: make(map[string]scorerMetrics, len(counts))}
	var genuine, total int
	for method, c := range counts {
		if c.Total == 0 {
			continue
		}
		result.ByScoringMethod[method] = scorerPrecision(c.Genuine, c.Total)
		genuine += c.Genuine
		total += c.Total
	}
	result.scorerMetrics = scorerPrecision(genuine, total)
	if total == 0 {
		result.Message = "no labeled conflicts — label some via PUT /v1/admin/conflicts/{id}/label first"
	}
	return result
}

// HandleScorerEval handles POST /v1/admin/scorer-eval.
// Measures precision on adjudicated pairs using the existing conflict_labels
// taxonomy. Blind gold labels are a separate evaluation dataset.
func (h *Handlers) HandleScorerEval(w http.ResponseWriter, r *http.Request) {
	counts, err := h.db.GetConflictLabelCountsByMethod(r.Context(), OrgIDFromContext(r.Context()))
	if err != nil {
		h.writeInternalError(w, r, "failed to get label counts", err)
		return
	}
	writeJSON(w, r, http.StatusOK, summarizeScorerLabels(counts))
}

package server

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/authz"
	"github.com/ashita-ai/akashi/internal/conflicts"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/storage"
)

// HandleListConflicts handles GET /v1/conflicts.
func (h *Handlers) HandleListConflicts(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	filters, err := parseConflictFilters(r)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
		return
	}
	limit := queryLimit(r, 25)
	offset := queryOffset(r)

	total, err := h.db.CountConflicts(r.Context(), orgID, filters)
	if err != nil {
		h.writeInternalError(w, r, "failed to count conflicts", err)
		return
	}

	conflicts, err := h.db.ListConflicts(r.Context(), orgID, filters, limit, offset)
	if err != nil {
		h.writeInternalError(w, r, "failed to list conflicts", err)
		return
	}

	preFilterCount := len(conflicts)
	conflicts, err = filterConflictsByAccess(r.Context(), h.db, claims, conflicts, h.grantCache)
	if err != nil {
		h.writeInternalError(w, r, "authorization check failed", err)
		return
	}

	ptotal, hasMore := computePagination(len(conflicts), preFilterCount, limit, offset, total)
	writeListJSON(w, r, conflicts, ptotal, hasMore, limit, offset)
}

// HandleListConflictGroups handles GET /v1/conflict-groups.
// Returns one entry per logical conflict cluster (same agents × decision-type) with
// the highest-significance representative conflict embedded. This is the deduplicated
// view that eliminates N×M pairwise noise from the raw conflicts list.
func (h *Handlers) HandleListConflictGroups(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	filters, err := parseConflictGroupFilters(r)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
		return
	}

	limit := queryLimit(r, 25)
	offset := queryOffset(r)

	total, err := h.db.CountConflictGroups(r.Context(), orgID, filters)
	if err != nil {
		h.writeInternalError(w, r, "failed to count conflict groups", err)
		return
	}

	groups, err := h.db.ListConflictGroups(r.Context(), orgID, filters, limit, offset)
	if err != nil {
		h.writeInternalError(w, r, "failed to list conflict groups", err)
		return
	}

	preFilterCount := len(groups)
	groups, err = filterConflictGroupsByAccess(r.Context(), h.db, claims, groups, h.grantCache)
	if err != nil {
		h.writeInternalError(w, r, "authorization check failed", err)
		return
	}

	ptotal, hasMore := computePagination(len(groups), preFilterCount, limit, offset, total)
	writeListJSON(w, r, groups, ptotal, hasMore, limit, offset)
}

// cascadeSimilarityThreshold is the minimum cosine similarity between a
// winning decision's outcome_embedding and a candidate conflict's side for
// the cascade to auto-resolve that conflict. 0.80 is conservative enough to
// avoid false matches while catching genuine variants of the same disagreement.
const cascadeSimilarityThreshold = storage.CascadeThreshold

// validResolutionStatuses defines the allowed values for conflict status transitions.
// Used by both individual conflict patches and batch group resolution.
var validResolutionStatuses = map[string]bool{
	"resolved":       true,
	"false_positive": true,
}

// HandlePatchConflict handles PATCH /v1/conflicts/{id}.
// Transitions a conflict to a new lifecycle state.
func (h *Handlers) HandlePatchConflict(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	id, err := parsePathUUID(r, "id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid conflict id")
		return
	}

	var req model.ConflictStatusUpdate
	if err := decodeJSON(w, r, &req, h.maxRequestBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}

	if !validResolutionStatuses[req.Status] {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
			"status must be one of: resolved, false_positive")
		return
	}

	// winning_decision_id is only valid when resolving a conflict.
	if req.WinningDecisionID != nil && req.Status != "resolved" {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
			"winning_decision_id can only be set when status is 'resolved'")
		return
	}

	// Fetch the conflict upfront to enforce access control (non-admins must
	// have access to both sides of the conflict) and validate winning_decision_id.
	existing, cErr := h.db.GetConflict(r.Context(), id, orgID)
	if cErr != nil {
		if isNotFoundError(cErr) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "conflict not found")
			return
		}
		h.writeInternalError(w, r, "failed to get conflict", cErr)
		return
	}
	if existing == nil {
		writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "conflict not found")
		return
	}

	filteredExisting, authErr := filterConflictsByAccess(r.Context(), h.db, claims, []model.DecisionConflict{*existing}, h.grantCache)
	if authErr != nil {
		h.writeInternalError(w, r, "authorization check failed", authErr)
		return
	}
	if len(filteredExisting) == 0 {
		writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "conflict not found")
		return
	}

	// If a winner is declared, validate it belongs to this conflict before
	// touching the DB (avoids a silent no-op or cross-conflict winner reference).
	if req.WinningDecisionID != nil {
		if *req.WinningDecisionID != existing.DecisionAID && *req.WinningDecisionID != existing.DecisionBID {
			writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
				"winning_decision_id must be one of the two decisions in this conflict")
			return
		}
	}

	resolvedBy := claims.ActorID()

	resolutionLabel := storage.ComputeResolutionLabel(req.Status, req.WinningDecisionID, req.FalsePositiveLabel)

	audit := h.buildAuditEntry(r, orgID,
		"conflict_status_changed", "conflict", id.String(),
		nil, nil,
		map[string]any{"new_status": req.Status, "resolved_by": resolvedBy},
	)
	review, ok := h.reviewOptions(w, r, req.Review, req.Cascade, req.WinningDecisionID, false)
	if !ok {
		return
	}
	if review != nil {
		if err := h.db.UpdateReviewedConflict(r.Context(), id, orgID, req, resolvedBy, audit, review); err != nil {
			h.reviewError(w, r, err)
			return
		}
	} else if _, err := h.db.UpdateConflictStatusWithAudit(r.Context(), id, orgID, req.Status, resolvedBy, req.ResolutionNote, req.WinningDecisionID, resolutionLabel, audit); err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "conflict not found")
			return
		}
		if errors.Is(err, storage.ErrWinningDecisionNotInConflict) {
			writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
				"winning_decision_id must be one of the two decisions in this conflict")
			return
		}
		h.writeInternalError(w, r, "failed to update conflict", err)
		return
	}

	conflict, err := h.db.GetConflict(r.Context(), id, orgID)
	if err != nil || conflict == nil {
		// Preserve the receipt even if we cannot reload the whole conflict.
		if review != nil {
			writeJSON(w, r, http.StatusOK, map[string]any{"id": id, "status": req.Status, "resolution_batch_id": review.ID})
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if h.resolutionRecorder != nil {
		h.resolutionRecorder.RecordResolution(r.Context(), req.Status, string(conflict.ConflictKind), 1)
	}

	// Resolution cascade: when a conflict is resolved with a winner and belongs
	// to a group, auto-resolve other open conflicts in the same group whose
	// outcome embeddings align with the winning decision.
	if review != nil {
		conflict.ResolutionBatchID = &review.ID
	} else if req.Status == "resolved" && req.WinningDecisionID != nil && (req.Cascade == nil || *req.Cascade) {
		h.executeCascadeResolution(r, orgID, *conflict, *req.WinningDecisionID)
	}

	writeJSON(w, r, http.StatusOK, conflict)
}

type conflictResolutionNoteUpdate struct {
	ResolutionNote *string `json:"resolution_note"`
}

// HandleAmendConflictResolutionNote handles PATCH /v1/admin/conflicts/{id}/resolution-note.
func (h *Handlers) HandleAmendConflictResolutionNote(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	id, err := parsePathUUID(r, "id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid conflict id")
		return
	}

	var req conflictResolutionNoteUpdate
	if err := decodeJSON(w, r, &req, h.maxRequestBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}
	if req.ResolutionNote == nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "resolution_note is required")
		return
	}

	amendedBy := claims.ActorID()
	audit := h.buildAuditEntry(r, orgID,
		"conflict_resolution_note_amended", "conflict", id.String(),
		nil, nil,
		map[string]any{"amended_by": amendedBy},
	)
	if err := h.db.UpdateConflictResolutionNoteWithAudit(r.Context(), id, orgID, req.ResolutionNote, amendedBy, audit); err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "conflict not found")
			return
		}
		if errors.Is(err, storage.ErrConflictOpen) {
			writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "resolution_note can only be amended after a conflict is resolved")
			return
		}
		h.writeInternalError(w, r, "failed to amend conflict resolution note", err)
		return
	}

	conflict, err := h.db.GetConflict(r.Context(), id, orgID)
	if err != nil || conflict == nil {
		h.writeInternalError(w, r, "failed to fetch updated conflict", err)
		return
	}
	writeJSON(w, r, http.StatusOK, conflict)
}

// HandleResolveConflictGroup handles PATCH /v1/conflict-groups/{id}/resolve.
// Batch-resolves all open conflicts in a conflict group.
func (h *Handlers) HandleResolveConflictGroup(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	groupID, err := parsePathUUID(r, "id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid conflict group id")
		return
	}

	var req model.ConflictGroupResolveRequest
	if err := decodeJSON(w, r, &req, h.maxRequestBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}

	if !validResolutionStatuses[req.Status] {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
			"status must be one of: resolved, false_positive")
		return
	}

	if req.WinningAgent != nil && req.Status != "resolved" {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
			"winning_agent can only be set when status is 'resolved'")
		return
	}

	// Non-admin callers must have access to both agents in the conflict group
	// before mutating it (return 404 without leaking group existence).
	if !model.RoleAtLeast(claims.Role, model.RoleAdmin) {
		members, mErr := h.db.ListConflicts(r.Context(), orgID, storage.ConflictFilters{GroupID: &groupID}, 1, 0)
		if mErr != nil {
			h.writeInternalError(w, r, "failed to verify conflict group access", mErr)
			return
		}
		if len(members) == 0 {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "conflict group not found")
			return
		}
		allowed, authErr := filterConflictsByAccess(r.Context(), h.db, claims, members, h.grantCache)
		if authErr != nil {
			h.writeInternalError(w, r, "authorization check failed", authErr)
			return
		}
		if len(allowed) == 0 {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "conflict group not found")
			return
		}
	}

	resolvedBy := claims.ActorID()

	audit := h.buildAuditEntry(r, orgID,
		"conflict_group_resolved", "conflict_group", groupID.String(),
		nil, nil,
		map[string]any{"new_status": req.Status, "resolved_by": resolvedBy},
	)

	resolutionLabel := storage.ComputeGroupResolutionLabel(req.Status, req.WinningAgent, req.FalsePositiveLabel)

	affected, err := h.db.ResolveConflictGroup(r.Context(), groupID, orgID, req.Status, resolvedBy, req.ResolutionNote, req.WinningAgent, resolutionLabel, audit)
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "conflict group not found")
			return
		}
		if errors.Is(err, storage.ErrAmbiguousWinningAgent) {
			writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
				"both sides belong to the same agent. Resolve each conflict individually to select a winning decision")
			return
		}
		if errors.Is(err, storage.ErrWinningAgentNotInGroup) {
			writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
				"winning_agent does not match either agent in this conflict group")
			return
		}
		if errors.Is(err, storage.ErrRevisedDecisions) {
			writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
				"some conflicts in the group reference revised decisions and cannot be resolved with a winner")
			return
		}
		h.writeInternalError(w, r, "failed to resolve conflict group", err)
		return
	}

	if h.resolutionRecorder != nil && affected > 0 {
		groupKind, kindErr := h.db.GetConflictGroupKind(r.Context(), groupID, orgID)
		if kindErr == nil {
			h.resolutionRecorder.RecordResolution(r.Context(), req.Status, groupKind, affected)
		}
	}

	writeJSON(w, r, http.StatusOK, model.ConflictGroupResolveResult{
		GroupID:  groupID,
		Status:   req.Status,
		Resolved: affected,
	})
}

// HandleAdjudicateConflict handles POST /v1/conflicts/{id}/adjudicate.
// Creates an adjudication decision trace and links it to the conflict.
func (h *Handlers) HandleAdjudicateConflict(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	id, err := parsePathUUID(r, "id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid conflict id")
		return
	}

	var req struct {
		Outcome           string             `json:"outcome"`
		Reasoning         *string            `json:"reasoning,omitempty"`
		DecisionType      string             `json:"decision_type,omitempty"`
		WinningDecisionID *uuid.UUID         `json:"winning_decision_id,omitempty"`
		Cascade           *bool              `json:"cascade,omitempty"`
		Supersedes        []uuid.UUID        `json:"supersedes,omitempty"`
		Review            *model.ReviewInput `json:"review,omitempty"`
	}
	if err := decodeJSON(w, r, &req, h.maxRequestBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}
	if req.Outcome == "" {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "outcome is required")
		return
	}
	if req.DecisionType == "" {
		if len(req.Supersedes) > 1 {
			req.DecisionType = "reconciliation"
		} else {
			req.DecisionType = "conflict_resolution"
		}
	}

	// Verify the conflict exists, belongs to this org, and caller can access both sides.
	conflict, err := h.db.GetConflict(r.Context(), id, orgID)
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "conflict not found")
			return
		}
		h.writeInternalError(w, r, "failed to get conflict", err)
		return
	}
	if conflict == nil {
		writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "conflict not found")
		return
	}
	allowedConflict, authErr := filterConflictsByAccess(r.Context(), h.db, claims, []model.DecisionConflict{*conflict}, h.grantCache)
	if authErr != nil {
		h.writeInternalError(w, r, "authorization check failed", authErr)
		return
	}
	if len(allowedConflict) == 0 {
		writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "conflict not found")
		return
	}

	// Validate winning_decision_id: if provided, must be one of the two conflict sides.
	if req.WinningDecisionID != nil {
		if *req.WinningDecisionID != conflict.DecisionAID && *req.WinningDecisionID != conflict.DecisionBID {
			writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
				"winning_decision_id must be one of the two decisions in this conflict")
			return
		}
	}
	for _, supersededID := range req.Supersedes {
		if supersededID != conflict.DecisionAID && supersededID != conflict.DecisionBID {
			writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
				"supersedes entries must be one of the two decisions in this conflict")
			return
		}
	}

	if req.Review != nil && len(req.Supersedes) > 0 && (len(req.Supersedes) != 2 || req.Supersedes[0] == req.Supersedes[1]) {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "Reviewed replacement requires both original decisions.")
		return
	}
	review, ok := h.reviewOptions(w, r, req.Review, req.Cascade, req.WinningDecisionID, len(req.Supersedes) > 0)
	if !ok {
		return
	}
	resolverAgent := claims.ActorID()

	// Ensure the resolver agent exists (auto-create if admin+).
	autoRegAudit := h.buildAuditEntry(r, orgID, "", "agent", resolverAgent, nil, nil, nil)
	if _, err := h.decisionSvc.ResolveOrCreateAgent(r.Context(), orgID, resolverAgent, claims.Role, &autoRegAudit); err != nil {
		if errors.Is(err, decisions.ErrAgentNotFound) {
			writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
			return
		}
		h.writeInternalError(w, r, "failed to resolve agent", err)
		return
	}

	// Create an adjudication decision trace AND resolve the conflict atomically.
	// A single transaction prevents the failure mode where an adjudication decision
	// exists but the conflict remains unresolved.
	note := "Resolved by adjudication trace"
	conflictAudit := h.buildAuditEntry(r, orgID,
		"conflict_adjudicated_with_decision", "conflict", id.String(),
		nil, nil,
		map[string]any{"resolved_by": resolverAgent},
	)
	// Inherit project onto the created reconciliation decision when both sides
	// share a project (or one has a project and the other is nil).
	var agentContext map[string]any
	if inheritedProject := inheritConflictProject(conflict.ProjectA, conflict.ProjectB); inheritedProject != "" {
		agentContext = map[string]any{
			"server": map[string]any{
				"project": inheritedProject,
			},
		}
	}

	result, err := h.decisionSvc.AdjudicateConflictWithTrace(r.Context(), orgID, decisions.TraceInput{
		AgentID: resolverAgent,
		Decision: model.TraceDecision{
			DecisionType: req.DecisionType,
			Outcome:      req.Outcome,
			Confidence:   1.0, // Adjudication decisions are definitive.
			Reasoning:    req.Reasoning,
		},
		SupersedesIDs: req.Supersedes,
		AgentContext:  agentContext,
		APIKeyID:      claims.APIKeyID,
		AuditMeta:     h.buildAuditMeta(r, orgID),
	}, storage.AdjudicateConflictInTraceParams{
		Review:            review,
		ConflictID:        id,
		ResolvedBy:        resolverAgent,
		ResNote:           &note,
		Audit:             conflictAudit,
		WinningDecisionID: req.WinningDecisionID,
		SupersedesIDs:     req.Supersedes,
		Relationship:      "reconciles",
	})
	if err != nil {
		if errors.Is(err, storage.ErrReviewChanged) || errors.Is(err, storage.ErrReviewAccess) {
			h.reviewError(w, r, err)
			return
		}
		if rej := decisions.AsCompletenessRejection(err); rej != nil {
			writeErrorWithDetails(w, r, http.StatusUnprocessableEntity, model.ErrCodeCompletenessBelowThreshold,
				rej.Error(),
				map[string]any{
					"decision_type":      rej.DecisionType,
					"completeness_score": rej.Score,
					"required_min":       rej.Threshold,
				},
			)
			return
		}
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "conflict not found")
			return
		}
		if errors.Is(err, storage.ErrSupersededDecisionNotInConflict) {
			writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
				"supersedes entries must be one of the two decisions in this conflict")
			return
		}
		h.writeInternalError(w, r, "failed to adjudicate conflict", err)
		return
	}

	if h.resolutionRecorder != nil {
		h.resolutionRecorder.RecordResolution(r.Context(), "resolved", string(conflict.ConflictKind), 1)
	}

	// Auto-assess winner/loser when a winning decision was declared.
	if review == nil && req.WinningDecisionID != nil {
		loserID := conflict.DecisionBID
		if *req.WinningDecisionID == conflict.DecisionBID {
			loserID = conflict.DecisionAID
		}
		h.decisionSvc.AssessConflictResolution(r.Context(), orgID, *req.WinningDecisionID, loserID)
	}

	// Resolution cascade: auto-resolve related conflicts in the same group.
	if review == nil && req.WinningDecisionID != nil && (req.Cascade == nil || *req.Cascade) {
		h.executeCascadeResolution(r, orgID, *conflict, *req.WinningDecisionID)
	}

	// Return the updated conflict.
	updated, err := h.db.GetConflict(r.Context(), id, orgID)
	if err != nil || updated == nil {
		// Resolution succeeded but re-fetch failed — return decision info.
		receipt := map[string]any{"conflict_id": id, "decision_id": result.DecisionID, "status": "resolved"}
		if review != nil {
			receipt["resolution_batch_id"] = review.ID
		}
		writeJSON(w, r, http.StatusOK, receipt)
		return
	}

	if review != nil {
		updated.ResolutionBatchID = &review.ID
	}
	writeJSON(w, r, http.StatusOK, updated)
}

// HandleGetConflict handles GET /v1/conflicts/{id}.
// Returns a single conflict with a lazily-computed resolution recommendation.
func (h *Handlers) HandleGetConflict(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	id, err := parsePathUUID(r, "id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid conflict id")
		return
	}

	conflict, err := h.db.GetConflict(r.Context(), id, orgID)
	if err != nil {
		h.writeInternalError(w, r, "failed to get conflict", err)
		return
	}
	if conflict == nil {
		writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "conflict not found")
		return
	}

	// RBAC: verify the caller can see both decisions in this conflict.
	filtered, err := filterConflictsByAccess(r.Context(), h.db, claims, []model.DecisionConflict{*conflict}, h.grantCache)
	if err != nil {
		h.writeInternalError(w, r, "authorization check failed", err)
		return
	}
	if len(filtered) == 0 {
		writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "conflict not found")
		return
	}

	detail := model.ConflictDetail{DecisionConflict: *conflict}

	// Compute recommendation for open conflicts only.
	if conflict.Status == "open" {
		detail.Recommendation = h.computeRecommendation(r.Context(), *conflict, orgID)
	}

	// Hydrate reopened resolution details when this conflict reopens a prior one.
	if conflict.ReopensResolutionID != nil {
		res, resErr := h.db.GetConflictResolution(r.Context(), *conflict.ReopensResolutionID, orgID)
		if resErr != nil {
			h.logger.Warn("failed to hydrate reopens_resolution", "error", resErr,
				"conflict_id", id, "reopens_resolution_id", conflict.ReopensResolutionID)
		} else if res != nil {
			// The previous review may involve different agents. Visibility
			// of today's pair does not grant access to yesterday's evidence.
			grants, grantErr := authz.LoadGrantedSet(r.Context(), h.db, claims, h.grantCache)
			if grantErr == nil && (grants == nil || grants[res.WinningAgent] && grants[res.LosingAgent]) {
				detail.ReopensResolution = res
			} else {
				detail.ReopensResolutionID = nil
			}
		}
	}

	writeJSON(w, r, http.StatusOK, detail)
}

// computeRecommendation gathers signals and computes a resolution recommendation.
// Errors from signal queries are logged and treated as zero-signal rather than
// failing the request — a partial recommendation is better than none.
func (h *Handlers) computeRecommendation(ctx context.Context, c model.DecisionConflict, orgID uuid.UUID) *model.Recommendation {
	agents := []string{c.AgentA, c.AgentB}
	winRates, err := h.db.GetAgentWinRates(ctx, orgID, agents, c.DecisionType)
	if err != nil {
		h.logger.Warn("recommendation: failed to get agent win rates", "error", err)
		winRates = map[string]storage.AgentWinRate{}
	}

	// Fetch revision depths concurrently — they're independent queries.
	var depthA, depthB int
	var errA, errB error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		depthA, errA = h.db.GetRevisionDepth(ctx, c.DecisionAID, orgID)
	}()
	go func() {
		defer wg.Done()
		depthB, errB = h.db.GetRevisionDepth(ctx, c.DecisionBID, orgID)
	}()
	wg.Wait()

	if errA != nil {
		h.logger.Warn("recommendation: failed to get revision depth for decision A", "error", errA)
	}
	if errB != nil {
		h.logger.Warn("recommendation: failed to get revision depth for decision B", "error", errB)
	}

	return conflicts.Recommend(conflicts.RecommendationInput{
		Conflict:       c,
		WinRateA:       winRates[c.AgentA].WinRate,
		WinRateB:       winRates[c.AgentB].WinRate,
		WinCountA:      winRates[c.AgentA].Total,
		WinCountB:      winRates[c.AgentB].Total,
		RevisionDepthA: depthA,
		RevisionDepthB: depthB,
	})
}

// validAnalyticsPeriods maps convenience period strings to durations.
var validAnalyticsPeriods = map[string]time.Duration{
	"7d":  7 * 24 * time.Hour,
	"30d": 30 * 24 * time.Hour,
	"90d": 90 * 24 * time.Hour,
}

const maxAnalyticsRangeDays = 365

// HandleConflictAnalytics handles GET /v1/conflicts/analytics.
// Returns aggregated conflict metrics over a time window: summary stats,
// breakdowns by agent pair / decision type / severity, and a daily trend.
func (h *Handlers) HandleConflictAnalytics(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	// Determine time range from query parameters.
	var from, to time.Time
	now := time.Now().UTC()

	fromParam, err := queryTime(r, "from")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
		return
	}
	toParam, err := queryTime(r, "to")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
		return
	}

	if fromParam != nil && toParam != nil {
		from = *fromParam
		to = *toParam
	} else {
		period := r.URL.Query().Get("period")
		if period == "" {
			period = "7d"
		}
		dur, ok := validAnalyticsPeriods[period]
		if !ok {
			writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
				"invalid period: must be one of 7d, 30d, 90d")
			return
		}
		from = now.Add(-dur)
		to = now
	}

	if !from.Before(to) {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
			"from must be before to")
		return
	}
	if to.Sub(from).Hours() > float64(maxAnalyticsRangeDays*24) {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
			"time range must not exceed 365 days")
		return
	}

	// Build filters.
	filters := storage.ConflictAnalyticsFilters{From: from, To: to}
	if v := r.URL.Query().Get("agent_id"); v != "" {
		filters.AgentID = &v
	}
	if v := r.URL.Query().Get("decision_type"); v != "" {
		filters.DecisionType = &v
	}
	if v := r.URL.Query().Get("conflict_kind"); v != "" {
		if !model.ValidConflictKind(v) {
			writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
				errInvalidConflictKind(v).Error())
			return
		}
		filters.ConflictKind = &v
	}

	// Enforce grant-based authorization for non-admin callers.
	granted, authErr := authz.LoadGrantedSet(r.Context(), h.db, claims, h.grantCache)
	if authErr != nil {
		h.writeInternalError(w, r, "authorization check failed", authErr)
		return
	}
	if granted != nil {
		if filters.AgentID != nil && !granted[*filters.AgentID] {
			writeError(w, r, http.StatusForbidden, model.ErrCodeForbidden,
				"no access to this agent's conflict analytics")
			return
		}
		if len(granted) == 0 {
			writeJSON(w, r, http.StatusOK, model.ConflictAnalytics{
				Period:         model.TimePeriod{Start: filters.From, End: filters.To},
				ByAgentPair:    []model.AgentPairConflictStats{},
				ByDecisionType: []model.DecisionTypeConflictStats{},
				BySeverity:     []model.SeverityConflictStats{},
				Trend:          []model.ConflictTrendPoint{},
			})
			return
		}
		allowed := make([]string, 0, len(granted))
		for id := range granted {
			allowed = append(allowed, id)
		}
		filters.AllowedAgents = allowed
	}

	analytics, err := h.db.GetConflictAnalytics(r.Context(), orgID, filters)
	if err != nil {
		h.writeInternalError(w, r, "failed to get conflict analytics", err)
		return
	}

	if granted != nil {
		analytics.ByAgentPair = filterAgentPairStatsByAccess(analytics.ByAgentPair, granted)
	}

	writeJSON(w, r, http.StatusOK, analytics)
}

// HandleDecisionConflicts handles GET /v1/decisions/{id}/conflicts.
// Returns conflicts involving a specific decision (as A or B side), paginated.
// Accepts ?limit, ?offset, and ?status query parameters.
func (h *Handlers) HandleDecisionConflicts(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	decisionID, err := parsePathUUID(r, "id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid decision ID")
		return
	}

	limit := queryLimit(r, 50)
	if limit > 200 {
		limit = 200
	}
	offset := queryOffset(r)

	filters := storage.ConflictFilters{DecisionID: &decisionID}
	if st := r.URL.Query().Get("status"); st != "" {
		filters.Status = &st
	}

	total, err := h.db.CountConflicts(r.Context(), orgID, filters)
	if err != nil {
		h.writeInternalError(w, r, "failed to count decision conflicts", err)
		return
	}

	conflicts, err := h.db.ListConflicts(r.Context(), orgID, filters, limit, offset)
	if err != nil {
		h.writeInternalError(w, r, "failed to list decision conflicts", err)
		return
	}

	preFilterCount := len(conflicts)
	conflicts, err = filterConflictsByAccess(r.Context(), h.db, claims, conflicts, h.grantCache)
	if err != nil {
		h.writeInternalError(w, r, "authorization check failed", err)
		return
	}

	ptotal, hasMore := computePagination(len(conflicts), preFilterCount, limit, offset, total)
	writeListJSON(w, r, conflicts, ptotal, hasMore, limit, offset)
}

// executeCascadeResolution auto-resolves related conflicts in the same group
// whose outcome embeddings align with the winning decision. Called after both
// manual resolution (PATCH) and adjudication (POST .../adjudicate) to propagate
// the winner across the conflict group. No-op when the conflict has no group.
func (h *Handlers) executeCascadeResolution(r *http.Request, orgID uuid.UUID, conflict model.DecisionConflict, winningDecisionID uuid.UUID) {
	if conflict.GroupID == nil {
		return
	}
	cascadeAudit := h.buildAuditEntry(r, orgID,
		"conflict_cascade_resolved", "conflict", conflict.ID.String(),
		nil, nil,
		map[string]any{
			"trigger_conflict_id": conflict.ID.String(),
			"winning_decision_id": winningDecisionID.String(),
		},
	)
	cascaded, cascadeErr := h.db.CascadeResolveByOutcome(
		r.Context(), orgID, *conflict.GroupID, winningDecisionID, conflict.ID,
		cascadeSimilarityThreshold, cascadeAudit,
	)
	if cascadeErr != nil {
		h.logger.Warn("resolution cascade failed", "conflict_id", conflict.ID, "error", cascadeErr)
	} else if cascaded > 0 {
		h.logger.Info("resolution cascade resolved conflicts",
			"trigger_conflict_id", conflict.ID,
			"group_id", conflict.GroupID,
			"cascade_resolved", cascaded,
		)
		if h.resolutionRecorder != nil {
			h.resolutionRecorder.RecordResolution(r.Context(), "resolved", string(conflict.ConflictKind), cascaded)
		}
	}
}

// parseConflictFilters extracts conflict filter parameters from the request query string.
// Returns an error if conflict_kind is present but not a recognized value.
func parseConflictFilters(r *http.Request) (storage.ConflictFilters, error) {
	filters := storage.ConflictFilters{}
	if dt := r.URL.Query().Get("decision_type"); dt != "" {
		filters.DecisionType = &dt
	}
	if aid := r.URL.Query().Get("agent_id"); aid != "" {
		filters.AgentID = &aid
	}
	if ck := r.URL.Query().Get("conflict_kind"); ck != "" {
		if !model.ValidConflictKind(ck) {
			return filters, errInvalidConflictKind(ck)
		}
		filters.ConflictKind = &ck
	}
	if sev := r.URL.Query().Get("severity"); sev != "" {
		filters.Severity = &sev
	}
	if cat := r.URL.Query().Get("category"); cat != "" {
		filters.Category = &cat
	}
	if st := r.URL.Query().Get("status"); st != "" {
		filters.Status = &st
	}
	if proj := r.URL.Query().Get("project"); proj != "" {
		filters.Project = &proj
	}
	return filters, nil
}

// parseConflictGroupFilters extracts conflict group filter parameters from the
// request query string.
func parseConflictGroupFilters(r *http.Request) (storage.ConflictGroupFilters, error) {
	filters := storage.ConflictGroupFilters{}
	if dt := r.URL.Query().Get("decision_type"); dt != "" {
		filters.DecisionType = &dt
	}
	if aid := r.URL.Query().Get("agent_id"); aid != "" {
		filters.AgentID = &aid
	}
	if ck := r.URL.Query().Get("conflict_kind"); ck != "" {
		if !model.ValidConflictKind(ck) {
			return filters, errInvalidConflictKind(ck)
		}
		filters.ConflictKind = &ck
	}
	if st := r.URL.Query().Get("status"); st != "" {
		filters.Status = &st
	}
	if proj := r.URL.Query().Get("project"); proj != "" {
		filters.Project = &proj
	}
	if sev := r.URL.Query().Get("severity"); sev != "" {
		filters.Severity = &sev
	}
	if cat := r.URL.Query().Get("category"); cat != "" {
		filters.Category = &cat
	}
	detectedSince, err := queryTime(r, "detected_since")
	if err != nil {
		return filters, err
	}
	if detectedSince != nil {
		filters.DetectedSince = detectedSince
	}
	return filters, nil
}

// inheritConflictProject returns the project a reconciliation decision should
// inherit from the two conflicting sides: returns the shared project when both
// sides match, or the non-empty side when only one side carries a project.
// Returns "" when neither side has a project or the two sides belong to
// different projects.
func inheritConflictProject(projectA, projectB *string) string {
	var a, b string
	if projectA != nil {
		a = *projectA
	}
	if projectB != nil {
		b = *projectB
	}
	switch {
	case a != "" && b != "":
		if a == b {
			return a
		}
		return ""
	case a != "":
		return a
	case b != "":
		return b
	default:
		return ""
	}
}

// filterAgentPairStatsByAccess filters conflict analytics agent-pair breakdowns
// to pairs where the caller has access to both agents.
func filterAgentPairStatsByAccess(pairs []model.AgentPairConflictStats, granted map[string]bool) []model.AgentPairConflictStats {
	filtered := make([]model.AgentPairConflictStats, 0, len(pairs))
	for _, p := range pairs {
		if granted[p.AgentA] && granted[p.AgentB] {
			filtered = append(filtered, p)
		}
	}
	return filtered
}

// invalidConflictKindMsg builds a user-facing message listing valid conflict_kind values.
func errInvalidConflictKind(got string) error {
	return errors.New("invalid conflict_kind " + got + "; valid values are cross_agent, self_contradiction")
}

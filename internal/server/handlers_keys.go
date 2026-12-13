package server

import (
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// canManageAgentKeys reports whether caller is allowed to create, rotate, or
// revoke API keys for target. Callers may always manage their own keys, and
// platform_admin may manage any agent's keys; otherwise the caller must
// strictly outrank target (preventing an admin from minting, rotating, or
// revoking keys for an org_owner, platform_admin, or peer admin).
func canManageAgentKeys(caller *auth.Claims, target model.Agent) bool {
	if caller == nil {
		return false
	}
	if caller.AgentID == target.AgentID {
		return true
	}
	if caller.Role == model.RolePlatformAdmin {
		return true
	}
	return model.RoleRank(caller.Role) > model.RoleRank(target.Role)
}

// HandleCreateKey handles POST /v1/keys (admin-only).
// Mints a new API key for the specified agent and returns the raw key
// exactly once. After this response, only the prefix is available.
func (h *Handlers) HandleCreateKey(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	var req model.CreateKeyRequest
	if err := decodeJSON(w, r, &req, h.maxRequestBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}

	if req.AgentID == "" {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "agent_id is required")
		return
	}
	if err := model.ValidateAgentID(req.AgentID); err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
		return
	}
	if err := model.ValidateKeyLabel(req.Label); err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
		return
	}

	// Verify the target agent exists in this org and caller outranks it.
	target, err := h.db.GetAgentByAgentID(r.Context(), orgID, req.AgentID)
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "agent not found")
			return
		}
		h.writeInternalError(w, r, "failed to verify agent", err)
		return
	}
	if !canManageAgentKeys(claims, target) {
		writeError(w, r, http.StatusForbidden, model.ErrCodeForbidden,
			"cannot create api key for agent with role equal to or higher than your own")
		return
	}

	var expiresAt *time.Time
	if req.ExpiresAt != nil {
		t, err := time.Parse(time.RFC3339, *req.ExpiresAt)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid expires_at format (expected RFC3339)")
			return
		}
		if t.Before(time.Now()) {
			writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "expires_at must be in the future")
			return
		}
		expiresAt = &t
	}

	rawKey, prefix, err := model.GenerateRawKey()
	if err != nil {
		h.writeInternalError(w, r, "failed to generate api key", err)
		return
	}

	hash, err := auth.HashAPIKey(rawKey)
	if err != nil {
		h.writeInternalError(w, r, "failed to hash api key", err)
		return
	}

	apiKey := model.APIKey{
		Prefix:    prefix,
		KeyHash:   hash,
		AgentID:   req.AgentID,
		OrgID:     orgID,
		Label:     req.Label,
		CreatedBy: claims.AgentID,
		ExpiresAt: expiresAt,
	}

	audit := h.buildAuditEntry(r, orgID, "create_api_key", "api_key", "", nil, nil, nil)
	created, err := h.db.CreateAPIKeyWithAudit(r.Context(), apiKey, audit)
	if err != nil {
		h.writeInternalError(w, r, "failed to create api key", err)
		return
	}

	writeJSON(w, r, http.StatusCreated, model.APIKeyWithRawKey{
		APIKey: created,
		RawKey: rawKey,
	})
}

// HandleListKeys handles GET /v1/keys (admin-only).
// Returns all keys for the org. Key hashes are never exposed.
func (h *Handlers) HandleListKeys(w http.ResponseWriter, r *http.Request) {
	orgID := OrgIDFromContext(r.Context())
	limit := queryLimit(r, 50)
	offset := queryOffset(r)

	keys, total, err := h.db.ListAPIKeys(r.Context(), orgID, limit, offset)
	if err != nil {
		h.writeInternalError(w, r, "failed to list api keys", err)
		return
	}

	ptotal := total
	writeListJSON(w, r, keys, &ptotal, offset+len(keys) < total, limit, offset)
}

// HandleRevokeKey handles DELETE /v1/keys/{id} (admin-only).
// Revokes a key by setting revoked_at. The key immediately stops working.
func (h *Handlers) HandleRevokeKey(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	keyID, err := parsePathUUID(r, "id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid key id")
		return
	}

	// Fetch the key and target agent to enforce role hierarchy before revoking.
	existingKey, err := h.db.GetAPIKeyByID(r.Context(), orgID, keyID)
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "api key not found")
			return
		}
		h.writeInternalError(w, r, "failed to get api key", err)
		return
	}
	target, err := h.db.GetAgentByAgentID(r.Context(), orgID, existingKey.AgentID)
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "agent not found")
			return
		}
		h.writeInternalError(w, r, "failed to verify agent", err)
		return
	}
	if !canManageAgentKeys(claims, target) {
		writeError(w, r, http.StatusForbidden, model.ErrCodeForbidden,
			"cannot revoke api key for agent with role equal to or higher than your own")
		return
	}

	audit := h.buildAuditEntry(r, orgID, "revoke_api_key", "api_key", keyID.String(), nil, nil, nil)
	if err := h.db.RevokeAPIKeyWithAudit(r.Context(), orgID, keyID, audit); err != nil {
		if errors.Is(err, storage.ErrAlreadyRevoked) {
			writeError(w, r, http.StatusConflict, model.ErrCodeConflict, "api key is already revoked")
			return
		}
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "api key not found")
			return
		}
		h.writeInternalError(w, r, "failed to revoke api key", err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// HandleRotateKey handles POST /v1/keys/{id}/rotate (admin-only).
// Atomically revokes the old key and creates a new one with the same
// agent_id and label. Returns the new raw key exactly once.
func (h *Handlers) HandleRotateKey(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	oldKeyID, err := parsePathUUID(r, "id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid key id")
		return
	}

	// Fetch the old key to inherit agent_id and label.
	oldKey, err := h.db.GetAPIKeyByID(r.Context(), orgID, oldKeyID)
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "api key not found")
			return
		}
		h.writeInternalError(w, r, "failed to get api key", err)
		return
	}
	// Enforce role hierarchy against the key's owning agent before revealing
	// key state or rotating.
	target, err := h.db.GetAgentByAgentID(r.Context(), orgID, oldKey.AgentID)
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "agent not found")
			return
		}
		h.writeInternalError(w, r, "failed to verify agent", err)
		return
	}
	if !canManageAgentKeys(claims, target) {
		writeError(w, r, http.StatusForbidden, model.ErrCodeForbidden,
			"cannot rotate api key for agent with role equal to or higher than your own")
		return
	}

	if oldKey.RevokedAt != nil {
		writeError(w, r, http.StatusConflict, model.ErrCodeConflict, "key is already revoked")
		return
	}

	rawKey, prefix, err := model.GenerateRawKey()
	if err != nil {
		h.writeInternalError(w, r, "failed to generate api key", err)
		return
	}

	hash, err := auth.HashAPIKey(rawKey)
	if err != nil {
		h.writeInternalError(w, r, "failed to hash api key", err)
		return
	}

	newKey := model.APIKey{
		Prefix:    prefix,
		KeyHash:   hash,
		AgentID:   oldKey.AgentID,
		OrgID:     orgID,
		Label:     oldKey.Label,
		CreatedBy: claims.AgentID,
		ExpiresAt: oldKey.ExpiresAt, // Inherit expiration.
	}

	audit := h.buildAuditEntry(r, orgID, "rotate_api_key", "api_key", oldKeyID.String(), nil, nil, nil)
	created, err := h.db.RotateAPIKeyWithAudit(r.Context(), orgID, oldKeyID, newKey, audit)
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "api key not found or already revoked")
			return
		}
		h.writeInternalError(w, r, "failed to rotate api key", err)
		return
	}

	writeJSON(w, r, http.StatusOK, model.RotateKeyResponse{
		NewKey: model.APIKeyWithRawKey{
			APIKey: created,
			RawKey: rawKey,
		},
		RevokedKeyID: oldKeyID,
	})
}

// HandleGetUsage handles GET /v1/usage (admin-only).
// Returns decision counts grouped by API key for billing/metering.
// Accepts ?period=YYYY-MM query parameter (defaults to current month).
func (h *Handlers) HandleGetUsage(w http.ResponseWriter, r *http.Request) {
	orgID := OrgIDFromContext(r.Context())

	// Parse period (YYYY-MM format).
	periodStr := r.URL.Query().Get("period")
	var from, to time.Time
	if periodStr == "" {
		now := time.Now().UTC()
		from = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		to = from.AddDate(0, 1, 0)
		periodStr = from.Format("2006-01")
	} else {
		parsed, err := time.Parse("2006-01", periodStr)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid period format (expected YYYY-MM)")
			return
		}
		from = parsed
		to = from.AddDate(0, 1, 0)
	}

	byKey, total, err := h.db.CountDecisionsByAPIKey(r.Context(), orgID, from, to)
	if err != nil {
		h.writeInternalError(w, r, "failed to get usage", err)
		return
	}

	// Enrich with key metadata using a single batch query to avoid N+1 round-trips.

	// Collect managed key IDs (skip uuid.Nil = legacy / unattributed).
	var keyIDs []uuid.UUID
	for keyID := range byKey {
		if keyID != uuid.Nil {
			keyIDs = append(keyIDs, keyID)
		}
	}

	// Batch-fetch key metadata in one round-trip.
	keysByID := make(map[uuid.UUID]model.APIKey, len(keyIDs))
	if len(keyIDs) > 0 {
		fetchedKeys, fetchErr := h.db.GetAPIKeysByIDs(r.Context(), orgID, keyIDs)
		if fetchErr == nil {
			for _, k := range fetchedKeys {
				keysByID[k.ID] = k
			}
		}
	}

	var keyUsages []model.UsageByKey
	for keyID, count := range byKey {
		if keyID == uuid.Nil {
			keyUsages = append(keyUsages, model.UsageByKey{
				KeyID:   nil,
				Prefix:  "",
				Label:   "(legacy)",
				AgentID: "",
				Count:   count,
			})
			continue
		}
		kid := keyID
		if k, ok := keysByID[keyID]; ok {
			keyUsages = append(keyUsages, model.UsageByKey{
				KeyID:   &kid,
				Prefix:  k.Prefix,
				Label:   k.Label,
				AgentID: k.AgentID,
				Count:   count,
			})
		} else {
			// Key was deleted — show ID only. Best-effort.
			keyUsages = append(keyUsages, model.UsageByKey{
				KeyID: &kid,
				Count: count,
			})
		}
	}

	// Aggregate by agent_id.
	agentCounts := make(map[string]int)
	for _, ku := range keyUsages {
		if ku.AgentID != "" {
			agentCounts[ku.AgentID] += ku.Count
		}
	}
	var byAgent []model.UsageByAgent
	for aid, cnt := range agentCounts {
		byAgent = append(byAgent, model.UsageByAgent{AgentID: aid, Decisions: cnt})
	}

	writeJSON(w, r, http.StatusOK, model.GetUsageResponse{
		OrgID:          orgID,
		Period:         periodStr,
		TotalDecisions: total,
		ByKey:          keyUsages,
		ByAgent:        byAgent,
	})
}

package server

import (
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// HandleCreateAgent handles POST /v1/agents (admin-only).
// The api_key field is optional: if omitted, a managed-format key is generated
// server-side and returned once in the response. If provided, the caller-supplied
// key is stored. Either way, the credential lives in api_keys (not agents.api_key_hash).
func (h *Handlers) HandleCreateAgent(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	var req model.CreateAgentRequest
	if err := decodeJSON(w, r, &req, h.maxRequestBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}

	if req.AgentID == "" || req.Name == "" {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "agent_id and name are required")
		return
	}
	if err := model.ValidateAgentID(req.AgentID); err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
		return
	}
	if model.IsReservedAgentID(req.AgentID) {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
			"agent_id \""+req.AgentID+"\" is reserved and cannot be used")
		return
	}

	if req.Role == "" {
		req.Role = model.RoleAgent
	}

	// Validate role is known and caller outranks the requested role.
	if model.RoleRank(req.Role) == 0 {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
			"invalid role: must be one of platform_admin, org_owner, admin, agent, reader")
		return
	}
	if model.RoleRank(claims.Role) <= model.RoleRank(req.Role) {
		writeError(w, r, http.StatusForbidden, model.ErrCodeForbidden,
			"cannot create agent with role equal to or higher than your own")
		return
	}

	// Validate tags if provided.
	for _, tag := range req.Tags {
		if err := model.ValidateTag(tag); err != nil {
			writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
			return
		}
	}

	// Determine the raw key value and whether to expose it in the response.
	// Server-generates a managed-format key when none is supplied by the caller.
	rawKey := req.APIKey
	showRawKey := false
	var prefix string
	if rawKey == "" {
		var genErr error
		rawKey, prefix, genErr = model.GenerateRawKey()
		if genErr != nil {
			h.writeInternalError(w, r, "failed to generate api key", genErr)
			return
		}
		showRawKey = true
	} else {
		// Best-effort prefix extraction for managed-format keys.
		if p, _, err := model.ParseRawKey(rawKey); err == nil {
			prefix = p
		}
	}

	hash, err := auth.HashAPIKey(rawKey)
	if err != nil {
		h.writeInternalError(w, r, "failed to hash api key", err)
		return
	}

	agentAudit := h.buildAuditEntry(r, orgID, "create_agent", "agent", "", nil, nil, nil)
	keyAudit := h.buildAuditEntry(r, orgID, "create_api_key", "api_key", "", nil, nil, nil)

	agent, apiKey, err := h.db.CreateAgentAndKeyTx(r.Context(),
		model.Agent{
			AgentID:  req.AgentID,
			OrgID:    orgID,
			Name:     req.Name,
			Role:     req.Role,
			Tags:     req.Tags,
			Metadata: req.Metadata,
		},
		model.APIKey{
			Prefix:    prefix,
			KeyHash:   hash,
			AgentID:   req.AgentID,
			OrgID:     orgID,
			Label:     "default",
			CreatedBy: claims.AgentID,
		},
		agentAudit,
		keyAudit,
	)
	if err != nil {
		if isDuplicateKeyError(err) {
			writeError(w, r, http.StatusConflict, model.ErrCodeConflict, "agent_id already exists")
			return
		}
		h.writeInternalError(w, r, "failed to create agent", err)
		return
	}

	resp := model.CreateAgentResponse{
		Agent: agent,
		APIKey: model.CreateAgentAPIKeyInfo{
			ID:     apiKey.ID,
			Prefix: apiKey.Prefix,
		},
	}
	if showRawKey {
		resp.RawKey = rawKey
	}
	writeJSON(w, r, http.StatusCreated, resp)
}

// HandleListAgents handles GET /v1/agents (admin-only).
// Supports ?include=stats to enrich each agent with decision_count and last_decision_at.
func (h *Handlers) HandleListAgents(w http.ResponseWriter, r *http.Request) {
	orgID := OrgIDFromContext(r.Context())
	limit := queryLimit(r, 200)
	offset := queryOffset(r)

	agents, err := h.db.ListAgents(r.Context(), orgID, limit, offset)
	if err != nil {
		h.writeInternalError(w, r, "failed to list agents", err)
		return
	}
	total, err := h.db.CountAgents(r.Context(), orgID)
	if err != nil {
		h.writeInternalError(w, r, "failed to count agents", err)
		return
	}

	ptotal := total
	hasMore := offset+len(agents) < total

	if r.URL.Query().Get("include") == "stats" {
		statsMap, err := h.db.GetAgentListStats(r.Context(), orgID)
		if err != nil {
			h.writeInternalError(w, r, "failed to get agent stats", err)
			return
		}
		type agentWithStats struct {
			model.Agent
			DecisionCount  int        `json:"decision_count"`
			LastDecisionAt *time.Time `json:"last_decision_at,omitempty"`
		}
		enriched := make([]agentWithStats, len(agents))
		for i, a := range agents {
			enriched[i] = agentWithStats{Agent: a}
			if s, ok := statsMap[a.AgentID]; ok {
				enriched[i].DecisionCount = s.DecisionCount
				enriched[i].LastDecisionAt = s.LastDecisionAt
			}
		}
		writeListJSON(w, r, enriched, &ptotal, hasMore, limit, offset)
	} else {
		writeListJSON(w, r, agents, &ptotal, hasMore, limit, offset)
	}
}

// validGrantResourceTypes defines the allowed values for grant resource_type.
var validGrantResourceTypes = map[string]bool{
	string(model.ResourceAgentTraces): true,
}

// validGrantPermissions defines the allowed values for grant permission.
var validGrantPermissions = map[string]bool{
	string(model.PermissionRead): true,
}

// HandleCreateGrant handles POST /v1/grants.
func (h *Handlers) HandleCreateGrant(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	var req model.CreateGrantRequest
	if err := decodeJSON(w, r, &req, h.maxRequestBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}

	// Validate resource_type and permission against known constants.
	if !validGrantResourceTypes[req.ResourceType] {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid resource_type")
		return
	}
	if !validGrantPermissions[req.Permission] {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid permission")
		return
	}

	// Get grantor agent.
	grantor, err := h.db.GetAgentByAgentID(r.Context(), orgID, claims.AgentID)
	if err != nil {
		h.writeInternalError(w, r, "failed to get grantor", err)
		return
	}

	// Only admins and the owner of the resource can grant access.
	// Non-admin agents can only create grants for agent_traces on their own traces.
	if !model.RoleAtLeast(claims.Role, model.RoleAdmin) {
		if req.ResourceType != string(model.ResourceAgentTraces) {
			writeError(w, r, http.StatusForbidden, model.ErrCodeForbidden, "agents can only grant access to their own traces")
			return
		}
		if req.ResourceID == nil || *req.ResourceID != claims.AgentID {
			writeError(w, r, http.StatusForbidden, model.ErrCodeForbidden, "can only grant access to your own traces")
			return
		}
	}

	// Get grantee agent.
	grantee, err := h.db.GetAgentByAgentID(r.Context(), orgID, req.GranteeAgentID)
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "grantee agent not found")
			return
		}
		h.writeInternalError(w, r, "failed to get grantee agent", err)
		return
	}

	var expiresAt *time.Time
	if req.ExpiresAt != nil {
		t, err := time.Parse(time.RFC3339, *req.ExpiresAt)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid expires_at format")
			return
		}
		expiresAt = &t
	}

	audit := h.buildAuditEntry(r, orgID, "create_grant", "access_grant", "", nil, nil, nil)
	grant, err := h.db.CreateGrantWithAudit(r.Context(), model.AccessGrant{
		OrgID:        orgID,
		GrantorID:    grantor.ID,
		GranteeID:    grantee.ID,
		ResourceType: req.ResourceType,
		ResourceID:   req.ResourceID,
		Permission:   req.Permission,
		ExpiresAt:    expiresAt,
	}, audit)
	if err != nil {
		if isDuplicateKeyError(err) {
			writeError(w, r, http.StatusConflict, model.ErrCodeConflict, "grant already exists")
			return
		}
		h.writeInternalError(w, r, "failed to create grant", err)
		return
	}

	// Invalidate the grantee's cached access set so the new grant takes effect immediately.
	if h.grantCache != nil {
		h.grantCache.Invalidate(orgID.String() + ":" + grantee.ID.String())
	}

	writeJSON(w, r, http.StatusCreated, grant)
}

// HandleDeleteGrant handles DELETE /v1/grants/{grant_id}.
func (h *Handlers) HandleDeleteGrant(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	grantID, err := parsePathUUID(r, "grant_id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid grant_id")
		return
	}

	// Verify the grant exists and belongs to the caller's org.
	grant, err := h.db.GetGrant(r.Context(), orgID, grantID)
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "grant not found")
			return
		}
		h.writeInternalError(w, r, "failed to get grant", err)
		return
	}

	// Only admins or the grantor can delete a grant.
	if !model.RoleAtLeast(claims.Role, model.RoleAdmin) {
		grantor, err := h.db.GetAgentByAgentID(r.Context(), orgID, claims.AgentID)
		if err != nil || grant.GrantorID != grantor.ID {
			writeError(w, r, http.StatusForbidden, model.ErrCodeForbidden, "can only delete your own grants")
			return
		}
	}

	audit := h.buildAuditEntry(r, orgID, "delete_grant", "access_grant", grant.ID.String(), grant, nil, nil)
	if err := h.db.DeleteGrantWithAudit(r.Context(), orgID, grantID, audit); err != nil {
		h.writeInternalError(w, r, "failed to delete grant", err)
		return
	}

	// Invalidate the grantee's cached access set so the revocation takes effect immediately.
	if h.grantCache != nil {
		h.grantCache.Invalidate(orgID.String() + ":" + grant.GranteeID.String())
	}

	w.WriteHeader(http.StatusNoContent)
}

// HandleListGrants handles GET /v1/grants (admin-only).
func (h *Handlers) HandleListGrants(w http.ResponseWriter, r *http.Request) {
	orgID := OrgIDFromContext(r.Context())
	limit := queryLimit(r, 50)
	offset := queryOffset(r)

	grants, total, err := h.db.ListGrants(r.Context(), orgID, limit, offset)
	if err != nil {
		h.writeInternalError(w, r, "failed to list grants", err)
		return
	}

	ptotal := total
	writeListJSON(w, r, grants, &ptotal, offset+len(grants) < total, limit, offset)
}

// HandleGetAgent handles GET /v1/agents/{agent_id} (admin-only).
func (h *Handlers) HandleGetAgent(w http.ResponseWriter, r *http.Request) {
	orgID := OrgIDFromContext(r.Context())
	agentID := r.PathValue("agent_id")
	if err := model.ValidateAgentID(agentID); err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
		return
	}

	agent, err := h.db.GetAgentByAgentID(r.Context(), orgID, agentID)
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "agent not found")
			return
		}
		h.writeInternalError(w, r, "failed to get agent", err)
		return
	}

	writeJSON(w, r, http.StatusOK, agent)
}

// HandleUpdateAgent handles PATCH /v1/agents/{agent_id} (admin-only).
// Performs a partial update of agent name and/or metadata (merge patch for metadata).
func (h *Handlers) HandleUpdateAgent(w http.ResponseWriter, r *http.Request) {
	orgID := OrgIDFromContext(r.Context())
	agentID := r.PathValue("agent_id")
	if err := model.ValidateAgentID(agentID); err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
		return
	}

	var req model.UpdateAgentRequest
	if err := decodeJSON(w, r, &req, h.maxRequestBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}

	if req.Name == nil && req.Metadata == nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "at least one of name or metadata is required")
		return
	}

	if req.Name != nil && *req.Name == "" {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "name must not be empty")
		return
	}

	beforeAgent, err := h.db.GetAgentByAgentID(r.Context(), orgID, agentID)
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "agent not found")
			return
		}
		h.writeInternalError(w, r, "failed to get existing agent", err)
		return
	}

	audit := h.buildAuditEntry(r, orgID, "update_agent", "agent", agentID, beforeAgent, nil, nil)
	agent, err := h.db.UpdateAgentWithAudit(r.Context(), orgID, agentID, req.Name, req.Metadata, audit)
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "agent not found")
			return
		}
		h.writeInternalError(w, r, "failed to update agent", err)
		return
	}

	writeJSON(w, r, http.StatusOK, agent)
}

// HandleAgentStats handles GET /v1/agents/{agent_id}/stats (admin-only).
// Returns aggregate decision statistics for a specific agent.
func (h *Handlers) HandleAgentStats(w http.ResponseWriter, r *http.Request) {
	orgID := OrgIDFromContext(r.Context())
	agentID := r.PathValue("agent_id")
	if err := model.ValidateAgentID(agentID); err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
		return
	}

	// Verify the agent exists.
	if _, err := h.db.GetAgentByAgentID(r.Context(), orgID, agentID); err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "agent not found")
			return
		}
		h.writeInternalError(w, r, "failed to get agent", err)
		return
	}

	stats, err := h.db.GetAgentStats(r.Context(), orgID, agentID)
	if err != nil {
		h.writeInternalError(w, r, "failed to get agent stats", err)
		return
	}

	writeJSON(w, r, http.StatusOK, model.AgentStatsResponse{
		AgentID: agentID,
		Stats:   stats,
	})
}

// HandleDeleteAgent handles DELETE /v1/agents/{agent_id} (admin-only).
// Deletes all data associated with the agent (GDPR right to erasure).
func (h *Handlers) HandleDeleteAgent(w http.ResponseWriter, r *http.Request) {
	if !h.enableDestructiveDelete {
		writeError(w, r, http.StatusForbidden, model.ErrCodeForbidden,
			"destructive delete is disabled; set AKASHI_ENABLE_DESTRUCTIVE_DELETE=true to enable")
		return
	}

	orgID := OrgIDFromContext(r.Context())
	agentID := r.PathValue("agent_id")
	if err := model.ValidateAgentID(agentID); err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
		return
	}

	// Protect the seed admin (agent_id="admin") created during server startup.
	// Other admin-role agents are deletable by org_owner+ callers.
	if agentID == "admin" {
		writeError(w, r, http.StatusForbidden, model.ErrCodeForbidden, "cannot delete the admin agent")
		return
	}

	claims := ClaimsFromContext(r.Context())

	// Fetch target agent and enforce role hierarchy: a caller cannot delete an
	// agent whose role rank is equal to or higher than their own.
	target, err := h.db.GetAgentByAgentID(r.Context(), orgID, agentID)
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "agent not found")
			return
		}
		h.writeInternalError(w, r, "failed to get agent", err)
		return
	}
	if model.RoleRank(claims.Role) <= model.RoleRank(target.Role) {
		writeError(w, r, http.StatusForbidden, model.ErrCodeForbidden,
			"cannot delete agent with role equal to or higher than your own")
		return
	}

	// Block deletion if an active legal hold covers this agent's decisions.
	holdActive, err := h.db.ActiveHoldsExistForAgent(r.Context(), orgID, agentID)
	if err != nil {
		h.writeInternalError(w, r, "failed to check legal holds", err)
		return
	}
	if holdActive {
		writeError(w, r, http.StatusConflict, model.ErrCodeConflict,
			"agent data is covered by an active legal hold and cannot be deleted")
		return
	}

	initiatedBy := claims.ActorID()

	audit := h.buildAuditEntry(r, orgID, "delete_agent", "agent", agentID,
		map[string]any{"agent_id": agentID}, nil, nil)
	result, err := h.db.DeleteAgentData(r.Context(), orgID, agentID, &audit)
	if err != nil {
		if errors.Is(err, storage.ErrAgentNotFound) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "agent not found")
			return
		}
		h.writeInternalError(w, r, "failed to delete agent data", err)
		return
	}

	// Invalidate all cached grant sets in this org because grants referencing
	// the deleted agent may have been cached for other callers.
	if h.grantCache != nil {
		h.grantCache.InvalidateOrg(orgID.String())
	}

	// Record the GDPR erasure in the operation-level deletion log.
	logID, lerr := h.db.StartDeletionLog(r.Context(), orgID, "gdpr", initiatedBy,
		map[string]any{"agent_id": agentID})
	if lerr == nil {
		countMap := map[string]any{
			"decisions":    result.Decisions,
			"alternatives": result.Alternatives,
			"evidence":     result.Evidence,
			"claims":       result.Claims,
			"events":       result.Events,
		}
		_ = h.db.CompleteDeletionLog(r.Context(), orgID, logID, countMap)
	}

	writeJSON(w, r, http.StatusOK, model.DeleteAgentResponse{
		AgentID: agentID,
		Deleted: result,
	})
}

// HandleUpdateAgentTags handles PATCH /v1/agents/{agent_id}/tags (admin-only).
func (h *Handlers) HandleUpdateAgentTags(w http.ResponseWriter, r *http.Request) {
	orgID := OrgIDFromContext(r.Context())
	agentID := r.PathValue("agent_id")
	if err := model.ValidateAgentID(agentID); err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
		return
	}

	var req model.UpdateAgentTagsRequest
	if err := decodeJSON(w, r, &req, h.maxRequestBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}

	if req.Tags == nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "tags field is required")
		return
	}

	for _, tag := range req.Tags {
		if err := model.ValidateTag(tag); err != nil {
			writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
			return
		}
	}

	// Deduplicate tags while preserving order.
	seen := make(map[string]struct{}, len(req.Tags))
	deduped := make([]string, 0, len(req.Tags))
	for _, tag := range req.Tags {
		if _, ok := seen[tag]; !ok {
			seen[tag] = struct{}{}
			deduped = append(deduped, tag)
		}
	}

	beforeAgent, err := h.db.GetAgentByAgentID(r.Context(), orgID, agentID)
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "agent not found")
			return
		}
		h.writeInternalError(w, r, "failed to get existing agent", err)
		return
	}

	audit := h.buildAuditEntry(r, orgID, "update_agent_tags", "agent", agentID,
		map[string]any{"tags": beforeAgent.Tags}, nil, nil)
	agent, err := h.db.UpdateAgentTagsWithAudit(r.Context(), orgID, agentID, deduped, audit)
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "agent not found")
			return
		}
		h.writeInternalError(w, r, "failed to update agent tags", err)
		return
	}

	// Tag changes affect tag-based grants across the org; flush the org's cache.
	if h.grantCache != nil {
		h.grantCache.InvalidateOrg(orgID.String())
	}

	writeJSON(w, r, http.StatusOK, agent)
}

// isDuplicateKeyError checks if a Postgres error is a unique_violation (23505).
func isDuplicateKeyError(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// isForeignKeyViolation checks if a Postgres error is a foreign_key_violation (23503).
func isForeignKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503"
}

// isNotFoundError checks if the error indicates a missing resource.
// Uses sentinel error matching instead of fragile string comparison.
func isNotFoundError(err error) bool {
	return errors.Is(err, storage.ErrNotFound) || errors.Is(err, pgx.ErrNoRows)
}

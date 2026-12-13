package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/authz"
	"github.com/ashita-ai/akashi/internal/compact"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/service/quality"
	"github.com/ashita-ai/akashi/internal/storage"
)

// HandleTrace handles POST /v1/trace (convenience endpoint).
func (h *Handlers) HandleTrace(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	var req model.TraceRequest
	if err := decodeJSON(w, r, &req, h.maxRequestBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}

	if err := model.ValidateAgentID(req.AgentID); err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
		return
	}
	if req.Decision.DecisionType == "" {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "decision.decision_type is required")
		return
	}
	if req.Decision.Outcome == "" {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "decision.outcome is required")
		return
	}
	if !req.Decision.ConfidencePresent() {
		// Reject explicitly rather than fall through to a silent default —
		// see ashita-ai/akashi#713. A missing field was previously stored as
		// 0.0, indistinguishable from a caller's deliberate 0.0 choice.
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
			"decision.confidence is required (must be a number between 0 and 1)")
		return
	}
	if req.Decision.Confidence < 0 || req.Decision.Confidence > 1 {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "decision.confidence must be between 0 and 1")
		return
	}
	if err := model.ValidateTraceDecision(req.Decision); err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
		return
	}
	if err := model.ValidateMetadataSize("metadata", req.Metadata); err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
		return
	}
	if err := model.ValidateMetadataSize("context", req.Context); err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
		return
	}
	if req.PrecedentReason != nil && len(*req.PrecedentReason) > model.MaxPrecedentReasonLen {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
			fmt.Sprintf("precedent_reason exceeds maximum length of %d bytes", model.MaxPrecedentReasonLen))
		return
	}
	if req.PrecedentReason != nil && req.PrecedentRef == nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
			"precedent_reason requires precedent_ref to be set")
		return
	}
	if req.SupersedesID != nil && *req.SupersedesID == uuid.Nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
			"supersedes_id must be a valid non-nil UUID")
		return
	}
	if req.SupersedesID != nil && req.PrecedentRef != nil && *req.SupersedesID == *req.PrecedentRef {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
			"supersedes_id and precedent_ref cannot reference the same decision")
		return
	}

	if !model.RoleAtLeast(claims.Role, model.RoleAdmin) && req.AgentID != claims.AgentID {
		writeError(w, r, http.StatusForbidden, model.ErrCodeForbidden, "can only trace for your own agent_id")
		return
	}

	// Verify the agent exists within the caller's org, auto-registering if the
	// caller is admin+ and the agent is new (reduces friction for first-time traces).
	// The returned agent is reused below for operator enrichment, avoiding a second DB fetch.
	autoRegAudit := h.buildAuditEntry(r, orgID, "", "agent", req.AgentID, nil, nil, nil)
	resolvedAgent, err := h.decisionSvc.ResolveOrCreateAgent(r.Context(), orgID, req.AgentID, claims.Role, &autoRegAudit)
	if err != nil {
		if errors.Is(err, decisions.ErrAgentNotFound) {
			writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
			return
		}
		h.writeInternalError(w, r, "failed to resolve agent", err)
		return
	}

	// Session from header.
	var sessionID *uuid.UUID
	sessionHeader := ""
	if sh := r.Header.Get("X-Akashi-Session"); sh != "" {
		sessionHeader = sh
		if sid, parseErr := uuid.Parse(sh); parseErr == nil {
			sessionID = &sid
		}
	}

	// Check idempotency BEFORE building agent context so duplicate/replayed
	// writes skip redundant DB lookups and no background goroutine can race
	// with request teardown on early return.
	idemPayload := struct {
		Request       model.TraceRequest `json:"request"`
		SessionHeader string             `json:"session_header,omitempty"`
		UserAgent     string             `json:"user_agent,omitempty"`
	}{
		Request:       req,
		SessionHeader: sessionHeader,
		UserAgent:     r.Header.Get("User-Agent"),
	}
	idem, proceed := h.beginIdempotentWrite(w, r, orgID, req.AgentID, "POST:/v1/trace", idemPayload)
	if !proceed {
		return
	}

	agentContext, projectErr := h.buildTraceAgentContext(r, orgID, claims, req, resolvedAgent)

	if agentContext == nil {
		h.clearIdempotentWrite(r, orgID, idem)
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, projectErr)
		return
	}

	result, err := h.decisionSvc.Trace(r.Context(), orgID, decisions.TraceInput{
		AgentID:         req.AgentID,
		TraceID:         req.TraceID,
		Metadata:        req.Metadata,
		Decision:        req.Decision,
		PrecedentRef:    req.PrecedentRef,
		PrecedentReason: req.PrecedentReason,
		SupersedesID:    req.SupersedesID,
		SessionID:       sessionID,
		AgentContext:    agentContext,
		APIKeyID:        claims.APIKeyID,
		AuditMeta:       h.buildAuditMeta(r, orgID),
	})
	if err != nil {
		h.clearIdempotentWrite(r, orgID, idem)
		if rej := decisions.AsCompletenessRejection(err); rej != nil {
			// 422 Unprocessable Entity: the request was syntactically valid
			// but failed the structural-quality gate configured by the operator.
			// Details carry the score/threshold/type so the agent can self-correct.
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
		if req.SupersedesID != nil && (errors.Is(err, storage.ErrNotFound) || isForeignKeyViolation(err)) {
			writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
				"superseded decision not found or already superseded")
			return
		}
		h.writeInternalError(w, r, "failed to create trace", err)
		return
	}

	// Fire OnDecisionTraced hooks asynchronously. Hook failures are logged
	// but never fail the request — the decision is already durably stored.
	if len(h.decisionHooks) > 0 {
		decision := result.Decision
		hooks := h.decisionHooks
		logger := h.logger
		go func() {
			hookCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			for _, hook := range hooks {
				if err := hook.OnDecisionTraced(hookCtx, decision); err != nil {
					logger.Warn("event hook OnDecisionTraced failed", "error", err)
				}
			}
		}()
	}

	resp := model.TraceResponse{
		RunID:            result.RunID,
		DecisionID:       result.DecisionID,
		EventCount:       result.EventCount,
		EmbeddingSkipped: result.EmbeddingSkipped,
	}
	if warnings := model.HighConfidenceWarnings(req.Decision.Confidence, len(req.Decision.Evidence), h.highConfidenceWarnThreshold); len(warnings) > 0 {
		resp.Warnings = warnings
	}
	// Append any service-produced warnings (currently the completeness gate
	// in warn mode, #715). Done after the high-confidence pass so the order
	// is stable: confidence warnings first, completeness warnings second.
	if len(result.Warnings) > 0 {
		resp.Warnings = append(resp.Warnings, result.Warnings...)
	}
	reasoningLen := 0
	if req.Decision.Reasoning != nil {
		reasoningLen = len(strings.TrimSpace(*req.Decision.Reasoning))
	}
	if confAdj := quality.AdjustConfidence(req.Decision.Confidence, len(req.Decision.Evidence), len(req.Decision.Alternatives), reasoningLen); confAdj.WasAdjusted {
		resp.ConfidenceAdjusted = true
		resp.OriginalConfidence = confAdj.Original
		resp.StoredConfidence = confAdj.Adjusted
		resp.ConfidenceReasons = confAdj.Reasons
	}

	h.completeIdempotentWriteBestEffort(r, orgID, idem, http.StatusCreated, resp)
	writeJSON(w, r, http.StatusCreated, resp)
}

// buildTraceAgentContext constructs the namespaced agent_context map for a
// trace request. It merges three sources:
//   - "client": caller-supplied context from the request body (self-reported).
//   - "server": server-verified values extracted from HTTP headers and JWT claims
//     (tool name from User-Agent, API key prefix, operator display name).
//
// The server namespace is omitted when empty so traces from plain HTTP callers
// (no User-Agent prefix, no API key, anonymous context) produce a compact JSON payload.
func (h *Handlers) buildTraceAgentContext(
	r *http.Request,
	orgID uuid.UUID,
	claims *auth.Claims,
	req model.TraceRequest,
	resolvedAgent model.Agent,
) (map[string]any, string) {
	serverCtx := map[string]any{}
	clientCtx := map[string]any{}

	// Client-reported context from request body (backward compat: flat → client).
	for k, v := range req.Context {
		clientCtx[k] = v
	}

	// Tool from User-Agent header (SDKs send "akashi-go/0.1.0" etc).
	if ua := r.Header.Get("User-Agent"); ua != "" && strings.HasPrefix(ua, "akashi-") {
		parts := strings.SplitN(ua, "/", 2)
		serverCtx["tool"] = parts[0]
		if len(parts) > 1 {
			serverCtx["tool_version"] = parts[1]
		}
	}

	// Server-inferred model from X-Model header. Only set when the client
	// hasn't already self-reported a model in the request body context, so
	// explicit values always take priority (generated column: client > server > flat).
	if _, hasClientModel := clientCtx["model"]; !hasClientModel {
		if xm := r.Header.Get("X-Model"); xm != "" {
			serverCtx["model"] = xm
		}
	}

	// API key prefix for server-verified attribution.
	if claims.APIKeyID != nil {
		key, keyErr := h.db.GetAPIKeyByID(r.Context(), orgID, *claims.APIKeyID)
		if keyErr == nil && key.Prefix != "" {
			serverCtx["api_key_prefix"] = key.Prefix
		}
	}

	// Operator: the agent's display name when it differs from agent_id.
	// If the calling agent is the same as the traced agent, reuse the already-fetched
	// record. Otherwise fetch the caller separately (admin tracing on behalf of another agent).
	if claims != nil {
		var callerAgent model.Agent
		if claims.AgentID == req.AgentID {
			callerAgent = resolvedAgent
		} else {
			callerAgent, _ = h.db.GetAgentByAgentID(r.Context(), orgID, claims.AgentID)
		}
		if callerAgent.Name != "" && callerAgent.Name != callerAgent.AgentID {
			clientCtx["operator"] = callerAgent.Name
		}
	}

	// Normalize project name: resolve workspace aliases, repo_url parsing,
	// and server-inferred values to a canonical project name.
	if errMsg := normalizeTraceProject(
		clientCtx,
		"", // HTTP handler has no server-inferred project (can't run git on client's machine)
		func(project string) string {
			canonical, err := h.db.ResolveProjectAlias(r.Context(), orgID, project)
			if err != nil {
				return ""
			}
			return canonical
		},
		func(project string) bool {
			exists, err := h.db.ProjectExists(r.Context(), orgID, project)
			if err != nil {
				// DB error — fail closed. Reject the project rather than
				// silently accepting an unvalidated name.
				h.logger.Error("project existence check failed", "project", project, "error", err)
				return false
			}
			if exists {
				return true
			}
			// First-ever project in this org — accept to bootstrap.
			hasProjects, hpErr := h.db.HasAnyProjects(r.Context(), orgID)
			if hpErr != nil {
				h.logger.Error("has-any-projects check failed", "error", hpErr)
				return false
			}
			return !hasProjects
		},
		func() bool {
			hasProjects, err := h.db.HasAnyProjects(r.Context(), orgID)
			if err != nil {
				h.logger.Error("has-any-projects check failed", "error", err)
				return false // fail open for bootstrapping
			}
			return hasProjects
		},
		func() []string {
			projects, err := h.db.DistinctProjects(r.Context(), orgID)
			if err != nil {
				h.logger.Warn("distinct projects lookup failed (suggestions suppressed)", "error", err)
				return nil
			}
			return projects
		},
		h.logger,
	); errMsg != "" {
		return nil, errMsg
	}

	agentContext := map[string]any{}
	if len(serverCtx) > 0 {
		agentContext["server"] = serverCtx
	}
	if len(clientCtx) > 0 {
		agentContext["client"] = clientCtx
	}
	return agentContext, ""
}

// HandleGetDecision handles GET /v1/decisions/{id} (reader+).
// Returns a single decision by UUID with alternatives and evidence.
func (h *Handlers) HandleGetDecision(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	id, err := parsePathUUID(r, "id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid decision ID")
		return
	}

	d, err := h.db.GetDecision(r.Context(), orgID, id, storage.GetDecisionOpts{
		IncludeAlts:     true,
		IncludeEvidence: true,
	})
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "decision not found")
			return
		}
		h.writeInternalError(w, r, "failed to get decision", err)
		return
	}

	ok, err := canAccessAgent(r.Context(), h.db, claims, d.AgentID)
	if err != nil {
		h.writeInternalError(w, r, "authorization check failed", err)
		return
	}
	if !ok {
		writeError(w, r, http.StatusForbidden, model.ErrCodeForbidden, "no access to this decision")
		return
	}

	// Populate enrichment data concurrently — these are independent read-only queries.
	var (
		agreementCount, conflictCount int
		consensusErr                  error
		signals                       model.OutcomeSignals
		signalsErr                    error
		summary                       model.AssessmentSummary
		summaryErr                    error
	)
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		agreementCount, conflictCount, consensusErr = h.decisionSvc.ConsensusScores(r.Context(), d.ID, orgID)
	}()
	go func() {
		defer wg.Done()
		signals, signalsErr = h.db.GetDecisionOutcomeSignals(r.Context(), d.ID, orgID)
	}()
	go func() {
		defer wg.Done()
		summary, summaryErr = h.db.GetAssessmentSummary(r.Context(), orgID, d.ID)
	}()
	wg.Wait()

	if consensusErr == nil {
		d.AgreementCount = agreementCount
		d.ConflictCount = conflictCount
		d.ConsensusWeight = model.ComputeConsensusWeight(agreementCount, conflictCount)
	}
	if signalsErr == nil {
		d.SupersessionVelocityHours = signals.SupersessionVelocityHours
		d.PrecedentCitationCount = signals.PrecedentCitationCount
		d.ConflictFate = signals.ConflictFate
	}
	if summaryErr == nil {
		d.AssessmentSummary = &summary
	}

	writeJSON(w, r, http.StatusOK, d)
}

// HandleQuery handles POST /v1/query.
func (h *Handlers) HandleQuery(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	var req model.QueryRequest
	if err := decodeJSON(w, r, &req, h.maxRequestBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}
	if req.Limit <= 0 {
		req.Limit = 50
	} else if req.Limit > maxQueryLimit {
		req.Limit = maxQueryLimit
	}
	if req.Offset < 0 {
		req.Offset = 0
	}
	if req.Offset > maxQueryOffset {
		req.Offset = maxQueryOffset
	}

	decisions, total, err := h.decisionSvc.Query(r.Context(), orgID, req)
	if err != nil {
		h.writeInternalError(w, r, "query failed", err)
		return
	}

	preFilterCount := len(decisions)
	decisions, err = filterDecisionsByAccess(r.Context(), h.db, claims, decisions, h.grantCache)
	if err != nil {
		h.writeInternalError(w, r, "authorization check failed", err)
		return
	}

	ptotal, hasMore := computePagination(len(decisions), preFilterCount, req.Limit, req.Offset, total)
	writeListJSON(w, r, decisions, ptotal, hasMore, req.Limit, req.Offset)
}

// HandleTemporalQuery handles POST /v1/query/temporal.
func (h *Handlers) HandleTemporalQuery(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	var req model.TemporalQueryRequest
	if err := decodeJSON(w, r, &req, h.maxRequestBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}

	// Reject future timestamps with a 1-minute tolerance for clock skew.
	// A future as_of produces empty or misleading results with no signal to the caller.
	if req.AsOf.After(time.Now().Add(time.Minute)) {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "as_of must not be in the future")
		return
	}

	decisions, err := h.decisionSvc.QueryTemporal(r.Context(), orgID, req)
	if err != nil {
		h.writeInternalError(w, r, "temporal query failed", err)
		return
	}

	decisions, err = filterDecisionsByAccess(r.Context(), h.db, claims, decisions, h.grantCache)
	if err != nil {
		h.writeInternalError(w, r, "authorization check failed", err)
		return
	}

	writeJSON(w, r, http.StatusOK, model.TemporalQueryResponse{
		AsOf:      req.AsOf,
		Decisions: decisions,
	})
}

// HandleAgentHistory handles GET /v1/agents/{agent_id}/history.
func (h *Handlers) HandleAgentHistory(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())
	agentID := r.PathValue("agent_id")
	if err := model.ValidateAgentID(agentID); err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
		return
	}

	ok, err := canAccessAgent(r.Context(), h.db, claims, agentID)
	if err != nil {
		h.writeInternalError(w, r, "authorization check failed", err)
		return
	}
	if !ok {
		writeError(w, r, http.StatusForbidden, model.ErrCodeForbidden, "no access to this agent's history")
		return
	}

	limit := queryLimit(r, 50)
	offset := queryOffset(r)
	from, err := queryTime(r, "from")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
		return
	}
	to, err := queryTime(r, "to")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
		return
	}

	decisions, total, err := h.db.GetDecisionsByAgent(r.Context(), orgID, agentID, limit, offset, from, to)
	if err != nil {
		h.writeInternalError(w, r, "failed to get history", err)
		return
	}

	ptotal := total
	writeListJSON(w, r, decisions, &ptotal, offset+len(decisions) < total, limit, offset)
}

// HandleSearch handles POST /v1/search.
func (h *Handlers) HandleSearch(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	var req model.SearchRequest
	if err := decodeJSON(w, r, &req, h.maxRequestBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}

	if req.Query == "" {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "query is required")
		return
	}

	if req.Limit <= 0 || req.Limit > 1000 {
		req.Limit = 100
	}

	// Detect whether Qdrant is reachable before the search. If the searcher is
	// absent or unhealthy, the service falls back to text search — we signal this
	// to the caller via X-Search-Backend so they know results are not semantic.
	searchBackend := "qdrant"
	if h.searcher == nil || h.searcher.Healthy(r.Context()) != nil {
		searchBackend = "text"
	}

	results, err := h.decisionSvc.Search(r.Context(), orgID, req.Query, req.Semantic, req.Filters, req.Limit)
	if err != nil {
		h.writeInternalError(w, r, "search failed", err)
		return
	}

	results, err = filterSearchResultsByAccess(r.Context(), h.db, claims, results, h.grantCache)
	if err != nil {
		h.writeInternalError(w, r, "authorization check failed", err)
		return
	}

	total := len(results)
	w.Header().Set("X-Search-Backend", searchBackend)
	writeListJSON(w, r, results, &total, false, len(results), 0)
}

// HandleCheck handles POST /v1/check.
func (h *Handlers) HandleCheck(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	var req model.CheckRequest
	if err := decodeJSON(w, r, &req, h.maxRequestBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}

	if req.DecisionType == "" {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "decision_type is required")
		return
	}

	// Record after request validation so a malformed or empty-type body cannot
	// open the PreToolUse hook gate.
	if claims != nil {
		h.hookChecks.Record(claims.AgentID)
	}

	// Preload the RBAC grant set concurrently with the check queries.
	// For admin+ callers this returns nil immediately (no DB call).
	// For agents, this overlaps the grant DB lookup with the search/conflict queries.
	var granted map[string]bool
	var grantErr error
	var grantWg sync.WaitGroup
	grantWg.Add(1)
	defer grantWg.Wait()
	go func() {
		defer grantWg.Done()
		granted, grantErr = authz.LoadGrantedSet(r.Context(), h.db, claims, h.grantCache)
	}()

	resp, err := h.decisionSvc.Check(r.Context(), orgID, decisions.CheckInput{
		DecisionType: req.DecisionType,
		Query:        req.Query,
		AgentID:      req.AgentID,
		Project:      req.Project,
		Limit:        req.Limit,
	})
	if err != nil {
		h.writeInternalError(w, r, "check failed", err)
		return
	}

	grantWg.Wait()
	if grantErr != nil {
		h.writeInternalError(w, r, "authorization check failed", grantErr)
		return
	}

	// Apply RBAC filtering with the preloaded grant set across decisions,
	// conflicts, prior resolutions, and supersedes suggestions.
	if granted != nil {
		var extraAgents map[uuid.UUID]string
		if len(resp.SupersedesSuggestions) > 0 {
			known := make(map[uuid.UUID]struct{}, len(resp.Decisions))
			for _, d := range resp.Decisions {
				known[d.ID] = struct{}{}
			}
			var missingIDs []uuid.UUID
			seenMissing := make(map[uuid.UUID]struct{})
			for _, sug := range resp.SupersedesSuggestions {
				for _, id := range []uuid.UUID{sug.SupersedingID, sug.SupersededID} {
					if _, ok := known[id]; !ok {
						if _, dup := seenMissing[id]; !dup {
							seenMissing[id] = struct{}{}
							missingIDs = append(missingIDs, id)
						}
					}
				}
			}
			if len(missingIDs) > 0 {
				if byID, fetchErr := h.db.GetDecisionsByIDs(r.Context(), orgID, missingIDs); fetchErr == nil {
					extraAgents = make(map[uuid.UUID]string, len(byID))
					for id, d := range byID {
						extraAgents[id] = d.AgentID
					}
				}
			}
		}
		filterCheckResponseByGrants(&resp, granted, extraAgents)
	}
	resp.HasPrecedent = len(resp.Decisions) > 0

	// Concise format: compact the response using the same logic as the MCP layer.
	if req.Format == "concise" {
		canSuggestPrecedent := claims != nil && model.RoleAtLeast(claims.Role, model.RoleAgent)
		writeJSON(w, r, http.StatusOK, compact.CheckResult(resp, canSuggestPrecedent))
		return
	}

	writeJSON(w, r, http.StatusOK, resp)
}

// HandleDecisionsRecent handles GET /v1/decisions/recent.
func (h *Handlers) HandleDecisionsRecent(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())
	limit := queryLimit(r, 10)
	offset := queryOffset(r)

	filters := model.QueryFilters{}
	if agentID := r.URL.Query().Get("agent_id"); agentID != "" {
		filters.AgentIDs = []string{agentID}
	}
	if dt := r.URL.Query().Get("decision_type"); dt != "" {
		filters.DecisionType = &dt
	}

	decisions, total, err := h.decisionSvc.Recent(r.Context(), orgID, filters, limit, offset)
	if err != nil {
		h.writeInternalError(w, r, "query failed", err)
		return
	}

	preFilterCount := len(decisions)
	decisions, err = filterDecisionsByAccess(r.Context(), h.db, claims, decisions, h.grantCache)
	if err != nil {
		h.writeInternalError(w, r, "authorization check failed", err)
		return
	}

	ptotal, hasMore := computePagination(len(decisions), preFilterCount, limit, offset, total)
	writeListJSON(w, r, decisions, ptotal, hasMore, limit, offset)
}

// HandleDecisionRevisions handles GET /v1/decisions/{id}/revisions.
// Returns the full revision chain for a decision (all versions, ordered by valid_from).
func (h *Handlers) HandleDecisionRevisions(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	id, err := parsePathUUID(r, "id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid decision ID")
		return
	}

	revisions, err := h.db.GetDecisionRevisions(r.Context(), orgID, id)
	if err != nil {
		h.writeInternalError(w, r, "failed to get revisions", err)
		return
	}

	revisions, err = filterDecisionsByAccess(r.Context(), h.db, claims, revisions, h.grantCache)
	if err != nil {
		h.writeInternalError(w, r, "authorization check failed", err)
		return
	}

	writeJSON(w, r, http.StatusOK, model.DecisionRevisionsResponse{
		DecisionID: id,
		Revisions:  revisions,
		Count:      len(revisions),
	})
}

// HandleRetractDecision handles DELETE /v1/decisions/{id}.
// Soft-deletes a decision by setting valid_to and recording a DecisionRetracted event.
func (h *Handlers) HandleRetractDecision(w http.ResponseWriter, r *http.Request) {
	orgID := OrgIDFromContext(r.Context())

	id, err := parsePathUUID(r, "id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid decision id")
		return
	}

	// Decode optional body with reason.
	var req struct {
		Reason string `json:"reason"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeJSON(w, r, &req, h.maxRequestBodyBytes); err != nil {
			handleDecodeError(w, r, err)
			return
		}
	}

	claims := ClaimsFromContext(r.Context())
	retractedBy := claims.ActorID()

	audit := h.buildAuditEntry(r, orgID,
		"decision_retracted", "decision", id.String(),
		nil, nil,
		map[string]any{"retracted_by": retractedBy, "reason": req.Reason},
	)
	if err := h.db.RetractDecision(r.Context(), orgID, id, req.Reason, retractedBy, &audit); err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "decision not found")
			return
		}
		h.writeInternalError(w, r, "failed to retract decision", err)
		return
	}

	// Return the retracted decision (with valid_to set).
	decision, err := h.db.GetDecision(r.Context(), orgID, id, storage.GetDecisionOpts{CurrentOnly: false})
	if err != nil {
		// Retraction succeeded but re-fetch failed — return 204 rather than error.
		w.WriteHeader(http.StatusNoContent)
		return
	}

	writeJSON(w, r, http.StatusOK, decision)
}

// HandleEraseDecision handles POST /v1/decisions/{id}/erase.
// GDPR Art. 17 tombstone erasure: scrubs PII fields in-place without deleting
// the decision row, preserving the audit chain. Requires org_owner role.
func (h *Handlers) HandleEraseDecision(w http.ResponseWriter, r *http.Request) {
	orgID := OrgIDFromContext(r.Context())

	id, err := parsePathUUID(r, "id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid decision id")
		return
	}

	// Decode optional body with reason.
	var req struct {
		Reason string `json:"reason"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeJSON(w, r, &req, h.maxRequestBodyBytes); err != nil {
			handleDecodeError(w, r, err)
			return
		}
	}

	// Block erasure if an active legal hold covers this decision.
	holdActive, err := h.db.ActiveHoldsExistForDecision(r.Context(), orgID, id)
	if err != nil {
		h.writeInternalError(w, r, "failed to check legal holds", err)
		return
	}
	if holdActive {
		writeError(w, r, http.StatusConflict, model.ErrCodeConflict,
			"decision is covered by an active legal hold and cannot be erased")
		return
	}

	claims := ClaimsFromContext(r.Context())
	erasedBy := claims.ActorID()

	audit := h.buildAuditEntry(r, orgID,
		"decision_erased", "decision", id.String(),
		nil, nil,
		map[string]any{"erased_by": erasedBy, "reason": req.Reason},
	)
	result, err := h.db.EraseDecision(r.Context(), orgID, id, req.Reason, erasedBy, &audit)
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "decision not found")
			return
		}
		if errors.Is(err, storage.ErrAlreadyErased) {
			writeError(w, r, http.StatusConflict, model.ErrCodeConflict, "decision has already been erased")
			return
		}
		h.writeInternalError(w, r, "failed to erase decision", err)
		return
	}

	writeJSON(w, r, http.StatusOK, model.EraseDecisionResponse{
		DecisionID:         id,
		ErasedAt:           &result.Erasure.ErasedAt,
		OriginalHash:       result.Erasure.OriginalHash,
		ErasedHash:         result.Erasure.ErasedHash,
		AlternativesErased: result.AlternativesErased,
		EvidenceErased:     result.EvidenceErased,
		ClaimsErased:       result.ClaimsErased,
	})
}

// maxTimelineRangeDays caps the GET /v1/decisions/timeline date range to
// prevent OOM or expensive bucket generation from unbounded ranges (e.g. 1970-2030).
const maxTimelineRangeDays = 366

// HandleDecisionTimeline handles GET /v1/decisions/timeline.
// Returns decisions aggregated into time buckets for an executive summary view.
// Query params: granularity (day|week), agent_id, project, from, to.
func (h *Handlers) HandleDecisionTimeline(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	granularity := r.URL.Query().Get("granularity")
	if granularity == "" {
		granularity = "day"
	}
	if granularity != "day" && granularity != "week" {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
			"granularity must be 'day' or 'week'")
		return
	}

	// Default time range: last 30 days.
	now := time.Now().UTC()
	to := now
	from := now.AddDate(0, 0, -30)

	if fromParam, err := queryTime(r, "from"); err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
		return
	} else if fromParam != nil {
		from = *fromParam
	}
	if toParam, err := queryTime(r, "to"); err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
		return
	} else if toParam != nil {
		to = *toParam
	}

	if !from.Before(to) {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
			"from must be before to")
		return
	}
	if to.Sub(from) > time.Duration(maxTimelineRangeDays)*24*time.Hour {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput,
			"time range must not exceed 366 days")
		return
	}

	var agentID *string
	if v := r.URL.Query().Get("agent_id"); v != "" {
		agentID = &v
	}
	var project *string
	if v := r.URL.Query().Get("project"); v != "" {
		project = &v
	}

	// Enforce grant-based authorization for non-admin callers.
	granted, authErr := authz.LoadGrantedSet(r.Context(), h.db, claims, h.grantCache)
	if authErr != nil {
		h.writeInternalError(w, r, "authorization check failed", authErr)
		return
	}
	var allowedAgents []string
	if granted != nil {
		if agentID != nil && !granted[*agentID] {
			writeError(w, r, http.StatusForbidden, model.ErrCodeForbidden,
				"no access to this agent's timeline")
			return
		}
		if len(granted) == 0 {
			writeJSON(w, r, http.StatusOK, model.TimelineResponse{
				Granularity: granularity,
				Buckets:     []model.TimelineBucket{},
				Projects:    []string{},
			})
			return
		}
		allowedAgents = make([]string, 0, len(granted))
		for id := range granted {
			allowedAgents = append(allowedAgents, id)
		}
	}

	topN := 5

	var (
		buckets  []model.TimelineBucket
		projects []string
		buckErr  error
		projErr  error
		wg       sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		buckets, buckErr = h.db.GetDecisionTimelineScoped(r.Context(), orgID, granularity, agentID, project, from, to, topN, allowedAgents)
	}()
	go func() {
		defer wg.Done()
		projects, projErr = h.db.DistinctProjects(r.Context(), orgID)
	}()
	wg.Wait()

	if buckErr != nil {
		h.writeInternalError(w, r, "failed to build decision timeline", buckErr)
		return
	}
	if projErr != nil {
		h.writeInternalError(w, r, "failed to list projects", projErr)
		return
	}

	if granted != nil {
		buckets = filterTimelineBucketsByAccess(buckets, granted)
	}

	writeJSON(w, r, http.StatusOK, model.TimelineResponse{
		Granularity: granularity,
		Buckets:     buckets,
		Projects:    projects,
	})
}

// HandleDecisionFacets returns distinct decision types and projects for filter dropdowns.
func (h *Handlers) HandleDecisionFacets(w http.ResponseWriter, r *http.Request) {
	orgID := OrgIDFromContext(r.Context())

	var (
		types    []string
		projects []string
		typeErr  error
		projErr  error
		wg       sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		types, typeErr = h.db.DistinctDecisionTypes(r.Context(), orgID)
	}()
	go func() {
		defer wg.Done()
		projects, projErr = h.db.DistinctProjects(r.Context(), orgID)
	}()
	wg.Wait()

	if typeErr != nil {
		h.writeInternalError(w, r, "failed to list decision types", typeErr)
		return
	}
	if projErr != nil {
		h.writeInternalError(w, r, "failed to list projects", projErr)
		return
	}

	writeJSON(w, r, http.StatusOK, struct {
		Types    []string `json:"types"`
		Projects []string `json:"projects"`
	}{
		Types:    types,
		Projects: projects,
	})
}

// HandleGetDecisionLineage handles GET /v1/decisions/{id}/lineage (reader+).
// Returns the precedent chain: the decision this one cites and decisions that cite it.
func (h *Handlers) HandleGetDecisionLineage(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	id, err := parsePathUUID(r, "id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid decision ID")
		return
	}

	// Check access to the target decision itself before querying lineage.
	// Return 404 when unauthorized to avoid a 200-vs-404 existence oracle.
	target, err := h.db.GetDecision(r.Context(), orgID, id, storage.GetDecisionOpts{})
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "decision not found")
			return
		}
		h.writeInternalError(w, r, "failed to get decision", err)
		return
	}
	ok, err := canAccessAgent(r.Context(), h.db, claims, target.AgentID)
	if err != nil {
		h.writeInternalError(w, r, "authorization check failed", err)
		return
	}
	if !ok {
		writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "decision not found")
		return
	}

	lineage, err := h.db.GetDecisionLineage(r.Context(), id, orgID, 20)
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "decision not found")
			return
		}
		h.writeInternalError(w, r, "failed to get decision lineage", err)
		return
	}

	lineage, err = filterLineageByAccess(r.Context(), h.db, claims, lineage, h.grantCache)
	if err != nil {
		h.writeInternalError(w, r, "authorization check failed", err)
		return
	}

	writeJSON(w, r, http.StatusOK, lineage)
}

// filterCheckResponseByGrants filters all agent-scoped slices on a CheckResponse
// against the caller's preloaded grant set. extraDecisionAgents optionally maps
// decision IDs not present in resp.Decisions (e.g. SupersededIDs) to their
// owning agent_id; suggestions referencing decisions whose owner is unknown or
// ungranted are dropped (fail-closed).
func filterCheckResponseByGrants(resp *model.CheckResponse, granted map[string]bool, extraDecisionAgents map[uuid.UUID]string) {
	if granted == nil {
		return
	}

	allowedDecisionIDs := make(map[uuid.UUID]bool, len(resp.Decisions))
	filtered := make([]model.Decision, 0, len(resp.Decisions))
	for _, d := range resp.Decisions {
		if granted[d.AgentID] {
			filtered = append(filtered, d)
			allowedDecisionIDs[d.ID] = true
		}
	}
	resp.Decisions = filtered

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
		for id, agentID := range extraDecisionAgents {
			if granted[agentID] {
				allowedDecisionIDs[id] = true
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

// filterTimelineBucketsByAccess strips decisions and agent counts belonging to
// ungranted agents from timeline buckets.
func filterTimelineBucketsByAccess(buckets []model.TimelineBucket, granted map[string]bool) []model.TimelineBucket {
	out := make([]model.TimelineBucket, len(buckets))
	for i, b := range buckets {
		filteredTop := make([]model.TimelineDecision, 0, len(b.TopDecisions))
		for _, td := range b.TopDecisions {
			if granted[td.AgentID] {
				filteredTop = append(filteredTop, td)
			}
		}
		b.TopDecisions = filteredTop

		if b.Agents != nil {
			filteredAgents := make(map[string]int, len(b.Agents))
			total := 0
			for aid, cnt := range b.Agents {
				if granted[aid] {
					filteredAgents[aid] = cnt
					total += cnt
				}
			}
			if len(filteredAgents) < len(b.Agents) {
				b.DecisionCount = total
			}
			b.Agents = filteredAgents
		}
		out[i] = b
	}
	return out
}

// HandlePatchDecision handles PATCH /v1/decisions/{id} (admin-only).
// Currently supports updating the project field on a decision.
func (h *Handlers) HandlePatchDecision(w http.ResponseWriter, r *http.Request) {
	orgID := OrgIDFromContext(r.Context())

	id, err := parsePathUUID(r, "id")
	if err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid decision id")
		return
	}

	var req struct {
		Project *string `json:"project"`
	}
	if err := decodeJSON(w, r, &req, h.maxRequestBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}

	if req.Project == nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "at least one field must be provided (project)")
		return
	}

	if *req.Project == "" {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "project must not be empty")
		return
	}

	claims := ClaimsFromContext(r.Context())
	audit := h.buildAuditEntry(r, orgID,
		"decision_project_updated", "decision", id.String(),
		nil, nil,
		map[string]any{"updated_by": claims.ActorID(), "project": *req.Project},
	)

	_, err = h.db.UpdateDecisionProject(r.Context(), orgID, id, *req.Project, &audit)
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound, "decision not found")
			return
		}
		h.writeInternalError(w, r, "failed to update decision project", err)
		return
	}

	// Return the updated decision.
	decision, err := h.db.GetDecision(r.Context(), orgID, id, storage.GetDecisionOpts{CurrentOnly: true})
	if err != nil {
		h.writeInternalError(w, r, "failed to get decision after project update", err)
		return
	}

	writeJSON(w, r, http.StatusOK, decision)
}

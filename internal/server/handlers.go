package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/authz"
	"github.com/ashita-ai/akashi/internal/conflicts"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/ratelimit"
	"github.com/ashita-ai/akashi/internal/search"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/service/pendingassess"
	"github.com/ashita-ai/akashi/internal/service/trace"
	"github.com/ashita-ai/akashi/internal/storage"
)

// Handlers holds HTTP handler dependencies.
type Handlers struct {
	db                      *storage.DB
	jwtMgr                  *auth.JWTManager
	decisionSvc             *decisions.Service
	buffer                  *trace.Buffer
	broker                  *Broker
	searcher                search.Searcher
	grantCache              *authz.GrantCache
	logger                  *slog.Logger
	startedAt               time.Time
	version                 string
	maxRequestBodyBytes     int64
	openapiSpec             []byte
	enableDestructiveDelete bool
	retentionInterval       time.Duration
	// decisionHooks are fired asynchronously after decision lifecycle events.
	// Nil or empty slice means no hooks registered.
	decisionHooks []DecisionHook
	// hookChecks tracks when each IDE session last called akashi_check.
	hookChecks *hookCheckStore
	// hookSem bounds concurrent background auto-trace goroutines spawned by
	// POST /hooks/post-tool-use.
	hookSem chan struct{}
	// hookWg tracks in-flight background auto-trace goroutines drained by Shutdown.
	hookWg sync.WaitGroup
	// autoTraceFn overrides autoTraceCommit in tests when non-nil.
	autoTraceFn func(input hookPostToolUseInput, localCWD string, commit hookCommit)
	// autoTrace enables automatic decision tracing on git commits via IDE hooks.
	autoTrace bool
	// signupLimiter enforces a tight per-IP rate limit on POST /auth/signup.
	// Set by server.New when signup is enabled; nil otherwise.
	signupLimiter ratelimit.Limiter
	// trustProxy controls whether to read client IP from X-Forwarded-For.
	trustProxy bool
	// resolutionRecorder records conflict resolution events for OTel metrics.
	// Nil-safe: callers check before use.
	resolutionRecorder conflicts.ResolutionRecorder
	// conflictValidator classifies relationships between decision pairs.
	// Nil-safe: eval endpoint returns 501 when not configured.
	conflictValidator conflicts.Validator
	// highConfidenceWarnThreshold triggers a response warning when confidence
	// exceeds this value and no evidence items are provided (default 0.85).
	highConfidenceWarnThreshold float32
	// exportPageSize is the batch size used by HandleExportDecisions when
	// streaming NDJSON via keyset pagination. Validated at config load (1–10000).
	exportPageSize int
	// pendingAssessSvc resolves the per-type window list and queries pending
	// outcome-assessments. Shared with the MCP tool path.
	pendingAssessSvc *pendingassess.Service
}

// HandlersDeps holds all dependencies for constructing Handlers.
// Optional (nil-safe): Broker, Searcher, GrantCache, OpenAPISpec, DecisionHooks.
type HandlersDeps struct {
	DB                          *storage.DB
	JWTMgr                      *auth.JWTManager
	DecisionSvc                 *decisions.Service
	Buffer                      *trace.Buffer
	Broker                      *Broker
	Searcher                    search.Searcher
	GrantCache                  *authz.GrantCache
	Logger                      *slog.Logger
	Version                     string
	MaxRequestBodyBytes         int64
	OpenAPISpec                 []byte
	EnableDestructiveDelete     bool
	RetentionInterval           time.Duration
	DecisionHooks               []DecisionHook
	AutoTrace                   bool
	TrustProxy                  bool
	ResolutionRecorder          conflicts.ResolutionRecorder
	ConflictValidator           conflicts.Validator
	HighConfidenceWarnThreshold float32
	ExportPageSize              int
	PendingAssessSvc            *pendingassess.Service
}

// NewHandlers creates a new Handlers with all dependencies.
func NewHandlers(d HandlersDeps) *Handlers {
	return &Handlers{
		db:                          d.DB,
		jwtMgr:                      d.JWTMgr,
		decisionSvc:                 d.DecisionSvc,
		buffer:                      d.Buffer,
		broker:                      d.Broker,
		searcher:                    d.Searcher,
		grantCache:                  d.GrantCache,
		logger:                      d.Logger,
		startedAt:                   time.Now(),
		version:                     d.Version,
		maxRequestBodyBytes:         d.MaxRequestBodyBytes,
		openapiSpec:                 d.OpenAPISpec,
		enableDestructiveDelete:     d.EnableDestructiveDelete,
		retentionInterval:           d.RetentionInterval,
		decisionHooks:               d.DecisionHooks,
		hookChecks:                  newHookCheckStore(),
		hookSem:                     make(chan struct{}, maxHookAutoTraceConcurrency),
		autoTrace:                   d.AutoTrace,
		trustProxy:                  d.TrustProxy,
		resolutionRecorder:          d.ResolutionRecorder,
		conflictValidator:           d.ConflictValidator,
		highConfidenceWarnThreshold: d.HighConfidenceWarnThreshold,
		exportPageSize:              exportPageSizeOrDefault(d.ExportPageSize),
		pendingAssessSvc:            d.PendingAssessSvc,
	}
}

// exportPageSizeOrDefault returns a safe page size for export pagination.
// Configuration's Validate enforces the bound, but callers constructing Handlers
// directly (tests, future embedders) may leave the field zero. We fall back to
// the documented default of 100 rather than using 0 — a zero page size would
// make ExportDecisionsCursor return empty results indefinitely.
func exportPageSizeOrDefault(n int) int {
	if n <= 0 {
		return 100
	}
	return n
}

// HandleAuthToken handles POST /auth/token.
// Delegates credential verification to the shared authenticateAPIKey helper.
func (h *Handlers) HandleAuthToken(w http.ResponseWriter, r *http.Request) {
	var req model.AuthTokenRequest
	if err := decodeJSON(w, r, &req, h.maxRequestBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}

	matched, matchedKeyID, err := authenticateAPIKey(
		r.Context(),
		h.db,
		req.AgentID,
		req.APIKey,
		r.Header.Get("X-Akashi-Org-ID"),
	)
	if err != nil {
		writeError(w, r, http.StatusUnauthorized, model.ErrCodeUnauthorized, "invalid credentials")
		return
	}

	token, expiresAt, err := h.jwtMgr.IssueToken(*matched)
	if err != nil {
		h.writeInternalError(w, r, "failed to issue token", err)
		return
	}

	// Audit: record successful token issuance. Best-effort — failure to
	// audit must not block the token response.
	auditMeta := map[string]any{
		"ip":         r.RemoteAddr,
		"user_agent": r.UserAgent(),
		"token_exp":  expiresAt,
	}
	if matchedKeyID != nil {
		auditMeta["api_key_id"] = matchedKeyID.String()
	}
	if auditErr := h.recordMutationAuditBestEffort(r, matched.OrgID,
		"token_issued", "auth_token", matched.AgentID, nil, nil, auditMeta,
	); auditErr != nil {
		h.logger.Error("failed to audit token issuance",
			"agent_id", matched.AgentID, "org_id", matched.OrgID, "error", auditErr)
	}

	writeJSON(w, r, http.StatusOK, model.AuthTokenResponse{
		Token:     token,
		ExpiresAt: expiresAt,
	})
}

// HandleScopedToken handles POST /auth/scoped-token (admin-only).
// Issues a short-lived JWT that acts as the target agent, with the issuing
// admin's agent_id recorded in the ScopedBy claim. Useful for testing access
// control and debugging what a specific agent can see without needing its key.
func (h *Handlers) HandleScopedToken(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	orgID := OrgIDFromContext(r.Context())

	// Scoped tokens cannot issue further scoped tokens — no delegation chains.
	if claims.ScopedBy != "" {
		writeError(w, r, http.StatusForbidden, model.ErrCodeForbidden,
			"scoped tokens cannot issue further scoped tokens")
		return
	}

	var req model.ScopedTokenRequest
	if err := decodeJSON(w, r, &req, h.maxRequestBodyBytes); err != nil {
		handleDecodeError(w, r, err)
		return
	}
	if req.AsAgentID == "" {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "as_agent_id is required")
		return
	}
	if err := model.ValidateAgentID(req.AsAgentID); err != nil {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, err.Error())
		return
	}

	ttl := 5 * time.Minute
	if req.ExpiresIn > 0 {
		ttl = time.Duration(req.ExpiresIn) * time.Second
	}
	// Cap is enforced inside IssueScopedToken, but clamp the value used for
	// the audit log so it reflects what was actually issued.
	if ttl > auth.MaxScopedTokenTTL {
		ttl = auth.MaxScopedTokenTTL
	}

	target, err := h.db.GetAgentByAgentID(r.Context(), orgID, req.AsAgentID)
	if err != nil {
		if isNotFoundError(err) {
			writeError(w, r, http.StatusNotFound, model.ErrCodeNotFound,
				"agent not found: "+req.AsAgentID)
			return
		}
		h.writeInternalError(w, r, "failed to get agent", err)
		return
	}

	// Privilege escalation guard: callers can only impersonate agents whose role
	// is strictly below their own. Without this check an admin-role caller could
	// issue a scoped token for org_owner or platform_admin.
	if model.RoleRank(claims.Role) <= model.RoleRank(target.Role) {
		writeError(w, r, http.StatusForbidden, model.ErrCodeForbidden,
			"cannot issue scoped token for agent with role equal to or higher than your own")
		return
	}

	token, expiresAt, err := h.jwtMgr.IssueScopedToken(claims.AgentID, target, ttl)
	if err != nil {
		h.writeInternalError(w, r, "failed to issue scoped token", err)
		return
	}

	h.logger.Info("scoped token issued",
		"issuer", claims.AgentID,
		"as_agent_id", target.AgentID,
		"as_role", target.Role,
		"ttl_seconds", int(ttl.Seconds()),
		"request_id", RequestIDFromContext(r.Context()),
	)

	if auditErr := h.recordMutationAuditBestEffort(r, orgID,
		"scoped_token_issued", "auth_token", target.AgentID, nil, nil,
		map[string]any{
			"issuer":      claims.AgentID,
			"as_role":     string(target.Role),
			"ttl_seconds": int(ttl.Seconds()),
			"token_exp":   expiresAt,
		},
	); auditErr != nil {
		h.logger.Error("failed to audit scoped token issuance",
			"issuer", claims.AgentID, "as_agent_id", target.AgentID, "error", auditErr)
	}

	writeJSON(w, r, http.StatusOK, model.ScopedTokenResponse{
		Token:     token,
		ExpiresAt: expiresAt,
		AsAgentID: target.AgentID,
		ScopedBy:  claims.AgentID,
	})
}

// HandleSubscribe handles GET /v1/subscribe (SSE).
func (h *Handlers) HandleSubscribe(w http.ResponseWriter, r *http.Request) {
	if h.broker == nil {
		h.logger.Error("SSE not available",
			"error", "broker not initialized (LISTEN/NOTIFY not configured)",
			"method", r.Method,
			"path", r.URL.Path,
			"request_id", RequestIDFromContext(r.Context()))
		writeError(w, r, http.StatusServiceUnavailable, model.ErrCodeInternalError,
			"SSE not available (LISTEN/NOTIFY not configured)")
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		h.writeInternalError(w, r, "streaming not supported", errors.New("http.Flusher not implemented"))
		return
	}

	ctx := r.Context()
	orgID := OrgIDFromContext(ctx)
	allow := h.sseEventFilter(ctx, ClaimsFromContext(ctx))
	replay := conflictReplay{db: h.broker.db, orgID: orgID, allow: allow}
	checkpoint, err := replay.start(ctx, r.Header.Get("Last-Event-ID"))
	if err != nil {
		h.writeInternalError(w, r, "failed to initialize conflict stream", err)
		return
	}

	// Register before catch-up. An event racing registration is in either
	// the journal or both paths. The replay position removes the overlap.
	ch := h.broker.SubscribeWithFilter(orgID, allow)
	defer h.broker.Unsubscribe(ch)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	if len(checkpoint) > 0 {
		if _, err := w.Write(checkpoint); err != nil { //nolint:gosec // G705: SSE checkpoint contains a server-generated UUID and static text.
			return
		}
	}
	drain := func() bool {
		if err := replay.drain(ctx, w); err != nil {
			if ctx.Err() == nil {
				h.logger.Warn("conflict replay failed", "org_id", orgID, "error", err)
			}
			return false
		}
		flusher.Flush()
		return true
	}
	if !drain() {
		return
	}

	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-keepalive.C:
			if !drain() {
				return
			}
			if _, err := w.Write([]byte(":keepalive\n\n")); err != nil {
				return
			}
			flusher.Flush()
		case event, ok := <-ch:
			if !ok {
				return
			}
			if h.broker.db != nil && parseSSEEvent(event).Channel == storage.ChannelConflicts {
				if !drain() {
					return
				}
				continue
			}
			if _, err := w.Write(event); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (h *Handlers) sseEventFilter(subCtx context.Context, claims *auth.Claims) func(SSEEvent) bool {
	var store storage.Store
	if h.db != nil {
		store = h.db
	}
	return newSSEEventFilter(subCtx, store, claims, h.grantCache, h.logger)
}

// HandleHealth handles GET /health.
func (h *Handlers) HandleHealth(w http.ResponseWriter, r *http.Request) {
	pgStatus := "connected"
	status := "healthy"
	httpStatus := http.StatusOK

	if err := h.db.Ping(r.Context()); err != nil {
		pgStatus = "disconnected"
		status = "unhealthy"
		httpStatus = http.StatusServiceUnavailable
	}

	// Buffer health: >50% capacity = high, >75% capacity = critical.
	// Compare event count only — Capacity bounds events, not audit entries.
	bufDepth := 0
	bufStatus := "ok"
	if h.buffer != nil {
		bufDepth = h.buffer.EventLen()
		cap := h.buffer.Capacity()
		if bufDepth > cap*3/4 {
			bufStatus = "critical"
			if status == "healthy" {
				status = "degraded"
			}
		} else if bufDepth > cap/2 {
			bufStatus = "high"
		}
	}

	resp := model.HealthResponse{
		Status:       status,
		Version:      h.version,
		Postgres:     pgStatus,
		BufferDepth:  bufDepth,
		BufferStatus: bufStatus,
		Uptime:       int64(time.Since(h.startedAt).Seconds()),
	}

	if h.searcher != nil {
		if err := h.searcher.Healthy(r.Context()); err == nil {
			resp.Qdrant = "connected"
		} else {
			resp.Qdrant = "disconnected"
		}
	}

	if h.broker != nil {
		resp.SSEBroker = "running"
	}

	writeJSON(w, r, httpStatus, resp)
}

// HandleReadyz handles GET /readyz — a readiness probe for orchestrators.
// Unlike /health (liveness), this returns 503 if any dependency required to
// serve requests is unreachable, signalling that traffic should not be routed
// to this instance.
func (h *Handlers) HandleReadyz(w http.ResponseWriter, r *http.Request) {
	checks := map[string]string{}
	ready := true

	if err := h.db.Ping(r.Context()); err != nil {
		checks["postgres"] = "disconnected"
		ready = false
	} else {
		checks["postgres"] = "connected"
	}

	if h.searcher != nil {
		if err := h.searcher.Healthy(r.Context()); err != nil {
			checks["qdrant"] = "disconnected"
			ready = false
		} else {
			checks["qdrant"] = "connected"
		}
	}

	status := "ready"
	httpStatus := http.StatusOK
	if !ready {
		status = "not_ready"
		httpStatus = http.StatusServiceUnavailable
	}

	writeJSON(w, r, httpStatus, model.ReadyzResponse{
		Status: status,
		Checks: checks,
	})
}

// HandleMCPInfo handles GET /mcp/info (unauthenticated).
// Returns static metadata about the MCP endpoint so clients can confirm
// connectivity and discover supported auth schemes before adding credentials
// to their config.
func (h *Handlers) HandleMCPInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, r, http.StatusOK, model.MCPInfoResponse{
		Version:   h.version,
		Transport: "streamable-http",
		Auth: model.MCPAuthInfo{
			Schemes:   []string{"ApiKey", "Bearer"},
			Preferred: "ApiKey",
			Note:      `ApiKey credentials do not expire and are recommended for MCP config files. Format: "ApiKey <agent_id>:<api_key>"`,
		},
	})
}

// HandleOpenAPISpec serves the embedded OpenAPI specification.
func (h *Handlers) HandleOpenAPISpec(w http.ResponseWriter, r *http.Request) {
	if len(h.openapiSpec) == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/yaml")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(h.openapiSpec)
}

// SeedAdmin creates the initial admin agent if the agents table is empty.
// NotifyCheckCalled records that the given agent invoked akashi_check. Called
// by the MCP handleCheck handler so the IDE hook gate (PreToolUse) can confirm
// the specific agent performed a check before allowing edits.
func (h *Handlers) NotifyCheckCalled(agentID string) {
	h.hookChecks.Record(agentID)
}

// NotifyTraceComplete records the outcome of an akashi_trace tool call.
// On error, the agent's most-recent-rejection marker is set so the
// post-commit hook can warn at git commit time. On success, the marker is
// cleared (the agent recovered, no warning needed). This wires the
// "agent burned trace attempts and silently committed" failure mode to
// a visible warning at the next commit.
func (h *Handlers) NotifyTraceComplete(agentID string, isError bool, errMsg string) {
	if isError {
		h.hookChecks.MarkTraceErrored(agentID, errMsg)
	} else {
		h.hookChecks.ClearTraceError(agentID)
	}
}

// CleanupHookChecks evicts expired entries from the hook check store.
// Called periodically by the background cleanup loop in akashi.go.
func (h *Handlers) CleanupHookChecks() {
	h.hookChecks.Cleanup()
}

func (h *Handlers) SeedAdmin(ctx context.Context, adminAPIKey string) error {
	if adminAPIKey == "" {
		totalAgents, err := h.db.CountAgentsGlobal(ctx)
		if err != nil {
			return fmt.Errorf("seed admin: count global agents: %w", err)
		}
		if totalAgents == 0 {
			return fmt.Errorf("seed admin: AKASHI_ADMIN_API_KEY is empty and no agents exist; set AKASHI_ADMIN_API_KEY to bootstrap initial admin access")
		}
		h.logger.Info("no admin API key configured, skipping admin seed", "existing_agents", totalAgents)
		return nil
	}

	// Default org UUID for the pre-migration seed admin.
	defaultOrgID := uuid.Nil

	// Ensure the default org exists so the agents FK is satisfied on fresh DBs.
	if err := h.db.EnsureDefaultOrg(ctx); err != nil {
		return fmt.Errorf("seed admin: ensure default org: %w", err)
	}

	count, err := h.db.CountAgents(ctx, defaultOrgID)
	if err != nil {
		return fmt.Errorf("seed admin: count agents: %w", err)
	}
	if count > 0 {
		h.logger.Info("agents table not empty, skipping admin seed")
		return nil
	}

	hash, err := auth.HashAPIKey(adminAPIKey)
	if err != nil {
		return fmt.Errorf("seed admin: hash key: %w", err)
	}

	_, err = h.db.CreateAgent(ctx, model.Agent{
		AgentID:    "admin",
		OrgID:      defaultOrgID,
		Name:       "System Admin",
		Role:       model.RoleAdmin,
		APIKeyHash: &hash,
	})
	if err != nil {
		return fmt.Errorf("seed admin: create agent: %w", err)
	}

	h.logger.Info("seeded initial admin agent")
	return nil
}

// HandleConfig returns feature flags for the current deployment so the UI
// can adapt to optional capabilities. No auth required.
// search_enabled is true only when semantic search works (Qdrant + real embedder).
func (h *Handlers) HandleConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, r, http.StatusOK, map[string]bool{
		"search_enabled": h.decisionSvc.SemanticSearchAvailable(),
	})
}

// --- Shared helpers ---

// parsePathUUID extracts and parses a UUID path parameter from the request.
func parsePathUUID(r *http.Request, name string) (uuid.UUID, error) {
	return uuid.Parse(r.PathValue(name))
}

// maxQueryLimit is the maximum allowed value for limit query parameters.
const maxQueryLimit = 1000

func queryInt(r *http.Request, key string, defaultVal int) int {
	if v := r.URL.Query().Get(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return defaultVal
}

// maxQueryOffset prevents absurdly large offset values that cause expensive sequential scans.
const maxQueryOffset = 100_000

// queryOffset returns a bounded, non-negative offset from query params.
func queryOffset(r *http.Request) int {
	offset := queryInt(r, "offset", 0)
	if offset < 0 {
		return 0
	}
	if offset > maxQueryOffset {
		return maxQueryOffset
	}
	return offset
}

// queryLimit returns a bounded limit value from query params.
// Values are clamped to [1, maxQueryLimit].
func queryLimit(r *http.Request, defaultVal int) int {
	limit := queryInt(r, "limit", defaultVal)
	if limit < 1 {
		return 1
	}
	if limit > maxQueryLimit {
		return maxQueryLimit
	}
	return limit
}

func queryTime(r *http.Request, key string) (*time.Time, error) {
	v := r.URL.Query().Get(key)
	if v == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return nil, fmt.Errorf("invalid '%s': expected RFC3339 format (e.g. 2024-01-01T00:00:00Z)", key)
	}
	utc := t.UTC()
	return &utc, nil
}

// computePagination derives pagination metadata from a query result set,
// correctly handling the case where access-filtering reduced the visible result
// set below the DB total.
//
// When returned < preFilter, some rows were hidden by access control and the
// true total is unknowable without scanning every page — total is nil and
// has_more is estimated conservatively from the page size. Otherwise the DB
// total is exact and returned as a non-nil pointer.
func computePagination(returned, preFilter, limit, offset, dbTotal int) (total *int, hasMore bool) {
	if returned < preFilter {
		return nil, returned == limit
	}
	t := dbTotal
	return &t, offset+returned < dbTotal
}

// writeListJSON writes a standard list response envelope (data array + pagination metadata).
func writeListJSON(w http.ResponseWriter, r *http.Request, items any, total *int, hasMore bool, limit, offset int) {
	writeListResponse(w, r, model.ListResponse{
		Data: items, Total: total, HasMore: hasMore, Limit: limit, Offset: offset,
	})
}

func writeListResponse(w http.ResponseWriter, r *http.Request, response model.ListResponse) {
	response.Meta = model.ResponseMeta{
		RequestID: RequestIDFromContext(r.Context()),
		Timestamp: time.Now().UTC(),
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(response); err != nil {
		slog.Warn("failed to encode list JSON response",
			"error", err,
			"request_id", RequestIDFromContext(r.Context()))
	}
}

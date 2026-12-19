// Package server implements the HTTP API server for Akashi.
package server

import (
	"compress/gzip"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	otelmetric "go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/ctxutil"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/ratelimit"
	"github.com/ashita-ai/akashi/internal/storage"
)

type contextKey string

const (
	contextKeyRequestID          contextKey = "request_id"
	contextKeyAuthInfo           contextKey = "auth_info"
	contextKeyPreAuthRateLimited contextKey = "pre_auth_rate_limited"
)

// requestAuthInfo is a mutable struct injected into the request context by outer
// observability middlewares (tracingMiddleware, loggingMiddleware) and populated
// by authMiddleware once authentication succeeds. Because Go contexts are
// immutable downward, this allows outer middlewares to log and trace the
// authenticated agent_id, role, and scoped_by after next.ServeHTTP returns.
type requestAuthInfo struct {
	AgentID  string
	Role     model.AgentRole
	ScopedBy string
}

// ensureRequestAuthInfo returns the existing *requestAuthInfo from ctx or
// attaches a fresh one to a derived context.
func ensureRequestAuthInfo(ctx context.Context) (context.Context, *requestAuthInfo) {
	if info, ok := ctx.Value(contextKeyAuthInfo).(*requestAuthInfo); ok && info != nil {
		return ctx, info
	}
	info := &requestAuthInfo{}
	return context.WithValue(ctx, contextKeyAuthInfo, info), info
}

// touchLastSeenReq is a request to update agent last_seen and optional API key last_used_at.
type touchLastSeenReq struct {
	orgID    uuid.UUID
	agentID  string
	apiKeyID *uuid.UUID
}

// touchLastSeenPool manages a bounded worker pool for asynchronous TouchLastSeen
// and TouchAPIKeyLastUsed updates. Scoped per Server instance so workers exit
// cleanly during Server.Shutdown rather than leaking package-global goroutines.
type touchLastSeenPool struct {
	ch     chan touchLastSeenReq
	wg     sync.WaitGroup
	mu     sync.RWMutex
	closed bool
}

// newTouchLastSeenPool creates and starts a bounded worker pool draining
// TouchLastSeen updates. Returns nil when db is nil or workers <= 0.
func newTouchLastSeenPool(db *storage.DB, workers int) *touchLastSeenPool {
	if db == nil || workers <= 0 {
		return nil
	}
	p := &touchLastSeenPool{
		ch: make(chan touchLastSeenReq, 256),
	}
	for range workers {
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			for req := range p.ch {
				bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				if err := db.TouchLastSeen(bgCtx, req.orgID, req.agentID); err != nil {
					slog.Warn("failed to update agent last_seen", "agent_id", req.agentID, "error", err)
				}
				if req.apiKeyID != nil {
					if err := db.TouchAPIKeyLastUsed(bgCtx, req.orgID, *req.apiKeyID); err != nil {
						slog.Warn("failed to update api key last_used_at", "key_id", req.apiKeyID, "error", err)
					}
				}
				cancel()
			}
		}()
	}
	return p
}

// Enqueue submits a touch request without blocking. Drops silently if the pool
// is nil, already closed, or its buffer is full.
func (p *touchLastSeenPool) Enqueue(req touchLastSeenReq) {
	if p == nil {
		return
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.closed {
		return
	}
	select {
	case p.ch <- req:
	default:
		// Channel full — drop the update silently. Under sustained load
		// this is expected; the most recent update wins anyway.
	}
}

// Close closes the pool channel and waits for all workers to finish draining.
// Safe to call on nil or multiple times.
func (p *touchLastSeenPool) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		close(p.ch)
	}
	p.mu.Unlock()
	p.wg.Wait()
}

// RequestIDFromContext extracts the request ID from the context.
func RequestIDFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(contextKeyRequestID).(string); ok {
		return v
	}
	return ""
}

// ClaimsFromContext extracts the JWT claims from the context.
// Delegates to ctxutil so MCP tools can use the same accessor.
func ClaimsFromContext(ctx context.Context) *auth.Claims {
	return ctxutil.ClaimsFromContext(ctx)
}

// OrgIDFromContext extracts the org_id from the context (set from JWT claims).
// Delegates to ctxutil so MCP tools can use the same accessor.
func OrgIDFromContext(ctx context.Context) uuid.UUID {
	return ctxutil.OrgIDFromContext(ctx)
}

// requestIDMiddleware assigns a unique request ID to each request.
// Client-supplied IDs are accepted if they are reasonable length (≤128 chars)
// and contain only printable ASCII. Otherwise, a fresh UUID is generated.
func requestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqID := r.Header.Get("X-Request-ID")
		if !isValidRequestID(reqID) {
			reqID = uuid.New().String()
		}
		ctx := context.WithValue(r.Context(), contextKeyRequestID, reqID)
		w.Header().Set("X-Request-ID", reqID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// isValidRequestID checks that a client-supplied request ID is safe to log and echo.
func isValidRequestID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c < 0x20 || c > 0x7e { // reject control chars and non-ASCII
			return false
		}
	}
	return true
}

// loggingMiddleware logs each request with structured fields.
func loggingMiddleware(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ctx, authInfo := ensureRequestAuthInfo(r.Context())
		wrapped := &statusWriter{ResponseWriter: w, statusCode: http.StatusOK}
		next.ServeHTTP(wrapped, r.WithContext(ctx))

		attrs := []any{
			"method", r.Method,
			"path", r.URL.Path,
			"status", wrapped.statusCode,
			"duration_ms", time.Since(start).Milliseconds(),
			"request_id", RequestIDFromContext(ctx),
		}
		if tid := traceIDFromContext(ctx); tid != "" {
			attrs = append(attrs, "trace_id", tid)
		}
		agentID := authInfo.AgentID
		role := authInfo.Role
		scopedBy := authInfo.ScopedBy
		if agentID == "" {
			if claims := ClaimsFromContext(ctx); claims != nil {
				agentID = claims.AgentID
				role = claims.Role
				scopedBy = claims.ScopedBy
			}
		}
		if agentID != "" {
			attrs = append(attrs, "agent_id", agentID)
			if role != "" {
				attrs = append(attrs, "role", string(role))
			}
			if scopedBy != "" {
				attrs = append(attrs, "scoped_by", scopedBy)
			}
		}

		level := slog.LevelInfo
		if wrapped.statusCode >= 500 {
			level = slog.LevelError
		} else if wrapped.statusCode >= 400 {
			level = slog.LevelWarn
		}
		logger.Log(ctx, level, "http request", attrs...)
	})
}

type statusWriter struct {
	http.ResponseWriter
	statusCode  int
	wroteHeader bool
}

func (w *statusWriter) WriteHeader(code int) {
	if w.wroteHeader {
		// Subsequent calls (e.g. SSE handler error after 200 flush) are
		// no-ops. We keep the first status code since that's what the
		// client actually received.
		return
	}
	w.wroteHeader = true
	w.statusCode = code
	w.ResponseWriter.WriteHeader(code)
}

// Flush implements http.Flusher so SSE works through the middleware chain.
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap returns the underlying ResponseWriter, enabling http.ResponseController
// and other Go 1.20+ features (Hijack, SetReadDeadline, etc.) to find it.
func (w *statusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

var (
	tracer           = otel.Tracer("akashi/http")
	httpMeter        = otel.GetMeterProvider().Meter("akashi/http")
	httpRequestCount otelmetric.Int64Counter
	httpDuration     otelmetric.Float64Histogram
)

func init() {
	var err error
	httpRequestCount, err = httpMeter.Int64Counter("http.server.request_count")
	if err != nil {
		slog.Warn("middleware: failed to create http.server.request_count metric, using fallback", "error", err)
		httpRequestCount, _ = httpMeter.Int64Counter("http.server.request_count.fallback")
	}
	httpDuration, err = httpMeter.Float64Histogram("http.server.duration",
		otelmetric.WithUnit("ms"))
	if err != nil {
		slog.Warn("middleware: failed to create http.server.duration metric, using fallback", "error", err)
		httpDuration, _ = httpMeter.Float64Histogram("http.server.duration.fallback",
			otelmetric.WithUnit("ms"))
	}
}

// routePattern extracts the registered mux pattern for metrics/spans.
// Falls back to method + first two path segments if the pattern is empty
// (e.g., for middleware-handled paths like /health that resolve before the mux).
func routePattern(r *http.Request) string {
	if pat := r.Pattern; pat != "" {
		return pat
	}
	// Fallback: use the first two path segments to bound cardinality.
	parts := strings.SplitN(r.URL.Path, "/", 4)
	if len(parts) >= 3 {
		return r.Method + " /" + parts[1] + "/" + parts[2]
	}
	return r.Method + " " + r.URL.Path
}

// tracingMiddleware creates an OTEL span for each HTTP request
// and records request count and duration metrics. The span name and
// metric labels use the mux route pattern (e.g., "GET /v1/runs/{run_id}")
// instead of the resolved URL path to avoid unbounded OTEL cardinality.
func tracingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Attach mutable auth info holder so inner authMiddleware can report
		// authenticated identity back up to this outer span/metrics layer.
		baseCtx, authInfo := ensureRequestAuthInfo(r.Context())

		// Start the span with a generic name; we update it after mux dispatch
		// once r.Pattern is populated.
		ctx, span := tracer.Start(baseCtx, "http.request",
			trace.WithAttributes(
				attribute.String("http.method", r.Method),
				attribute.String("http.url", r.URL.Path),
				attribute.String("http.request_id", RequestIDFromContext(baseCtx)),
			),
		)
		defer span.End()

		// Inject trace context into response headers so clients can correlate
		// their downstream operations with Akashi's server-side trace.
		otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(w.Header()))

		start := time.Now()

		// Reuse an existing statusWriter if the logging middleware already
		// wrapped the ResponseWriter (avoids one allocation per request).
		sw, ok := w.(*statusWriter)
		if !ok {
			sw = &statusWriter{ResponseWriter: w, statusCode: http.StatusOK}
		}
		next.ServeHTTP(sw, r.WithContext(ctx))

		// After mux dispatch, r.Pattern is available.
		pattern := routePattern(r)
		span.SetName(pattern)

		duration := time.Since(start)
		statusStr := strconv.Itoa(sw.statusCode)

		span.SetAttributes(
			attribute.Int("http.status_code", sw.statusCode),
		)

		attrs := []attribute.KeyValue{
			attribute.String("http.method", r.Method),
			attribute.String("http.route", pattern),
			attribute.String("http.status_code", statusStr),
		}

		agentID := authInfo.AgentID
		role := authInfo.Role
		if agentID == "" {
			if claims := ClaimsFromContext(ctx); claims != nil {
				agentID = claims.AgentID
				role = claims.Role
			}
		}
		if agentID != "" {
			span.SetAttributes(
				attribute.String("akashi.agent_id", agentID),
				attribute.String("akashi.role", string(role)),
			)
			attrs = append(attrs, attribute.String("akashi.agent_id", agentID))
		}

		// Record metrics using pre-created instruments (no per-request allocation).
		httpRequestCount.Add(ctx, 1, otelmetric.WithAttributes(attrs...))
		httpDuration.Record(ctx, float64(duration.Milliseconds()), otelmetric.WithAttributes(attrs...))
	})
}

// traceIDFromContext extracts the OTEL trace ID from the context, if any.
func traceIDFromContext(ctx context.Context) string {
	sc := trace.SpanContextFromContext(ctx)
	if sc.HasTraceID() {
		return sc.TraceID().String()
	}
	return ""
}

// baggageMiddleware extracts the akashi.context_id OTEL baggage member (if present)
// and sets it as a span attribute. This enables cross-service correlation: a calling
// service can pass its Akashi run ID via OTEL baggage, and the span will include it.
func baggageMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bag := baggage.FromContext(r.Context())
		if member := bag.Member("akashi.context_id"); member.Value() != "" {
			span := trace.SpanFromContext(r.Context())
			span.SetAttributes(attribute.String("akashi.context_id", member.Value()))
		}
		next.ServeHTTP(w, r)
	})
}

// pathNeedsAuth returns true if the request path requires valid credentials.
// Public endpoints such as /mcp/info (unauthenticated MCP discovery), /health,
// /readyz, /config, /auth/*, and SPA assets return false.
func pathNeedsAuth(p string) bool {
	if p == "/mcp/info" {
		return false
	}
	if strings.HasPrefix(p, "/v1/") {
		return true
	}
	return p == "/mcp" || strings.HasPrefix(p, "/mcp/")
}

// authMiddleware validates JWT tokens or API keys and populates context with claims.
// Only paths matching pathNeedsAuth (/v1/*, /mcp, /mcp/* excluding /mcp/info)
// require valid credentials. All other paths (SPA static assets, /auth/token,
// /health, /mcp/info, etc.) pass through without authentication.
//
// Supported authorization schemes:
//   - Bearer <jwt>           — standard JWT (fast, Ed25519 signature check)
//   - ApiKey <agent_id>:<key> — direct API key auth (Argon2 verify per request,
//     suitable for MCP clients and machine-to-machine integrations where token
//     refresh is impractical)
func authMiddleware(jwtMgr *auth.JWTManager, db *storage.DB, next http.Handler) http.Handler {
	return authMiddlewareWithTouchPool(jwtMgr, db, nil, next)
}

func authMiddlewareWithTouchPool(jwtMgr *auth.JWTManager, db *storage.DB, touchPool *touchLastSeenPool, next http.Handler) http.Handler {
	return authMiddlewareWithOptions(jwtMgr, db, touchPool, nil, nil, false, next)
}

func authMiddlewareWithOptions(jwtMgr *auth.JWTManager, db *storage.DB, touchPool *touchLastSeenPool, limiter ratelimit.Limiter, logger *slog.Logger, trustProxy bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !pathNeedsAuth(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		// All authenticated-prefix paths require valid credentials.
		authHeader := r.Header.Get("Authorization")
		if authHeader == "" {
			writeError(w, r, http.StatusUnauthorized, model.ErrCodeUnauthorized, "missing authorization header")
			return
		}

		parts := strings.SplitN(authHeader, " ", 2)
		if len(parts) != 2 {
			writeError(w, r, http.StatusUnauthorized, model.ErrCodeUnauthorized, "invalid authorization format")
			return
		}

		scheme := parts[0]
		credential := parts[1]

		var claims *auth.Claims

		switch {
		case strings.EqualFold(scheme, "Bearer"):
			var err error
			claims, err = jwtMgr.ValidateToken(credential)
			if err != nil {
				// Compact Bearer tokens bypass preAuthRateLimitMiddleware; charge
				// the IP rate limiter once on invalid signature to prevent unthrottled
				// 401 floods without double-charging malformed tokens.
				if limiter != nil && hasCompactJWTShape(credential) {
					key := "ip:" + clientIP(r, trustProxy)
					res, limErr := limiter.Allow(r.Context(), key)
					if limErr != nil {
						if logger != nil {
							logger.Warn("bearer auth failure rate limiter error, permitting 401",
								"error", limErr,
								"key", key,
								"request_id", RequestIDFromContext(r.Context()))
						}
					} else {
						setRateLimitHeaders(w, res)
						if !res.Allowed {
							w.Header().Set("Retry-After", retryAfterSeconds(res))
							if logger != nil {
								logger.Warn("pre-auth rate limit exceeded on invalid bearer token",
									"key", key,
									"path", r.URL.Path,
									"request_id", RequestIDFromContext(r.Context()))
							}
							writeError(w, r, http.StatusTooManyRequests, model.ErrCodeRateLimited, "rate limit exceeded")
							return
						}
					}
				}
				writeError(w, r, http.StatusUnauthorized, model.ErrCodeUnauthorized, "invalid or expired token")
				return
			}

		case strings.EqualFold(scheme, "ApiKey"):
			var err error
			claims, err = verifyAPIKey(r.Context(), db, credential, r.Header.Get("X-Akashi-Org-ID"))
			if err != nil {
				writeError(w, r, http.StatusUnauthorized, model.ErrCodeUnauthorized, "invalid api key")
				return
			}

		default:
			writeError(w, r, http.StatusUnauthorized, model.ErrCodeUnauthorized,
				"unsupported authorization scheme (use Bearer or ApiKey)")
			return
		}

		if info, ok := r.Context().Value(contextKeyAuthInfo).(*requestAuthInfo); ok && info != nil {
			info.AgentID = claims.AgentID
			info.Role = claims.Role
			info.ScopedBy = claims.ScopedBy
		}

		ctx := ctxutil.WithClaims(r.Context(), claims)

		// Update last_seen (agent) and last_used_at (key) asynchronously.
		// Best-effort — uses the server-owned bounded worker pool.
		touchPool.Enqueue(touchLastSeenReq{
			orgID:    claims.OrgID,
			agentID:  claims.AgentID,
			apiKeyID: claims.APIKeyID,
		})

		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// verifyAPIKey authenticates a request using "ApiKey agent_id:secret" credentials.
// Delegates to the shared authenticateAPIKey helper and synthesizes auth.Claims.
func verifyAPIKey(ctx context.Context, db *storage.DB, credential, orgHeader string) (*auth.Claims, error) {
	// Parse "agent_id:api_key" — agent_ids cannot contain colons (validated on creation).
	colonIdx := strings.IndexByte(credential, ':')
	if colonIdx < 1 || colonIdx == len(credential)-1 {
		_ = auth.DummyVerifyContext(ctx) // Timing: burn Argon2 time so format errors aren't faster than auth failures.
		return nil, fmt.Errorf("invalid api key format")
	}
	agentID := credential[:colonIdx]
	apiKey := credential[colonIdx+1:]

	agent, keyID, err := authenticateAPIKey(ctx, db, agentID, apiKey, orgHeader)
	if err != nil {
		return nil, err
	}
	claims := &auth.Claims{
		AgentID:  agent.AgentID,
		OrgID:    agent.OrgID,
		Role:     agent.Role,
		APIKeyID: keyID,
	}
	claims.Subject = agent.ID.String()
	return claims, nil
}

// authenticateAPIKey is the single shared credential verifier used by both
// POST /auth/token (HandleAuthToken) and ApiKey header auth (verifyAPIKey).
//
// Checks the managed api_keys table first (using prefix index lookup for ak_
// keys via GetAPIKeysByPrefixAndAgent so multi-org keys never collide on LIMIT 1),
// then falls back to legacy agents.api_key_hash. Uses VerifyAPIKeyContext /
// DummyVerifyContext so Argon2id calls respect the concurrency semaphore and
// request cancellation.
//
// Timing-attack resistance: every non-canceled failure path executes at least
// one Argon2id comparison (setting verified = true ONLY when VerifyAPIKeyContext
// actually runs, never merely because candidate rows existed).
func authenticateAPIKey(ctx context.Context, db *storage.DB, agentID, apiKey, orgHeader string) (*model.Agent, *uuid.UUID, error) {
	if agentID == "" || apiKey == "" {
		_ = auth.DummyVerifyContext(ctx)
		return nil, nil, fmt.Errorf("invalid api key format")
	}

	var requestedOrg *uuid.UUID
	if trimmed := strings.TrimSpace(orgHeader); trimmed != "" {
		orgID, parseErr := uuid.Parse(trimmed)
		if parseErr != nil {
			_ = auth.DummyVerifyContext(ctx) // Timing: burn Argon2 time so org-parse errors aren't faster than auth failures.
			return nil, nil, fmt.Errorf("invalid org header")
		}
		requestedOrg = &orgID
	}

	verified := false

	// Phase 1: check managed api_keys table.
	// Optimization: for ak_-format keys, use GetAPIKeysByPrefixAndAgent (with
	// optional org filter) so all matching rows across orgs are checked without
	// LIMIT 1 collisions. For non-ak_ keys (legacy format), scan active keys.
	var managedKeys []model.APIKey
	if prefix, _, parseErr := model.ParseRawKey(apiKey); parseErr == nil {
		var dbErr error
		managedKeys, dbErr = db.GetAPIKeysByPrefixAndAgent(ctx, agentID, prefix, requestedOrg)
		if dbErr != nil {
			slog.Warn("auth: failed to query managed api keys by prefix", "agent_id", agentID, "error", dbErr)
		}
	} else {
		var dbErr error
		managedKeys, dbErr = db.GetActiveAPIKeysByAgentIDGlobal(ctx, agentID)
		if dbErr != nil {
			slog.Warn("auth: failed to query active managed api keys", "agent_id", agentID, "error", dbErr)
		}
	}

	for _, k := range managedKeys {
		if requestedOrg != nil && k.OrgID != *requestedOrg {
			continue
		}
		valid, verr := auth.VerifyAPIKeyContext(ctx, apiKey, k.KeyHash)
		if verr != nil {
			if errors.Is(verr, context.Canceled) || errors.Is(verr, context.DeadlineExceeded) {
				return nil, nil, verr
			}
			continue
		}
		verified = true
		if !valid {
			continue
		}
		// Matched a managed key — look up the agent to get role and UUID.
		agent, err := db.GetAgentByAgentID(ctx, k.OrgID, k.AgentID)
		if err != nil {
			continue
		}
		kid := k.ID
		return &agent, &kid, nil
	}

	// Phase 2: fall back to legacy agents.api_key_hash.
	agents, err := db.GetAgentsByAgentIDGlobal(ctx, agentID)
	if err != nil {
		if !verified {
			_ = auth.DummyVerifyContext(ctx)
		}
		return nil, nil, fmt.Errorf("invalid credentials")
	}

	if requestedOrg == nil && len(agents) > 1 && !verified {
		_ = auth.DummyVerifyContext(ctx) // Timing: no Argon2 ran yet, burn time before returning.
		return nil, nil, fmt.Errorf("org header required for ambiguous agent_id")
	}

	for i := range agents {
		a := &agents[i]
		if requestedOrg != nil && a.OrgID != *requestedOrg {
			continue
		}
		if a.APIKeyHash == nil {
			continue
		}
		valid, verr := auth.VerifyAPIKeyContext(ctx, apiKey, *a.APIKeyHash)
		if verr != nil {
			if errors.Is(verr, context.Canceled) || errors.Is(verr, context.DeadlineExceeded) {
				return nil, nil, verr
			}
			continue
		}
		verified = true
		if !valid {
			continue
		}
		return a, nil, nil
	}

	// Timing: if neither phase actually ran an Argon2 comparison, burn time now.
	if !verified {
		_ = auth.DummyVerifyContext(ctx)
	}
	return nil, nil, fmt.Errorf("invalid credentials")
}

// requireRole returns middleware that enforces a minimum role level.
//
// The hierarchy has five levels, not three (model.RoleRank):
//
//	platform_admin (5) > org_owner (4) > admin (3) > agent (2) > reader (1)
//
// Pick the lowest role that is still correct. admin is NOT the ceiling: erasure
// is gated on org_owner (server.go:172) because it is irreversible, and a
// destructive endpoint documented as "admin-only" is under-gated by two levels.
func requireRole(minRole model.AgentRole) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims := ClaimsFromContext(r.Context())
			if claims == nil {
				writeError(w, r, http.StatusUnauthorized, model.ErrCodeUnauthorized, "no claims in context")
				return
			}
			if !model.RoleAtLeast(claims.Role, minRole) {
				writeError(w, r, http.StatusForbidden, model.ErrCodeForbidden, "insufficient permissions")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// writeJSON writes a JSON response with the standard envelope.
func writeJSON(w http.ResponseWriter, r *http.Request, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(model.APIResponse{
		Data: data,
		Meta: model.ResponseMeta{
			RequestID: RequestIDFromContext(r.Context()),
			Timestamp: time.Now().UTC(),
		},
	}); err != nil {
		slog.Warn("failed to encode JSON response",
			"error", err,
			"request_id", RequestIDFromContext(r.Context()))
	}
}

// writeError writes a JSON error response with the standard envelope.
func writeError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	writeErrorWithDetails(w, r, status, code, message, nil)
}

// writeErrorWithDetails writes a JSON error response with structured details
// attached under the `details` field. Used when the caller needs to surface
// actionable fields (e.g. completeness score and threshold for the #715 gate)
// alongside the human-readable message.
func writeErrorWithDetails(w http.ResponseWriter, r *http.Request, status int, code, message string, details any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(model.APIError{
		Error: model.ErrorDetail{Code: code, Message: message, Details: details},
		Meta: model.ResponseMeta{
			RequestID: RequestIDFromContext(r.Context()),
			Timestamp: time.Now().UTC(),
		},
	}); err != nil {
		slog.Warn("failed to encode JSON error response",
			"error", err,
			"request_id", RequestIDFromContext(r.Context()))
	}
}

// writeInternalError logs the underlying error and writes a generic 500 response.
// This ensures every internal server error is visible in server logs for debugging,
// without leaking internal details to the client.
func (h *Handlers) writeInternalError(w http.ResponseWriter, r *http.Request, msg string, err error) {
	h.logger.Error(msg,
		"error", err,
		"method", r.Method,
		"path", r.URL.Path,
		"request_id", RequestIDFromContext(r.Context()))
	writeError(w, r, http.StatusInternalServerError, model.ErrCodeInternalError, msg)
}

// recoveryMiddleware catches panics in downstream handlers, logs the stack trace,
// and returns a 500 error instead of crashing the server.
func recoveryMiddleware(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				logger.Error("panic recovered",
					"error", rec,
					"stack", string(debug.Stack()),
					"method", r.Method,
					"path", r.URL.Path,
					"request_id", RequestIDFromContext(r.Context()),
				)
				writeError(w, r, http.StatusInternalServerError, model.ErrCodeInternalError, "internal server error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// clientIP returns the client IP for rate limiting. When trustProxy is true and
// X-Forwarded-For is present, extracts the rightmost non-empty entry (the address
// appended by the trusted reverse proxy, which cannot be spoofed by the client).
// Otherwise uses r.RemoteAddr. Only enable trustProxy when behind a trusted
// reverse proxy.
func clientIP(r *http.Request, trustProxy bool) string {
	if trustProxy {
		values := r.Header.Values("X-Forwarded-For")
		for i := len(values) - 1; i >= 0; i-- {
			parts := strings.Split(values[i], ",")
			for j := len(parts) - 1; j >= 0; j-- {
				if ip := strings.TrimSpace(parts[j]); ip != "" {
					return ip
				}
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	if host == "" {
		return r.RemoteAddr
	}
	return host
}

// setRateLimitHeaders writes X-RateLimit-* headers from a ratelimit.Result.
// Skipped when Limit is 0 (NoopLimiter / rate limiting disabled).
func setRateLimitHeaders(w http.ResponseWriter, res ratelimit.Result) {
	if res.Limit == 0 {
		return
	}
	w.Header().Set("X-RateLimit-Limit", strconv.Itoa(res.Limit))
	w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(res.Remaining))
	if !res.ResetAt.IsZero() {
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(res.ResetAt.Unix(), 10))
	}
}

// retryAfterSeconds returns the Retry-After header value from a denied Result.
// Falls back to "1" if the duration is zero or sub-second.
func retryAfterSeconds(res ratelimit.Result) string {
	if s := int64(res.RetryAfter.Seconds()); s > 0 {
		return strconv.FormatInt(s, 10)
	}
	return "1"
}

// hasCompactJWTShape reports whether token has the three non-empty dot-separated
// segments of a compact JWS/JWT. Non-JWT strings (e.g. "Bearer x") are rate-limited
// by IP before reaching authMiddleware.
func hasCompactJWTShape(token string) bool {
	i := strings.IndexByte(token, '.')
	if i <= 0 {
		return false
	}
	rest := token[i+1:]
	j := strings.IndexByte(rest, '.')
	if j <= 0 || j == len(rest)-1 {
		return false
	}
	return strings.IndexByte(rest[j+1:], '.') == -1
}

// preAuthRateLimitMiddleware applies IP-based rate limiting BEFORE authMiddleware
// for requests that do not carry a compact Bearer JWT on authenticated routes (i.e.,
// ApiKey requests, unauthenticated requests, malformed Bearer headers, and /auth/token).
// This prevents unauthenticated or ApiKey credential floods from burning Argon2id CPU
// before rate limiting can reject them, while preserving Bearer JWT per-agent and
// platform_admin rate-limit semantics in the inner rateLimitMiddleware.
func preAuthRateLimitMiddleware(limiter ratelimit.Limiter, logger *slog.Logger, trustProxy bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Authenticated routes using compact Bearer JWTs run cheap Ed25519
		// verification in authMiddleware (which charges the IP limiter on invalid
		// signatures) and per-agent/key limiting in the inner rateLimitMiddleware.
		authHeader := r.Header.Get("Authorization")
		if pathNeedsAuth(r.URL.Path) && len(authHeader) >= 7 && strings.EqualFold(authHeader[:7], "Bearer ") && hasCompactJWTShape(authHeader[7:]) {
			next.ServeHTTP(w, r)
			return
		}

		key := "ip:" + clientIP(r, trustProxy)
		res, err := limiter.Allow(r.Context(), key)
		if err != nil {
			logger.Warn("pre-auth rate limiter error, permitting request",
				"error", err,
				"key", key,
				"request_id", RequestIDFromContext(r.Context()))
			next.ServeHTTP(w, r)
			return
		}
		setRateLimitHeaders(w, res)
		if !res.Allowed {
			w.Header().Set("Retry-After", retryAfterSeconds(res))
			writeError(w, r, http.StatusTooManyRequests, model.ErrCodeRateLimited, "rate limit exceeded")
			return
		}

		ctx := context.WithValue(r.Context(), contextKeyPreAuthRateLimited, true)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// rateLimitMiddleware enforces per-key rate limiting on all requests.
// Unauthenticated paths use IP-based keys (skipped if already charged by
// preAuthRateLimitMiddleware); authenticated paths use per-agent or per-API-key
// keys. Platform admins bypass rate limiting.
// On limiter error, the request is permitted (fail-open).
//
// All responses (both allowed and denied) include X-RateLimit-* headers
// so clients can implement proactive throttling.
func rateLimitMiddleware(limiter ratelimit.Limiter, logger *slog.Logger, trustProxy bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := ctxutil.ClaimsFromContext(r.Context())
		if claims == nil {
			if already, _ := r.Context().Value(contextKeyPreAuthRateLimited).(bool); already {
				next.ServeHTTP(w, r)
				return
			}
			// Unauthenticated path — apply IP-based rate limiting to protect
			// endpoints like /auth/token from brute-force attacks.
			key := "ip:" + clientIP(r, trustProxy)
			res, err := limiter.Allow(r.Context(), key)
			if err == nil {
				setRateLimitHeaders(w, res)
				if !res.Allowed {
					w.Header().Set("Retry-After", retryAfterSeconds(res))
					writeError(w, r, http.StatusTooManyRequests, model.ErrCodeRateLimited, "rate limit exceeded")
					return
				}
			}
			next.ServeHTTP(w, r)
			return
		}

		// Platform admins bypass rate limiting.
		if claims.Role == model.RolePlatformAdmin {
			next.ServeHTTP(w, r)
			return
		}

		// Use per-key rate limiting when a managed API key is identified,
		// otherwise fall back to per-agent limiting.
		var key string
		if claims.APIKeyID != nil {
			key = "org:" + claims.OrgID.String() + ":key:" + claims.APIKeyID.String()
		} else {
			key = "org:" + claims.OrgID.String() + ":agent:" + claims.AgentID
		}
		res, err := limiter.Allow(r.Context(), key)
		if err != nil {
			// Fail-open: a broken limiter should not block all traffic.
			logger.Warn("rate limiter error, permitting request",
				"error", err,
				"key", key,
				"request_id", RequestIDFromContext(r.Context()))
			next.ServeHTTP(w, r)
			return
		}
		setRateLimitHeaders(w, res)
		if !res.Allowed {
			w.Header().Set("Retry-After", retryAfterSeconds(res))
			writeError(w, r, http.StatusTooManyRequests, model.ErrCodeRateLimited, "rate limit exceeded")
			return
		}

		next.ServeHTTP(w, r)
	})
}

// corsMiddleware handles CORS preflight requests and sets response headers.
// Only origins listed in allowedOrigins are reflected. A single entry of "*"
// permits any origin (suitable for development or APIs using only bearer tokens).
func corsMiddleware(allowedOrigins []string, next http.Handler) http.Handler {
	// Pre-compute a set for O(1) lookup.
	originSet := make(map[string]bool, len(allowedOrigins))
	allowAll := false
	for _, o := range allowedOrigins {
		if o == "*" {
			allowAll = true
			break
		}
		originSet[o] = true
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		// Always set Vary: Origin so caches know the response varies by origin,
		// even when the request origin doesn't match the allowlist.
		w.Header().Set("Vary", "Origin")
		if origin != "" && (allowAll || originSet[origin]) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Request-ID, Idempotency-Key, X-Akashi-Session, X-Akashi-Org-ID, X-Model")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, PATCH, OPTIONS")
			w.Header().Set("Access-Control-Max-Age", "86400")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// securityHeadersMiddleware adds standard security response headers.
func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; font-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'")
		w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=()")
		next.ServeHTTP(w, r)
	})
}

// localhostOnly restricts an endpoint to loopback addresses (127.0.0.1, ::1).
// When trustProxy is true, a loopback TCP peer behind a local reverse proxy
// must also report a loopback client IP; otherwise remote traffic forwarded
// through localhost must present a valid X-Akashi-Hook-Key.
// If AKASHI_HOOKS_API_KEY is configured, non-loopback requests are permitted when
// the X-Akashi-Hook-Key header matches. Returns 403 otherwise.
func localhostOnly(apiKey string, trustProxy bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isLoopbackRemoteAddr(r.RemoteAddr) && (!trustProxy || isLoopbackIP(clientIP(r, true))) {
			next.ServeHTTP(w, r)
			return
		}
		if apiKey != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Akashi-Hook-Key")), []byte(apiKey)) == 1 {
			next.ServeHTTP(w, r)
			return
		}
		writeError(w, r, http.StatusForbidden, model.ErrCodeForbidden, "hook endpoints are localhost-only")
	})
}

// gzipWriterPool reuses gzip.Writer instances across requests to avoid
// allocating ~32KB of internal buffers per gzip-eligible request.
var gzipWriterPool = sync.Pool{
	New: func() any {
		gz, _ := gzip.NewWriterLevel(nil, gzip.BestSpeed)
		return gz
	},
}

// gzipMiddleware compresses JSON API responses for clients that accept gzip.
// Uses BestSpeed to minimize CPU overhead on hot paths (check, trace).
// The underlying gzip.Writer is lazily initialized on the first non-empty Write
// so 204 No Content, 304 Not Modified, HEAD, and empty-body responses never
// carry a Content-Encoding header or a 20-byte gzip trailer.
func gzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Skip SSE streams, MCP transport, and HEAD requests.
		if r.URL.Path == "/v1/subscribe" || r.URL.Path == "/mcp" || r.Method == http.MethodHead {
			next.ServeHTTP(w, r)
			return
		}
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}

		// Preserve existing Vary headers (e.g. Vary: Origin from corsMiddleware).
		w.Header().Add("Vary", "Accept-Encoding")

		gw := &gzipResponseWriter{ResponseWriter: w}
		defer gw.Close()

		next.ServeHTTP(gw, r)
	})
}

// gzipResponseWriter wraps http.ResponseWriter to lazily pipe non-empty
// response bodies through a pooled gzip.Writer.
type gzipResponseWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	statusCode  int
	wroteHeader bool
	headerSent  bool
	noBody      bool
}

func (g *gzipResponseWriter) WriteHeader(statusCode int) {
	if g.wroteHeader {
		return
	}
	g.wroteHeader = true
	g.statusCode = statusCode
	if (statusCode >= 100 && statusCode < 200) || statusCode == http.StatusNoContent || statusCode == http.StatusNotModified {
		g.noBody = true
		g.headerSent = true
		g.ResponseWriter.WriteHeader(statusCode)
	}
}

func (g *gzipResponseWriter) Write(b []byte) (int, error) {
	if g.noBody {
		return 0, http.ErrBodyNotAllowed
	}
	if len(b) == 0 {
		return 0, nil
	}
	// If headers were already flushed uncompressed (e.g. Flush() called before
	// first Write), continue writing uncompressed to match response headers.
	if g.headerSent && g.gz == nil {
		return g.ResponseWriter.Write(b)
	}
	if g.gz == nil {
		h := g.Header()
		h.Set("Content-Encoding", "gzip")
		h.Del("Content-Length")
		if h.Get("Content-Type") == "" {
			h.Set("Content-Type", http.DetectContentType(b))
		}
		if !g.wroteHeader {
			g.wroteHeader = true
			g.statusCode = http.StatusOK
		}
		g.headerSent = true
		g.ResponseWriter.WriteHeader(g.statusCode)

		gz := gzipWriterPool.Get().(*gzip.Writer)
		gz.Reset(g.ResponseWriter)
		g.gz = gz
	}
	return g.gz.Write(b)
}

// Flush implements http.Flusher so streaming responses work through gzipMiddleware.
func (g *gzipResponseWriter) Flush() {
	if g.gz != nil {
		_ = g.gz.Flush()
	} else if !g.headerSent {
		if !g.wroteHeader {
			g.wroteHeader = true
			g.statusCode = http.StatusOK
		}
		g.headerSent = true
		g.ResponseWriter.WriteHeader(g.statusCode)
	}
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap returns the underlying ResponseWriter for http.ResponseController.
func (g *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return g.ResponseWriter
}

// Close finalizes the gzip stream (if initialized) and returns the writer to
// the pool, or flushes a deferred body-less status header.
func (g *gzipResponseWriter) Close() {
	if g.gz != nil {
		_ = g.gz.Close()
		gzipWriterPool.Put(g.gz)
		g.gz = nil
	} else if g.wroteHeader && !g.headerSent {
		g.headerSent = true
		g.ResponseWriter.WriteHeader(g.statusCode)
	}
}

// errBodyTooLarge is returned by decodeJSON when the request body exceeds maxBytes.
// Callers must respond with 413 Request Entity Too Large, not 400 Bad Request.
var errBodyTooLarge = errors.New("request body too large")

// decodeJSON decodes a JSON request body into the target struct.
// Applies MaxBytesReader to prevent unbounded request bodies. The ResponseWriter
// is required so that MaxBytesReader can close the connection on over-limit bodies.
// Returns errBodyTooLarge if the body exceeds maxBytes; returns a JSON parse error
// for malformed input. Use handleDecodeError to respond correctly in either case.
func decodeJSON(w http.ResponseWriter, r *http.Request, target any, maxBytes int64) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return errBodyTooLarge
		}
		return err
	}
	return nil
}

// decodeJSONLenient decodes JSON without rejecting unknown fields.
// Use this for payloads from external systems (e.g. Claude Code hooks)
// where the sender may add new fields at any time.
func decodeJSONLenient(w http.ResponseWriter, r *http.Request, target any, maxBytes int64) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	if err := json.NewDecoder(r.Body).Decode(target); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return errBodyTooLarge
		}
		return err
	}
	return nil
}

// handleDecodeError writes the appropriate HTTP error for a decodeJSON failure.
// Returns 413 for bodies that exceed the size limit, 400 for malformed JSON.
func handleDecodeError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errBodyTooLarge) {
		writeError(w, r, http.StatusRequestEntityTooLarge, model.ErrCodeInvalidInput, "request body too large")
	} else {
		writeError(w, r, http.StatusBadRequest, model.ErrCodeInvalidInput, "invalid request body")
	}
}

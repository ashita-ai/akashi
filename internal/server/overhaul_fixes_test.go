package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/ctxutil"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/ratelimit"
)

func TestHandleTraceRejectsInvalidDecisionBeforeStorage(t *testing.T) {
	for _, tc := range []struct{ decisionType, outcome, want string }{
		{" ", "cache for five minutes", "decision_type is required"},
		{"architecture", " ", "outcome is required"},
		{"architecture", "cache for five minutes", "bound twice"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			data, err := json.Marshal(model.TraceRequest{
				AgentID: "new-agent",
				Decision: model.TraceDecision{
					DecisionType: tc.decisionType, Outcome: tc.outcome, Confidence: 0.7,
					Bindings: []model.TraceBinding{{Parameter: "cache.ttl", Value: "5m"}, {Parameter: "cache_ttl", Value: "10m"}},
				},
			})
			require.NoError(t, err)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/trace", bytes.NewReader(data))
			h := &Handlers{maxRequestBodyBytes: 1 << 20}
			h.HandleTrace(rec, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, rec.Body.String(), tc.want)
		})
	}
}

// --- Gzip middleware fixes ---

func TestGzipMiddleware_LazyInitAndNoBodyStatusCodes(t *testing.T) {
	t.Run("204 No Content writes zero bytes and no Content-Encoding", func(t *testing.T) {
		inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
		handler := gzipMiddleware(inner)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodDelete, "/v1/keys/abc", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		handler.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusNoContent, rec.Code)
		assert.Empty(t, rec.Header().Get("Content-Encoding"))
		assert.Equal(t, 0, rec.Body.Len(), "204 must not contain a 20-byte gzip trailer")
	})

	t.Run("304 Not Modified writes zero bytes and no Content-Encoding", func(t *testing.T) {
		inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotModified)
		})
		handler := gzipMiddleware(inner)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/decisions/recent", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		handler.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusNotModified, rec.Code)
		assert.Empty(t, rec.Header().Get("Content-Encoding"))
		assert.Equal(t, 0, rec.Body.Len())
	})

	t.Run("empty 200 body does not emit gzip trailer", func(t *testing.T) {
		inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		handler := gzipMiddleware(inner)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/empty", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		handler.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Empty(t, rec.Header().Get("Content-Encoding"))
		assert.Equal(t, 0, rec.Body.Len())
	})

	t.Run("non-empty body is gzip compressed and preserves Vary: Origin", func(t *testing.T) {
		inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"hello":"world"}`))
		})
		handler := corsMiddleware([]string{"https://app.example.com"}, gzipMiddleware(inner))

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/test", nil)
		req.Header.Set("Origin", "https://app.example.com")
		req.Header.Set("Accept-Encoding", "gzip")
		handler.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "gzip", rec.Header().Get("Content-Encoding"))
		assert.ElementsMatch(t, []string{"Origin", "Accept-Encoding"}, rec.Header().Values("Vary"))

		gr, err := gzip.NewReader(rec.Body)
		require.NoError(t, err)
		defer func() { _ = gr.Close() }()
		plain, err := io.ReadAll(gr)
		require.NoError(t, err)
		assert.Equal(t, `{"hello":"world"}`, string(plain))
	})

	t.Run("gzipResponseWriter implements Flush and Unwrap", func(t *testing.T) {
		rec := httptest.NewRecorder()
		gw := &gzipResponseWriter{ResponseWriter: rec}
		assert.Equal(t, rec, gw.Unwrap())

		_, err := gw.Write([]byte("chunk-1"))
		require.NoError(t, err)
		gw.Flush()
		assert.True(t, rec.Flushed)
		gw.Close()

		gr, err := gzip.NewReader(rec.Body)
		require.NoError(t, err)
		defer func() { _ = gr.Close() }()
		plain, err := io.ReadAll(gr)
		require.NoError(t, err)
		assert.Equal(t, "chunk-1", string(plain))
	})

	t.Run("Flush before first Write falls back to uncompressed streaming", func(t *testing.T) {
		rec := httptest.NewRecorder()
		gw := &gzipResponseWriter{ResponseWriter: rec}
		gw.WriteHeader(http.StatusOK)
		gw.Flush()
		assert.True(t, rec.Flushed)

		_, err := gw.Write([]byte("plain-stream"))
		require.NoError(t, err)
		gw.Close()

		assert.Empty(t, rec.Header().Get("Content-Encoding"))
		assert.Equal(t, "plain-stream", rec.Body.String())
	})
}

// --- CORS middleware fixes ---

func TestCorsMiddleware_IncludesPUTAndXModel(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := corsMiddleware([]string{"https://app.example.com"}, inner)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodOptions, "/v1/org/settings", nil)
	req.Header.Set("Origin", "https://app.example.com")
	handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNoContent, rec.Code)
	assert.Contains(t, rec.Header().Get("Access-Control-Allow-Methods"), "PUT")
	assert.Contains(t, rec.Header().Get("Access-Control-Allow-Headers"), "X-Model")
}

// --- /mcp/info unauthenticated discovery ---

func TestPathNeedsAuth_MCPInfoExempt(t *testing.T) {
	assert.False(t, pathNeedsAuth("/mcp/info"))
	assert.False(t, pathNeedsAuth("/mcpserver"))
	assert.False(t, pathNeedsAuth("/health"))
	assert.False(t, pathNeedsAuth("/auth/token"))
	assert.True(t, pathNeedsAuth("/mcp"))
	assert.True(t, pathNeedsAuth("/mcp/sse"))
	assert.True(t, pathNeedsAuth("/v1/agents"))
}

func TestServer_MCPInfoUnauthenticatedDiscovery(t *testing.T) {
	jwtMgr, err := auth.NewJWTManager("", "", time.Hour)
	require.NoError(t, err)

	srv := New(ServerConfig{
		JWTMgr:  jwtMgr,
		Logger:  quietLogger(),
		Version: "1.2.3-test",
	})
	defer func() { _ = srv.Shutdown(context.Background()) }()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/mcp/info", nil)
	srv.Handler().ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	var envelope struct {
		Data model.MCPInfoResponse `json:"data"`
	}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&envelope))
	assert.Equal(t, "1.2.3-test", envelope.Data.Version)
	assert.Equal(t, "streamable-http", envelope.Data.Transport)
}

// --- Logging & tracing auth info propagation ---

func TestLoggingAndTracingMiddleware_PropagateAuthInfoFromInnerAuth(t *testing.T) {
	jwtMgr, err := auth.NewJWTManager("", "", time.Hour)
	require.NoError(t, err)

	target := model.Agent{
		ID:      uuid.New(),
		AgentID: "scoped-worker",
		OrgID:   uuid.New(),
		Role:    model.RoleAgent,
	}
	token, _, err := jwtMgr.IssueScopedToken("org-admin", target, 2*time.Minute)
	require.NoError(t, err)

	// Capture structured JSON logs.
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	// Capture OTEL spans via an in-memory exporter.
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prevTP := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	prevTracer := tracer
	tracer = tp.Tracer("akashi/http")
	t.Cleanup(func() {
		tracer = prevTracer
		otel.SetTracerProvider(prevTP)
		_ = tp.Shutdown(context.Background())
	})

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/ping", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	// Exact outer->inner ordering from server.go: tracing -> logging -> auth -> mux.
	handler := tracingMiddleware(
		loggingMiddleware(logger,
			authMiddleware(jwtMgr, nil, mux),
		),
	)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/ping", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)

	// Verify loggingMiddleware recorded agent_id, role, and scoped_by.
	var logEntry map[string]any
	require.NoError(t, json.Unmarshal(logBuf.Bytes(), &logEntry))
	assert.Equal(t, "scoped-worker", logEntry["agent_id"])
	assert.Equal(t, string(model.RoleAgent), logEntry["role"])
	assert.Equal(t, "org-admin", logEntry["scoped_by"])

	// Verify tracingMiddleware recorded akashi.agent_id and akashi.role on the span.
	spans := exporter.GetSpans()
	require.Len(t, spans, 1)
	spanAttrs := make(map[string]string)
	for _, kv := range spans[0].Attributes {
		spanAttrs[string(kv.Key)] = kv.Value.AsString()
	}
	assert.Equal(t, "scoped-worker", spanAttrs["akashi.agent_id"])
	assert.Equal(t, string(model.RoleAgent), spanAttrs["akashi.role"])
}

// --- Pre-auth rate limiting ---

func TestPreAuthRateLimitMiddleware_ThrottlesApiKeyBeforeAuth(t *testing.T) {
	limiter := ratelimit.NewMemoryLimiter(1, 2) // burst 2
	defer func() { _ = limiter.Close() }()

	var authReached atomic.Int32
	fakeAuth := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		authReached.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	})

	handler := preAuthRateLimitMiddleware(limiter, quietLogger(), false, fakeAuth)

	for i := range 4 {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/decisions/recent", nil)
		req.RemoteAddr = "198.51.100.10:5555"
		req.Header.Set("Authorization", "ApiKey admin:wrong-secret")
		handler.ServeHTTP(rec, req)

		if i < 2 {
			assert.Equal(t, http.StatusUnauthorized, rec.Code)
		} else {
			assert.Equal(t, http.StatusTooManyRequests, rec.Code, "flood request %d must be rejected before auth", i+1)
			assert.NotEmpty(t, rec.Header().Get("Retry-After"))
		}
	}
	assert.Equal(t, int32(2), authReached.Load(), "authMiddleware must not be called once pre-auth burst is exhausted")
}

func TestPreAuthRateLimitMiddleware_NoDoubleChargeOnAuthToken(t *testing.T) {
	limiter := ratelimit.NewMemoryLimiter(1, 2) // burst 2
	defer func() { _ = limiter.Close() }()

	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	// Chained exactly like server.go: preAuth -> inner rateLimit -> handler.
	handler := preAuthRateLimitMiddleware(limiter, quietLogger(), false,
		rateLimitMiddleware(limiter, quietLogger(), false, inner))

	// Both burst slots should succeed (if double-charged, the 2nd would 429).
	for i := range 2 {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/auth/token", nil)
		req.RemoteAddr = "198.51.100.20:5555"
		handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code, "request %d should succeed within burst=2", i+1)
	}

	// 3rd request hits 429.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/auth/token", nil)
	req.RemoteAddr = "198.51.100.20:5555"
	handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
}

func TestPreAuthRateLimitMiddleware_BearerJWTPassesToInnerRateLimiter(t *testing.T) {
	limiter := ratelimit.NewMemoryLimiter(1, 1) // burst 1
	defer func() { _ = limiter.Close() }()

	jwtMgr, err := auth.NewJWTManager("", "", time.Hour)
	require.NoError(t, err)
	platformAdminToken, _, err := jwtMgr.IssueToken(model.Agent{
		ID:      uuid.New(),
		AgentID: "root-admin",
		OrgID:   uuid.New(),
		Role:    model.RolePlatformAdmin,
	})
	require.NoError(t, err)

	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := preAuthRateLimitMiddleware(limiter, quietLogger(), false,
		authMiddleware(jwtMgr, nil,
			rateLimitMiddleware(limiter, quietLogger(), false, inner)))

	// Platform admin using Bearer JWT must bypass rate limiting across multiple requests.
	for i := range 5 {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
		req.RemoteAddr = "198.51.100.30:5555"
		req.Header.Set("Authorization", "Bearer "+platformAdminToken)
		handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code, "platform_admin Bearer request %d must bypass rate limit", i+1)
	}
}

func TestPreAuthRateLimitMiddleware_InvalidBearerIsRateLimited(t *testing.T) {
	limiter := ratelimit.NewMemoryLimiter(1, 2) // burst 2
	defer func() { _ = limiter.Close() }()

	jwtMgr, err := auth.NewJWTManager("", "", time.Hour)
	require.NoError(t, err)

	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := preAuthRateLimitMiddleware(limiter, quietLogger(), false,
		authMiddlewareWithOptions(jwtMgr, nil, nil, limiter, quietLogger(), false, inner))

	// Malformed Bearer ("Bearer x") is caught in preAuthRateLimitMiddleware.
	for i := range 3 {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
		req.RemoteAddr = "198.51.100.40:5555"
		req.Header.Set("Authorization", "Bearer x")
		handler.ServeHTTP(rec, req)
		if i < 2 {
			assert.Equal(t, http.StatusUnauthorized, rec.Code)
		} else {
			assert.Equal(t, http.StatusTooManyRequests, rec.Code)
		}
	}

	// Forged 3-part JWT ("Bearer a.b.c") fails verification and is charged in authMiddleware.
	for i := range 3 {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
		req.RemoteAddr = "198.51.100.41:5555"
		req.Header.Set("Authorization", "Bearer aaa.bbb.ccc")
		handler.ServeHTTP(rec, req)
		if i < 2 {
			assert.Equal(t, http.StatusUnauthorized, rec.Code)
		} else {
			assert.Equal(t, http.StatusTooManyRequests, rec.Code)
		}
	}
}

// --- clientIP multiple headers ---

func TestClientIP_MultipleXFFHeaders(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.RemoteAddr = "10.0.0.1:8080"
	req.Header.Add("X-Forwarded-For", "1.1.1.1, 2.2.2.2")
	req.Header.Add("X-Forwarded-For", "3.3.3.3, 4.4.4.4")

	assert.Equal(t, "4.4.4.4", clientIP(req, true))
	assert.Equal(t, "10.0.0.1", clientIP(req, false))
}

// --- SPA request path preservation ---

func TestSPAHandler_DoesNotMutateRequestPath(t *testing.T) {
	fsys := fstest.MapFS{
		"index.html": {Data: []byte("<html>SPA</html>")},
	}
	handler := newSPAHandler(fsys)

	req := httptest.NewRequest(http.MethodGet, "/decisions/12345", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "/decisions/12345", req.URL.Path, "SPA fallback must not mutate caller's r.URL.Path")
}

// --- Role-rank checks on key management ---

func TestCanManageAgentKeys(t *testing.T) {
	tests := []struct {
		name   string
		caller *auth.Claims
		target model.Agent
		want   bool
	}{
		{
			name:   "nil claims denied",
			caller: nil,
			target: model.Agent{AgentID: "a", Role: model.RoleReader},
			want:   false,
		},
		{
			name:   "admin can manage agent",
			caller: &auth.Claims{AgentID: "admin-1", Role: model.RoleAdmin},
			target: model.Agent{AgentID: "worker", Role: model.RoleAgent},
			want:   true,
		},
		{
			name:   "admin can manage reader",
			caller: &auth.Claims{AgentID: "admin-1", Role: model.RoleAdmin},
			target: model.Agent{AgentID: "viewer", Role: model.RoleReader},
			want:   true,
		},
		{
			name:   "admin can manage own keys",
			caller: &auth.Claims{AgentID: "admin-1", Role: model.RoleAdmin},
			target: model.Agent{AgentID: "admin-1", Role: model.RoleAdmin},
			want:   true,
		},
		{
			name:   "admin cannot manage peer admin",
			caller: &auth.Claims{AgentID: "admin-1", Role: model.RoleAdmin},
			target: model.Agent{AgentID: "admin-2", Role: model.RoleAdmin},
			want:   false,
		},
		{
			name:   "admin cannot manage org_owner",
			caller: &auth.Claims{AgentID: "admin-1", Role: model.RoleAdmin},
			target: model.Agent{AgentID: "owner-1", Role: model.RoleOrgOwner},
			want:   false,
		},
		{
			name:   "admin cannot manage platform_admin",
			caller: &auth.Claims{AgentID: "admin-1", Role: model.RoleAdmin},
			target: model.Agent{AgentID: "root", Role: model.RolePlatformAdmin},
			want:   false,
		},
		{
			name:   "org_owner can manage admin",
			caller: &auth.Claims{AgentID: "owner-1", Role: model.RoleOrgOwner},
			target: model.Agent{AgentID: "admin-1", Role: model.RoleAdmin},
			want:   true,
		},
		{
			name:   "org_owner cannot manage platform_admin",
			caller: &auth.Claims{AgentID: "owner-1", Role: model.RoleOrgOwner},
			target: model.Agent{AgentID: "root", Role: model.RolePlatformAdmin},
			want:   false,
		},
		{
			name:   "platform_admin can manage platform_admin",
			caller: &auth.Claims{AgentID: "root-1", Role: model.RolePlatformAdmin},
			target: model.Agent{AgentID: "root-2", Role: model.RolePlatformAdmin},
			want:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, canManageAgentKeys(tt.caller, tt.target))
		})
	}
}

// --- Project link validation and alias direction ---

func TestNormalizeProjectLink(t *testing.T) {
	t.Run("conflict_scope sorts project pair", func(t *testing.T) {
		a, b, lt, err := normalizeProjectLink("zeta", "alpha", "conflict_scope")
		require.NoError(t, err)
		assert.Equal(t, "alpha", a)
		assert.Equal(t, "zeta", b)
		assert.Equal(t, "conflict_scope", lt)
	})

	t.Run("empty link_type defaults to conflict_scope and sorts", func(t *testing.T) {
		a, b, lt, err := normalizeProjectLink("zeta", "alpha", "")
		require.NoError(t, err)
		assert.Equal(t, "alpha", a)
		assert.Equal(t, "zeta", b)
		assert.Equal(t, "conflict_scope", lt)
	})

	t.Run("alias preserves alias -> canonical direction even when alias > canonical", func(t *testing.T) {
		a, b, lt, err := normalizeProjectLink("z-workspace-alias", "a-canonical-repo", "alias")
		require.NoError(t, err)
		assert.Equal(t, "z-workspace-alias", a)
		assert.Equal(t, "a-canonical-repo", b)
		assert.Equal(t, "alias", lt)
	})

	t.Run("rejects unknown link_type", func(t *testing.T) {
		_, _, _, err := normalizeProjectLink("a", "b", "arbitrary_type")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "link_type")
	})

	t.Run("rejects empty or identical projects", func(t *testing.T) {
		_, _, _, err := normalizeProjectLink("", "b", "conflict_scope")
		assert.Error(t, err)
		_, _, _, err = normalizeProjectLink("same", "same", "alias")
		assert.Error(t, err)
	})
}

func TestHandleCreateProjectLink_RejectsInvalidLinkType(t *testing.T) {
	h := NewHandlers(HandlersDeps{Logger: quietLogger(), MaxRequestBodyBytes: 1 << 20})
	body := `{"project_a":"a","project_b":"b","link_type":"bogus"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/project-links", bytes.NewBufferString(body))
	ctx := ctxutil.WithClaims(req.Context(), &auth.Claims{AgentID: "admin", Role: model.RoleAdmin, OrgID: uuid.New()})
	rec := httptest.NewRecorder()

	h.HandleCreateProjectLink(rec, req.WithContext(ctx))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestHandleGrantAllProjectLinks_RejectsAliasLinkType(t *testing.T) {
	h := NewHandlers(HandlersDeps{Logger: quietLogger(), MaxRequestBodyBytes: 1 << 20})
	body := `{"link_type":"alias"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/project-links/grant-all", bytes.NewBufferString(body))
	ctx := ctxutil.WithClaims(req.Context(), &auth.Claims{AgentID: "admin", Role: model.RoleAdmin, OrgID: uuid.New()})
	rec := httptest.NewRecorder()

	h.HandleGrantAllProjectLinks(rec, req.WithContext(ctx))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

// --- Conflict group filter parsing & project inheritance ---

func TestParseConflictGroupFilters(t *testing.T) {
	ts := "2026-01-15T12:00:00Z"
	req := httptest.NewRequest(http.MethodGet,
		"/v1/conflict-groups?project=akashi&severity=high&category=strategic&detected_since="+ts+"&status=open&conflict_kind=cross_agent&decision_type=architecture&agent_id=alice",
		nil)

	f, err := parseConflictGroupFilters(req)
	require.NoError(t, err)
	require.NotNil(t, f.Project)
	assert.Equal(t, "akashi", *f.Project)
	require.NotNil(t, f.Severity)
	assert.Equal(t, "high", *f.Severity)
	require.NotNil(t, f.Category)
	assert.Equal(t, "strategic", *f.Category)
	require.NotNil(t, f.DetectedSince)
	assert.Equal(t, time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC), *f.DetectedSince)
	require.NotNil(t, f.Status)
	assert.Equal(t, "open", *f.Status)
	require.NotNil(t, f.ConflictKind)
	assert.Equal(t, "cross_agent", *f.ConflictKind)
	require.NotNil(t, f.DecisionType)
	assert.Equal(t, "architecture", *f.DecisionType)
	require.NotNil(t, f.AgentID)
	assert.Equal(t, "alice", *f.AgentID)

	badReq := httptest.NewRequest(http.MethodGet, "/v1/conflict-groups?detected_since=not-a-timestamp", nil)
	_, err = parseConflictGroupFilters(badReq)
	assert.Error(t, err)
}

func TestInheritConflictProject(t *testing.T) {
	str := func(s string) *string { return &s }

	assert.Equal(t, "akashi", inheritConflictProject(str("akashi"), str("akashi")))
	assert.Equal(t, "akashi", inheritConflictProject(str("akashi"), nil))
	assert.Equal(t, "akashi", inheritConflictProject(nil, str("akashi")))
	assert.Equal(t, "", inheritConflictProject(str("proj-a"), str("proj-b")))
	assert.Equal(t, "", inheritConflictProject(nil, nil))
}

// --- Analytics and timeline grant filtering ---

func TestFilterAgentPairStatsByAccess(t *testing.T) {
	pairs := []model.AgentPairConflictStats{
		{AgentA: "alice", AgentB: "carol", Count: 3},
		{AgentA: "alice", AgentB: "bob", Count: 5},
		{AgentA: "bob", AgentB: "dave", Count: 2},
	}
	filtered := filterAgentPairStatsByAccess(pairs, map[string]bool{"alice": true, "carol": true})
	require.Len(t, filtered, 1)
	assert.Equal(t, "alice", filtered[0].AgentA)
	assert.Equal(t, "carol", filtered[0].AgentB)
}

func TestFilterTimelineBucketsByAccess(t *testing.T) {
	buckets := []model.TimelineBucket{
		{
			Bucket:        "2026-01-15",
			DecisionCount: 5,
			Agents:        map[string]int{"alice": 2, "bob": 3},
			TopDecisions: []model.TimelineDecision{
				{ID: uuid.New(), AgentID: "alice"},
				{ID: uuid.New(), AgentID: "bob"},
			},
		},
	}
	filtered := filterTimelineBucketsByAccess(buckets, map[string]bool{"alice": true})
	require.Len(t, filtered, 1)
	assert.Equal(t, 2, filtered[0].DecisionCount)
	assert.Equal(t, map[string]int{"alice": 2}, filtered[0].Agents)
	require.Len(t, filtered[0].TopDecisions, 1)
	assert.Equal(t, "alice", filtered[0].TopDecisions[0].AgentID)
}

// --- Validation bounds: Timeline, Retention Purge, Check hook recording ---

func TestHandleDecisionTimeline_RejectsExcessiveDateRange(t *testing.T) {
	h := NewHandlers(HandlersDeps{Logger: quietLogger(), MaxRequestBodyBytes: 1 << 20})
	ctx := ctxutil.WithClaims(context.Background(), &auth.Claims{AgentID: "admin", Role: model.RoleAdmin, OrgID: uuid.New()})

	t.Run("range exceeding 366 days returns 400", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet,
			"/v1/decisions/timeline?from=1970-01-01T00:00:00Z&to=2030-01-01T00:00:00Z", nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		h.HandleDecisionTimeline(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("from after to returns 400", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet,
			"/v1/decisions/timeline?from=2026-02-01T00:00:00Z&to=2026-01-01T00:00:00Z", nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		h.HandleDecisionTimeline(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})
}

func TestHandlePurge_RejectsFutureBeforeTimestamp(t *testing.T) {
	h := NewHandlers(HandlersDeps{Logger: quietLogger(), MaxRequestBodyBytes: 1 << 20})
	future := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)
	body := `{"before":"` + future + `","dry_run":true}`

	req := httptest.NewRequest(http.MethodPost, "/v1/retention/purge", bytes.NewBufferString(body))
	ctx := ctxutil.WithClaims(req.Context(), &auth.Claims{AgentID: "admin", Role: model.RoleAdmin, OrgID: uuid.New()})
	rec := httptest.NewRecorder()

	h.HandlePurge(rec, req.WithContext(ctx))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "future")
}

func TestHandleCheck_EmptyDecisionTypeDoesNotRecordHookCheck(t *testing.T) {
	h := NewHandlers(HandlersDeps{Logger: quietLogger(), MaxRequestBodyBytes: 1 << 20})
	req := httptest.NewRequest(http.MethodPost, "/v1/check", bytes.NewBufferString(`{"decision_type":""}`))
	ctx := ctxutil.WithClaims(req.Context(), &auth.Claims{AgentID: "worker-1", Role: model.RoleAgent, OrgID: uuid.New()})
	rec := httptest.NewRecorder()

	h.HandleCheck(rec, req.WithContext(ctx))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.False(t, h.hookChecks.IsRecent("worker-1"), "invalid check request must not open the PreToolUse hook gate")
}

// --- buildDecisionEnrichments cancellation ---

func TestBuildSingleEnrichment_CanceledContextReturnsFalse(t *testing.T) {
	h := NewHandlers(HandlersDeps{Logger: quietLogger()})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var lineageDegraded, conflictsDegraded atomic.Bool
	_, ok := h.buildSingleEnrichment(ctx, uuid.New(), nil, model.Decision{ID: uuid.New()},
		nil, &lineageDegraded, nil, &conflictsDegraded)
	assert.False(t, ok, "pre-canceled context must return ok=false so caller inserts degraded stub")
}

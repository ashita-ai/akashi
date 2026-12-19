package akashi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const userAgent = "akashi-go/0.2.0"

// maxResponseBodySize caps how much data we read from the server to prevent
// a misbehaving or compromised server from OOMing the client.
const maxResponseBodySize = 10 << 20 // 10 MiB

// Config holds the settings needed to construct a Client.
type Config struct {
	// BaseURL is the root URL of the Akashi server (e.g. "http://localhost:8080").
	BaseURL string

	// AgentID identifies this agent for authentication and tracing.
	AgentID string

	// APIKey is the secret used to obtain a JWT token.
	APIKey string

	// HTTPClient is an optional custom HTTP client. If nil, a default client
	// with a 30-second timeout is used.
	HTTPClient *http.Client

	// Timeout applies to individual API requests. Defaults to 30 seconds.
	Timeout time.Duration

	// SessionID overrides the auto-generated session UUID. If nil, a random
	// UUID is generated on client construction.
	SessionID *uuid.UUID

	// MaxRetries is the number of times to retry a failed request on
	// transient errors (429, 5xx, network errors). Defaults to 3. Set to 0
	// to disable retries.
	MaxRetries *int

	// RetryBaseDelay is the base delay for exponential backoff between
	// retries. Actual delay is base * 2^attempt with ±25% jitter.
	// Defaults to 500ms.
	RetryBaseDelay time.Duration
}

// Client is an HTTP client for the Akashi decision-tracing API.
// All methods are safe for concurrent use.
type Client struct {
	baseURL        string
	agentID        string
	sessionID      uuid.UUID
	client         *http.Client
	tokenMgr       *tokenManager
	maxRetries     int
	retryBaseDelay time.Duration
}

// NewClient creates a Client from the given configuration.
// Returns an error if BaseURL, AgentID, or APIKey is empty.
func NewClient(cfg Config) (*Client, error) {
	if cfg.BaseURL == "" {
		return nil, fmt.Errorf("akashi: BaseURL is required")
	}
	if cfg.AgentID == "" {
		return nil, fmt.Errorf("akashi: AgentID is required")
	}
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("akashi: APIKey is required")
	}

	baseURL := strings.TrimRight(cfg.BaseURL, "/")

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		timeout := cfg.Timeout
		if timeout == 0 {
			timeout = 30 * time.Second
		}
		httpClient = &http.Client{Timeout: timeout}
	}

	sessionID := uuid.New()
	if cfg.SessionID != nil {
		sessionID = *cfg.SessionID
	}

	maxRetries := defaultMaxRetries
	if cfg.MaxRetries != nil {
		maxRetries = *cfg.MaxRetries
	}
	retryBaseDelay := cfg.RetryBaseDelay
	if retryBaseDelay == 0 {
		retryBaseDelay = defaultRetryBaseDelay
	}

	return &Client{
		baseURL:        baseURL,
		agentID:        cfg.AgentID,
		sessionID:      sessionID,
		client:         httpClient,
		tokenMgr:       newTokenManager(baseURL, cfg.AgentID, cfg.APIKey, httpClient),
		maxRetries:     maxRetries,
		retryBaseDelay: retryBaseDelay,
	}, nil
}

// Check looks up existing decisions before making a new one.
// If query is non-empty, a semantic search is performed; otherwise a
// structured lookup by decision type is used. Conflicts on the decision
// type are always included.
func (c *Client) Check(ctx context.Context, req CheckRequest) (*CheckResponse, error) {
	if req.Limit <= 0 {
		req.Limit = 5
	}
	var resp CheckResponse
	if err := c.post(ctx, "/v1/check", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Trace records a decision so other agents can learn from it.
// The client's AgentID and SessionID are automatically included.
// An idempotency key is generated automatically unless one is provided
// via TraceRequest.IdempotencyKey.
func (c *Client) Trace(ctx context.Context, req TraceRequest) (*TraceResponse, error) {
	idemKey := req.IdempotencyKey
	if idemKey == "" {
		idemKey = uuid.New().String()
	}
	body := buildTraceBody(c.agentID, req)
	var resp TraceResponse
	if err := c.postWithHeaders(ctx, "/v1/trace", body, &resp, http.Header{
		"X-Idempotency-Key": {idemKey},
	}); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Query retrieves past decisions with structured filters and pagination.
// Nil opts are replaced with sensible defaults.
func (c *Client) Query(ctx context.Context, filters *QueryFilters, opts *QueryOptions) (*QueryResponse, error) {
	body := buildQueryBody(filters, opts)
	var items []Decision
	env, err := c.doPostList(ctx, "/v1/query", body, &items)
	if err != nil {
		return nil, err
	}
	total := 0
	if env.Total != nil {
		total = *env.Total
	}
	return &QueryResponse{
		Decisions: items,
		Total:     total,
		HasMore:   env.HasMore,
		Limit:     env.Limit,
		Offset:    env.Offset,
	}, nil
}

// Search performs a similarity search over decision history.
// When semantic is true, vector similarity search is used (requires Qdrant);
// when false, PostgreSQL text search is used as a fallback.
func (c *Client) Search(ctx context.Context, query string, limit int, semantic bool) (*SearchResponse, error) {
	if limit <= 0 {
		limit = 5
	}
	body := map[string]any{"query": query, "limit": limit, "semantic": semantic}
	var items []SearchResult
	env, err := c.doPostList(ctx, "/v1/search", body, &items)
	if err != nil {
		return nil, err
	}
	total := len(items)
	if env.Total != nil {
		total = *env.Total
	}
	return &SearchResponse{
		Results: items,
		Total:   total,
	}, nil
}

// RecentOptions are optional filters for the Recent method.
type RecentOptions struct {
	Limit        int
	AgentID      string
	DecisionType string
}

// Recent returns the most recent decisions, optionally filtered.
func (c *Client) Recent(ctx context.Context, opts *RecentOptions) ([]Decision, error) {
	params := url.Values{}
	if opts != nil {
		if opts.Limit > 0 {
			params.Set("limit", strconv.Itoa(opts.Limit))
		}
		if opts.AgentID != "" {
			params.Set("agent_id", opts.AgentID)
		}
		if opts.DecisionType != "" {
			params.Set("decision_type", opts.DecisionType)
		}
	}
	if params.Get("limit") == "" {
		params.Set("limit", "10")
	}

	path := "/v1/decisions/recent?" + params.Encode()
	var items []Decision
	if _, err := c.doGetList(ctx, path, &items); err != nil {
		return nil, err
	}
	return items, nil
}

// ---------------------------------------------------------------------------
// Run lifecycle
// ---------------------------------------------------------------------------

// CreateRun starts a new agent run.
func (c *Client) CreateRun(ctx context.Context, req CreateRunRequest) (*AgentRun, error) {
	var resp AgentRun
	if err := c.post(ctx, "/v1/runs", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// AppendEvents appends events to an existing run.
// An idempotency key is generated automatically unless one is provided
// via the idempotencyKey parameter.
func (c *Client) AppendEvents(ctx context.Context, runID uuid.UUID, events []EventInput, idempotencyKey ...string) (*AppendEventsResponse, error) {
	idemKey := ""
	if len(idempotencyKey) > 0 {
		idemKey = idempotencyKey[0]
	}
	if idemKey == "" {
		idemKey = uuid.New().String()
	}
	body := map[string]any{"events": events}
	var resp AppendEventsResponse
	if err := c.postWithHeaders(ctx, "/v1/runs/"+runID.String()+"/events", body, &resp, http.Header{
		"X-Idempotency-Key": {idemKey},
	}); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CompleteRun marks a run as completed or failed.
// An idempotency key is generated automatically unless one is provided
// via the idempotencyKey parameter.
func (c *Client) CompleteRun(ctx context.Context, runID uuid.UUID, status string, metadata map[string]any, idempotencyKey ...string) (*AgentRun, error) {
	idemKey := ""
	if len(idempotencyKey) > 0 {
		idemKey = idempotencyKey[0]
	}
	if idemKey == "" {
		idemKey = uuid.New().String()
	}
	body := CompleteRunRequest{Status: status, Metadata: metadata}
	var resp AgentRun
	if err := c.postWithHeaders(ctx, "/v1/runs/"+runID.String()+"/complete", body, &resp, http.Header{
		"X-Idempotency-Key": {idemKey},
	}); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetRun retrieves a run with its events and decisions.
func (c *Client) GetRun(ctx context.Context, runID uuid.UUID) (*GetRunResponse, error) {
	var resp GetRunResponse
	if err := c.get(ctx, "/v1/runs/"+runID.String(), &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ---------------------------------------------------------------------------
// Agents (admin-only)
// ---------------------------------------------------------------------------

// CreateAgent creates a new agent identity. Requires admin role.
func (c *Client) CreateAgent(ctx context.Context, req CreateAgentRequest) (*Agent, error) {
	var resp Agent
	if err := c.post(ctx, "/v1/agents", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ListAgents lists all agents in the caller's organization. Requires admin role.
func (c *Client) ListAgents(ctx context.Context) ([]Agent, error) {
	var resp []Agent
	if err := c.get(ctx, "/v1/agents", &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// DeleteAgent deletes an agent and all associated data. Requires admin role.
func (c *Client) DeleteAgent(ctx context.Context, agentID string) (*DeleteAgentResponse, error) {
	var resp DeleteAgentResponse
	if err := c.doDelete(ctx, "/v1/agents/"+agentID, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ---------------------------------------------------------------------------
// Temporal queries
// ---------------------------------------------------------------------------

// TemporalQuery retrieves decisions as they existed at a specific point in time.
func (c *Client) TemporalQuery(ctx context.Context, asOf time.Time, filters *QueryFilters) (*TemporalQueryResponse, error) {
	body := TemporalQueryRequest{AsOf: asOf}
	if filters != nil {
		body.Filters = *filters
	}
	var resp TemporalQueryResponse
	if err := c.post(ctx, "/v1/query/temporal", body, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// AgentHistory retrieves the decision history for a specific agent.
func (c *Client) AgentHistory(ctx context.Context, agentID string, limit int) (*AgentHistoryResponse, error) {
	if limit <= 0 {
		limit = 50
	}
	params := url.Values{}
	params.Set("limit", strconv.Itoa(limit))

	path := "/v1/agents/" + agentID + "/history?" + params.Encode()
	var items []Decision
	env, err := c.doGetList(ctx, path, &items)
	if err != nil {
		return nil, err
	}
	total := 0
	if env.Total != nil {
		total = *env.Total
	}
	return &AgentHistoryResponse{
		AgentID:   agentID,
		Decisions: items,
		Total:     total,
		HasMore:   env.HasMore,
		Limit:     env.Limit,
		Offset:    env.Offset,
	}, nil
}

// ---------------------------------------------------------------------------
// Grants
// ---------------------------------------------------------------------------

// CreateGrant creates a fine-grained access grant between agents.
func (c *Client) CreateGrant(ctx context.Context, req CreateGrantRequest) (*Grant, error) {
	var resp Grant
	if err := c.post(ctx, "/v1/grants", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// DeleteGrant revokes an access grant. Returns nil on success (204 No Content).
func (c *Client) DeleteGrant(ctx context.Context, grantID uuid.UUID) error {
	return c.doDelete(ctx, "/v1/grants/"+grantID.String(), nil)
}

// ---------------------------------------------------------------------------
// Integrity
// ---------------------------------------------------------------------------

// GetDecisionRevisions retrieves the full revision chain for a decision.
func (c *Client) GetDecisionRevisions(ctx context.Context, decisionID uuid.UUID) (*RevisionsResponse, error) {
	var resp RevisionsResponse
	if err := c.get(ctx, "/v1/decisions/"+decisionID.String()+"/revisions", &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// VerifyDecision recomputes the SHA-256 content hash for a decision and
// compares it to the stored hash. Returns whether the decision is intact.
func (c *Client) VerifyDecision(ctx context.Context, decisionID uuid.UUID) (*VerifyResponse, error) {
	var resp VerifyResponse
	if err := c.get(ctx, "/v1/verify/"+decisionID.String(), &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ---------------------------------------------------------------------------
// Assessments
// ---------------------------------------------------------------------------

// Assess records an outcome assessment for a prior decision.
// Assessments are append-only — each call creates a new row. An assessor
// changing their verdict over time is itself an auditable event; prior
// assessments are never overwritten.
func (c *Client) Assess(ctx context.Context, decisionID uuid.UUID, req AssessRequest) (*AssessResponse, error) {
	var resp AssessResponse
	if err := c.post(ctx, "/v1/decisions/"+decisionID.String()+"/assess", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ListAssessments returns the full assessment history for a decision, newest first.
// Multiple rows from the same assessor reflect verdict changes over time.
func (c *Client) ListAssessments(ctx context.Context, decisionID uuid.UUID) ([]AssessResponse, error) {
	var resp AssessmentListResponse
	if err := c.get(ctx, "/v1/decisions/"+decisionID.String()+"/assessments", &resp); err != nil {
		return nil, err
	}
	if resp.Assessments == nil {
		return []AssessResponse{}, nil
	}
	return resp.Assessments, nil
}

// ---------------------------------------------------------------------------
// Agent tags
// ---------------------------------------------------------------------------

// UpdateAgentTags replaces the tags for an agent. Requires admin role.
func (c *Client) UpdateAgentTags(ctx context.Context, agentID string, tags []string) (*Agent, error) {
	body := map[string]any{"tags": tags}
	var resp Agent
	if err := c.patch(ctx, "/v1/agents/"+agentID+"/tags", body, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ---------------------------------------------------------------------------
// Conflicts, usage, and health
// ---------------------------------------------------------------------------

// ListConflicts retrieves detected decision conflicts, optionally filtered.
func (c *Client) ListConflicts(ctx context.Context, opts *ConflictOptions) (*ConflictsResponse, error) {
	params := url.Values{}
	if opts != nil {
		if opts.DecisionType != "" {
			params.Set("decision_type", opts.DecisionType)
		}
		if opts.AgentID != "" {
			params.Set("agent_id", opts.AgentID)
		}
		if opts.ConflictKind != "" {
			params.Set("conflict_kind", opts.ConflictKind)
		}
		if opts.Limit > 0 {
			params.Set("limit", strconv.Itoa(opts.Limit))
		}
		if opts.Offset > 0 {
			params.Set("offset", strconv.Itoa(opts.Offset))
		}
	}

	path := "/v1/conflicts"
	if len(params) > 0 {
		path += "?" + params.Encode()
	}
	var items []DecisionConflict
	env, err := c.doGetList(ctx, path, &items)
	if err != nil {
		return nil, err
	}
	total := 0
	if env.Total != nil {
		total = *env.Total
	}
	return &ConflictsResponse{
		Conflicts: items,
		Total:     total,
		HasMore:   env.HasMore,
		Limit:     env.Limit,
		Offset:    env.Offset,
	}, nil
}

// Health checks the server's health status. This endpoint does not require
// authentication and will work even if the client has invalid credentials.
func (c *Client) Health(ctx context.Context) (*HealthResponse, error) {
	var resp HealthResponse
	if err := c.getNoAuth(ctx, "/health", &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ---------------------------------------------------------------------------
// Wire-format body builders
// ---------------------------------------------------------------------------

// traceBody is the wire format for POST /v1/trace. The server expects a
// nested "decision" object rather than flat fields.
type traceBody struct {
	AgentID         string         `json:"agent_id"`
	TraceID         *string        `json:"trace_id,omitempty"`
	Decision        traceDecision  `json:"decision"`
	PrecedentRef    *uuid.UUID     `json:"precedent_ref,omitempty"`
	PrecedentReason *string        `json:"precedent_reason,omitempty"`
	SupersedesID    *uuid.UUID     `json:"supersedes_id,omitempty"`
	Metadata        map[string]any `json:"metadata,omitempty"`
	Context         map[string]any `json:"context,omitempty"`
}

type traceDecision struct {
	DecisionType string             `json:"decision_type"`
	Outcome      string             `json:"outcome"`
	Confidence   float32            `json:"confidence"`
	Reasoning    *string            `json:"reasoning,omitempty"`
	Alternatives []TraceAlternative `json:"alternatives,omitempty"`
	Evidence     []TraceEvidence    `json:"evidence,omitempty"`
	Bindings     []TraceBinding     `json:"bindings,omitempty"`
}

func buildTraceBody(agentID string, req TraceRequest) traceBody {
	// Project inference must not mutate a context reused by other traces.
	ctx := maps.Clone(req.Context)
	// Auto-detect project from git remote when not explicitly set.
	// This prevents workspace/directory names from leaking as project names.
	if ctx == nil || ctx["project"] == nil || ctx["project"] == "" {
		if detected := inferProjectFromGit(); detected != "" {
			if ctx == nil {
				ctx = map[string]any{}
			}
			ctx["project"] = detected
		}
	}

	return traceBody{
		AgentID: agentID,
		TraceID: req.TraceID,
		Decision: traceDecision{
			DecisionType: strings.ToLower(strings.TrimSpace(req.DecisionType)),
			Outcome:      req.Outcome,
			Confidence:   req.Confidence,
			Reasoning:    req.Reasoning,
			Alternatives: req.Alternatives,
			Evidence:     req.Evidence,
			Bindings:     req.Bindings,
		},
		PrecedentRef:    req.PrecedentRef,
		PrecedentReason: req.PrecedentReason,
		SupersedesID:    req.SupersedesID,
		Metadata:        req.Metadata,
		Context:         ctx,
	}
}

// queryBody is the wire format for POST /v1/query.
type queryBody struct {
	Filters  QueryFilters `json:"filters"`
	Limit    int          `json:"limit"`
	Offset   int          `json:"offset"`
	OrderBy  string       `json:"order_by"`
	OrderDir string       `json:"order_dir"`
}

func buildQueryBody(filters *QueryFilters, opts *QueryOptions) queryBody {
	b := queryBody{
		Limit:    50,
		Offset:   0,
		OrderBy:  "valid_from",
		OrderDir: "desc",
	}
	if filters != nil {
		b.Filters = *filters
	}
	if opts != nil {
		if opts.Limit > 0 {
			b.Limit = opts.Limit
		}
		if opts.Offset > 0 {
			b.Offset = opts.Offset
		}
		if opts.OrderBy != "" {
			b.OrderBy = opts.OrderBy
		}
		if opts.OrderDir != "" {
			b.OrderDir = opts.OrderDir
		}
	}
	return b
}

// ---------------------------------------------------------------------------
// HTTP transport
// ---------------------------------------------------------------------------

// apiEnvelope is the server's standard response wrapper.
type apiEnvelope struct {
	Data json.RawMessage `json:"data"`
}

// listEnvelope is the server's response wrapper for paginated list endpoints.
// data is the items array; total is nil when access-filtering makes the DB
// total unreliable.
type listEnvelope struct {
	Data    json.RawMessage `json:"data"`
	Total   *int            `json:"total"`
	HasMore bool            `json:"has_more"`
	Limit   int             `json:"limit"`
	Offset  int             `json:"offset"`
}

// apiErrorEnvelope is the server's standard error response wrapper.
type apiErrorEnvelope struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (c *Client) post(ctx context.Context, path string, body any, dest any) error {
	return c.postWithHeaders(ctx, path, body, dest, nil)
}

func (c *Client) postWithHeaders(ctx context.Context, path string, body any, dest any, extra http.Header) error {
	encoded, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("akashi: marshal request body: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(encoded))
	if err != nil {
		return fmt.Errorf("akashi: create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, vs := range extra {
		for _, v := range vs {
			req.Header.Set(k, v)
		}
	}

	return c.doRequest(ctx, req, dest)
}

func (c *Client) get(ctx context.Context, path string, dest any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return fmt.Errorf("akashi: create request: %w", err)
	}

	return c.doRequest(ctx, req, dest)
}

func (c *Client) doDelete(ctx context.Context, path string, dest any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.baseURL+path, nil)
	if err != nil {
		return fmt.Errorf("akashi: create request: %w", err)
	}

	return c.doRequest(ctx, req, dest)
}

func (c *Client) patch(ctx context.Context, path string, body any, dest any) error {
	encoded, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("akashi: marshal request body: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, c.baseURL+path, bytes.NewReader(encoded))
	if err != nil {
		return fmt.Errorf("akashi: create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	return c.doRequest(ctx, req, dest)
}

func (c *Client) getNoAuth(ctx context.Context, path string, dest any) error {
	var lastErr error
	for attempt := range c.maxRetries + 1 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
		if err != nil {
			return fmt.Errorf("akashi: create request: %w", err)
		}
		req.Header.Set("User-Agent", userAgent)

		resp, doErr := c.client.Do(req)
		if doErr != nil {
			lastErr = fmt.Errorf("akashi: %s %s: %w", req.Method, req.URL.Path, doErr)
			if attempt < c.maxRetries {
				if waitErr := retrySleep(ctx, attempt, c.retryBaseDelay, 0); waitErr != nil {
					return waitErr
				}
				continue
			}
			return lastErr
		}

		if isRetryableStatus(resp.StatusCode) && attempt < c.maxRetries {
			retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if waitErr := retrySleep(ctx, attempt, c.retryBaseDelay, retryAfter); waitErr != nil {
				return waitErr
			}
			continue
		}

		defer func() { _ = resp.Body.Close() }()
		return handleResponse(resp, dest)
	}

	return lastErr
}

// execStreamRequest adds auth and session headers and executes a streaming HTTP
// request (SSE or NDJSON export) using a shallow copy of the client with
// Timeout disabled so long-lived streams are not killed after 30s.
func (c *Client) execStreamRequest(ctx context.Context, req *http.Request) (*http.Response, error) {
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("X-Akashi-Session", c.sessionID.String())

	token, err := c.tokenMgr.getToken(ctx)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)

	streamClient := *c.client
	streamClient.Timeout = 0
	resp, execErr := streamClient.Do(req)
	if execErr != nil {
		return nil, fmt.Errorf("akashi: %s %s: %w", req.Method, req.URL.Path, execErr)
	}
	return resp, nil
}

// execRequest adds auth and session headers, executes the HTTP request, and
// retries on transient failures (429, 5xx, network errors) with exponential
// backoff + jitter.  The caller is responsible for closing the response body.
func (c *Client) execRequest(ctx context.Context, req *http.Request) (*http.Response, error) {
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("X-Akashi-Session", c.sessionID.String())

	token, err := c.tokenMgr.getToken(ctx)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)

	// Fast path when retries are disabled.
	if c.maxRetries == 0 {
		resp, execErr := c.client.Do(req)
		if execErr != nil {
			return nil, fmt.Errorf("akashi: %s %s: %w", req.Method, req.URL.Path, execErr)
		}
		return resp, nil
	}

	// Buffer body so we can replay it on retries.
	var bodyBytes []byte
	if req.Body != nil {
		bodyBytes, err = io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("akashi: buffer request body: %w", err)
		}
	}

	var lastErr error
	for attempt := range c.maxRetries + 1 {
		// Reset body for each attempt.
		if bodyBytes != nil {
			req.Body = io.NopCloser(bytes.NewReader(bodyBytes))
			req.ContentLength = int64(len(bodyBytes))
		} else {
			req.Body = nil
			req.ContentLength = 0
		}

		resp, doErr := c.client.Do(req)
		if doErr != nil {
			lastErr = fmt.Errorf("akashi: %s %s: %w", req.Method, req.URL.Path, doErr)
			if attempt < c.maxRetries {
				if waitErr := retrySleep(ctx, attempt, c.retryBaseDelay, 0); waitErr != nil {
					return nil, waitErr
				}
				// Token may have expired during backoff.
				if t, tErr := c.tokenMgr.getToken(ctx); tErr == nil {
					req.Header.Set("Authorization", "Bearer "+t)
				}
				continue
			}
			return nil, lastErr
		}

		if isRetryableStatus(resp.StatusCode) && attempt < c.maxRetries {
			retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if waitErr := retrySleep(ctx, attempt, c.retryBaseDelay, retryAfter); waitErr != nil {
				return nil, waitErr
			}
			if t, tErr := c.tokenMgr.getToken(ctx); tErr == nil {
				req.Header.Set("Authorization", "Bearer "+t)
			}
			continue
		}

		return resp, nil
	}

	return nil, lastErr
}

func (c *Client) doRequest(ctx context.Context, req *http.Request, dest any) error {
	resp, err := c.execRequest(ctx, req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return handleResponse(resp, dest)
}

// doGetList issues a GET request and decodes the list envelope.
// items must be a pointer to a slice.
func (c *Client) doGetList(ctx context.Context, path string, items any) (listEnvelope, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return listEnvelope{}, fmt.Errorf("akashi: create request: %w", err)
	}
	resp, err := c.execRequest(ctx, req)
	if err != nil {
		return listEnvelope{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	return handleListResponse(resp, items)
}

// doPostList issues a POST request and decodes the list envelope.
// items must be a pointer to a slice.
func (c *Client) doPostList(ctx context.Context, path string, body any, items any) (listEnvelope, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return listEnvelope{}, fmt.Errorf("akashi: marshal request body: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(encoded))
	if err != nil {
		return listEnvelope{}, fmt.Errorf("akashi: create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.execRequest(ctx, req)
	if err != nil {
		return listEnvelope{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	return handleListResponse(resp, items)
}

func handleResponse(resp *http.Response, dest any) error {
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodySize))
	if err != nil {
		return fmt.Errorf("akashi: read response body: %w", err)
	}

	if resp.StatusCode >= 400 {
		return parseErrorResponse(resp.StatusCode, bodyBytes)
	}

	// 204 No Content — nothing to decode.
	if resp.StatusCode == http.StatusNoContent || dest == nil {
		return nil
	}

	// Unwrap the server's { "data": ... } envelope.
	var envelope apiEnvelope
	if err := json.Unmarshal(bodyBytes, &envelope); err != nil {
		return fmt.Errorf("akashi: decode response envelope: %w", err)
	}

	if envelope.Data == nil {
		// Fallback: some endpoints may not wrap in "data".
		return json.Unmarshal(bodyBytes, dest)
	}

	return json.Unmarshal(envelope.Data, dest)
}

// handleListResponse parses the list envelope from a response body.
// items must be a pointer to a slice (e.g., *[]Decision).
func handleListResponse(resp *http.Response, items any) (listEnvelope, error) {
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodySize))
	if err != nil {
		return listEnvelope{}, fmt.Errorf("akashi: read response body: %w", err)
	}

	if resp.StatusCode >= 400 {
		return listEnvelope{}, parseErrorResponse(resp.StatusCode, bodyBytes)
	}

	var env listEnvelope
	if err := json.Unmarshal(bodyBytes, &env); err != nil {
		return listEnvelope{}, fmt.Errorf("akashi: decode list envelope: %w", err)
	}

	if env.Data != nil && items != nil {
		if err := json.Unmarshal(env.Data, items); err != nil {
			return listEnvelope{}, fmt.Errorf("akashi: decode list items: %w", err)
		}
	}
	return env, nil
}

func parseErrorResponse(statusCode int, body []byte) *Error {
	apiErr := &Error{StatusCode: statusCode}

	var envelope apiErrorEnvelope
	if err := json.Unmarshal(body, &envelope); err == nil && envelope.Error.Message != "" {
		apiErr.Code = envelope.Error.Code
		apiErr.Message = envelope.Error.Message
	} else {
		apiErr.Code = http.StatusText(statusCode)
		apiErr.Message = string(body)
	}

	return apiErr
}

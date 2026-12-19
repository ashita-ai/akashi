# Akashi Go SDK

Go client for the [Akashi](../../README.md) decision audit API -- version control for AI decisions. Uses `net/http` with no dependencies beyond `github.com/google/uuid`.

## Install

```bash
go get github.com/ashita-ai/akashi/sdk/go/akashi
```

## Quick start

```go
package main

import (
    "context"
    "fmt"
    "log"

    "github.com/ashita-ai/akashi/sdk/go/akashi"
)

func main() {
    client, err := akashi.NewClient(akashi.Config{
        BaseURL: "http://localhost:8080",
        AgentID: "my-agent",
        APIKey:  "my-api-key",
    })
    if err != nil {
        log.Fatal(err)
    }

    ctx := context.Background()

    // Check for precedents before making a decision.
    check, err := client.Check(ctx, akashi.CheckRequest{
        DecisionType: "model_selection",
    })
    if err != nil {
        log.Fatal(err)
    }

    if check.HasPrecedent {
        fmt.Printf("Found %d prior decisions\n", len(check.Decisions))
    }

    // Record a decision.
    reasoning := "Best quality-to-cost ratio for summarization"
    resp, err := client.Trace(ctx, akashi.TraceRequest{
        DecisionType: "model_selection",
        Outcome:      "chose gpt-4o for summarization",
        Confidence:   0.85,
        Reasoning:    &reasoning,
        Bindings:     []akashi.TraceBinding{{Parameter: "summary.model", Value: "gpt-4o"}},
        Alternatives: []akashi.TraceAlternative{
            {Label: "gpt-4o"},
            {Label: "claude-3-haiku"},
        },
    })
    if err != nil {
        log.Fatal(err)
    }
    fmt.Printf("Recorded decision %s\n", resp.DecisionID)
}
```

## Check and trace feedback

Before reusing a decision, inspect `ScoringWarning`, `ConflictsUnavailable`
and the decision's `AssessmentUnavailable`. A historical winner can later
be disputed. Look for `WinnerWarning` on the prior resolution.
A setting's `Provenance` distinguishes a declaration from an inference.

Check `Warnings` after a successful trace. For example, the server can
save a decision while ignoring an unavailable citation. Older servers can also return confidence adjustments. Compare trace IDs when testing identity. The
`Warnings` and `ConfidenceReasons` slices make `TraceResponse` unsuitable
for direct comparison with `==` or as a map key.

## Constructor

### `NewClient(cfg Config) (*Client, error)`

Creates a client. Returns an error if any required field is empty.

| Field | Type | Required | Default | Description |
|-------|------|----------|---------|-------------|
| `BaseURL` | `string` | yes | | Server URL (e.g. `http://localhost:8080`) |
| `AgentID` | `string` | yes | | Agent identifier for auth and tracing |
| `APIKey` | `string` | yes | | Secret for JWT token acquisition |
| `HTTPClient` | `*http.Client` | no | 30s timeout | Custom HTTP client |
| `Timeout` | `time.Duration` | no | 30s | Request timeout (ignored if HTTPClient is set) |

## API reference

All methods take `context.Context` as the first argument and are safe for concurrent use. JWT tokens are acquired and refreshed automatically. The tables below highlight the core workflow; `Client` exposes 80+ methods covering assessments (`Assess`, `ListAssessments`, `ListPendingAssessments`), daily changes (`GetChanges`), conflict reviews & undo (`PreviewConflictResolution`, `ListResolutionBatches`, `UndoResolutionBatch`), supersession suggestions, Merkle integrity proofs (`GetIntegrityProof`), SSE subscriptions (`Subscribe`), NDJSON exports (`ExportDecisions`), agents, grants, retention, and admin endpoints—see [`client.go`](client.go), [`client_endpoints.go`](client_endpoints.go), and [`client_reviews.go`](client_reviews.go).

### Decision tracing

| Method | Description |
|--------|-------------|
| `Trace(ctx, TraceRequest) (*TraceResponse, error)` | Record a decision with alternatives, evidence, and reasoning. The client's AgentID is included automatically. |
| `Check(ctx, CheckRequest) (*CheckResponse, error)` | Look up existing decisions before making a new one. Performs semantic search if `Query` is set; structured lookup otherwise. |

For a short check, pass `Format: "concise"` in `CheckRequest`. Read
`Summary`, `ActionNeeded` and the optional `PrecedentRefHint`. Verify a
hint applies before citing it. If `OutcomeTruncated` is true, read the
full record first. Full-only fields such as `RunID` are zero in concise
rows. The conflict reference on a prior ruling is `ConflictID` in concise
format and `ID` in full format.

### Run lifecycle

| Method | Description |
|--------|-------------|
| `CreateRun(ctx, CreateRunRequest) (*AgentRun, error)` | Start a new agent run. |
| `AppendEvents(ctx, runID, []EventInput) (*AppendEventsResponse, error)` | Append events to a running run. |
| `CompleteRun(ctx, runID, status, metadata) (*AgentRun, error)` | Mark a run as completed or failed. |
| `GetRun(ctx, runID) (*GetRunResponse, error)` | Retrieve a run with its events and decisions. |

### Querying

| Method | Description |
|--------|-------------|
| `Query(ctx, *QueryFilters, *QueryOptions) (*QueryResponse, error)` | Query decisions with structured filters and pagination. |
| `TemporalQuery(ctx, asOf, *QueryFilters) (*TemporalQueryResponse, error)` | Bi-temporal query: decisions valid at a point in time. |
| `Search(ctx, query, limit) (*SearchResponse, error)` | Semantic similarity search over decision history. |
| `Recent(ctx, *RecentOptions) ([]Decision, error)` | Get the most recent decisions, optionally filtered. |

### Agent history

| Method | Description |
|--------|-------------|
| `AgentHistory(ctx, agentID, limit) (*AgentHistoryResponse, error)` | Get the decision history for a specific agent. |

### Agent management

| Method | Description |
|--------|-------------|
| `CreateAgent(ctx, CreateAgentRequest) (*Agent, error)` | Register a new agent. Requires admin role. |
| `ListAgents(ctx) ([]Agent, error)` | List all agents in the organization. Requires admin role. |
| `DeleteAgent(ctx, agentID) (*DeleteAgentResponse, error)` | Delete an agent and all associated data. Requires admin role. |
| `UpdateAgentTags(ctx, agentID, tags) (*Agent, error)` | Replace an agent's tags. Requires admin role. |

### Access control

| Method | Description |
|--------|-------------|
| `CreateGrant(ctx, CreateGrantRequest) (*Grant, error)` | Grant another agent access to specific resources. |
| `DeleteGrant(ctx, grantID) error` | Revoke an access grant. |

### Integrity

| Method | Description |
|--------|-------------|
| `VerifyDecision(ctx, decisionID) (*VerifyResponse, error)` | Recompute the SHA-256 content hash and compare to the stored hash. |
| `GetDecisionRevisions(ctx, decisionID) (*RevisionsResponse, error)` | Get the full revision chain for a decision. |

### Monitoring

| Method | Description |
|--------|-------------|
| `ListConflicts(ctx, *ConflictOptions) (*ConflictsResponse, error)` | List detected conflicts between decisions. |
| `Health(ctx) (*HealthResponse, error)` | Check server health. Does not require authentication. |

## Error handling

All API errors are returned as `*akashi.Error` with `StatusCode`, `Code`, and `Message` fields.

```go
resp, err := client.Trace(ctx, req)
if err != nil {
    if akashi.IsRateLimited(err) {
        // Back off and retry
    }
    if akashi.IsNotFound(err) {
        // Resource does not exist
    }
    log.Fatal(err)
}
```

Helper functions:

| Function | Matches |
|----------|---------|
| `IsValidation(err)` | HTTP 400 |
| `IsUnauthorized(err)` | HTTP 401 |
| `IsForbidden(err)` | HTTP 403 |
| `IsNotFound(err)` | HTTP 404 |
| `IsConflict(err)` | HTTP 409 |
| `IsRateLimited(err)` | HTTP 429 |

## Retry and rate limiting

The SDK automatically retries failed requests using exponential backoff with jitter. By default, up to 3 retries are attempted for HTTP 429 (rate limited) and 5xx (server error) responses. The base delay is 500ms, doubling each attempt up to a 30s cap. Disable retries by setting `MaxRetries` to `&n` (where `n := 0`) in the client `Config`. When the server returns a `Retry-After` header, that value takes precedence over the computed delay.

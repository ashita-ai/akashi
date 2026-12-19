# Akashi TypeScript SDK

TypeScript client for the [Akashi](../../README.md) decision audit API -- version control for AI decisions. Uses native `fetch` with zero runtime dependencies.

**Requirements:** Node.js 18+ or any runtime with global `fetch` (Deno, Bun, Cloudflare Workers)

## Install

```bash
# Clone the repository and build locally
git clone https://github.com/ashita-ai/akashi.git
cd akashi/sdk/typescript && npm install && npm run build
```

Then reference the built package from your project (for example `"akashi": "file:../akashi/sdk/typescript"` in `package.json`).

> **API surface:** The quick start below covers the core workflow (`check`, `trace`, `query`, `search`, `recent`). `AkashiClient` exposes 70+ methods across assessments, conflicts, agents, grants, runs, integrity verification, retention, and SSE subscriptions — see [`src/client.ts`](src/client.ts) for the full list.

## Quick start

```typescript
import { AkashiClient } from "akashi";

const client = new AkashiClient({
  baseUrl: "http://localhost:8080",
  agentId: "my-agent",
  apiKey: "my-api-key",
});

// Check for precedents before making a decision.
const check = await client.check("model_selection");
if (check.has_precedent) {
  console.log(`Found ${check.decisions.length} prior decisions`);
}

// Record a decision.
const resp = await client.trace({
  decisionType: "model_selection",
  outcome: "chose gpt-4o for summarization",
  confidence: 0.85,
  reasoning: "Best quality-to-cost ratio",
  bindings: [{ parameter: "summary.model", value: "gpt-4o" }],
  alternatives: [
    { label: "gpt-4o" },
    { label: "claude-3-haiku" },
  ],
});
console.log(`Recorded decision ${resp.decision_id}`);
```

In Node.js, `trace` uses the repository name from the working directory’s Git
`origin` when available. Set `context: { project: "catalog" }` to choose an explicit
project. The SDK sends the name alone and caches the lookup until the working
directory changes. Pass the matching `project` option to `check` to scope its results.

## Check and trace feedback

Inspect `scoring_warning`, `conflicts_unavailable` and each decision's
`assessment_unavailable` before relying on a check. A `winner_warning`
on a past ruling means the winner needs verification. A binding's
`provenance` distinguishes a declaration from an inference.

A successful trace can still return `warnings`. For example, a referenced
decision may have been unavailable. On older servers, if `confidence_adjusted` is true,
read `stored_confidence` and `confidence_reasons` before using the score.

## API

### `new AkashiClient(config)`

| Field | Type | Required | Default | Description |
|-------|------|----------|---------|-------------|
| `baseUrl` | `string` | yes | | Server URL |
| `agentId` | `string` | yes | | Agent identifier |
| `apiKey` | `string` | yes | | Secret for JWT acquisition |
| `timeoutMs` | `number` | no | `30000` | Request timeout in ms |
| `sessionId` | `string` | no | auto-generated UUID | Override session identifier |
| `maxRetries` | `number` | no | `3` | Maximum retries on transient errors |
| `retryBaseDelayMs` | `number` | no | `500` | Base delay for exponential backoff (ms) |

### Retry behavior

The client automatically retries requests that fail with transient errors:

- **Retried:** 429 (rate limit), all 5xx server errors, and network errors (e.g. `fetch` failures)
- **Not retried:** 400, 401, 403, 404, 409, 422 — these indicate client-side issues that won't resolve on retry

Backoff uses exponential delay with ±25% jitter: `baseDelay × 2^attempt`. The delay is capped at 30 seconds. When a `Retry-After` header is present on a 429 response, the client respects it if it exceeds the calculated delay.

```typescript
const client = new AkashiClient({
  baseUrl: "http://localhost:8080",
  agentId: "my-agent",
  apiKey: "my-api-key",
  maxRetries: 5,            // up to 5 retries (6 total attempts)
  retryBaseDelayMs: 1000,   // start at 1s, then 2s, 4s, 8s, 16s
});
```

Set `maxRetries: 0` to disable retries entirely.

### Methods

| Method | Returns | Description |
|--------|---------|-------------|
| `check(decisionType, query?, options?)` | `CheckResponse` or `ConciseCheckResponse` | Precedent lookup |
| `trace(request)` | `TraceResponse` | Record a decision |
| `query(filters?, options?)` | `QueryResponse` | Structured query |
| `search(query, limit?)` | `SearchResponse` | Semantic search |
| `recent(options?)` | `Decision[]` | Recent decisions |

Use `format: "concise"` to receive a summary and optional citation
guidance. Read full outcomes before relying on a truncated excerpt.
Only cite a hint when it directly influenced your choice.

```typescript
const page = await client.check("policy", "archive.workers", {
  project: "library",
  format: "concise",
});
console.log(page.summary, page.action_needed, page.precedent_ref_hint);
```

## Middleware

The `withAkashi` function wraps a decision-making function with automatic check and trace:

```typescript
import { AkashiClient, withAkashi } from "akashi";
import type { CheckResponse, TraceRequest } from "akashi";

const client = new AkashiClient({ baseUrl: "...", agentId: "...", apiKey: "..." });

const result = await withAkashi(client, "model_selection", async (precedents) => {
  // Use precedents.decisions to inform your choice...
  const model = precedents.has_precedent ? precedents.decisions[0].outcome : "gpt-4o";

  return {
    model,
    toTrace: (): TraceRequest => ({
      decisionType: "model_selection",
      outcome: `chose ${model}`,
      confidence: 0.85,
      reasoning: "Based on precedent analysis",
    }),
  };
});

console.log(result.model);
```

The return value must implement the `Traceable` interface (a `toTrace()` method returning `TraceRequest`).

## Error handling

All errors extend `AkashiError` and include `statusCode` and `message`:

```typescript
import {
  AkashiError,           // Base class
  AuthenticationError,   // 401
  AuthorizationError,    // 403
  NotFoundError,         // 404
  ValidationError,       // 400
  ConflictError,         // 409
  ServerError,           // 5xx
} from "akashi";

try {
  await client.check("...");
} catch (err) {
  if (err instanceof NotFoundError) {
    // handle 404
  }
}
```

## Types

All types are exported from the main entry point:

```typescript
import type {
  Decision, Alternative, Evidence, DecisionConflict,
  TraceRequest, TraceAlternative, TraceBinding, TraceEvidence,
  TraceResponse, CheckResponse, QueryResponse,
  SearchResult, SearchResponse, QueryFilters,
  Traceable, AkashiConfig,
} from "akashi";
```

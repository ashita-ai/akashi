# Subsystem Reference

This reference covers embeddings, rate limiting and Qdrant search when running
Akashi [with services](https://github.com/ashita-ai/akashi/blob/main/README.md#with-services). See [decisions](decisions.md),
[conflicts](conflicts.md), [configuration](configuration.md) and the [runbook](runbook.md).

---

## Embedding Provider

The embedding provider is selected at startup and used for the server's lifetime.

### Provider Chain

```
AKASHI_EMBEDDING_PROVIDER=auto (default)
    │
    ├─ Try Ollama (GET /api/tags, 2s timeout)
    │  ├─ Reachable → OllamaProvider
    │  └─ Unreachable ↓
    │
    ├─ Check OPENAI_API_KEY
    │  ├─ Set → OpenAIProvider
    │  └─ Empty ↓
    │
    └─ NoopProvider (skips embedding generation)
```

Set `AKASHI_EMBEDDING_PROVIDER` to `ollama`, `openai`, or `noop` to skip auto-detection.

### Provider Implementations

| Provider | Model | Dimensions | Context Window | Data Residency |
|----------|-------|------------|----------------|----------------|
| `OllamaProvider` | `mxbai-embed-large` | 1024 | 512 tokens | On-premises |
| `OpenAIProvider` | `text-embedding-3-small` | 1024 | 8191 tokens | OpenAI servers |
| `NoopProvider` | N/A | configurable | N/A | N/A |

### Input Truncation

Both providers truncate input at a word boundary before sending, using a shared `truncateText` function. This prevents silent failures where the API rejects oversized input and the decision stores with `embedding = NULL`.

| Provider | Max chars | Approx tokens | Model limit |
|----------|-----------|---------------|-------------|
| Ollama | 2,000 | ~500 | 512 tokens |
| OpenAI | 30,000 | ~7,500 | 8,191 tokens |

**Ollama** also has a server-side safety net: the `/api/embed` endpoint truncates at the token level if the character-based estimate overshoots.

Decisions are always stored in full — only the embedding input is truncated.

### Batch Support

`EmbedBatch` first tries Ollama's native batch API (`/api/embed` with an array input). If that fails (e.g., older Ollama versions), it falls back to concurrent single-text requests with a semaphore (max 4 concurrent).

OpenAI's `EmbedBatch` truncates all texts, then sends them in a single API call (native batch).

### Embedding Backfill

On startup, the server queries for decisions with `embedding IS NULL` and processes them in batches. This handles decisions that were created when the embedding provider was unavailable (e.g., Ollama was down) or before the provider was configured.

The backfill runs once per startup and logs progress:

```
{"level":"INFO","msg":"backfill: embedded decisions","count":5,"batch":1}
{"level":"INFO","msg":"embedding backfill complete","count":5}
```

### What Gets Embedded

Two embeddings are computed per decision:

| Embedding | Input | Stored As |
|-----------|-------|-----------|
| Full | `{decision_type}: {outcome} {reasoning}` | `decisions.embedding` |
| Outcome-only | `{outcome}` | `decisions.outcome_embedding` |

The full embedding powers semantic search and conflict **topic similarity**. The outcome-only embedding powers conflict **outcome divergence**. Alternatives and evidence are not included. See [decisions.md](decisions.md).

### Outcome Embedding Backfill

On startup, after the main embedding backfill, the server also backfills `outcome_embedding` for decisions that have `embedding` but not `outcome_embedding`. This handles decisions created before migration 027.

### Failure Behavior

If embedding fails for a decision (provider error, timeout, etc.), the decision is stored with `embedding = NULL`. It remains queryable via SQL filters and full-text search, but is invisible to semantic (vector) search. The server retries missing embeddings at startup and every five minutes.

---

## Rate Limiting

### Interface

```go
type Limiter interface {
    Allow(ctx context.Context, key string) (Result, error)
    Close() error
}
```

Implementations must be safe for concurrent use. Errors are treated as fail-open: a broken limiter does not block traffic.

### OSS Implementation: MemoryLimiter

In-memory token bucket with per-key independent buckets.

- **Refill**: Tokens are added at `rate` per second (default 100).
- **Burst**: Bucket capacity (default 200). A new key starts with a full bucket.
- **Eviction**: A background goroutine evicts keys not accessed in 10 minutes (runs every minute).

### Key Construction

- **Authenticated requests:** `org:<uuid>:agent:<id>` for agent/JWT credentials, and `org:<uuid>:key:<key_id>` for managed API keys. Platform admins bypass rate limiting.
- **Unauthenticated paths** (`/auth/token`, `/health`, etc.): Rate-limited per client IP as `ip:<client_ip>` (respecting `AKASHI_TRUST_PROXY` when configured).

### HTTP Behavior

When rate limited, the server returns `429 Too Many Requests` with the standard JSON error envelope (`{"error": {"code": "RATE_LIMITED", "message": "..."}, "meta": {...}}`) and `Retry-After` / `X-RateLimit-*` headers.

### Enterprise Extension

Enterprise deployments replace `MemoryLimiter` with a Redis-backed implementation for cross-instance coordination. The `Limiter` interface is the contract — the middleware is unaware of the backing store.

---

## Search Pipeline (Qdrant Sync)

Decisions are stored in PostgreSQL (source of truth) and indexed in Qdrant (derived search index). The outbox pattern ensures eventual consistency without distributed transactions.

### Data Flow

```
POST /v1/trace
    │
    ├─ 1. Decision written to PostgreSQL (with embedding)
    ├─ 2. Row inserted into search_outbox (same transaction)
    │
    └─ (async) OutboxWorker polls search_outbox
         │
         ├─ SELECT ... FOR UPDATE SKIP LOCKED (batch, max 100)
         ├─ Lock entries for 60s
         ├─ Fetch full decision data from PostgreSQL
         ├─ Upsert points to Qdrant (or delete)
         │
         ├─ Success → DELETE from search_outbox
         └─ Failure → INCREMENT attempts, exponential backoff
                       (2^attempts seconds, capped at 5 min)
```

### Qdrant Collection

Created automatically on startup if missing. Configuration:

| Property | Value |
|----------|-------|
| Collection name | `akashi_decisions` (configurable) |
| Vector size | 1024 (matches embedding dimensions) |
| Distance metric | Cosine similarity |
| HNSW M | 16 |
| HNSW ef_construct | 128 |

**Payload indexes** support filtered search. Keyword fields include
`org_id`, `agent_id`, `decision_type`, `session_id`, `tool`, `model` and
`project`. Float fields include `confidence`, `completeness_score` and
`valid_from_unix`.

At startup, Akashi checks the existing collection's payload schema and
skips indexes with the expected type. It requests missing indexes. When a
type differs, Akashi logs a warning and requests the expected type once.
Qdrant can change the field's index type in response. If the schema lookup
fails, Akashi requests all ten indexes. An index creation error still stops
startup.

Tenant isolation: every query includes `org_id` as a required filter.

### Retry and Dead Letters

| Behavior | Value |
|----------|-------|
| Max attempts | 10 |
| Backoff | Exponential: `2^attempts` seconds, capped at 5 minutes |
| Dead-letter cleanup | Entries with `attempts >= 10` and older than 7 days are archived to `search_outbox_dead_letters`, then deleted from `search_outbox` (checked hourly) |
| Lock duration | 60 seconds per batch (prevents double-processing) |

Dead-lettered entries remain in PostgreSQL and are queryable via SQL. They are not indexed in Qdrant until manually reset:

```sql
UPDATE search_outbox
SET attempts = 0, locked_until = NULL, last_error = NULL
WHERE attempts >= 10;
```

**This only works within the 7-day window.** After the hourly cleanup archives an entry, it
is no longer in `search_outbox` and the `UPDATE` above matches nothing — it succeeds and does
nothing, which is the worst way to find out. To replay an archived entry, re-queue it:

```sql
INSERT INTO search_outbox (decision_id, org_id, operation)
SELECT decision_id, org_id, operation
FROM search_outbox_dead_letters
WHERE outbox_id = <id>
ON CONFLICT (decision_id, operation) DO UPDATE
   SET attempts = 0, locked_until = NULL, last_error = NULL, created_at = now();
```

### Re-Scoring

Raw Qdrant similarity scores are adjusted before returning results:

Five outcome signals are combined into a weight that scales raw similarity, alongside a recency
decay. Assessment feedback dominates at 40%, then citations, stability, agreement, and conflict
win rate.

A visible review loss removes the boosts for citations and agreement.
The search result keeps the original counts. A reference may explain
why an old rule changed. Direct assessments still count. A majority of
incorrect assessments removes all five boosts.

**The authoritative formula is the doc comment on `ReScore` in `internal/search/search.go`** —
read it there for exact weights and edge cases. The high-level components are:

- **Assessment (primary, 40%)**: Explicit correctness feedback from `akashi_assess`. Contributes 0 when no assessments exist.
- **Citations (25%)**: Percentile-normalized within the org when percentile data is available; falls back to a logarithmic cap (saturating at 5 citations) when it is not.
- **Stability (15%)**: Each predecessor scores zero for stability if its first confirmed replacement takes effect from zero to less than 48 hours later. A backdated replacement keeps its signed delay and falls outside that interval. Suggestions and undone reviews do not count.
- **Agreement (10%) / conflict win rate (10%)**: Minor boosts based on consensus signals. Win rate contributes 0 when there is no conflict history.
- **Recency decay**: `1 / (1 + age_days/90)` — halved at 90 days, but hyperbolic rather than exponential, so it keeps flattening rather than halving again (one third at 180 days, not one quarter).
- **Completeness**: not a factor. It was removed deliberately — a thoroughly filled-out trace is not a correct one.
- **Over-fetch**: Qdrant returns `limit * 3` results; re-scoring and truncation happen in Go.

### Graceful Shutdown

On shutdown, the outbox worker:

1. Cancels the poll loop.
2. Runs one final `processBatch` with the caller's drain context (respects deadline).
3. Signals completion via the `done` channel.

If the drain context expires before the final batch completes, the log emits `"search outbox: drain timed out"`. Remaining entries stay in the outbox and sync on next startup.

### Fallback: No Qdrant

When `QDRANT_URL` is empty, the outbox worker is not started and `POST /v1/search` falls back to PostgreSQL full-text search (`tsvector` with GIN index) plus ILIKE matching. Semantic similarity is unavailable; results are ranked by text relevance only.


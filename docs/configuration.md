# Configuration Reference

These environment variables configure Akashi [with services](https://github.com/ashita-ai/akashi/blob/main/README.md#with-services).
See [`.env.example`](https://github.com/ashita-ai/akashi/blob/main/.env.example) for an example. For SQLite, see the
[self-contained setup](https://github.com/ashita-ai/akashi/blob/main/README.md#self-contained).

## Required

| Variable | Default | Description |
|----------|---------|-------------|
| `DATABASE_URL` | `postgres://akashi:akashi@localhost:6432/akashi?sslmode=disable` | PostgreSQL connection string for queries and writes. The default assumes PgBouncer on port 6432; for direct Postgres use port 5432 |
| `AKASHI_ADMIN_API_KEY` | _(empty)_ | Bootstrap API key for the admin agent. Required when the agents table is empty |

## Server

| Variable | Default | Description |
|----------|---------|-------------|
| `AKASHI_PORT` | `8080` | HTTP listen port |
| `AKASHI_READ_TIMEOUT` | `30s` | HTTP read timeout |
| `AKASHI_WRITE_TIMEOUT` | `30s` | HTTP write timeout |
| `AKASHI_MAX_REQUEST_BODY_BYTES` | `1048576` | Max request body size (1 MB) |
| `AKASHI_EXPORT_PAGE_SIZE` | `100` | Batch size for `GET /v1/export/decisions` NDJSON streaming (keyset pagination). Larger values reduce round-trips on large exports; smaller values lower per-page memory. Must be between 1 and 10000 |
| `AKASHI_LOG_LEVEL` | `info` | Log level: `debug`, `info`, `warn`, `error` |
| `AKASHI_CORS_ALLOWED_ORIGINS` | _(empty)_ | Comma-separated allowed CORS origins. Empty = deny cross-origin browser requests unless same-origin |

## Database

| Variable | Default | Description |
|----------|---------|-------------|
| `NOTIFY_URL` | `postgres://akashi:akashi@localhost:5432/akashi?sslmode=disable` | Direct Postgres connection for LISTEN/NOTIFY (SSE). Must bypass PgBouncer — transaction-mode poolers do not support LISTEN. Set `NOTIFY_URL=` to disable SSE push entirely |
| `AKASHI_DB_MAX_CONNS` | `0` (pgxpool default: `max(4, NumCPU)`) | Maximum connections in the pool. With 11+ background workers, HTTP handlers, and async goroutines, production deployments should set this explicitly (e.g. 20–50) to avoid pool exhaustion |
| `AKASHI_DB_MIN_CONNS` | `0` (pgxpool default: `0`) | Minimum idle connections kept open. Setting this avoids cold-start latency when traffic arrives after an idle period |
| `AKASHI_SKIP_EMBEDDED_MIGRATIONS` | `false` | Skip startup migrations when Atlas or another external runner owns them. Embedded migrations require a direct or session-pooled `DATABASE_URL` to hold a PostgreSQL advisory lock. For transaction-mode PgBouncer, run migrations separately and set this to `true`. |

See [ADR-007](https://github.com/ashita-ai/akashi/blob/main/adrs/ADR-007-dual-postgres-connections.md) for why two connections are needed.

## Authentication

| Variable | Default | Description |
|----------|---------|-------------|
| `AKASHI_ADMIN_API_KEY` | _(empty)_ | Bootstrap admin API key. If no agents exist and this is empty, startup fails to prevent admin lockout |
| `AKASHI_JWT_PRIVATE_KEY` | _(empty)_ | Path to Ed25519 private key PEM file. **Empty = ephemeral key generated on every startup** — all tokens are invalidated on each restart. Use persistent keys for any real use. |
| `AKASHI_JWT_PUBLIC_KEY` | _(empty)_ | Path to Ed25519 public key PEM file (must be set alongside the private key) |
| `AKASHI_JWT_EXPIRATION` | `24h` | JWT token lifetime |
| `AKASHI_SIGNUP_ENABLED` | `false` | Enable unauthenticated `POST /auth/signup` for self-serve org creation. Keep `false` for self-hosted; set `true` for cloud deployments |

Both key files must have `0600` permissions. The server rejects looser modes at startup.

**Generating persistent keys** (run once from the repo root):

```bash
go run scripts/genkey/main.go
# Writes: data/jwt_private.pem, data/jwt_public.pem
```

The `docker-compose.yml` mounts `./data` as `/data` in the container and sets the key paths to `/data/jwt_private.pem` and `/data/jwt_public.pem` by default, so the keys survive container rebuilds automatically.

See [ADR-005](https://github.com/ashita-ai/akashi/blob/main/adrs/ADR-005-auth-rbac.md) for the full auth architecture.

For `Authorization: ApiKey <agent_id>:<api_key>`, send `X-Akashi-Org-ID` when the same `agent_id` exists in multiple organizations. Ambiguous API key auth requests are rejected.

## Embeddings

| Variable | Default | Description |
|----------|---------|-------------|
| `AKASHI_EMBEDDING_PROVIDER` | `auto` | Provider selection: `auto`, `ollama`, `openai`, `noop` |
| `AKASHI_EMBEDDING_DIMENSIONS` | `1024` | Vector dimensionality (must match the chosen model) |
| `OLLAMA_URL` | `http://localhost:11434` | Ollama server address |
| `OLLAMA_MODEL` | `mxbai-embed-large` | Ollama embedding model |
| `OPENAI_API_KEY` | _(empty)_ | OpenAI API key. Required when provider is `openai` |
| `AKASHI_EMBEDDING_MODEL` | `text-embedding-3-small` | OpenAI embedding model |

In `auto` mode, the server checks Ollama at startup, then OpenAI if
`OPENAI_API_KEY` is set. If neither is available, `noop` skips embedding
generation. See [ADR-006](https://github.com/ashita-ai/akashi/blob/main/adrs/ADR-006-embedding-provider-chain.md).

## Vector Search (Qdrant)

| Variable | Default | Description |
|----------|---------|-------------|
| `QDRANT_URL` | _(empty)_ | Qdrant URL. `:6334` (gRPC) is preferred; `:6333` (REST) is accepted and auto-mapped to `:6334`. Empty = text search fallback |
| `QDRANT_API_KEY` | _(empty)_ | Qdrant API key |
| `QDRANT_COLLECTION` | `akashi_decisions` | Qdrant collection name |
| `AKASHI_OUTBOX_POLL_INTERVAL` | `1s` | How often the outbox worker checks for pending syncs |
| `AKASHI_OUTBOX_BATCH_SIZE` | `100` | Max decisions synced to Qdrant per poll cycle |

Leave `QDRANT_URL` unset for PostgreSQL full-text search. Semantic search
and similarity-based conflict checks require both Qdrant and embeddings.
Once configured, Qdrant must be reachable at startup. See the
[self-hosting guide](self-hosting.md#2-with-qdrant-vector-search).

## Rate Limiting

| Variable | Default | Description |
|----------|---------|-------------|
| `AKASHI_RATE_LIMIT_ENABLED` | `true` | Enable rate limiting middleware |
| `AKASHI_RATE_LIMIT_RPS` | `100` | Sustained requests per second per key |
| `AKASHI_RATE_LIMIT_BURST` | `200` | Token bucket capacity (max burst size) per key |
| `AKASHI_TRUST_PROXY` | `false` | When true, use X-Forwarded-For for IP-based rate limits (e.g. behind load balancer) |

Keys are constructed as `org:<uuid>:agent:<id>` for authenticated requests. For unauthenticated paths (e.g. `/auth/token`), the key is `ip:<client_ip>`. Enable `AKASHI_TRUST_PROXY` only when behind a trusted reverse proxy; otherwise X-Forwarded-For can be spoofed.

The OSS distribution uses an in-memory token bucket. Enterprise deployments can substitute a Redis-backed implementation via the `ratelimit.Limiter` interface.

## Observability (OpenTelemetry)

| Variable | Default | Description |
|----------|---------|-------------|
| `OTEL_EXPORTER_OTLP_ENDPOINT` | _(empty)_ | OTLP HTTP endpoint. Empty = OTEL disabled |
| `OTEL_EXPORTER_OTLP_INSECURE` | `false` | Use HTTP instead of HTTPS for OTLP |
| `OTEL_SERVICE_NAME` | `akashi` | Service name in OTEL spans and metrics |
| `AKASHI_OTEL_SAMPLE_RATE` | `1.0` | Fraction of traces to sample (0.0–1.0). Uses `ParentBased(TraceIDRatioBased)` when < 1.0 |

## Conflict Detection

### Profiles

Conflict detection thresholds are composed from two independent dimensions:

1. **Embedding model profile** — compensates for different similarity distributions across models
2. **Detection profile** — controls aggressiveness (balanced/high_precision/high_recall)

The effective threshold = model base + detection adjustment. Individual env var overrides always take precedence.

#### Detection profiles

Set `AKASHI_CONFLICT_PROFILE` to control detection aggressiveness. The table below shows values for the default embedding model (`mxbai-embed-large`):

| Profile | Significance | Early Exit | Claim Topic Sim | Claim Div | Decision Topic Sim | Cross-Encoder | Decay Lambda | Use case |
|---------|-------------|------------|-----------------|-----------|-------------------|--------------|-------------|----------|
| `balanced` | 0.30 | 0.25 | 0.60 | 0.15 | 0.70 | 0.50 | 0.01 | General-purpose (default) |
| `high_precision` | 0.40 | 0.35 | 0.65 | 0.20 | 0.75 | 0.60 | 0.01 | Fewer false positives, may miss marginal real conflicts |
| `high_recall` | 0.20 | 0.15 | 0.55 | 0.10 | 0.65 | 0.35 | 0.005 | Catches more real conflicts, accepts more noise |

#### Embedding model profiles

Set `AKASHI_EMBEDDING_MODEL_PROFILE` to override automatic model detection. By default, the model is auto-detected from `OLLAMA_MODEL` or `AKASHI_EMBEDDING_MODEL`.

| Model | Claim Topic Sim | Claim Div | Decision Topic Sim | Notes |
|-------|-----------------|-----------|-------------------|-------|
| `mxbai-embed-large` | 0.60 | 0.15 | 0.70 | Default, original tuning target |
| `nomic-embed-text` | 0.55 | 0.12 | 0.65 | Wider similarity spread |
| `bge-large-en-v1.5` | 0.58 | 0.14 | 0.68 | Strong on retrieval benchmarks |
| `text-embedding-3-small` | 0.52 | 0.12 | 0.62 | OpenAI API, wider distribution |
| `text-embedding-3-large` | 0.55 | 0.13 | 0.65 | OpenAI API, highest quality |

Unknown models fall back to `mxbai-embed-large` defaults. Run `go run ./cmd/eval-conflicts --mode=benchmark` to calibrate thresholds for a new model.

### Thresholds

| Variable | Default | Description |
|----------|---------|-------------|
| `AKASHI_CONFLICT_PROFILE` | `balanced` | Named profile: `balanced`, `high_precision`, or `high_recall`. Sets coherent defaults for all thresholds below. Individual overrides take precedence |
| `AKASHI_EMBEDDING_MODEL_PROFILE` | _(auto-detected)_ | Embedding model name for threshold profile selection. Auto-detected from `OLLAMA_MODEL` or `AKASHI_EMBEDDING_MODEL`. Set explicitly to override auto-detection |
| `AKASHI_CONFLICT_CANDIDATE_LIMIT` | `20` | Max candidates retrieved from Qdrant per decision. Lower values reduce LLM cost; higher values improve recall for embedding-only scoring |
| `AKASHI_CONFLICT_SIGNIFICANCE_THRESHOLD` | `0.30` | Min significance (topic_sim × outcome_div) to store a conflict |
| `AKASHI_CONFLICT_EARLY_EXIT_FLOOR` | `0.25` | Min pre-LLM significance for early exit pruning. Candidates are sorted by significance descending; once significance drops below this floor (and the candidate doesn't qualify for the bi-encoder bypass), remaining candidates are skipped. Set to `0` to disable early exit |
| `AKASHI_CONFLICT_OUTCOME_SIM_FLOOR` | `0.85` | Min outcome embedding cosine similarity to suppress a candidate pair as complementary (outcomes effectively agree). Pairs at or above this threshold are skipped without an LLM call, unless claim-level scoring found genuine disagreement or the pair qualifies for the bi-encoder bypass. Set to `0` to disable |
| `AKASHI_CONFLICT_SUPPRESSION_SAMPLE_RATE` | `0.0` | Fraction of structurally suppressed pairs sampled deterministically into `suppressed_pair_samples` for blind evaluation (`0.0` disables; e.g. `0.05` for evaluation deployments). See [conflict-study.md](conflict-study.md) |
| `AKASHI_CONFLICT_CLAIM_TOPIC_SIM_FLOOR` | `0.60` | Min cosine similarity for two claims to be considered "about the same thing." Below this, claims are too unrelated to constitute a conflict |
| `AKASHI_CONFLICT_CLAIM_DIV_FLOOR` | `0.15` | Min outcome divergence between two claims to count as a genuine disagreement. Below this, claims effectively agree |
| `AKASHI_CONFLICT_DECISION_TOPIC_SIM_FLOOR` | `0.70` | Min decision-level topic similarity to activate claim-level scoring. Below this, decisions are about different enough topics that claim analysis adds noise |
| `AKASHI_CONFLICT_REFRESH_INTERVAL` | `30s` | Poll interval for conflict hooks, notification retention and agent state refresh. [Conflict SSE](runbook.md#conflict-replay-and-deduplication) wakes at commit and catches up on each 15-second heartbeat. |
| `AKASHI_CONFLICT_LLM_MODEL` | _(empty)_ | LLM model for conflict validation. Set to an Ollama model name (e.g. `qwen3.5:9b`) to use local validation, or leave empty to auto-detect (OpenAI if `OPENAI_API_KEY` is set, otherwise noop). |
| `AKASHI_CONFLICT_OPENAI_MODEL` | `gpt-4o-mini` | OpenAI judge model used when `AKASHI_CONFLICT_LLM_MODEL` is unset and `OPENAI_API_KEY` is set. Stronger judges materially improve queue precision (see [conflict-detection.md](conflict-detection.md)); raise `AKASHI_CONFLICT_LLM_TIMEOUT` for reasoning models |
| `AKASHI_CONFLICT_SCREEN_MODEL` | _(empty)_ | Optional stage-1 screening model for ADR-017's two-stage cascade (empty = disabled). Select a model available to the configured account. Candidates flagged as contradictions, replacements or refinements go to `AKASHI_CONFLICT_OPENAI_MODEL` for confirmation. After changing either model, [check failed pairs](scoring-retries.md). |
| `AKASHI_CONFLICT_BINDING_EXTRACTION` | `false` | Extract structured parameter bindings from decision prose via LLM alongside agent-declared bindings. Declared bindings always take precedence; conflicts involving extracted bindings use `scoring_method = 'binding_extracted_v1'` |
| `AKASHI_CONFLICT_BINDING_MODEL` | _(empty)_ | OpenAI model used for LLM binding extraction when `AKASHI_CONFLICT_BINDING_EXTRACTION=true`. When empty, falls back to `AKASHI_CONFLICT_SCREEN_MODEL` or `gpt-4o-mini`. |
| `AKASHI_CONFLICT_LLM_TIMEOUT` | `15s` | OpenAI validation deadline per call. For reasoning models start with 120s and measure timeouts. A timed-out pair enters the [retry queue](scoring-retries.md) with five total attempts per scorer version. |
| `AKASHI_CONFLICT_OLLAMA_TIMEOUT` | `90s` | Per-call deadline for Ollama conflict validation and warmup. Use a positive duration. Caller deadlines still apply. A timeout leaves a durable pair eligible for retry. |
| `AKASHI_CONFLICT_OLLAMA_NO_THINK` | `false` | Set to `true` to send `think: false` to a compatible Ollama judge. The default omits the field. Compare accuracy and timeouts first. Changing this option creates a distinct scorer version. Embeddings and claim extraction are unaffected. |
| `AKASHI_CONFLICT_OLLAMA_STRUCTURED` | `false` | Request a JSON schema for Ollama conflict verdicts. Unsupported or malformed responses count as errors. Test accuracy and false alarms with `--mode=ollama --check-order` before enabling. Independent of thinking mode. Changes the scorer version. |
| `AKASHI_CONFLICT_LLM_THREADS` | `floor(NumCPU/3)`, min 1 | CPU threads Ollama may use per inference call. Caps Ollama thread usage so conflict validation does not starve the main request-handling goroutines. Set to `0` to let Ollama decide (uses all available cores). |
| `AKASHI_CONFLICT_BACKFILL_WORKERS` | `4` | Maximum concurrent backfill workers. Each processes a single retry or discovers one decision with up to four concurrent validations. Akashi limits backfill to one worker for a direct Ollama validator. |
| `AKASHI_CONFLICT_BACKFILL_BATCH_SIZE` | `500` | Maximum work items per batch. A due retry consumes one slot and each remaining slot can process one unscored decision. A sweep can run multiple batches. |
| `AKASHI_CONFLICT_BACKFILL_INTERVAL` | `5m` | How often to sweep for due validation retries and decisions that missed inline scoring. A sweep also runs at startup. |
| `AKASHI_CONFLICT_BACKFILL_WINDOW` | `0` (unbounded) | How far back to discover unscored decisions, e.g. `720h` for 30 days. Widening the window later picks up older unscored decisions. Scheduled pair retries run independently of this window. |
| `AKASHI_CONFLICT_DECAY_LAMBDA` | `0.01` | Temporal decay rate for conflict significance. Higher values penalize older decision pairs more aggressively. Set to `0` to disable temporal decay. |
| `AKASHI_CONFLICT_MAX_GAP` | `0` (disabled) | Maximum allowed time separation `\|valid_from_a - valid_from_b\|` for pre-LLM conflict candidate pairs per ADR-017 Decision 5. When > 0 (e.g. `72h`), pairs farther apart than this duration are skipped before LLM validation. Set to `0` to disable. |
| `AKASHI_CONFLICT_NLI_URL` | _(empty)_ | URL of the NLI sidecar for stance-aware conflict pre-filtering (e.g. `http://nli:5000`). Uses a DeBERTa-v3-base NLI model trained on entailment/contradiction/neutral classification — more accurate than generic cross-encoders for decision conflict detection. Same `POST /score` contract as the cross-encoder. Takes precedence over `AKASHI_CONFLICT_CROSS_ENCODER_URL` when both are set. See `services/nli/` for the sidecar source. Empty = disabled |
| `AKASHI_CONFLICT_CROSS_ENCODER_URL` | _(empty)_ | URL of an external cross-encoder reranking service. When set, candidate pairs are scored for contradiction likelihood before LLM validation; pairs below `AKASHI_CONFLICT_CROSS_ENCODER_THRESHOLD` are filtered out, reducing LLM calls by 50-80%. The service must expose `POST /score` accepting `{"text_a": "...", "text_b": "..."}` and returning `{"score": 0.0-1.0}`. Superseded by `AKASHI_CONFLICT_NLI_URL` when both are set. Empty = disabled |
| `AKASHI_CONFLICT_CROSS_ENCODER_THRESHOLD` | `0.50` | Minimum contradiction score (0-1) for a candidate pair to proceed to LLM validation. Applies to both the NLI sidecar and cross-encoder. Lower values pass more pairs (higher recall, more LLM cost). Higher values filter more aggressively (lower recall, fewer LLM calls). Only effective when `AKASHI_CONFLICT_NLI_URL` or `AKASHI_CONFLICT_CROSS_ENCODER_URL` is set |
| `AKASHI_CLAIM_EXTRACTION_LLM` | `false` | Use the conflict LLM model for structured claim extraction. When enabled, claims are extracted with categories (finding, recommendation, assessment, status) and only findings and assessments participate in conflict scoring. Requires `AKASHI_CONFLICT_LLM_MODEL` or `OPENAI_API_KEY` to be set; falls back to regex extraction if LLM is unavailable. |
| `AKASHI_FORCE_CONFLICT_RESCORE` | `false` | On startup with an LLM validator, clear eligible open conflicts, reset discovery and clear the active version’s pair ledger across all organizations in one transaction. Reviewed resolutions, false positives and protected labels survive. Disable after one restart to avoid repeat charges. |

## Event WAL (Write-Ahead Log)

The WAL is **enabled by default** to ensure crash durability for buffered events. Without it, a process crash between flush intervals loses all in-memory events.

| Variable | Default | Description |
|----------|---------|-------------|
| `AKASHI_WAL_DIR` | `./data/wal` | Directory for WAL segment files. Created automatically on startup if it doesn't exist. Override to place WAL on a faster disk (e.g. `/var/lib/akashi/wal`) |
| `AKASHI_WAL_DISABLE` | `false` | Set to `true` to explicitly disable WAL (dev/testing only). Events will be buffered in memory only and lost on crash |
| `AKASHI_WAL_SYNC_MODE` | `batch` | Sync mode: `full` (fsync per write, safest), `batch` (periodic fsync, default), `none` (dev only, data loss on crash) |
| `AKASHI_WAL_SYNC_INTERVAL` | `10ms` | How often to fsync in `batch` mode. Lower = safer, higher = faster throughput |
| `AKASHI_WAL_SEGMENT_SIZE` | `67108864` | Max segment file size in bytes before rotation (default 64 MB) |
| `AKASHI_WAL_SEGMENT_RECORDS` | `100000` | Max records per segment before rotation |

When enabled, every event is written to the WAL before being buffered in memory. On startup, un-flushed events are recovered from the WAL and replayed to Postgres via an idempotent insert path. After a successful COPY flush, the WAL checkpoint advances and old segment files are reclaimed. See the architecture overview in `internal/service/trace/wal.go`.

Existing deployments that set `AKASHI_WAL_DIR` explicitly will continue to work unchanged. Deployments that relied on WAL being disabled by default should set `AKASHI_WAL_DISABLE=true` if they want to preserve the old behavior.

## Tuning

| Variable | Default | Description |
|----------|---------|-------------|
| `AKASHI_EVENT_BUFFER_SIZE` | `1000` | In-memory event buffer capacity before COPY flush |
| `AKASHI_EVENT_FLUSH_TIMEOUT` | `100ms` | Max time between buffer flushes |
| `AKASHI_INTEGRITY_PROOF_INTERVAL` | `5m` | How often Merkle tree proofs are built for new decisions |
| `AKASHI_INTEGRITY_AUDIT_INTERVAL` | `15m` | How often a sampling integrity audit runs. Each tick picks one random org and verifies its 10 newest proofs. With N orgs, each org is audited roughly every N × 15 min. Set `AKASHI_INTEGRITY_FULL_AUDIT_INTERVAL` > 0 to guarantee periodic exhaustive coverage |
| `AKASHI_INTEGRITY_AUDIT_TIMEOUT` | `5m` | Timeout for each integrity audit tick (both sampling and full sweep per-org) |
| `AKASHI_INTEGRITY_FULL_AUDIT_INTERVAL` | `24h` | How often the exhaustive integrity audit runs across all orgs. `0` = disabled |
| `AKASHI_INTEGRITY_FULL_AUDIT_PROOFS` | `50` | Number of proofs to check per org during a full audit sweep |
| `AKASHI_ENABLE_DESTRUCTIVE_DELETE` | `false` | Enables irreversible `DELETE /v1/agents/{agent_id}`. Keep `false` in production unless explicitly needed for GDPR workflows |
| `AKASHI_SHUTDOWN_HTTP_TIMEOUT` | `10s` | HTTP shutdown grace timeout (`0` = wait indefinitely) |
| `AKASHI_SHUTDOWN_ASYNC_DRAIN_TIMEOUT` | `30s` | Maximum time to drain in-flight post-trace async work (claim generation, conflict scoring) during shutdown. `0` = wait indefinitely |
| `AKASHI_SHUTDOWN_BUFFER_DRAIN_TIMEOUT` | `30s` | Maximum time to flush in-memory events to Postgres during shutdown. `0` = wait indefinitely. The 30s default prevents process hang on unreachable database while giving the WAL time to recover unflushed events on restart. |
| `AKASHI_SHUTDOWN_OUTBOX_DRAIN_TIMEOUT` | `0` | Outbox drain timeout (`0` = wait indefinitely) |
| `AKASHI_SHUTDOWN_LOOP_DRAIN_TIMEOUT` | `10s` | Maximum time to wait for background loops (conflict backfill, retention, integrity audit, etc.) to exit during shutdown. `0` = wait indefinitely |
| `AKASHI_PERCENTILE_REFRESH_INTERVAL` | `1h` | How often to refresh per-org signal percentile caches used for distribution-aware ReScore normalization. Set to `0` to disable |
| `AKASHI_AUTO_RESOLVE_INTERVAL` | `1h` | How often the background auto-resolution worker runs to resolve eligible conflicts per org policy. Set to `0` to disable |
| `AKASHI_ASSESSMENT_PROMPT_LIMIT` | `10` | Maximum decisions returned by `GET /v1/decisions/pending-assessment` and the `akashi_pending_assessments` MCP tool in a single call. Range: 1–100 |
| `AKASHI_ASSESSMENT_WINDOW_<TYPE>` | _see below_ | Per-decision-type window (`time.Duration`) before an unassessed decision is surfaced for follow-up. `<TYPE>` is uppercased (e.g. `AKASHI_ASSESSMENT_WINDOW_ARCHITECTURE=72h`). The literal value `0` disables prompting for that type. Built-in defaults: `architecture`, `security`, `design`, `trade_off` = 168h (7d); `planning` = 720h (30d); all other types = disabled |

## Write Idempotency

For retry-safe write APIs (`POST /v1/trace`, `POST /v1/runs`, `POST /v1/runs/{run_id}/events`), clients can send:

- `Idempotency-Key: <unique-key>`

Behavior:

- Same key + same payload => server replays the original success response (no duplicate write).
- Same key + different payload => `409 CONFLICT`.
- Same key while the first request is still processing => `409 CONFLICT` (retry later).

Scope and matching rules:

- Keys are scoped by `(org_id, agent_id, endpoint, idempotency_key)`.
- For run events, `endpoint` includes the concrete run ID (for example `POST:/v1/runs/<run_id>/events`).
- Payload matching uses a server-side SHA-256 hash of the canonical JSON payload:
  - `POST /v1/trace`: request body plus header-derived context that changes write semantics.
  - `POST /v1/runs`: request body.
  - `POST /v1/runs/{run_id}/events`: request body only.
- Replayed responses preserve the original HTTP status code and response body.

Client guidance:

- Use a UUIDv4 (or similarly random) key per logical write attempt.
- Retry transient network failures with the same key and same payload.
- On `409` with "already in progress", back off and retry.
- Never reuse a key for a different payload.

Operational idempotency settings:

| Variable | Default | Description |
|----------|---------|-------------|
| `AKASHI_IDEMPOTENCY_CLEANUP_INTERVAL` | `1h` | Background cleanup cadence for idempotency records |
| `AKASHI_IDEMPOTENCY_COMPLETED_TTL` | `168h` (7d) | Retention for completed idempotency records |
| `AKASHI_IDEMPOTENCY_ABANDONED_TTL` | `24h` | Retention for abandoned in-progress idempotency records |

## IDE Hook Endpoints

| Variable | Default | Description |
|----------|---------|-------------|
| `AKASHI_HOOKS_ENABLED` | `true` | Enable `/hooks/*` IDE integration endpoints for Claude Code and Cursor. When disabled, the routes are not registered |
| `AKASHI_HOOKS_API_KEY` | _(empty)_ | Optional API key for non-localhost hook access. When set, remote clients can authenticate with `X-Akashi-Hook-Key` header. Empty = localhost-only (recommended for local dev) |
| `AKASHI_AUTO_TRACE` | `true` | Automatically trace git commits detected in `PostToolUse` hooks as decisions with `confidence: 0.5`. Set to `false` to disable auto-tracing |

Hook endpoints (`/hooks/session-start`, `/hooks/pre-tool-use`, `/hooks/post-tool-use`) are unauthenticated but restricted to localhost by default (or via `X-Akashi-Hook-Key` when `AKASHI_HOOKS_API_KEY` is configured). They enable IDE agents to receive context injection, edit gating, and automatic decision tracing without shell-script marker files.

A commit hook queues work in the background, so a successful hook response
doesn't guarantee the decision was saved. For local checkouts the hook reads
the subject, body, and changed files from the same commit (excluding uncommitted
edits). Without access to that checkout it falls back to the quoted title supplied
by the client; when unavailable, the hook skips automatic recording and suggests
tracing manually.

## Completeness Profiles

| Variable | Default | Description |
|----------|---------|-------------|
| `AKASHI_COMPLETENESS_PROFILES` | _(empty)_ | JSON map of `decision_type` → profile overrides (`min_evidence`, `alternatives_expected`, `max_confidence_no_evidence`) for completeness tips. Validated at startup (`min_evidence >= 0`, `max_confidence_no_evidence` in `[0.0, 1.0]`; omitted fields inherit built-in defaults). See [quality-scoring.md](quality-scoring.md) |
| `AKASHI_STANDARD_DECISION_TYPES` | _(built-in 12)_ | Comma-separated list of decision types considered "standard" for suggestion tips. Replaces the built-in defaults when set. Example: `architecture,security,data_pipeline,access_control` |

## Trace Quality Warnings

| Variable | Default | Description |
|----------|---------|-------------|
| `AKASHI_HIGH_CONFIDENCE_WARN_THRESHOLD` | `0.85` | Confidence above this with zero evidence items triggers a `warnings` array in the trace response. Set to `1.0` to disable |

## Completeness Ingest Gate

The optional completeness ingest gate lets operators warn on or refuse low-completeness traces at ingest time using the same structural completeness score computed for every trace (see [quality-scoring.md](quality-scoring.md)). Disabled by default.

| Variable | Default | Description |
|----------|---------|-------------|
| `AKASHI_MIN_COMPLETENESS_MODE` | `off` | Gate behavior: `off` (default — never blocks), `warn` (accept and attach a warning to the response), or `reject` (refuse with HTTP 422 / MCP tool error). Aliases: `disabled`/`warning`/`block` |
| `AKASHI_MIN_COMPLETENESS` | `0.0` | Global minimum completeness score in `[0.0, 1.0]`. Traces below this are gated according to mode. A non-positive value disables the global floor (the gate then only fires for types listed in `_BY_TYPE`) |
| `AKASHI_MIN_COMPLETENESS_BY_TYPE` | _(empty)_ | JSON object mapping `decision_type` → per-type floor. Overrides the global floor for the named type. Keys are lowercased on load. Example: `{"security":0.60,"architecture":0.55,"code_review":0.45}` |

**Examples.**

Reject any trace that scores below 0.30:

```sh
AKASHI_MIN_COMPLETENESS_MODE=reject
AKASHI_MIN_COMPLETENESS=0.30
```

Enforce a per-type bar for high-stakes decisions only, leaving everything else ungated:

```sh
AKASHI_MIN_COMPLETENESS_MODE=reject
AKASHI_MIN_COMPLETENESS=0
AKASHI_MIN_COMPLETENESS_BY_TYPE={"security":0.60,"architecture":0.55}
```

Warn-only mode for a soft rollout — agents see what would be blocked without breaking ingest:

```sh
AKASHI_MIN_COMPLETENESS_MODE=warn
AKASHI_MIN_COMPLETENESS=0.30
```

**Response shape.**

In `reject` mode the HTTP API returns `422 Unprocessable Entity` with the `COMPLETENESS_BELOW_THRESHOLD` error code and a `details` object carrying `decision_type`, `completeness_score`, and `required_min`. The MCP `akashi_trace` tool returns the same information in a tool-error message. Rejected trace attempts are recorded in `mutation_audit_log` with operation `trace_decision_rejected` before the 422/tool error is returned. In `warn` mode the trace is persisted (201) and a string is appended to the response `warnings` array. The gate exposes two OTel counters: `akashi.trace.completeness_gate_rejects` and `akashi.trace.completeness_gate_warns`, both labeled by `decision_type`.

When running with services, the gate applies to HTTP `POST /v1/trace`,
the MCP `akashi_trace` tool and the IDE auto-trace hook. The self-contained
binary (`akashi-local`) ignores these variables and keeps the gate off.

## Data retention

Akashi supports per-org data retention policies that automatically delete decisions older than a configured threshold. Policies are set via `PUT /v1/retention` (admin-only). Legal holds (`POST /v1/retention/hold`) exempt matching decisions from both automated and GDPR deletion. All deletion operations are recorded in the `deletion_audit_log` table.

| Variable | Default | Description |
|----------|---------|-------------|
| `AKASHI_RETENTION_INTERVAL` | `24h` | How often the background retention worker runs. Set to `0` to disable. |
| `AKASHI_SUPERSEDES_SUGGESTION_TTL` | `720h` (30d) | Lifetime of unconfirmed detector-inferred supersedes suggestions before pruning. The retention loop deletes `decision_supersedes` rows with `relationship='suggested'` older than this. Set to `0` to disable pruning. |

## Claim embedding retry

When claim embedding generation fails during tracing (network issues, provider downtime), Akashi records the failure and retries with exponential backoff (5min, 20min, capped at 3 attempts). Successful retries automatically trigger conflict scoring.

| Variable | Default | Description |
|----------|---------|-------------|
| `AKASHI_CLAIM_RETRY_INTERVAL` | `2m` | How often the background claim embedding retry loop runs. Set to `0` to disable. |

## Self-contained CLI (`akashi-local`)

The standalone SQLite MCP server (`cmd/akashi-local`) reads a smaller set of environment variables:

| Variable | Default | Description |
|----------|---------|-------------|
| `AKASHI_DB_PATH` | `~/.akashi/local.db` | Path to the SQLite database file |
| `AKASHI_LOG_LEVEL` | `info` | Structured log verbosity (`debug`, `info`, `warn`, `error`) |
| `AKASHI_HOOK_SCOPE` | _(repo default)_ | Default scope used by `akashi-local` hook helpers (see [hooks.md](hooks.md)) |
| `AKASHI_URL` | `http://localhost:8080` | Server URL probed by `akashi-local doctor` when an HTTP MCP entry is configured |

# Akashi Operator's Runbook

This guide covers running Akashi [with services](https://github.com/ashita-ai/akashi/blob/main/README.md#with-services).

For lifecycle-specific retention, archival, and reconciliation procedures, see:
`docs/operations/data-lifecycle.md`.

---

## 1. Health Checks

### Endpoint

```
GET /health
```

No authentication required.

### Response

```json
{
  "data": {
    "status": "healthy",
    "version": "1.0.0",
    "postgres": "connected",
    "qdrant": "connected",
    "buffer_depth": 0,
    "buffer_status": "ok",
    "sse_broker": "running",
    "uptime_seconds": 86400
  },
  "meta": {
    "request_id": "9a4c58db-8d9f-4cad-9ec8-c9476e4af9a6",
    "timestamp": "2026-02-14T04:21:00Z"
  }
}
```

| Field (under `data`) | Healthy Value   | Unhealthy Value   |
|----------------------|-----------------|-------------------|
| `status`             | `"healthy"`     | `"degraded"` / `"unhealthy"` |
| `postgres`           | `"connected"`   | `"disconnected"`  |
| `qdrant`             | `"connected"`   | `"disconnected"`  |
| `buffer_status`      | `"ok"`          | `"high"` / `"critical"` |

Three status values:
- **`healthy`** (HTTP 200) — Postgres connected, buffer below 75% capacity.
- **`degraded`** (HTTP 200) — Postgres connected, but buffer above 75% capacity (`buffer_status: "critical"`).
- **`unhealthy`** (HTTP 503) — PostgreSQL is unreachable.

`/health` returns 503 only when PostgreSQL is unreachable. For traffic routing,
use `/readyz`, which also returns 503 if a configured Qdrant instance is down.

The `qdrant` field is omitted entirely when Qdrant is not configured (no `QDRANT_URL`).
The `sse_broker` field is omitted when SSE/NOTIFY is disabled.

### Kubernetes / Load Balancer Configuration

```yaml
# Kubernetes liveness probe
livenessProbe:
  httpGet:
    path: /health
    port: 8080
  initialDelaySeconds: 10
  periodSeconds: 15
  failureThreshold: 3

# Kubernetes readiness probe
readinessProbe:
  httpGet:
    path: /health
    port: 8080
  initialDelaySeconds: 5
  periodSeconds: 10
  failureThreshold: 2
```

For AWS ALB/NLB target groups, use `/health` with expected status 200.

---

## 2. Monitoring

### OTEL Metrics

Metrics are exported via OTLP/HTTP to the endpoint specified by `OTEL_EXPORTER_OTLP_ENDPOINT`. The metric reader flushes every 15 seconds. Traces are batched every 5 seconds. If the endpoint is not set, OTEL is disabled (no-op providers). Set `AKASHI_OTEL_SAMPLE_RATE` (0.0–1.0, default 1.0) to enable head sampling when trace volume is high.

| Metric                         | Type      | Unit | Labels                                                    |
|--------------------------------|-----------|------|-----------------------------------------------------------|
| `http.server.request_count`    | Counter   | 1    | `http.method`, `http.route`, `http.status_code`, `akashi.agent_id` |
| `http.server.duration`         | Histogram | ms   | `http.method`, `http.route`, `http.status_code`, `akashi.agent_id` |
| `akashi.buffer.depth`          | Gauge     | 1    | _(none)_ |
| `akashi.buffer.dropped_total`  | Gauge     | 1    | _(none; ingress rejections due to capacity or shutdown drain)_ |
| `akashi.embedding.duration`    | Histogram | ms   | _(none)_ |
| `akashi.search.duration`       | Histogram | ms   | _(none)_ |
| `akashi.outbox.depth`          | Gauge     | 1    | _(none, via pg_class.reltuples estimate)_ |

Trace spans include `http.method`, `http.url`, `http.request_id`, `http.status_code`, `akashi.agent_id`, and `akashi.role`.

### What to Alert On

*(PromQL examples below assume OTel metrics exported to a Prometheus-compatible backend.)*

| Condition                             | Query / Check                                                              | Suggested Threshold         | Severity |
|---------------------------------------|----------------------------------------------------------------------------|-----------------------------|----------|
| Request latency p99                   | `histogram_quantile(0.99, http.server.duration)`                           | > 2000 ms for 5 min        | Warning  |
| Request latency p99                   | `histogram_quantile(0.99, http.server.duration)`                           | > 5000 ms for 5 min        | Critical |
| 5xx error rate                        | `rate(http.server.request_count{http.status_code=~"5.."})`                 | > 1% of total for 5 min    | Warning  |
| 5xx error rate                        | `rate(http.server.request_count{http.status_code=~"5.."})`                 | > 5% of total for 2 min    | Critical |
| Health endpoint down                  | `GET /health` returns non-200                                              | 3 consecutive failures      | Critical |
| Outbox lag (stuck entries)            | `SELECT count(*) FROM search_outbox WHERE attempts > 0`                    | > 100 entries for 10 min   | Warning  |
| Outbox dead letters                   | `SELECT count(*) FROM search_outbox WHERE attempts >= 10`                  | > 0                         | Critical |
| Event ingestion rejected              | `akashi.buffer.dropped_total` increasing OR log line `"trace: buffer at capacity"` | Any occurrence              | Critical |
| PostgreSQL pool exhaustion            | pgxpool metrics or connection wait time                                    | > 80% utilization           | Warning  |
| Qdrant health                         | `/health` response `qdrant: "disconnected"`                                | Sustained > 5 min           | Warning  |
| Rate limit 429s                       | `rate(http.server.request_count{http.status_code="429"})`                  | > 10/s sustained            | Warning  |

### Log-Based Alerts

Akashi logs JSON to stdout. Key log messages to monitor:

| Log Message (substring)                        | Meaning                                              |
|-------------------------------------------------|------------------------------------------------------|
| `"trace: flush failed"`                         | Event buffer failed to write to PostgreSQL            |
| `"trace: buffer at capacity"`                   | Event ingestion backpressure engaged (request rejected) |
| `"trace: buffer is draining"`                   | Node is shutting down; new event ingestion rejected      |
| `"search outbox: dead-letter entry"`            | Outbox entry exceeded 10 retry attempts               |
| `"search outbox: qdrant upsert"` + `error`      | Qdrant write failure (entries will retry)             |
| `"storage: notify reconnect attempt failed"`    | LISTEN/NOTIFY connection dropped, attempting recovery |
| `"rate limiter error, permitting request"`      | Limiter malfunction; request allowed (fail-open)      |
| `"rate limit exceeded"`                         | Agent hit rate limit; request rejected with 429       |

---

## 3. Common Failure Modes and Remediation

### Qdrant is Down

**Symptoms**: `/health` shows `qdrant: "disconnected"`. `POST /v1/search` returns degraded results (text fallback). Outbox entries accumulate.

**Impact**: Semantic (vector) search unavailable. Text-based search still works. No data loss -- new decisions continue to be written to PostgreSQL and queued in the `search_outbox` table.

**Remediation**:
1. Restore Qdrant.
2. Outbox worker will automatically sync accumulated entries on next poll cycle.
3. Verify: `SELECT count(*) FROM search_outbox WHERE attempts < 10;` should trend to 0.

If entries reached ten attempts, check for [missing index points](#postgresqdrant-reconciliation).

---

### PgBouncer is Down

**Symptoms**: `/health` returns 503. All API requests fail with 500.

**Impact**: Complete service outage. No queries or writes succeed.

**Remediation**:
1. Restore PgBouncer.
2. If PgBouncer cannot be restored quickly, update `DATABASE_URL` to point directly to PostgreSQL and restart Akashi. Be aware that direct connections bypass pooling -- monitor connection count.

---

### NOTIFY Connection Drops

**Symptoms**: SSE subscriptions (`GET /v1/subscribe`) stop receiving updates. Log lines: `"storage: notify reconnect attempt failed"` followed by `"storage: notify connection restored"` on success.

**Impact**: Decision streaming pauses. Conflict subscribers continue to catch up at each heartbeat while the normal database pool is healthy.

**Automatic recovery**: The connection reconnects with exponential backoff (500ms base, doubling, up to 5 attempts with jitter). All previously subscribed channels (`akashi_decisions`, `akashi_conflicts`) are re-established on reconnect.

**Remediation** (if auto-reconnect fails after 5 attempts):
1. Check that the `NOTIFY_URL` PostgreSQL instance is reachable.
2. Restart the Akashi process to re-establish the connection.

---

### Event Buffer Full

**Symptoms**: `POST /v1/trace` and `POST /v1/runs/{run_id}/events` return errors. Log line: `"trace: buffer at capacity"`.

**Impact**: New event ingestion is rejected (backpressure). Decisions and queries are unaffected.

**Hard cap**: 100,000 events in memory regardless of `AKASHI_EVENT_BUFFER_SIZE`.

**Remediation**:
1. Check if PostgreSQL is accepting writes -- the buffer cannot flush if the database is down.
2. Check for log line `"trace: flush failed"` to identify the underlying cause.
3. If the load is legitimate, increase `AKASHI_EVENT_BUFFER_SIZE` (up to 100,000) and restart.
4. Requests rejected at capacity increment `akashi.buffer.dropped_total`; clients must retry to avoid event loss.

---

### Event recovery and shutdown

A shutdown timeout means the last writes are unconfirmed. PostgreSQL may
already have committed them. Check the run's events before resubmitting.
If the event write-ahead log is enabled, preserve its directory and the
checkpoint across restarts. A normal restart can replay events safely
even after a commit whose acknowledgement never arrived.

If startup logs `checkpoints paused until restart`, an earlier replay
failed. New writes can still reach PostgreSQL. Akashi retains the log
including later writes to avoid skipping the older events. Monitor free
space on the WAL volume until recovery succeeds.

1. Check the logged cause, PostgreSQL connectivity and access to the
   configured `AKASHI_WAL_DIR`. Correct the underlying failure.
2. Restart the same instance with its original volume. Avoid concurrent
   writers on that directory. Leave the checkpoint and segments intact.
3. Check for `recovered events from WAL` and verify the affected runs.
   Duplicate skips are expected when a later batch already committed.
   If replay fails again, preserve the volume and investigate the error.

### Idempotency Key Conflicts (409)

**Symptoms**: `POST /v1/trace`, `POST /v1/runs`, or `POST /v1/runs/{run_id}/events` returns `409 CONFLICT` with a message about idempotency key mismatch or request already in progress.

**Impact**:
- No duplicate write is committed.
- A conflicting request is rejected until key/payload consistency is restored.

**Common causes**:
- Same `Idempotency-Key` reused for a different payload
- Client retries while original request is still processing
- Very long-running request exceeded in-progress reclaim window

**Remediation**:
1. Verify retries use the same payload bytes for the same key.
2. For "already in progress", use exponential backoff and retry.
3. Stale in-progress keys are cleared by the background cleanup job (`AKASHI_IDEMPOTENCY_ABANDONED_TTL`).
4. Ensure key generation is unique per logical write operation.

---

### Outbox Dead Letters (attempts >= 10)

**Symptoms**: `SELECT count(*) FROM search_outbox WHERE attempts >= 10;` returns non-zero. Log line: `"search outbox: dead-letter entry"`.

**Impact**: Those specific decisions are not indexed in Qdrant. They exist in PostgreSQL and are queryable via SQL, but not via semantic search.

**Common causes**:
- Embedding dimension mismatch between Akashi config and Qdrant collection
- Qdrant collection deleted or renamed
- Persistent Qdrant connectivity issues

**Remediation**:
1. Inspect the error:
   ```sql
   SELECT id, decision_id, operation, attempts, last_error, created_at
   FROM search_outbox
   WHERE attempts >= 10
   ORDER BY created_at DESC
   LIMIT 20;
   ```
2. Fix the underlying issue (restore collection, fix dimensions, etc.).
3. Reset attempts to allow retry:
   ```sql
   UPDATE search_outbox
   SET attempts = 0, locked_until = NULL
   WHERE attempts >= 10;
   ```
4. The outbox worker will pick them up on the next poll cycle.

**Automatic cleanup**: Dead-letter entries older than 7 days are archived to `search_outbox_dead_letters`, then removed from `search_outbox` (checked hourly).

### Rate Limiting (429s)

**Symptoms**: Agents receiving `429 Too Many Requests` responses. Log line: `"rate limit exceeded"`.

**Default limits**: 100 requests/second sustained, 200 burst per agent per org.

**Tuning**:

```sh
AKASHI_RATE_LIMIT_RPS=200      # Double the sustained rate
AKASHI_RATE_LIMIT_BURST=500    # Allow larger bursts
```

**Disable entirely** (not recommended for production):

```sh
AKASHI_RATE_LIMIT_ENABLED=false
```

Platform admins are exempt from rate limiting. If a specific agent needs higher limits, either raise the global limit or promote the agent to platform_admin.

When Akashi runs behind a load balancer, set `AKASHI_TRUST_PROXY=true` so IP-based rate limits use the client IP from `X-Forwarded-For` instead of the proxy's address. Only enable when behind a trusted reverse proxy.

### Embedding Failures

**Symptoms**: Log line `"embedding: ... error"`. Decisions stored with `embedding = NULL`. Semantic search returns fewer results than expected.

**Common causes**:
- `AKASHI_EMBEDDING_PROVIDER=openai` but `OPENAI_API_KEY` is unset or invalid
- Ollama is down or unreachable (check `OLLAMA_URL` if using Ollama)
- Embedding dimension mismatch between `AKASHI_EMBEDDING_DIMENSIONS` and model output

After the provider recovers, the server retries missing embeddings every five
minutes. If startup selected `noop`, configure a provider and restart the server.

---

## 4. JWT Key Rotation

Akashi uses Ed25519 (EdDSA) for JWT signing. Keys are loaded from PEM files at startup.

### Generate a New Key Pair

```sh
openssl genpkey -algorithm Ed25519 -out akashi-private.pem
openssl pkey -in akashi-private.pem -pubout -out akashi-public.pem
chmod 600 akashi-private.pem akashi-public.pem
```

Key files **must** have permissions `0600` or stricter. The server refuses to start if they are world-readable.

### Rotate Keys

1. Generate new key pair (see above).
2. Place the files where the server can read them.
3. Update environment variables:
   ```sh
   AKASHI_JWT_PRIVATE_KEY=/path/to/new/akashi-private.pem
   AKASHI_JWT_PUBLIC_KEY=/path/to/new/akashi-public.pem
   ```
4. Restart the Akashi process.

### Token Expiry Behavior

- Default token lifetime: 24 hours (`AKASHI_JWT_EXPIRATION`).
- After rotation, existing tokens signed with the old key will **fail validation immediately** because the server only holds one public key in memory.
- There is no token revocation list. To force all sessions to re-authenticate, rotate keys and restart.
- If you need zero-downtime rotation, coordinate with clients to re-authenticate within the restart window.

### Development Mode

If `AKASHI_JWT_PRIVATE_KEY` and `AKASHI_JWT_PUBLIC_KEY` are both unset, the server generates an ephemeral key pair in memory. Tokens are invalidated on every restart. **Never use this in production** -- a warning is logged at startup.

---

## 5. Database Operations

### Migrations

Migrations are managed by [Atlas](https://atlasgo.io/). Files live in `migrations/` as sequential numbered SQL files.

```sh
# Apply pending migrations
atlas migrate apply --dir file://migrations --url "$DATABASE_URL"

# Validate migration integrity (checksums)
atlas migrate validate --dir file://migrations

# Rehash after modifying migration files
atlas migrate hash --dir file://migrations
```

**On startup**: by default, the server applies migrations from the embedded `migrations` package (built into the binary). Migration failure is fatal — the server will not start.

If you run Atlas externally in production, set:

```sh
AKASHI_SKIP_EMBEDDED_MIGRATIONS=true
```

This avoids startup migration races and keeps migration ownership with Atlas.

### Backup

Standard `pg_dump` works. Key tables by priority:

| Table                        | Notes                                                       |
|------------------------------|-------------------------------------------------------------|
| `organizations`              | Tenant configuration. Small. Always back up.                |
| `agents`                     | Auth identities. Small. Always back up.                     |
| `agent_runs`                 | Trace run metadata. Moderate size.                          |
| `agent_events`               | Append-only event log. Potentially very large. Consider partial or time-bounded backup. |
| `decisions`                  | Core decision data with embeddings. Can be large.           |
| `alternatives`               | Decision options. Required for complete decision reconstruction. |
| `evidence`                   | Decision evidence and citations.                            |
| `access_grants`              | RBAC grants. Small. Always back up.                         |
| `scored_conflicts`           | Conflict graph data used by conflict APIs.                  |
| `conflict_scoring_pairs`     | Paid validation progress, retries and exhausted pairs by scorer version. |
| `integrity_proofs`           | Merkle batch proofs for tamper/audit verification.          |
| `idempotency_keys`           | Replay safety records for write APIs.                       |
| `schema_migrations`          | Migration version tracking.                                 |
| `search_outbox`              | Pending sync queue for Qdrant.                              |
| `search_outbox_dead_letters` | Archived failed outbox entries (paper trail).               |
| `deletion_audit_log`         | Archived deleted records for destructive admin operations.   |
| `mutation_audit_log`         | Append-only ledger for API mutation paper trail.            |
| `agent_events_archive`       | Archived historical events moved out of the hot hypertable. |

```sh
# Full backup
pg_dump "$DATABASE_URL" -Fc -f akashi-backup-$(date +%Y%m%d).dump

# Data-only backup of core tables (skip events)
pg_dump "$DATABASE_URL" -Fc --table=organizations --table=agents \
  --table=decisions --table=agent_runs --table=access_grants \
  -f akashi-core-$(date +%Y%m%d).dump
```

### Restore (Durability-Critical Procedure)

1. Stop all Akashi instances so no new writes arrive during restore.
2. Restore PostgreSQL from a known-good dump:
   ```sh
   pg_restore --clean --if-exists --no-owner --no-privileges \
     -d "$DATABASE_URL" akashi-backup-YYYYMMDD.dump
   ```
3. Start Akashi and verify health:
   ```sh
   curl -sf http://localhost:8080/health | jq .data
   ```
4. Run post-restore checks:
   ```sql
   SELECT count(*) FROM decisions WHERE valid_to IS NULL;
   SELECT count(*) FROM agent_runs;
   SELECT count(*) FROM agent_events;
   SELECT count(*) FROM search_outbox WHERE attempts < 10;
   ```
5. If Qdrant index state is stale or missing, repopulate outbox from current decisions, then allow worker replay:
   ```sql
   INSERT INTO search_outbox (decision_id, org_id, operation)
   SELECT id, org_id, 'upsert'
   FROM decisions
   WHERE valid_to IS NULL AND embedding IS NOT NULL
   ON CONFLICT (decision_id, operation) DO UPDATE
      SET created_at = now(), attempts = 0, locked_until = NULL;
   ```

PostgreSQL is the source of truth. `search_outbox` is transient and cannot by itself reconstruct all historical sync intent after restore.

Automated verification helper:

```sh
# Verify restore invariants and table integrity checks
DATABASE_URL=postgres://... make verify-restore

# Optionally repopulate outbox from current decisions during drill recovery
DATABASE_URL=postgres://... REBUILD_OUTBOX=true make verify-restore
```

### Outbox Health Check

```sql
-- Overall sync status
SELECT count(*) AS pending,
       count(*) FILTER (WHERE attempts > 0) AS retrying,
       count(*) FILTER (WHERE attempts >= 10) AS dead_letter,
       max(attempts) AS max_attempts,
       min(created_at) AS oldest_entry
FROM search_outbox;

-- Recent errors
SELECT decision_id, operation, attempts, last_error, created_at
FROM search_outbox
WHERE last_error IS NOT NULL
ORDER BY created_at DESC
LIMIT 10;
```

### Claim extraction backlog

A short outcome can contain no extractable claims. A successful empty pass
records `empty_claims_version` on that decision so the next batch can advance.
The startup log `decisions_completed` includes these empty results. It counts
decisions processed, so a high number alone does not show how many claims exist.

To inspect one organization on PostgreSQL, bind `$1` to its UUID and `$2` to
`regex-v1` for sentence splitting or `llm-v1` for structured extraction.

```sql
SELECT count(*) FILTER (WHERE d.claim_embeddings_failed_at IS NOT NULL) AS failed,
       count(*) FILTER (WHERE d.claim_embeddings_failed_at IS NULL
                         AND d.empty_claims_version = $2) AS completed_empty,
       count(*) FILTER (WHERE d.claim_embeddings_failed_at IS NULL
                         AND d.empty_claims_version IS DISTINCT FROM $2) AS pending
FROM decisions d
WHERE d.org_id = $1 AND d.valid_to IS NULL AND d.embedding IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM decision_claims c
                  WHERE c.org_id = d.org_id AND c.decision_id = d.id)
  AND NOT EXISTS (SELECT 1 FROM decision_erasures e
                  WHERE e.org_id = d.org_id AND e.decision_id = d.id);
```

Check embedding provider health and worker logs for failures. Failed rows use
the retry path. Changing extraction versions revisits empty results automatically.
Existing claims are retained.

### Postgres/Qdrant Reconciliation

A healthy connection, an empty outbox or an archived failure does not establish
whether a decision is searchable. Compare PostgreSQL with the configured
Qdrant collection. Supply `DATABASE_URL` (PostgreSQL URI), `QDRANT_URL`,
`QDRANT_COLLECTION` and any required `QDRANT_API_KEY` through the environment.
The collection defaults to `akashi_decisions`. The script uses the Qdrant
REST API and maps port 6334 to 6333.

Start with a read-only check for one organization. Verify the collection and
counts, then queue repairs only if needed.

```sh
python3 scripts/reconcile_qdrant.py --org-id "$ORG_ID"
python3 scripts/reconcile_qdrant.py --org-id "$ORG_ID" --repair
# After the outbox drains, verify again.
python3 scripts/reconcile_qdrant.py --org-id "$ORG_ID"
```

`make reconcile-qdrant` and `make reconcile-qdrant-repair` cover all organizations.
The JSON counts describe the scan before repair.

| Field | Interpretation |
| --- | --- |
| `missing_in_qdrant` | Current, embedded, non-erased PostgreSQL decisions without a matching point in that organization. |
| `extra_in_qdrant` | Points without an eligible PostgreSQL decision in the same organization. Investigate manually. The script never deletes points. |
| `stale_in_qdrant` | Matching IDs whose project or whole-second `valid_from_unix` differs from PostgreSQL. Either field can affect conflict discovery. |
| `queued_repairs` | Newly inserted upserts in repair mode. Existing work, locked decisions and decisions that became ineligible are skipped. |

Exit code 0 means the scan matched or all requested repairs were queued.
Exit code 1 indicates drift or skipped work. Exit code 2 indicates a failed
check. A malformed or incomplete scroll stops before any repairs are queued.
Each repair batch commits independently. Run the read-only check again after
an interruption or concurrent changes. The scan does not compare vector
contents, call a model, or trigger historical conflict scoring.

### Exit Criteria Verification

Use a single verifier to evaluate durability/consistency gates with structured JSON output:

```sh
DATABASE_URL=postgres://... make verify-exit-criteria
```

Optional thresholds:

- `MAX_DEAD_LETTERS` (default `0`)
- `MAX_OUTBOX_OLDEST_SECONDS` (default `1800`)
- `STRICT_RETENTION_CHECK` (default `false`)
- `RETAIN_DAYS` (default `90`, only used when strict retention is enabled)

When `QDRANT_URL` is set, the verifier also checks Postgres/Qdrant drift by running reconciliation in read-only mode.

### Branch protection

Use the job names from [CI](https://github.com/ashita-ai/akashi/blob/main/.github/workflows/ci.yml) as required checks.
Include the build, integration, UI, SDK, workflow and chart checks, both
architecture packaging jobs and `Verify Exit Criteria`. Exclude
`Publish tagged release` because pull requests skip it. See the
[release guide](releases.md) for tag controls and verification.

### GDPR / Right-to-Erasure (Delete Agent Data)

Use the admin-only endpoint:

```http
DELETE /v1/agents/{agent_id}
Authorization: Bearer <admin-jwt>
X-Akashi-Org-Id: <org-uuid>
```

This performs a transactional delete of the agent and related records (runs, events, decisions, access grants), and clears supersedes links that point at deleted decisions.
The endpoint is disabled by default. Set `AKASHI_ENABLE_DESTRUCTIVE_DELETE=true` to enable it.
A hold or a decision with immutable [erasure evidence](erasure.md) blocks agent
deletion with HTTP 409. The agent and keys remain in place. Revoke credentials
separately when withdrawing access.

### Retention purge checklist

1. Confirm the organization, time cutoff and current backup. Review active
   holds with `GET /v1/retention`. Include both
   retention days and exclusions when replacing a policy with `PUT`.
2. Preview `POST /v1/retention/purge` with `dry_run` set to `true`. Review
   all six counts, especially events and assessments. Check the agent and
   decision type filters. An omitted filter broadens the operation.
3. When authorized, submit the same criteria with `dry_run` set to `false`.
   The preview is a snapshot. Check the returned counts against the deletion
   log and confirm that protected decisions still verify.
4. If a run fails, check for an incomplete log or `deleted_counts.partial`.
   Earlier batches may have committed. Preview the remaining scope before
   retrying. See [data lifecycle operations](operations/data-lifecycle.md).

### Event Retention and Archival (TimescaleDB)

`agent_events` is a Timescale hypertable and can grow quickly. Use archive-before-purge to preserve paper trail while controlling storage.

```sh
# Preview one archival window (safe default, no purge)
DATABASE_URL=postgres://... make archive-events-dry-run

# Archive then purge one window (explicit destructive mode)
DATABASE_URL=postgres://... DRY_RUN=false ENABLE_PURGE=true make archive-events
```

Optional knobs:

- `RETAIN_DAYS` (default `90`) - keep recent events in primary hypertable
- `BATCH_DAYS` (default `1`) - process one bounded time window per run to reduce lock pressure

Archive destination:

- `agent_events_archive` holds immutable historical rows moved out of the hot hypertable.

### Connection Pool Monitoring

```sql
-- Active connections (run against PostgreSQL directly, not PgBouncer)
SELECT count(*) AS total,
       count(*) FILTER (WHERE state = 'active') AS active,
       count(*) FILTER (WHERE state = 'idle') AS idle
FROM pg_stat_activity
WHERE datname = 'akashi';
```

---

## 6. Scaling Guidelines

### Single Instance Capacity

A single Akashi binary handles approximately 1,000 req/s on modest hardware (4 vCPU, 8 GB RAM). The event buffer and COPY-based batch writes amortize database round trips.

### Horizontal Scaling

Run multiple Akashi instances behind a load balancer.

| Component               | Scaling Behavior                                                                  |
|-------------------------|-----------------------------------------------------------------------------------|
| HTTP API                | Stateless. Any instance can serve any request.                                    |
| Event buffer            | Per-instance. Each instance flushes its own buffer to PostgreSQL.                 |
| Outbox worker           | Per-instance. Uses `FOR UPDATE SKIP LOCKED` -- multiple workers safely share work.|
| LISTEN/NOTIFY           | Per-instance. Each instance maintains its own direct PostgreSQL connection.        |
| SSE broker              | Each broker can replay conflict events from the same PostgreSQL database.|
| JWT validation          | Stateless. All instances must have the same public key.                            |

### Bottlenecks

1. **PostgreSQL** is the primary bottleneck. Scale read replicas for query load. Consider connection pooling (PgBouncer) tuning.
2. **Qdrant** for vector search at scale. Monitor query latency via `http.server.duration` on `/v1/search`.

### Conflict replay and deduplication

PostgreSQL records each new open conflict or reopening and sends a wakeup in the same transaction. Migration 114 starts with an empty journal. Existing open conflicts remain accessible through the API. A counter row per organization orders events by publication, including when transactions start in a different order or share a detection time. Rescoring an open conflict leaves its event ID unchanged.

A new `GET /v1/subscribe` stream starts at the current head with an `id:` checkpoint. Save the last complete SSE frame's ID and supply it as `Last-Event-ID` when reconnecting to any instance sharing the database. Each `akashi_conflicts` frame carries the same UUID in `id:` and the JSON `event_id`. Use that UUID for deduplication. Reopening the same conflict produces a fresh UUID. Keep the checkpoint separate for each identity. Replay checks the current organization and both agents' grants. Decision events are live only.

A 15-second heartbeat catches missed wakeups. The journal keeps up to 30 days of alerts under normal cleanup, and removing a conflict removes its events. An expired, malformed or unknown checkpoint yields `akashi_resync` with the current head as its ID. Refresh cached data from the API and continue from the new checkpoint. Replayed alerts describe past openings, so check current status before acting.

In-process `OnConflictDetected` hooks share a durable lease per event. Register the same handlers on each worker. Before dispatch, the worker checks that the conflict is still open, the event is its latest opening, and both decisions remain active and unerased. A reopening gets a new lease and event ID.

Each worker polls organizations in rounds. It claims one event per organization before returning to queues that still have work. After a poll deadline it resumes after the last organization visited. This position is local to the worker and resets on restart. Busy callbacks can still delay delivery when all eight slots are occupied. Refreshing the agent state view runs on a separate timer.

The worker attempts each callback even if an earlier callback returns an error or panics. It acknowledges the event only when all callbacks succeed. A failed attempt or interrupted acknowledgment can cause **every callback** to run again, including those that succeeded. Retries start after one minute with exponential backoff up to one hour while the event remains eligible and retained. Deduplicate each side effect using the destination and `akashi.ConflictEventID(ctx)`.

Run both regression tests on disposable data. The test with services launches
TimescaleDB and Qdrant in Docker, uses a deterministic validator and checks
authenticated HTTP requests and live SSE IDs. The self-contained test invokes
MCP tools against a temporary SQLite database. Both tests check audit records,
review, history, recurrence and project isolation.

```sh
go test -race -count=1 -tags integration ./internal/journey
go test -race -count=1 -tags lite ./internal/journey
```

---

## 7. Configuration Reference

See [configuration.md](configuration.md) for the full environment variable reference.

---

## 8. Graceful Shutdown

On `SIGTERM` or `SIGINT`, the server shuts down in this order:

```
1. HTTP server drains           -- stops accepting new requests, completes in-flight (`AKASHI_SHUTDOWN_HTTP_TIMEOUT`)
2. Async post-trace drain       -- waits for in-flight claim generation and conflict scoring (`AKASHI_SHUTDOWN_ASYNC_DRAIN_TIMEOUT`)
3. Event buffer drains          -- final flush to PostgreSQL (`AKASHI_SHUTDOWN_BUFFER_DRAIN_TIMEOUT`)
4. Outbox worker drains         -- syncs remaining entries to Qdrant (`AKASHI_SHUTDOWN_OUTBOX_DRAIN_TIMEOUT`)
5. Cleanup                      -- grant cache, rate limiter, Qdrant client closed
6. OTEL flushes                 -- final trace/metric export
7. Database pool closes         -- PgBouncer pool + NOTIFY connection
```

There is no single shared shutdown timeout. Each phase has its own timeout, and setting a timeout to `0` waits indefinitely.

### Warnings

- **DO NOT** send `kill -9` during shutdown. If the event buffer is mid-flush, events in memory will be lost.
- Event buffer drain is durability-critical (`AKASHI_SHUTDOWN_BUFFER_DRAIN_TIMEOUT`, default `30s`; set to `0` to wait indefinitely). Do not force-stop the process while draining.
- The outbox worker drain timeout (`AKASHI_SHUTDOWN_OUTBOX_DRAIN_TIMEOUT`, default `0` = wait indefinitely; log: `"search outbox: drain timed out"`) means some outbox entries were not synced to Qdrant. They remain in PostgreSQL and will sync on next startup.

### Pre-Deployment Checklist

1. Ensure load balancer has stopped sending traffic (remove from target group or mark unhealthy).
2. Send `SIGTERM`.
3. Wait for exit (can be indefinite when drain timeouts are set to `0`).
4. Verify clean shutdown: log line `"akashi stopped"` with exit code 0.

---

## 9. Quick Diagnostic Commands

```sh
# Is the server running?
curl -sf http://localhost:8080/health | jq .data.status

# Outbox sync status
psql "$DATABASE_URL" -c "
  SELECT count(*) AS pending,
         count(*) FILTER (WHERE attempts > 0) AS retrying,
         count(*) FILTER (WHERE attempts >= 10) AS dead_letter
  FROM search_outbox;
"

# Recent outbox errors
psql "$DATABASE_URL" -c "
  SELECT decision_id, attempts, last_error, created_at
  FROM search_outbox
  WHERE last_error IS NOT NULL
  ORDER BY created_at DESC LIMIT 5;
"

# Decision count per org (capacity check)
psql "$DATABASE_URL" -c "
  SELECT o.name, count(d.id) AS decisions
  FROM organizations o
  LEFT JOIN decisions d ON d.org_id = o.id AND d.valid_to IS NULL
  GROUP BY o.name
  ORDER BY decisions DESC;
"

# Active PostgreSQL connections
psql "$NOTIFY_URL" -c "
  SELECT count(*) AS total,
         count(*) FILTER (WHERE state = 'active') AS active
  FROM pg_stat_activity
  WHERE datname = 'akashi';
"

# Reset dead-letter outbox entries after fixing root cause
psql "$DATABASE_URL" -c "
  UPDATE search_outbox SET attempts = 0, locked_until = NULL WHERE attempts >= 10;
"
```

---

## 10. Conflict Detection Evaluation

Akashi detects conflicts between agent decisions using an embedding-based scorer followed by an optional LLM validator.

> **Read [conflict-detection.md](conflict-detection.md) and [ADR-017](https://github.com/ashita-ai/akashi/blob/main/adrs/ADR-017-conflict-detection-operating-point.md) before acting on anything in this section.** They carry the measured behaviour, and two of the instincts this section supports have been measured and rejected on the production corpus:
>
> - **Tuning scorer thresholds does not buy precision.** Contradictions are 3.35% of scored pairs, and no scorer feature separates them (best AUC 0.601, CI 0.54–0.66). Thresholds change throughput and cost, not the precision of what survives. The judge model is the discriminating component: `gpt-4o-mini` runs at ~8% queue precision, `gpt-5` at ~41.5%.
> - **The hand-written validator dataset cannot falsify the detector.** `DefaultEvalDataset` scored 1.000 precision / 1.000 recall while the shipped detector was running at 3.4% precision in production. An eval set written from the same intuitions as the prompt will always pass.
>
> The authoritative measurement is `--mode=gold` against `conflict_gold_labels`, described in [conflict-detection.md §3](conflict-detection.md). The label-based scorer eval below remains useful for one thing only: telling you how noisy *your* queue is right now.

### Concepts

| Term | Meaning |
|------|---------|
| **Scorer** | Embedding similarity pipeline that flags candidate conflicts. Fast, cheap, always on. |
| **Validator** | LLM-based second pass that confirms or rejects scorer candidates. Slower, costs API tokens. |
| **Ground truth label** | Human judgment on a detected conflict: was it real? |

### Label Types

Every detected conflict (in `scored_conflicts`) can be labeled with one of three values:

| Label | Meaning | Scorer eval role |
|-------|---------|-----------------|
| `genuine` | Real conflict — the decisions truly contradict each other | True positive |
| `related_not_contradicting` | Same topic but not actually contradictory (e.g. paraphrases) | False positive |
| `unrelated_false_positive` | Different topics entirely — should not have been flagged | False positive |

Resolution endpoints also create labels automatically: resolving with a declared
winner labels the conflict `genuine`, while marking a conflict `false_positive`
labels it with `false_positive_label` (default `unrelated_false_positive`).

### Labeling Conflicts via API

All label endpoints require admin authentication.

```sh
# Authenticate
TOKEN=$(curl -s http://localhost:8080/auth/token \
  -H "Content-Type: application/json" \
  -d '{"agent_id":"admin","api_key":"ak_..."}' | jq -r .data.token)

# List detected conflicts to find IDs to label
curl -s http://localhost:8080/v1/conflicts \
  -H "Authorization: Bearer $TOKEN" | jq '.data[:5]'

# Label a conflict as genuine
curl -X PUT http://localhost:8080/v1/admin/conflicts/{id}/label \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"label": "genuine", "notes": "clearly opposite caching strategies"}'

# Label a conflict as false positive
curl -X PUT http://localhost:8080/v1/admin/conflicts/{id}/label \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"label": "related_not_contradicting", "notes": "same decision, different wording"}'

# View a label
curl -s http://localhost:8080/v1/admin/conflicts/{id}/label \
  -H "Authorization: Bearer $TOKEN" | jq .

# List all labels with counts
curl -s http://localhost:8080/v1/admin/conflict-labels \
  -H "Authorization: Bearer $TOKEN" | jq .

# Delete a label (to re-label)
curl -X DELETE http://localhost:8080/v1/admin/conflicts/{id}/label \
  -H "Authorization: Bearer $TOKEN"
```

### Amending Resolution Notes

If a terminal conflict has a mis-keyed resolution note, amend the note through
the admin route instead of reopening the conflict:

```sh
curl -X PATCH http://localhost:8080/v1/admin/conflicts/{id}/resolution-note \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"resolution_note": "corrected rationale for this conflict"}'
```

Open conflicts return `400`; resolve or mark them false-positive first.

### Reducing False Positives

**Compare judges on a fixed sample.** A stronger judge reduced false alarms on
the historical [evaluation corpus](conflict-detection.md). Check the cost and label
quality on your own workload before changing defaults. To test the historical configuration
in a staging environment, set both the model and its deadline.

```sh
export AKASHI_CONFLICT_OPENAI_MODEL=gpt-5
export AKASHI_CONFLICT_LLM_TIMEOUT=120s
```

At the 15s default, 159 of 200 calls timed out in one historical run. Check
`akashi.conflicts.llm_calls{result="timeout"}` before interpreting a smaller
queue as improved precision. A timed-out pair has up to four retries after
the initial attempt. The scorer remembers completed sibling pairs.

**Check for exhausted pairs.** The `akashi.conflicts.backfill_remaining`
gauge tracks decisions awaiting discovery. It can reach zero while retries
remain. Set `ORG_ID` to the affected organization’s UUID and use the
[recovery procedure](scoring-retries.md) to inspect failures and replay
one exhausted pair after correcting the cause.

```sh
psql -X "$DATABASE_URL" -v org_id="$ORG_ID" -f scripts/scoring-retries.sql
```

**Reserve a forced rescore for deliberate, deployment-wide changes.**
The `high_precision` profile reduced true and false positives in similar
proportions on the historical sample. Measure the tradeoff in staging
before adopting it. To re-evaluate the last 30 days under this profile,
configure the following variables for a single restart.

```sh
export AKASHI_CONFLICT_PROFILE=high_precision
export AKASHI_CONFLICT_BACKFILL_WINDOW=720h
export AKASHI_FORCE_CONFLICT_RESCORE=true
```

The startup transaction clears eligible open conflicts, resets all decision
discovery marks and clears the active scorer version’s pair ledger across
**all organizations**. This also resets exhausted and scheduled work for
that version. The window limits rediscovery only. Older open conflicts can
disappear until discovery reaches them again. The reset preserves binding
conflicts, reviewed resolutions, false positives, adjudication and gold labels,
and other scorer versions’ ledgers.
Disable `AKASHI_FORCE_CONFLICT_RESCORE` after that restart. Each additional
restart with the flag enabled can incur fresh validation charges.

### Running Scorer Eval (Precision from Labels)

Once you have labeled conflicts, compute scorer precision. This measures what fraction of the scorer's detections are genuine conflicts.

**Precision = genuine / (genuine + related_not_contradicting + unrelated_false_positive)**

Note: recall cannot be computed from labels alone because labels only cover *detected* conflicts. Measuring recall requires a separate dataset of known conflicts that should have been detected.

```sh
# Via CLI (recommended)
export AKASHI_URL=http://localhost:8080
export AKASHI_AGENT_ID=admin
export AKASHI_API_KEY=ak_...

go run ./cmd/eval-conflicts --mode=scorer

# Save results to ./eval-results/
go run ./cmd/eval-conflicts --mode=scorer --save

# Via API directly
curl -X POST http://localhost:8080/v1/admin/scorer-eval \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{}' | jq .
```

Example output:

```
Scorer Precision: 85.7% (6 TP, 1 FP, 7 labeled)
```

### Running Validator Eval (LLM Accuracy)

The validator eval runs a hardcoded dataset of decision pairs through the LLM validator and reports precision and recall of the LLM's conflict/no-conflict judgments.

> **This number is not evidence of detection quality.** The dataset was written alongside the
> prompt it tests, and it scored a perfect 1.000/1.000 while the shipped detector was running
> at 3.4% precision in production. Treat it as a smoke test that the validator is wired up and
> parsing responses — nothing more. For a number you can act on, use `--mode=gold`
> ([conflict-detection.md §3](conflict-detection.md)).

```sh
export AKASHI_URL=http://localhost:8080
export AKASHI_AGENT_ID=admin
export AKASHI_API_KEY=ak_...

# Run validator eval (requires LLM API access — costs tokens)
go run ./cmd/eval-conflicts --mode=validator

# Save results
go run ./cmd/eval-conflicts --mode=validator --save
```

The validator eval requires the akashi server to have a working embedding/LLM provider configured.

### Saving and Reviewing Results

The `--save` flag writes JSON results to `./eval-results/`:

```
eval-results/
  scorer_2026-03-07T14-30-00.json
  validator_2026-03-07T14-35-00.json
```

This directory is gitignored. Results accumulate locally so you can track precision over time as you tune scorer thresholds or retrain embeddings.

### Synthetic Benchmark (Development Only)

A 300-pair synthetic dataset tests the scorer's embedding math in isolation (not real detection quality). This is gated behind an environment variable and requires a running TimescaleDB with testcontainers:

```sh
AKASHI_BENCH=1 go test -run TestScorerPrecisionRecall ./internal/conflicts/ -v
```

This is useful for verifying that threshold changes don't break the scorer's ability to distinguish orthogonal embeddings. It does not test real-world detection quality — use the label-based eval for that.

### Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `AKASHI_URL` | `http://localhost:8080` | Base URL of the akashi instance to evaluate |
| `AKASHI_AGENT_ID` | (required) | Agent ID for authentication |
| `AKASHI_API_KEY` | (required) | API key for admin authentication |

### Recommended Workflow

1. Run your akashi instance locally on port 8080 (default `AKASHI_PORT`).
2. Exercise the system — trace decisions, let the scorer detect conflicts.
3. Review detected conflicts via the UI or `GET /v1/conflicts`.
4. Label 20+ conflicts across all three categories.
5. Run `go run ./cmd/eval-conflicts --mode=scorer --save` to get your queue's current precision.
6. If it is low, **change the judge model** (see "Reducing False Positives" above). Do not
   reach for `AKASHI_CONFLICT_SIGNIFICANCE_THRESHOLD` or the early-exit floor — measured
   against 2,772 blind gold labels, no scorer-feature threshold separates contradictions from
   the rest, so tuning them shrinks the queue without cleaning it.
7. Re-run the scorer eval after the model change, and after any embedding change, to catch
   regressions.

Build a blind-labelled corpus and use `--mode=gold` to compare judges,
measure the false-positive rate or weigh the cost of misses against false
alarms. See the [evaluation guide](conflict-detection.md) for the procedure
and options for contributors without access to the private corpus.

# Self-Hosting Guide

For a local MCP client, see the [self-contained setup](https://github.com/ashita-ai/akashi/blob/main/README.md#self-contained)
with SQLite. This guide covers running Akashi **with services**. Start with
PostgreSQL for a shared HTTP endpoint and dashboard.
Add **both Qdrant and an embedding provider** for semantic search and
similarity-based conflict checks. See the [configuration reference](configuration.md).

## Prerequisites

- **Docker and Docker Compose** (v2.24+ for optional env files)
- **PostgreSQL 18+** with the [pgvector](https://github.com/pgvector/pgvector) and [TimescaleDB](https://www.timescale.com/) extensions

The complete Compose file includes PostgreSQL. The default file runs only
Akashi. Run the commands from the same repository directory so the services
share a Compose network.

For an existing PostgreSQL server, enable both extensions as in
[`docker/init.sql`](https://github.com/ashita-ai/akashi/blob/main/docker/init.sql). The [initial migration](https://github.com/ashita-ai/akashi/blob/main/migrations/001_initial.sql)
also enables `pg_trgm`. The schema uses pgvector columns even when embeddings
are disabled.

```sql
CREATE EXTENSION IF NOT EXISTS vector;
CREATE EXTENSION IF NOT EXISTS timescaledb;
```

<a name="1-minimal-setup-postgres-only"></a>

## 1. PostgreSQL only

Leave `QDRANT_URL` unset. The server stores decisions, searches their text
and flags conflicting values for the same declared setting. For example,
two agents can declare different values for `cache.ttl` in `bindings`.

For a local test, create a `.env` file with the values below. Replace the example credentials before deployment.

```bash
DATABASE_URL=postgres://akashi:akashi@postgres:5432/akashi?sslmode=disable
AKASHI_ADMIN_API_KEY=changeme
AKASHI_EMBEDDING_PROVIDER=noop
AKASHI_JWT_PRIVATE_KEY=/data/jwt_private.pem
AKASHI_JWT_PUBLIC_KEY=/data/jwt_public.pem
```

For an existing PostgreSQL instance, set `DATABASE_URL` to its address and
skip the first command. The remaining commands initialize the keys and
writable WAL directory, then build and start the server.

```bash
docker compose -f docker-compose.complete.yml up -d --wait postgres
docker compose -f docker-compose.complete.yml run --rm keygen
docker compose up -d --build akashi
```

Compose may report services from the other file as orphans. Keep them running. Run `docker compose up -d akashi` after each change to `.env` to apply it.

Setting `AKASHI_EMBEDDING_PROVIDER=noop` explicitly disables embeddings. The default `auto` mode checks for Ollama, then an OpenAI key, at startup.

## 2. With Qdrant (vector search)

[Qdrant](https://qdrant.tech/) indexes decision vectors. Pair it with
[Ollama](#3-with-ollama-local-embeddings) or [OpenAI](#4-with-openai-cloud-embeddings)
to generate those vectors.

For a fresh Qdrant volume, set `QDRANT_IMAGE=qdrant/qdrant:v1.16.2` in `.env`
(matching the Go client and integration tests). Existing deployments stay on the
default image pin unless you back up your volume and opt in.

```bash
docker compose -f docker-compose.complete.yml up -d --wait qdrant
```

Add the service address to `.env`. The server connects to Qdrant over gRPC on the internal port 6334.

```bash
QDRANT_URL=http://qdrant:6334
# QDRANT_COLLECTION=akashi_decisions    # default, change if running multiple instances
```

When `QDRANT_URL` is set, the server must reach Qdrant and initialize
the collection before it can start. A background worker copies embeddings
from PostgreSQL into the index, so newly recorded decisions can take time
to appear in semantic results.

## 3. With Ollama (local embeddings)

[Ollama](https://ollama.com/) provides local embedding generation — no API keys or external network calls.

```bash
docker compose -f docker-compose.complete.yml up -d --wait ollama
docker compose -f docker-compose.complete.yml exec ollama ollama pull mxbai-embed-large
```

Set the following in `.env`, replacing the previous provider.

```bash
OLLAMA_URL=http://ollama:11434
OLLAMA_MODEL=mxbai-embed-large
AKASHI_EMBEDDING_PROVIDER=ollama
AKASHI_EMBEDDING_DIMENSIONS=1024
```

For LLM-based conflict validation, also pull an instruction-following model.

```bash
docker compose -f docker-compose.complete.yml exec ollama ollama pull qwen3.5:9b
```

And add:

```bash
AKASHI_CONFLICT_LLM_MODEL=qwen3.5:9b
```

Alternatively, use `docker-compose.complete.yml` which wires all of this automatically:

```bash
docker compose -f docker-compose.complete.yml up -d
```

## 4. With OpenAI (cloud embeddings)

If you prefer cloud-hosted embeddings, set your OpenAI API key:

```bash
OPENAI_API_KEY=sk-...
AKASHI_EMBEDDING_PROVIDER=openai
AKASHI_EMBEDDING_MODEL=text-embedding-3-small
AKASHI_EMBEDDING_DIMENSIONS=1024
```

Unset `AKASHI_CONFLICT_LLM_MODEL` to use OpenAI for validation. An explicit Ollama judge takes precedence over the OpenAI key. The default OpenAI judge is `gpt-4o-mini`.

## 5. Persistent JWT signing keys

Without persistent keys, Akashi generates an ephemeral Ed25519 key pair on every startup. This invalidates all existing JWT tokens and browser sessions on each restart.

The keygen command in section 1 generates persistent keys and prepares `data/wal` automatically. For manual setup on Linux, ensure the server user (UID 10001) can read the keys and write WAL segments.

```bash
mkdir -p data/wal
openssl genpkey -algorithm ed25519 -out data/jwt_private.pem
openssl pkey -in data/jwt_private.pem -pubout -out data/jwt_public.pem
chmod 600 data/jwt_private.pem data/jwt_public.pem
sudo chown 10001:10001 data/wal data/jwt_private.pem data/jwt_public.pem
```

Add to `.env`:

```bash
AKASHI_JWT_PRIVATE_KEY=/data/jwt_private.pem
AKASHI_JWT_PUBLIC_KEY=/data/jwt_public.pem
```

Both `docker-compose.yml` and `docker-compose.complete.yml` mount `./data` as `/data` inside the container. The `docker-compose.complete.yml` stack generates these keys automatically on first launch.

## 6. Verify it works

Check server health:

```bash
curl -s http://localhost:8080/health | jq .
```

Expected response (`qdrant` and `sse_broker` appear only when those subsystems are configured):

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
    "uptime_seconds": 42
  },
  "meta": {
    "request_id": "...",
    "timestamp": "..."
  }
}
```

`status` has three values. `healthy` is the normal case. `degraded` means the trace event buffer
is over 75% of capacity — the server is still serving, but ingest is outrunning the flush, and
`buffer_status` will read `critical`. `unhealthy` means the Postgres ping failed, and the
endpoint returns 503 alongside it.

Use `GET /readyz` for traffic routing. It returns 503 when PostgreSQL
or a configured Qdrant instance is unreachable. During a Qdrant outage,
`/health` can still return 200 with `qdrant` set to `disconnected`.
Requests that reach the server can still use PostgreSQL text search and
check declared settings. Similarity-based conflict checks pause.

Record a test decision:

```bash
# Get a token
TOKEN=$(curl -s -X POST http://localhost:8080/auth/token \
  -H 'Content-Type: application/json' \
  -d '{"agent_id": "admin", "api_key": "changeme"}' \
  | jq -r '.data.token')

# Trace a decision
curl -s -X POST http://localhost:8080/v1/trace \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{
    "agent_id": "admin",
    "decision": {
      "decision_type": "test",
      "outcome": "self-hosting guide verification",
      "confidence": 1.0,
      "reasoning": "verifying the deployment works"
    }
  }' | jq .
```

A `201` response with a decision ID confirms the full write path (HTTP -> auth -> event buffer -> Postgres) is working.

Open `http://localhost:8080` in a browser to see the audit dashboard.

## 7. Troubleshooting

### `connection refused` or `FATAL: role "akashi" does not exist`

Verify the connection from the same network as the server. The name `postgres` resolves inside Compose. For a database address reachable from your host, you can use `psql` directly.

```bash
psql "$DATABASE_URL" -c "SELECT 1"
```

If using Docker, check the container is healthy:

```bash
docker compose -f docker-compose.complete.yml ps postgres
```

### `extension "vector" is not available` or `extension "timescaledb" is not available`

The Postgres instance is missing required extensions. Akashi requires both `pgvector` and `timescaledb`. If you are running your own Postgres (not the provided Docker image), install the extensions and run:

```sql
CREATE EXTENSION IF NOT EXISTS vector;
CREATE EXTENSION IF NOT EXISTS timescaledb;
```

The provided `timescale/timescaledb-ha:pg18` image includes both extensions. Use it if you do not want to manage extension installation yourself.

### `AKASHI_ADMIN_API_KEY is required` at startup

The server refuses to start without a bootstrap admin key when no agents exist yet. Set `AKASHI_ADMIN_API_KEY` in your `.env` or environment.

### All tokens invalidated after restart

You are using ephemeral JWT signing keys (the default). Generate persistent keys as described in [section 5](#5-persistent-jwt-signing-keys) above.

### Missing embeddings or unexpected text search results

Check the embedding provider in the startup logs. If `auto` selected
`noop`, restart after configuring a provider. If a running provider fails,
traces can be saved without embeddings and searches fall back to text.
The server retries missing embeddings at startup and every five minutes.

```bash
docker compose logs akashi | grep -i embed
```

Common causes:

- **Ollama not reachable:** Verify `OLLAMA_URL` points to a running Ollama instance and the model has been pulled (`ollama list`).
- **OpenAI key not set:** `auto` mode falls through to `noop` when neither Ollama nor OpenAI is available. Set `OPENAI_API_KEY` or configure Ollama.
- **Dimension mismatch:** `AKASHI_EMBEDDING_DIMENSIONS` must match the model output. The default `1024` works for `mxbai-embed-large` and `text-embedding-3-small`.

### Qdrant sync not working

Check the outbox worker logs:

```bash
docker compose logs akashi | grep -i outbox
```

Verify Qdrant is reachable:

```bash
curl -s http://localhost:6333/collections | jq .
```

Akashi creates a missing collection at startup. If its dimensions differ
from the configured model, check `AKASHI_EMBEDDING_DIMENSIONS` and
`QDRANT_COLLECTION` before changing the index. See the
[reconciliation steps](runbook.md#postgresqdrant-reconciliation) for missing points.

### Port already in use

Set a different port in `.env`:

```bash
AKASHI_PORT=8081
```

Then restart:

```bash
docker compose up -d
```

## Upgrading akashi-local (SQLite)

Before upgrading the `akashi-local` binary, stop all connected MCP clients and back up `~/.akashi/local.db` using SQLite's `.backup` command:

```bash
sqlite3 ~/.akashi/local.db ".backup ~/.akashi/local.db.bak"
```

- `akashi-local doctor` inspects the database read-only and never modifies schema.
- On startup or `init`, `akashi-local` upgrades earlier SQLite schemas inside a single transaction, preserving decision history, review notes, and confirmed revision links. (Schema version 2 adds per-pair conflict review tracking.)
- Keep the backup in case you need to roll back to an older binary. To test an upgrade on a copy first, point `AKASHI_DB_PATH` at the backup's absolute path.

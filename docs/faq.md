# Frequently asked questions

## General

### What is Akashi?

Akashi gives agents a shared record of decisions. Before choosing a course
of action, an agent can check what the team decided, why and whether another
decision conflicts with it.

### How is this different from a log aggregator?

A decision record links an outcome to its rationale, alternatives, confidence
and evidence. An agent can cite that record in a later decision or look up
how a reviewer settled a disagreement.

### What license does Akashi use?

Akashi is source-available under the [MIT + NO CLAUDE License (MITNC-1.0)](https://github.com/ashita-ai/akashi/blob/main/LICENSE), which grants permissive MIT-style rights to everyone except Anthropic, PBC.

### What AI agents and frameworks does Akashi work with?

Akashi is agent-agnostic. Any agent that can make HTTP calls or use MCP (Model Context Protocol) can integrate. SDKs are available for Go, Python, and TypeScript. The MCP interface works with Claude Code, Cursor, Windsurf, and any other MCP-compatible client. End-to-end walkthroughs for LangChain, CrewAI, and the Vercel AI SDK live in [`examples/`](https://github.com/ashita-ai/akashi/tree/main/examples).

---

## Setup and deployment

### What are the deployment options?

| Run Akashi | Connect through | Store decisions in |
| --- | --- | --- |
| [Self-contained](https://github.com/ashita-ai/akashi/blob/main/README.md#self-contained) | MCP over stdio with `akashi-local` | SQLite |
| [With services](https://github.com/ashita-ai/akashi/blob/main/README.md#with-services) | MCP over HTTP, REST or the dashboard with `akashi` | PostgreSQL |

Both setups support full-text search and can flag conflicting values
for a declared setting.

### Is Qdrant required?

Both setups work without Qdrant. For example, pass the project and
`cache.ttl` to `akashi_check` to find decisions that declare that setting.
To search by meaning or check similar decisions for conflicts, run Akashi
with services and configure Qdrant and embeddings from Ollama or OpenAI.

### What is the quickest way to get started?

For a local MCP client, follow the [self-contained setup](https://github.com/ashita-ai/akashi/blob/main/README.md#self-contained).
To run Akashi with services on the same machine, use Docker Compose.

```bash
docker compose -f docker-compose.complete.yml up -d
```

Ollama downloads the embedding and conflict validation models in the
background. The stack needs no external accounts or model API keys.

### What are the system requirements?

Allow at least 8 GB of memory for Docker when running Ollama alongside Akashi.
For a separate database, use PostgreSQL 18+ with pgvector and TimescaleDB.
The initial migration also enables `pg_trgm`. See the
[self-hosting guide](self-hosting.md).

### How can an agent connect to Akashi?

1. **MCP** — zero code changes. See [MCP integration](https://github.com/ashita-ai/akashi/blob/main/README.md#mcp-integration) in the README.
2. **SDK** — Go, Python, or TypeScript clients. See [SDKs](#which-sdks-are-available) below.
3. **HTTP API** — `POST /v1/trace` with any HTTP client. See the [OpenAPI spec](https://github.com/ashita-ai/akashi/blob/main/api/openapi.yaml).

---

## Core concepts

### What is a decision in Akashi?

A decision is a structured record with:

- **outcome** — what was decided
- **reasoning** — why it was decided (optional but scored)
- **decision_type** — a label like `architecture`, `code_review`, or `security`
- **confidence** — a 0.0–1.0 score indicating the agent's certainty
- **alternatives** — other options considered, with scores and rejection reasons
- **evidence** — references and supporting facts

Decisions are immutable once recorded. Revisions create new records that supersede the original.

### What does "check before deciding, trace after deciding" mean?

1. **Before** making a decision, the agent calls `akashi_check` with a description of what it is about to decide. Akashi returns any relevant precedents and known conflicts, so the agent can avoid contradicting prior work.
2. **After** making a decision, the agent calls `akashi_trace` with the full decision record. Akashi stores it, checks for conflicts and makes it searchable for future agents.

### How do I follow a citation?

Copy the full decision ID from `precedent_ref` or the terminal's `Cites`
line. Use the project where the cited decision was made.

```text
akashi_check(project="library", query="af43406a-31b1-4cc9-98a8-7a8c88b0c315", format="full")
```

Replace the example UUID with yours. If the citation might cross
projects, use `project="*"` and omit `resume`. The local terminal
equivalent is `akashi-local check ID`. Include the project before the ID
to restrict the lookup. A full hyphenated UUID as the entire query
retrieves just that current decision. Akashi skips text search and
citation hints. A retired or erased decision,
a record you cannot read and a record outside your filters all give
zero matches. If you add `resume=true`, other recent activity can still
appear separately.

### Which result should an agent cite?

In a concise `akashi_check` response, `has_precedent` means matching history exists, and `precedent_ref_hint` suggests a decision to cite when the evidence clearly supports it. Only pass `precedent_ref` to `akashi_trace` if that decision actually influenced your choice—a missing hint is normal and valid.

Akashi adjusts matching and citation hints depending on whether you search by topic, declared setting (`bindings`), ticket/PR ID, file path, UUID, or `resume=true`, and suppresses hints when conflicts are open, overridden, or disputed by direct assessments. See **[Checking Decisions & Citations](checking-decisions.md)** for the complete lookup rules, review verdict behavior, and response warning flags (`action_needed`, `winner_warning`, `scoring_warning`, `conflicts_unavailable`).

For an example of how a host application verifies a proposed setting value and citation before applying a change, see [`examples/python/setting_guard.py`](https://github.com/ashita-ai/akashi/blob/main/examples/python/setting_guard.py).

<a name="how-can-an-agent-resume-a-lite-session"></a>

### How can an agent resume a session over stdio?

Each new stdio connection gets its own session ID. Read `akashi://session/current`
for that connection. To pick up earlier work, pass the `session_id` from a
previous decision to `akashi_query` with the same project. Older records
without IDs remain available by project. A session identifies work on a
connection and may span several tasks.

### How does conflict detection work?

Akashi can flag two current decisions that declare different values for
the same setting. The self-contained setup also compares outcome text
within a project and decision type. Local comparisons finish before
`akashi_trace` returns. If the receipt warns that a comparison was
incomplete, the decision is already stored. Inspect the originals before
relying on the queue.

With Qdrant and embeddings, the server finds similar decisions and scores
how much their outcomes diverge. An optional language model can distinguish
contradictions from refinements or replacements. Reviewers can choose a winner
or mark a false positive. See [conflict detection](conflicts.md).

### What is the bi-temporal model?

Every decision has two time dimensions:

- **Business time** (`valid_from` / `valid_to`) — when the decision was valid in the real world. Active decisions have `valid_to IS NULL`. When a decision is revised, the old record gets a `valid_to` timestamp and a new record is created.
- **System time** (`transaction_time`) — when the decision was recorded in Akashi. This never changes.

These timestamps distinguish the decision in effect at a given time from the history available to an agent on that date.

### What is a completeness score?

This historical measure counts fields and text length. It supports reports
and an optional ingest gate. It cannot tell whether an explanation is true.
Search ranking ignores it. Akashi stores new confidence values as reported.
See [quality scoring](quality-scoring.md) for compatibility with older records.

### What is `akashi_assess`?

Use `akashi_assess` after observing the result of a decision. For example,
a test may show that the chosen cache lifetime lets customers see stale stock.
Record the outcome and what you observed. A new assessment from the same
reviewer updates their verdict and preserves the earlier record.

Search ranking, citation advice and confidence calibration use explicit
assessments from agents or people. Calibration averages each assessor's
latest verdict within a decision, then counts that decision once. Automatic
assessments triggered by citations, supersessions or conflict reviews stay
in the audit trail and in the stored `outcome_score`. They do not count as
independent evidence of correctness. The pending queue still excludes
decisions with any assessment.

---

## Authentication and access control

### How does authentication work?

Two mechanisms:

- **API keys** — `ApiKey <agent_id>:<key>` header. Survive server restarts, and never expire unless you set `expires_at` when creating the key. Recommended for configuration files and long-running integrations. Keys are hashed with Argon2id (memory-hard, GPU-resistant) and can be rotated or revoked.
- **JWT tokens** — `Bearer <token>` header. Ed25519-signed, expire after 24 hours by default. Obtained by exchanging an API key at `POST /auth/token`.

### What are the RBAC roles?

Five roles in descending privilege order:

| Role | Level | Can do |
|------|-------|--------|
| `platform_admin` | 5 | Cross-org operations, system config |
| `org_owner` | 4 | Full control within their org |
| `admin` | 3 | Manage agents, grants, and config within org |
| `agent` | 2 | Submit traces, query own and granted data |
| `reader` | 1 | Read-only access to explicitly granted resources |

### How does multi-tenancy work?

Every query, join, count, and mutation is scoped by `org_id`. Agents belong to exactly one organization, and all data access is filtered to that organization. Within an org, fine-grained access grants let one agent share its decisions with specific other agents.

---

## Integrity and auditing

### What does a matching decision hash establish?

Akashi recomputes a SHA-256 hash from the decision ID, type, outcome,
confidence, reasoning and validity start. A match means those fields agree
with the stored hash under the applicable encoding. Evidence, bindings,
agent identity and project fall outside this check. Older records may
have no hash. For an erased record the check covers the scrubbed fields.

On the server, a [Merkle proof](https://github.com/ashita-ai/akashi/blob/main/adrs/ADR-013-merkle-integrity-proofs.md)
can show that a decision hash belongs to a batch. Keep an independently
trusted root for comparison if the storage operator is part of your threat
model. Neither a matching hash nor batch membership establishes that a
request was approved or executed.

For an example of checking separate signed statements from a requester,
approver, executor and observer, see [action receipts](action-receipts.md).

### Does Akashi support GDPR erasure?

Yes. Decisions can be erased via tombstone erasure, which scrubs the content but preserves the structural record and a snapshot of the content hash (so integrity proofs remain valid). Legal holds can prevent erasure of specific decisions. See [docs/erasure.md](erasure.md) for details.

---

## Operations

### What happens if Qdrant goes down?

Leave `QDRANT_URL` unset to run without Qdrant. When set, the server must
reach Qdrant and initialize its collection at startup.

If Qdrant fails later, `/readyz` returns 503. Requests that still reach
the server can record decisions, run full-text searches and check declared
settings. Similarity checks pause. The outbox retries failed index updates
and marks them as dead letters after ten attempts. See the [runbook](runbook.md).

### Which index returned these search results?

Check the `X-Search-Backend` response header on `POST /v1/search`.
The value `qdrant` indicates vector matches. The value `text` covers
explicit text searches and text fallback, including an empty result.
Each vector hit also carries a one-based `qdrant_rank` before reranking.

### What happens if the embedding provider is unavailable?

With `AKASHI_EMBEDDING_PROVIDER=auto`, the server picks a provider once
at startup. It tries Ollama first, then OpenAI if a key is present.
If neither is available, it selects `noop`. Restart with a working provider
to enable embeddings.

If the selected provider fails during a request, the server can save a
decision without its embedding and use text search. Declared settings
still get checked. The server retries missing embeddings in the background.

### Where are the operational docs?

- **Configuration**: [configuration.md](configuration.md) — every env var with defaults
- **Runbook**: [runbook.md](runbook.md) — health checks, monitoring, alerting, troubleshooting

---

## SDKs and integration

### Which SDKs are available?

| Language | Install | Notes |
|----------|---------|-------|
| Go | `go get github.com/ashita-ai/akashi/sdk/go/akashi` | Zero external dependencies beyond `google/uuid` |
| Python | `pip install "git+https://github.com/ashita-ai/akashi.git#subdirectory=sdk/python"` | Async and sync clients, requires Python 3.10+ |
| TypeScript | Clone repo and build (`cd sdk/typescript && npm install && npm run build`) | Zero runtime dependencies, native `fetch` |

All three cover the same core workflow — `check`, `trace`, `assess`, `query`, `search`, `recent` — and each carries roughly 75 methods spanning conflicts, agents, grants, runs, retention, and admin endpoints. Coverage is close but not identical across languages, and neither is a complete mapping of the OpenAPI spec; check the SDK source for the method you need.

### Can an agent use Akashi without an SDK?

Yes. The HTTP API at `/v1/...` is fully documented in the OpenAPI spec served at `/openapi.yaml`. Any HTTP client works.

### How does Claude Code connect to Akashi?

See the [MCP integration](https://github.com/ashita-ai/akashi/blob/main/README.md#mcp-integration) section of the README. Optionally run `make install-hooks` to enforce the check-before/trace-after workflow via IDE hooks (see [IDE Hooks](hooks.md)).

---

## Architecture

### Why Go?

Go compiles to a single static binary, has excellent concurrency primitives for the event ingestion pipeline, and a mature standard library for HTTP servers. See [ADR-001](https://github.com/ashita-ai/akashi/blob/main/adrs/ADR-001-go-server-language.md) for the full rationale.

### Why PostgreSQL instead of a dedicated event store?

PostgreSQL stores decisions, evidence, review history and embeddings.
TimescaleDB partitions events by time and pgvector supplies the vector
columns. The server uses PostgreSQL for full-text search and Qdrant for
nearest-neighbor search. See [ADR-002](https://github.com/ashita-ai/akashi/blob/main/adrs/ADR-002-unified-postgres-storage.md).

### Why Ed25519 for JWTs instead of RS256?

Ed25519 (EdDSA) is ~20x faster than RSA-2048 for signing and verification, produces smaller keys and signatures, and has no known timing side-channels. See [ADR-005](https://github.com/ashita-ai/akashi/blob/main/adrs/ADR-005-auth-rbac.md).

### How does the event-sourced architecture work?

The `agent_events` table is an append-only TimescaleDB hypertable — the source of truth. Events (`DecisionMade`, `DecisionRevised`, `DecisionErased`, etc.) are flushed in batches via `COPY` for high throughput. Materialized tables (`decisions`, `alternatives`, `evidence`) are derived from events for efficient querying. See [ADR-003](https://github.com/ashita-ai/akashi/blob/main/adrs/ADR-003-event-sourced-bitemporal-model.md).

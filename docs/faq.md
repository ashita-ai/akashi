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

### Is Akashi open source?

Yes. Akashi is released under the Apache 2.0 license.

### What AI agents and frameworks does Akashi work with?

Akashi is agent-agnostic. Any agent that can make HTTP calls or use MCP (Model Context Protocol) can integrate. SDKs are available for Go, Python, and TypeScript. The MCP interface works with Claude Code, Cursor, Windsurf, and any other MCP-compatible client. End-to-end walkthroughs for LangChain, CrewAI, and the Vercel AI SDK live in [`examples/`](../examples/).

---

## Setup and deployment

### What are the deployment options?

| Run Akashi | Connect through | Store decisions in |
| --- | --- | --- |
| [Self-contained](../README.md#self-contained) | MCP over stdio with `akashi-local` | SQLite |
| [With services](../README.md#with-services) | MCP over HTTP, REST or the dashboard with `akashi` | PostgreSQL |

Both setups support full-text search and can flag conflicting values
for a declared setting.

### Is Qdrant required?

Both setups work without Qdrant. For example, pass the project and
`cache.ttl` to `akashi_check` to find decisions that declare that setting.
To search by meaning or check similar decisions for conflicts, run Akashi
with services and configure Qdrant and embeddings from Ollama or OpenAI.

### What is the quickest way to get started?

For a local MCP client, follow the [self-contained setup](../README.md#self-contained).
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

1. **MCP** — zero code changes. See [MCP integration](../README.md#mcp-integration) in the README.
2. **SDK** — Go, Python, or TypeScript clients. See [SDKs](#which-sdks-are-available) below.
3. **HTTP API** — `POST /v1/trace` with any HTTP client. See the [OpenAPI spec](../api/openapi.yaml).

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

### Which result should an agent cite?

In a concise `akashi_check` response, `has_precedent` means the search found
history. Only pass `precedent_ref_hint` to `akashi_trace` if that decision
actually informed your choice. A missing hint is a valid result.
The [setting example](../examples/python/setting_guard.py) shows how a host
can compare an integer proposal and its citation to that reply.

Concise topic checks group repeated statements with matching author,
rationale and context. `occurrences` counts the rows represented on this
page, including the one shown. The first ranked ID stays available for
citation. `relevant_count` counts the displayed rows. Use `format="full"`
for individual records. A repeat does not count as independent approval.
Browse, exact setting, ticket and file lookups retain individual matches.

A check without a query shows recent activity and omits citation hints.
If you paste a task and strict matching misses, Akashi can return up to
two decisions with `partial_match: true`. They share terms with your task.
Verify scope and exceptions before relying on them. These results also
omit citation hints. For precise lookup, use a short query with a concrete
subject such as `Redis session replication`.

For a work item, try `akashi_check(project="library", query="BOOK-42")`.
Use an uppercase key. Akashi checks the recorded task, Git branch, outcome
and rationale for the whole identifier, ignoring case. `BOOK-421` is
not an exact match. Multiple choices can share the same work item, so verify
which one applies before citing it.

If you know the file, pass its project and exact repository-relative path,
for example `akashi_check(project="library", query="internal/desk/reserve.go")`.
Akashi looks for active decisions that cite this document, including paths
recorded with `evidence_files`. Use the original spelling, with a directory
and forward slashes. The first directory must contain no spaces.
This lookup never reads the file. A reference can
concern a different function, so these matches have `partial_match: true`
and no suggested citation. If a declared setting also matches, it takes
precedence. If exact lookup misses, Akashi drops substring matches like
`reserve.go.bak` and marks remaining search results partial. Check the
spelling before relying on them.

For a setting, pass the project and the exact name, such as `cache.ttl`.
Akashi looks for active decisions that explicitly declared that setting,
even if the name never appears in their text. The concise result shows the
matching `bindings` entry for each decision. `cache_ttl` and `CacheTTL`
find the same setting. Numeric segments and scope markers are literal.
For example, `cache.ttl[zone.2]` and `cache.ttl[zone.3]` are distinct,
and `cache.<zone>.ttl` only finds that exact template.
If the limit hides other declarations or different
values still need review, check `action_needed` before choosing. If there
are no matching declarations, Akashi uses ordinary search.

When counting conflicts, check the scope of `akashi_conflicts` first.
`project_scope` is `explicit` for a named project, `inferred` for a detected
project or `all` for all accessible projects. `status_filter` defaults to
`open`. An empty page describes only those filters. Check `scoring_warning`
for incomplete scoring.

`total` counts groups on the returned page. `open_pairs_in_groups` counts
the open pairs inside them. For example, two groups may contain five open
pairs. If `has_more` is true, raise `limit` up to 100 or narrow the filters.
The concise result shows one representative per group. Use `format="full"`
to inspect its other open pairs before acting on the group.

Suppose a reviewer chose a 15-minute cache lifetime over a newer 60-minute
proposal. Both records remain searchable. While the conflict is open,
neither gets a hint. After review, if both match and the winner is eligible,
the hint points to the 15-minute rule. A search matching only the rejected
proposal sets `action_needed`, flags the override and leaves the hint out. Check
`akashi_conflicts(status="resolved")` for the representative pair's
`winning_decision_id` and `resolution_note`. Verify that the pair covers
your decision before citing it.

A reviewer can also replace both proposals with a third decision. Follow
`resolution_decision_id` on the resolved pair to read that replacement
when it is still current and accessible. This link does not select a
winning side. For a prior ruling returned by `akashi_check`, `conflict_id`
identifies the exact pair even if the same decision won multiple times.

Closing a conflict without choosing a winner gives neither side approval.
A check for either proposal asks for verification. Dismissing a false alarm
leaves both decisions eligible. For a setting with two different declared
values, a dismissal alone still cannot say which value to use.

Akashi limits ordinary citation suggestions after five visible, active
citations. An exact setting lookup can still recommend a reviewed winner
when the losing declaration is also visible and all values are accounted
for. New disputes, corrections and incomplete results still block that hint.

For a decision with direct feedback, Akashi suggests a citation only when
a majority of assessors marked it correct. A partial verdict may concern
the exact detail you need. If the top match has only partial, negative or
evenly split feedback, verify the relevant detail before acting. With no
direct feedback, the usual checks for conflicts and replacements still apply.
Both text and structured `akashi_query` history show the latest assessment
per reviewer. The count excludes automatic feedback from citations.
If a vector search returns `assessment_unavailable`, the feedback lookup
failed. Verify the decision before acting on it.

A prior resolution records what the reviewer chose at the time. Check
`winner_warning` even when the search matched only the losing decision.
The winner may have lost a different review, face an open conflict or
have another review that closed without a winner. Direct assessments
can also challenge the choice. The original ruling stays in history.
Verify which rule applies before following a disputed winner.

A typed search includes only prior resolutions involving a matched decision.
If a specific search comes up empty, try fewer terms in the same project.
If `conflicts_unavailable` is true, retry before relying on the result.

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
within a project and decision type.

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

Every traced decision receives a quality score (0.0–1.0) based on how much context the agent provided:

| Factor | Max weight |
|--------|-----------|
| Reasoning length and detail | 0.30 |
| Alternatives with rejection reasons | 0.20 |
| Confidence (penalizes extremes of 0 or 1) | 0.15 |
| Evidence items | 0.15 |
| Outcome length (full credit at 21–300 chars, less above) | 0.10 |
| Precedent reference | 0.10 |

The scoring has anti-gaming measures — padding fields with filler text does not help, and an over-long `outcome` scores worse than a concise one.

Completeness does **not** affect search ranking. It measures how thorough a trace is, not whether the decision was right; what surfaces a precedent higher is assessment feedback, citations, and stability. Its uses are the trace-health report and the optional ingest gate. See [quality-scoring.md](quality-scoring.md).

Confidence is also adjusted downward at write time when it is not backed by evidence, alternatives, or reasoning — see [quality-scoring.md § Confidence deflation](quality-scoring.md#confidence-deflation).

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

Every query is scoped by `org_id`. Agents belong to exactly one organization, and all data access is filtered by the agent's org. There are over 500 `org_id` references across the storage layer. Within an org, fine-grained access grants let one agent share its decisions with specific other agents.

---

## Integrity and auditing

### How does Akashi ensure decisions haven't been tampered with?

Three layers:

1. **Content hashing** — every decision, alternative, and evidence record gets a SHA-256 hash computed from its content.
2. **Merkle tree proofs** — periodically (every 5 minutes by default), Akashi builds a Merkle tree from recent decision hashes and stores the root. An auditor can verify any individual decision against the tree.
3. **Event audit trail** — every mutation is recorded as an immutable event, including erasures (for GDPR compliance).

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
| Python | `pip install akashi` | Async and sync clients, requires Python 3.10+ |
| TypeScript | `npm install akashi` | Zero runtime dependencies, native `fetch` |

All three cover the same core workflow — `check`, `trace`, `assess`, `query`, `search`, `recent` — and each carries roughly 75 methods spanning conflicts, agents, grants, runs, retention, and admin endpoints. Coverage is close but not identical across languages, and neither is a complete mapping of the OpenAPI spec; check the SDK source for the method you need.

### Can an agent use Akashi without an SDK?

Yes. The HTTP API at `/v1/...` is fully documented in the OpenAPI spec served at `/openapi.yaml`. Any HTTP client works.

### How does Claude Code connect to Akashi?

See the [MCP integration](../README.md#mcp-integration) section of the README. Optionally run `make install-hooks` to enforce the check-before/trace-after workflow via IDE hooks (see [IDE Hooks](hooks.md)).

---

## Architecture

### Why Go?

Go compiles to a single static binary, has excellent concurrency primitives for the event ingestion pipeline, and a mature standard library for HTTP servers. See [ADR-001](../adrs/ADR-001-go-server-language.md) for the full rationale.

### Why PostgreSQL instead of a dedicated event store?

PostgreSQL stores decisions, evidence, review history and embeddings.
TimescaleDB partitions events by time and pgvector supplies the vector
columns. The server uses PostgreSQL for full-text search and Qdrant for
nearest-neighbor search. See [ADR-002](../adrs/ADR-002-unified-postgres-storage.md).

### Why Ed25519 for JWTs instead of RS256?

Ed25519 (EdDSA) is ~20x faster than RSA-2048 for signing and verification, produces smaller keys and signatures, and has no known timing side-channels. See [ADR-005](../adrs/ADR-005-auth-rbac.md).

### How does the event-sourced architecture work?

The `agent_events` table is an append-only TimescaleDB hypertable — the source of truth. Events (`DecisionMade`, `DecisionRevised`, `DecisionErased`, etc.) are flushed in batches via `COPY` for high throughput. Materialized tables (`decisions`, `alternatives`, `evidence`) are derived from events for efficient querying. See [ADR-003](../adrs/ADR-003-event-sourced-bitemporal-model.md).

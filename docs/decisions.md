# How Decisions Work

This document describes the decision model, trace flow, and embeddings.

---

## Decision Model

A decision records what an agent decided and why:

| Field | Purpose |
|-------|---------|
| `decision_type` | Free-form label (e.g. `"architecture"`, `"code_review"`). Used for **filtering and UX**, not as a structural constraint. |
| `outcome` | What was decided (e.g. `"microservices"`, `"approve"`). |
| `reasoning` | Optional explanation. |
| `confidence` | 0–1 score. |
| `alternatives` | Other options considered (labels and rejection reasons). |
| `evidence` | References used (URIs, content, relevance). |
| `bindings` | Named parameters this decision *sets*, and the values it sets them to. The one field where conflict detection is an exact join rather than an inference — two decisions binding the same parameter to different values conflict by lookup, no model involved. |

Decisions are bi-temporal: `valid_from`/`valid_to` (business time) and `transaction_time` (when recorded). Revising a decision sets `valid_to` on the old row and inserts a new row with `supersedes_id` pointing to it.

---

## Trace Flow

With [services](https://github.com/ashita-ai/akashi/blob/main/README.md#with-services), `POST /v1/trace` records
a decision in this order:

1. **Type canonicalization** — Akashi trims and lowercases the submitted type and resolves
   existing aliases. [Spelling suggestions](quality-scoring.md#type-canonicalization) leave
   custom types intact.

2. **Completeness score** — Structural heuristic over reasoning, alternatives, evidence,
   confidence, outcome, and precedent ref. Computed on what the agent submitted.

3. **Ingest gate** (optional, off by default) — Refuses or warns when the score is below the
   configured floor for that type. Runs before any embedding work so a reject costs nothing.

4. **Embeddings** — If enabled, compute two vectors concurrently (full and
   outcome-only), plus one per evidence item. See [subsystems.md](subsystems.md#what-gets-embedded).

5. **Transactional write** — Decision with reported confidence, alternatives, evidence, bindings, and the search
   outbox entry in one transaction.

6. **Notifications** — `akashi_decisions` (LISTEN/NOTIFY) for real-time subscribers.

7. **Claims and conflict scoring** — After commit, Akashi checks declared settings.
   With Qdrant and embeddings, it also compares similar decisions.

### Project Resolution and Workspace Aliases

A Git remote or repository URL can normalize the project name on a trace:

- Akashi preserves the submitted project name in `client.project_submitted`.
- The HTTP trace handler uses `context.repo_url` (supply a credential-free remote) to infer the project and strips `repo_url` before storing the context.
- Only an explicit admin action creates a persistent project alias for future traces.
- If a project name already has active decisions of its own, it takes precedence over a workspace alias (the alias remains stored and resumes applying if that project has no current decisions). The same precedence applies to explicit MCP project filters.

---

## Embeddings

With services, Akashi can store two vectors per decision (`embedding` and
`outcome_embedding`). Missing embeddings stay `NULL` until a provider is
available. The server retries at startup and every five minutes. See the
[embedding provider reference](subsystems.md#embedding-provider).

---

## Conflict Detection

For the full conflict detection pipeline, scoring, LLM validation, resolution methods, analytics, and observability, see [conflicts.md](conflicts.md).

Key points relevant to the decision model:

- Both setups check declared settings across decision types. The self-contained
  setup compares outcome text within a type. With services, semantic checks
  can compare decisions across types.
- Decisions linked via `supersedes_id` (intentional revisions) are excluded from conflict scoring.
- Two embeddings per decision enable independent measurement of topic similarity (full embedding) and outcome divergence (outcome-only embedding).

---

## Storage

- **decisions** — Current-state table read by every query path; `embedding`,
  `outcome_embedding` nullable. Derived from `agent_events`, which is the append-only source
  of truth (see [ADR-003](https://github.com/ashita-ai/akashi/blob/main/adrs/ADR-003-event-sourced-bitemporal-model.md)).
- **alternatives**, **evidence** — Child rows written in the same transaction.
- **decision_bindings** — Named parameter/value pairs the decision sets, with canonicalized
  join keys.
- **decision_claims** — Sentence-level claims extracted from decision outcomes, with per-claim embeddings.
- **scored_conflicts** — Detected conflict pairs. See [conflicts.md](conflicts.md) for schema details.
- **decision_supersedes** — Confirmed and detector-suggested supersession links.
- **decision_type_aliases** — Per-org mapping from submitted type spellings to canonical types.
- **search_outbox** — Syncs decisions to Qdrant for semantic search (when configured).

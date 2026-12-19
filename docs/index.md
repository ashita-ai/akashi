# Akashi Documentation

**Version control for AI decisions.** Akashi gives coding agents and multi-agent systems a shared, tamper-evident record of what was decided, why it was chosen, what alternatives were rejected, and how disagreements were resolved.

Agents consult Akashi before acting (`akashi_check`), record consequential choices (`akashi_trace`), and log whether earlier choices worked (`akashi_assess`). You can also explore the [interactive browser demos](https://ashita.ai/akashi/demos/).

---

## Choose Your Path

### New to Akashi?

- **[Self-Hosting & Docker](self-hosting.md)** — Run locally with `akashi-local` (SQLite, zero infrastructure) or deploy the full HTTP server with PostgreSQL 18+, Qdrant, and Ollama.
- **[IDE Hooks](hooks.md)** — Connect Claude Code or Cursor so agents check precedents automatically at session start and before editing.
- **[Checking Decisions & Citations](checking-decisions.md)** — How `akashi_check` searches by topic, declared setting, ticket, or file path, and when it recommends a citation.
- **[FAQ](faq.md)** — Common questions about setup, auth, conflict detection, integrity proofs, and SDKs.

### Core Concepts

- **[Decisions & Trace Flow](decisions.md)** — The bi-temporal decision model, project resolution, embeddings, and the 7-step trace lifecycle.
- **[Conflict Detection & Resolution](conflicts.md)** — How Akashi catches contradictory decisions and declared settings, and how reviewers resolve or reconcile them.
- **[Reviewing & Undoing Resolutions](reviewed-resolutions.md)** — Cascade previews, stale-preview protection, reversible review batches, and how verdicts affect future checks.
- **[Assessments & Quality Scoring](quality-scoring.md)** — Recording outcome feedback with `akashi_assess`, how feedback shapes search ranking, and the optional completeness gate.
- **[Daily Changes](changes.md)** — Catch up on recent decisions, replacements, and unresolved conflicts in a project.
- **[GDPR Erasure](erasure.md)** — Cryptographic tombstone erasure and legal holds.

### Operating Akashi in Production

- **[Configuration Reference](configuration.md)** — Every `AKASHI_*` environment variable for the server and `akashi-local`.
- **[Production Runbook](runbook.md)** — Health checks, OpenTelemetry metrics, failure modes, graceful shutdown, and backup/restore.
- **[Data Lifecycle & Retention](operations/data-lifecycle.md)** — Archival, Postgres/Qdrant reconciliation, restore verification, and durability exit criteria.
- **[Scoring Retries & Recovery](scoring-retries.md)** — Investigating incomplete conflict scoring (`scoring_warning`) and replaying failed pairs.
- **[Releases](releases.md)** & **[Release Shadow Verification](release-shadow.md)** — Building, verifying, and shipping release artifacts.

### Architecture & Research

- **[Subsystems](subsystems.md)** — Embedding provider chain, rate limiting, Qdrant outbox sync, and search re-ranking.
- **[Diagrams & Schema](diagrams.md)** — Write path, read path, authentication flow, and database ERD.
- **[Detector Internals & Operating Point](conflict-detection.md)** — Contributor reference on judge models, precision/recall tradeoffs, and evaluation benchmarks.
- **[Blind Labeling Study Protocol](conflict-study.md)** & **[Conflict Quality Plan](quality-plan.md)** — Internal evaluation protocols and historical replay benchmarks.
- **[Signed Action Receipts (Experimental)](action-receipts.md)** — Multi-key Ed25519 approval, execution, and observation receipts.

---

## Glossary

| Term | Meaning |
| --- | --- |
| **Self-contained (`akashi-local`)** | Single Go binary speaking MCP over stdio backed by local SQLite (`~/.akashi/local.db`). No Docker, Postgres, Qdrant, or API keys required. Supports text search and declared-setting conflicts. |
| **With services (`akashi`)** | Full HTTP server, Streamable HTTP MCP endpoint (`/mcp`), and React audit dashboard backed by PostgreSQL 18+ (pgvector + TimescaleDB). Optionally adds Qdrant, Ollama/OpenAI embeddings, and an NLI sidecar for semantic search and LLM conflict validation. |
| **Declared setting (`bindings`)** | Structured key/value parameters (such as `export.concurrency = 4` or `cache.ttl = 15m`) attached to a decision via `bindings`. Detected deterministically as `binding_v1` conflicts in both SQLite and PostgreSQL. |
| **Inferred setting (`binding_extracted_v1`)** | A parameter/value pair extracted automatically from decision prose when the agent did not supply structured `bindings`. |
| **Precedent (`precedent_ref`)** | A citation linking a new decision to an earlier decision that influenced it. |
| **Supersession (`supersedes_id`)** | A revision link indicating that a newer decision replaces an earlier one (retiring the older decision by setting `valid_to`). |
| **Bi-temporal** | Decisions track both *business time* (`valid_from` / `valid_to`, when a decision was in effect) and *system time* (`transaction_time`, when it was recorded), enabling point-in-time queries. |
| **Assessment** | Explicit post-hoc feedback (`correct`, `partially_correct`, or `incorrect`) recorded via `akashi_assess`. Direct assessments influence search ranking; completeness scores do not. |
| **Operating point** | The configured conflict-scoring threshold and judge pipeline that balances precision (avoiding false alarms) against recall (catching real contradictions). |

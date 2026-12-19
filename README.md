[![License](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.26-00ADD8.svg)](https://go.dev/)
[![PostgreSQL](https://img.shields.io/badge/PostgreSQL-18-336791.svg)](https://www.postgresql.org/)

# Akashi

**Version control for AI decisions.**

On Tuesday, your team tried 12 export workers. Disk I/O saturated, so a reviewer approved 4. On Friday, a new coding agent searches the repo, finds the proposal for 12 first, and ships the wrong number.

Akashi records every proposal, its rationale, and how reviewers resolved disagreements. When Friday's agent calls `akashi_check` for `export.concurrency`, Akashi points it to the approved value (`4`)—and if a search turns up only the rejected proposal (`12`), Akashi warns against using it.

[Documentation (ashita.ai/akashi)](https://ashita.ai/akashi/) · [Interactive demos](https://ashita.ai/akashi/demos/) · [OpenAPI spec](api/openapi.yaml)

---

## Quickstart

Akashi runs in two modes—both expose the exact same nine MCP tools:

1. **[Self-contained (`akashi-local`)](#self-contained-sqlite)** — A single binary with SQLite. Zero Docker, database server, or API keys. Best for coding agents on one machine.
2. **[With services (`akashi`)](#with-services-postgresql-dashboard)** — Shared HTTP server, Streamable HTTP MCP, and React audit dashboard backed by PostgreSQL 18+, with optional Qdrant and Ollama/OpenAI for semantic search.

<a name="try-it-in-60-seconds"></a>
<a name="self-contained"></a>

### Self-contained (SQLite)

Requires Go and Make. `akashi-local` speaks MCP over stdio and stores history in `~/.akashi/local.db` ([ADR-009](adrs/ADR-009-distribution-local-lite-and-cloud-mcp.md)).

```bash
make build-local
./bin/akashi-local init     # registers MCP config, initializes ~/.akashi/local.db, verifies check
./bin/akashi-local doctor   # verifies binary, SQLite DB, project scope, and MCP registration
```

Pass `--dry-run`, `--client cursor`, or `--scope user` to customize `init`, or register manually in Claude Code:

```bash
claude mcp add akashi -- /absolute/path/to/bin/akashi-local
```

You can also query a local database directly from the terminal (read-only) without running `init`:

```bash
./bin/akashi-local check --resume library "archive exports"
./bin/akashi-local check <decision-uuid>    # follow a specific citation across projects
```

Pass `--json` for the concise MCP reply or `-` to read the query from stdin. Upgrading an existing `~/.akashi/local.db`? See [Upgrading akashi-local](docs/self-hosting.md#upgrading-akashi-local-sqlite).

<a name="quick-start-full-stack"></a>
<a name="with-services"></a>

### With services (PostgreSQL + dashboard)

Start PostgreSQL 18 (pgvector + TimescaleDB), Qdrant, Ollama, the NLI pre-filter, and Akashi together with Docker Compose—no external API keys needed:

```bash
docker compose -f docker-compose.complete.yml up -d
curl http://localhost:8080/health       # verify API health
open http://localhost:8080              # open audit dashboard
```

On first launch, Ollama downloads embedding and judge models in the background (~7 GB); text search and declared-setting conflict checks work immediately during the download.

Prefer to bring your own PostgreSQL without Qdrant or Ollama? See [PostgreSQL-only self-hosting](docs/self-hosting.md#1-postgresql-only).

---

## How It Works

Agents follow a three-step loop:

1. **Check before deciding (`akashi_check`)** — Search by project and topic, declared setting, ticket ID, or file path. Add `resume=true` when picking up recent work. See [Checking Decisions & Citations](docs/checking-decisions.md).
2. **Record the choice (`akashi_trace`)** — Log what you chose, why, rejected alternatives, evidence, and any structured settings (`bindings`). Cite an earlier decision with `precedent_ref` only if it actually influenced the choice.
3. **Record the outcome (`akashi_assess`)** — Mark past decisions `correct`, `partially_correct`, or `incorrect` once you observe the result. Direct assessments feed back into search ranking and citation advice.

> **Note on conflict detection:** An empty conflict queue does not prove agreement. Text search can miss paraphrases, and similar wording can flag compatible choices. Always check for [scoring warnings](docs/scoring-retries.md), and use consistent names and units in `bindings` for critical settings.

### Try the offline handoff demo

Run a self-contained demonstration with Go and Python 3 (temporary SQLite files, no running server or API keys):

```sh
python3 -m examples.python.handoff.write_demo
```

The script tests two conflicting proposals for `preview.minutes` (`17` vs `43`) and shows how a host client verifies the approved value and citation before writing a file:

| Review state | Result |
| --- | --- |
| Both proposals open | File unchanged |
| Reviewer approves `17` | Writes `17` and decision ID |
| Reviewer marks that choice `incorrect` | File unchanged |
| Reviewer corrects the assessment | Writes `17` and decision ID |

See [`examples/python/handoff/`](examples/python/handoff/) for details, or explore [three recorded coding runs in the interactive demos](https://ashita.ai/akashi/demos/#experiment).

---

## When Is Qdrant Needed?

Both setups support full-text search and catch conflicting values for the same declared setting (`bindings`). Add **Qdrant + embeddings** (Ollama or OpenAI) on the server when you want semantic search across paraphrased wording and similarity-based conflict detection.

```mermaid
flowchart LR
    client[Agent] -->|MCP over stdio| local[Self-contained] --> sqlite[(SQLite)]
    client -->|MCP or REST over HTTP| server[With services] --> pg[(PostgreSQL)]
    server -. embeddings .-> model[Ollama or OpenAI]
    server -. vector search .-> index[(Qdrant)]
```

Dashed lines are optional. PostgreSQL stores the server's decision history and requires pgvector and TimescaleDB even for text search alone. See [Self-Hosting](docs/self-hosting.md) and [Configuration](docs/configuration.md).

---

## MCP Integration

For the [self-contained setup](#self-contained), `akashi-local init` configures your client over stdio. For a shared server, connect over Streamable HTTP (`/mcp`) using an `ApiKey` (which survives server restarts):

### Claude Code

```bash
claude mcp add --transport http --scope user akashi http://localhost:8080/mcp \
  --header "Authorization: ApiKey admin:${AKASHI_ADMIN_API_KEY:-admin}"
```

### Cursor, Windsurf, and other MCP clients

```json
{
  "mcpServers": {
    "akashi": {
      "url": "http://localhost:8080/mcp",
      "headers": {
        "Authorization": "ApiKey admin:<your-api-key>"
      }
    }
  }
}
```

### MCP Tools

| Tool | Purpose |
| --- | --- |
| `akashi_check` | Find precedents, conflicts, and prior rulings before deciding |
| `akashi_trace` | Record a decision with rationale, evidence, alternatives, and `bindings` |
| `akashi_assess` | Record whether a past decision was correct, partially correct, or incorrect |
| `akashi_pending_assessments` | List earlier decisions awaiting an outcome assessment |
| `akashi_query` | Search decisions by filters, session ID, or text |
| `akashi_conflicts` | List conflict groups, open pair counts, and result scope |
| `akashi_resolve` | Resolve a conflict by picking a winner or dismissing a false positive |
| `akashi_reconcile` | Replace both sides of a conflict with a new synthesis decision |
| `akashi_stats` | Organization totals, evidence coverage, conflicts, and citation counts |

---

## SDKs and Framework Integrations

| Language | Package | Install |
| --- | --- | --- |
| **Go** | [`sdk/go`](sdk/go/) | `go get github.com/ashita-ai/akashi/sdk/go/akashi` |
| **Python** | [`sdk/python`](sdk/python/) | `pip install "git+https://github.com/ashita-ai/akashi.git#subdirectory=sdk/python"` |
| **TypeScript** | [`sdk/typescript`](sdk/typescript/) | Clone repo and build (`cd sdk/typescript && npm install && npm run build`) |
| **Integrations** | [`sdk/integrations`](sdk/integrations/) | LangChain (`akashi-langchain`), CrewAI (`akashi-crewai`), Vercel AI SDK (`akashi-vercel-ai`) |

---

## Documentation

Browse the full searchable docs at **[ashita.ai/akashi](https://ashita.ai/akashi/)** or start locally in [`docs/`](docs/):

### Getting Started
- [Self-Hosting & Docker](docs/self-hosting.md) — PostgreSQL-only, full Docker Compose stack, and SQLite upgrades
- [IDE Hooks](docs/hooks.md) — Claude Code and Cursor hook setup
- [Daily Changes](docs/changes.md) — Catch up on project activity and unresolved changes
- [FAQ](docs/faq.md) — Setup, auth, integrity proofs, and architecture

### Core Concepts
- [Decisions & Trace Flow](docs/decisions.md) — Bi-temporal model, trace ingestion, and embeddings
- [Checking Decisions & Citations](docs/checking-decisions.md) — Querying by topic, setting, ticket, or file path, plus citation rules
- [Conflict Detection & Resolution](docs/conflicts.md) — Declared settings, semantic checks, LLM validation, and review workflows
- [Reviewing & Undoing Resolutions](docs/reviewed-resolutions.md) — Cascade previews and reversible batches
- [Assessments & Quality Scoring](docs/quality-scoring.md) — Direct feedback, ranking impact, and optional ingest gate
- [GDPR Erasure](docs/erasure.md) — Cryptographic tombstone erasure and legal holds

### Operations & Architecture
- [Configuration](docs/configuration.md) — Complete environment variable reference
- [Production Runbook](docs/runbook.md) — Health checks, metrics, shutdown, and troubleshooting
- [Data Lifecycle](docs/operations/data-lifecycle.md) — Retention, archival, Qdrant reconciliation, and restore drills
- [Scoring Retries](docs/scoring-retries.md) — Diagnosing and replaying incomplete conflict scoring
- [Subsystems](docs/subsystems.md) & [Diagrams](docs/diagrams.md) — Embeddings, rate limiting, outbox sync, and schema ERD
- [Releases](docs/releases.md) & [OpenAPI Spec](api/openapi.yaml) — Release verification and full REST API spec (`GET /openapi.yaml`)

### Evaluation, ADRs & Experimental
- [Detector Internals](docs/conflict-detection.md) · [Blind Labeling Study](docs/conflict-study.md) · [Conflict Quality Plan](docs/quality-plan.md)
- [Architecture Decision Records (`adrs/`)](adrs/)
- [Action Receipts (Experimental)](docs/action-receipts.md) — Multi-key Ed25519 approval, execution, and observation receipts

---

## Contributing

Contributions are welcome. Unit tests require no Docker, database, or API keys:

```bash
go build ./...
go test -race ./...     # unit tests only; container-backed tests use -tags integration
```

Read [CONTRIBUTING.md](CONTRIBUTING.md) before opening a PR—it explains the two core invariants (`org_id` scoping and `valid_to IS NULL`) and points to [AGENTS.md](AGENTS.md) for repo conventions.

## License

Apache 2.0. See [LICENSE](LICENSE).

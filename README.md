[![License](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.26-00ADD8.svg)](https://go.dev/)
[![PostgreSQL](https://img.shields.io/badge/PostgreSQL-18-336791.svg)](https://www.postgresql.org/)

**Version control for AI decisions.**

Multi-agent AI systems make decisions across sessions with no shared history—contradicting earlier work, relitigating settled choices, and leaving no audit trail. Starting with coding agents over MCP, Akashi gives every agent a shared record of what was decided, why, and whether it still applies. When an agent makes a new choice, it leaves the evidence for whoever comes next.

## How it works

Imagine a team reviewed two inventory cache lifetimes. The newer proposal
says 60 minutes. The reviewer chose 15 minutes because stock changes quickly.
An agent reading the latest proposal could ship the rejected value.

1. **Check before deciding.** Call `akashi_check` with the project and
   `cache.ttl`. If both decisions declared that setting, one concise reply
   can show the disagreement and point to the reviewed winner. While review
   is open, verify the choice before acting.
2. **Record the decision.** Call `akashi_trace` with the outcome, rationale,
   confidence and evidence. Cite the earlier decision if it informed the
   choice. Use `bindings` for settings the decision actually fixes.
3. **Check the outcome.** When you observe the result, use `akashi_assess`
   to record what held up. Feedback can affect future search rankings
   and citation advice.

A search can miss relevant history, and similar wording can flag compatible
decisions. A partial match is a lead. An empty result establishes no default.
The [quality plan](docs/quality-plan.md) explains how to test whether agents
make fewer mistakes with fewer calls and less context.

[See the same coding task with two different approved rules](https://akashi.ai/#experiment).
The agents wrote different code and cited the decisions behind it. A third
agent left the code alone while the decision was still open.

To check which key approved a particular operation, try the experimental
[action receipts demo](docs/action-receipts.md). It links a local decision
to a signed request, a time-limited approval, an execution report and a
separate observation. The demo refuses a changed set of records even
when the count stays the same. A [second example](docs/action-receipts.md#use-separate-signing-tools)
uses four signing processes and supports review without database access.

**An empty conflict queue does not prove agreement.** Akashi checks selected
pairs. With services, [failed comparisons](docs/scoring-retries.md) can
produce a `scoring_warning` even when the list is empty. Verify the rule
before relying on it.

See [Conflict Detection](docs/conflicts.md) and [Subsystems](docs/subsystems.md) for internals.

## Run Akashi

Run Akashi [self-contained](#self-contained) for a local MCP client or
[with services](#with-services) for a shared HTTP endpoint and dashboard.

<a name="try-it-in-60-seconds"></a>

### Self-contained

`akashi-local` speaks MCP over stdio and stores decisions in SQLite.
It needs no Docker, database server, Qdrant or API keys.
See [ADR-009](adrs/ADR-009-distribution-local-lite-and-cloud-mcp.md).

```bash
make build-local
./bin/akashi-local init     # registers MCP config, initializes ~/.akashi/local.db, verifies check
./bin/akashi-local doctor   # verifies binary, SQLite DB, project scope, and MCP registration
```

Pass `--dry-run`, `--client cursor`, or `--scope user` to customize `init`, or register the binary manually in Claude Code:

```bash
claude mcp add akashi -- /absolute/path/to/bin/akashi-local
```

`akashi_check` and `akashi_trace` work immediately. Akashi compares outcome
text and flags conflicting [declared settings](docs/conflicts.md#declared-settings-with-sqlite).

**Before upgrading `akashi-local`**, stop all clients and back up the database
with SQLite’s `.backup` command. On first open, the binary upgrades earlier
SQLite schemas in a transaction. It preserves decision history, review notes and
confirmed revision links. Schema version 2 separates new conflict groups by
project. Keep the backup if you need to roll back to an older binary.
If the upgrade fails, keep the original database
and check the reported error. You can try the upgrade on your backup copy
by setting `AKASHI_DB_PATH` to the copy's absolute path.

<a name="quick-start-full-stack"></a>

### With services

Run `akashi` with [PostgreSQL alone](docs/self-hosting.md#1-postgresql-only)
or start PostgreSQL, Qdrant and Ollama together with Docker Compose.

```bash
docker compose -f docker-compose.complete.yml up -d
```

This command runs all services locally. On first launch, Ollama downloads
models in the background. Text search works during the download. No external
accounts or model API keys are required.

```bash
curl http://localhost:8080/health       # verify
open http://localhost:8080              # audit dashboard
```

## When is Qdrant needed?

Both setups support text search and can flag conflicting values for the same
declared setting. The server needs **Qdrant and embeddings** to search by meaning and
find potential conflicts between similar decisions.

```mermaid
flowchart LR
    client[Agent] -->|MCP over stdio| local[Self-contained] --> sqlite[(SQLite)]
    client -->|MCP or REST over HTTP| server[With services] --> pg[(PostgreSQL)]
    server -. embeddings .-> model[Ollama or OpenAI]
    server -. vector search .-> index[(Qdrant)]
```

The dashed lines show the optional services. PostgreSQL stores the server's
decision history and requires pgvector and TimescaleDB even for text search
alone. See the [self-hosting guide](docs/self-hosting.md) and
[configuration reference](docs/configuration.md).

## MCP integration

For the [self-contained setup](#self-contained), register `akashi-local` with
your client. When running with services, use the HTTP endpoint below.
An `ApiKey` survives server restarts.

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

### Tools

| Tool | Purpose |
|------|---------|
| `akashi_check` | Find precedents and conflicts before deciding |
| `akashi_trace` | Record a decision with reasoning and confidence |
| `akashi_assess` | Record whether a past decision was correct |
| `akashi_pending_assessments` | List decisions still awaiting an assessment |
| `akashi_query` | Search decisions by filters or semantics |
| `akashi_conflicts` | List conflict groups, open pair counts and the scope of the result |
| `akashi_resolve` | Resolve a conflict, or mark it a false positive |
| `akashi_reconcile` | Resolve a conflict with a synthesis decision that retires both sides |
| `akashi_stats` | Decision trail health metrics |

## SDKs

| Language | Install |
|----------|---------|
| [Go](sdk/go/) | `go get github.com/ashita-ai/akashi/sdk/go/akashi` |
| [Python](sdk/python/) | `pip install git+https://github.com/ashita-ai/akashi.git#subdirectory=sdk/python` |
| [TypeScript](sdk/typescript/) | `npm install github:ashita-ai/akashi#path:sdk/typescript` |

## Docs

| | |
|---|---|
| [FAQ](docs/faq.md) | Setup, concepts, auth, integrity, SDKs, architecture |
| [Self-Hosting](docs/self-hosting.md) | Run Akashi with PostgreSQL and optional Qdrant and Ollama |
| [Releases](docs/releases.md) | Download CI builds, verify archives and publish stable versions |
| [Configuration](docs/configuration.md) | Every environment variable |
| [Daily Changes](docs/changes.md) | Catch up on a project, compare replacements and review unresolved changes |
| [Conflict Detection](docs/conflicts.md) | Scoring, LLM validation, resolution |
| [Detector Internals](docs/conflict-detection.md) | Operating point, judge models, evaluation, rejected alternatives |
| [Conflict Quality Plan](docs/quality-plan.md) | How to measure missed conflicts, reviewer effort and resolution quality |
| [Quality Scoring](docs/quality-scoring.md) | Completeness scores and anti-gaming |
| [GDPR Erasure](docs/erasure.md) | Tombstone erasure for right-to-be-forgotten |
| [IDE Hooks](docs/hooks.md) | Claude Code and Cursor integration |
| [Decisions](docs/decisions.md) | The decision model, trace flow, and embeddings |
| [Subsystems](docs/subsystems.md) | Embeddings, rate limiting, Qdrant pipeline |
| [Runbook](docs/runbook.md) | Health checks, monitoring, troubleshooting |
| [Data Lifecycle](docs/operations/data-lifecycle.md) | Retention, archival, reconciliation, restore drills |
| [Diagrams](docs/diagrams.md) | Write path, read path, auth flow, schema |
| [ADRs](adrs/) | Architecture decision records |
| [OpenAPI](api/openapi.yaml) | Full API spec (also at `GET /openapi.yaml`) |
| [Contributing](CONTRIBUTING.md) | Local setup, the pre-commit gate, and the invariants a PR is judged against |

## Contributing

Contributions are welcome. The fast path needs no Docker, no database, and no API keys:

```bash
go build ./...
go test -race ./...     # unit tests only; every container-backed test is behind a build tag
```

That is the whole loop for most changes, and it takes seconds. Read
[CONTRIBUTING.md](CONTRIBUTING.md) before opening a PR — it names the two invariants
(`org_id` scoping and `valid_to IS NULL`) that a reviewer will check first, and points at
[AGENTS.md](AGENTS.md), which is normative for conventions.

## License

Apache 2.0. See [LICENSE](LICENSE).

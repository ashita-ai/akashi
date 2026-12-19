# Contributing to Akashi

This guide covers local development setup, common workflows, and the architecture you'll encounter when contributing to Akashi.

[AGENTS.md](AGENTS.md) is normative for conventions and project structure. This file is the
human-facing subset; where the two disagree, AGENTS.md wins.

## Architecture invariants

Scope every tenant query by `org_id`, including joins, counts and writes. Filter
current decisions with `valid_to IS NULL`. Keep historical queries explicit
about business time and transaction time. Test tenant isolation and superseded
records when modifying a query in `internal/storage/`.

Check the [ask-first rules](AGENTS.md#start-here) before changing endpoint
permissions, MCP tool definitions, direct dependencies or access to stored data.

End every PR description with the [required blockquote](AGENTS.md#commits-and-pull-requests).

## Local dev setup

### Prerequisites

- **Go 1.26.1+** ([install](https://go.dev/dl/))
- **Docker** for integration tests and running local services with Compose
- **Atlas CLI** ([install](https://atlasgo.io/getting-started#installation)) — database migration tool
- **Python 3** — `make preflight` runs `scripts/check_doc_config_consistency.py`
- **golangci-lint v2.11.0** — `go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.11.0`
- **goimports v0.42.0** — `go install golang.org/x/tools/cmd/goimports@v0.42.0` (used by `make fmt`)
- **govulncheck v1.11.0** — `go install golang.org/x/vuln/cmd/govulncheck@v1.11.0` (used by `make ci`)
- **Node.js 22** (for the UI and TypeScript SDK)

Add `$(go env GOPATH)/bin` to your `PATH` for tools installed with `go install`
unless you set `GOBIN`. See [CI](.github/workflows/ci.yml) for the lint and
audit versions used on pull requests.

### Starting the test database

Tests use [testcontainers-go](https://golang.testcontainers.org/) to spin up ephemeral TimescaleDB instances automatically — no manual database setup required for most work.

To keep PostgreSQL and Qdrant running for manual tests, use Docker Compose.

```sh
docker compose -f docker-compose.complete.yml up -d postgres qdrant
```

This starts TimescaleDB (with pgvector) on port 5432 and Qdrant on port 6333, both bound to
loopback only. Verify before going further — the containers report healthy whether or not the
ports reached your host:

```sh
psql postgres://akashi:akashi@localhost:5432/akashi -c 'select 1'
```

If you already run Postgres or Qdrant locally, the bind fails loudly. Set `POSTGRES_PORT` or
`QDRANT_PORT` to move the published port, and adjust `DATABASE_URL` to match.

To run Akashi with services, including PostgreSQL, Qdrant and Ollama, use the following command.

```sh
docker compose -f docker-compose.complete.yml up -d
```

Ollama downloads models in the background on first launch. Follow the logs to check progress.

```sh
docker compose -f docker-compose.complete.yml logs -f ollama-init
```

### Running the server from source

For a [self-contained setup](README.md#self-contained), run `make build-local`
and start `bin/akashi-local`. To run with services, point `bin/akashi` at
PostgreSQL. The server reads a `.env` from the working directory on startup.
Keep your existing file if you have one.

```sh
cp -n .env.example .env
```

Then edit `.env` for a host run — `.env.example` is written for the container:

- `AKASHI_JWT_PRIVATE_KEY` and `AKASHI_JWT_PUBLIC_KEY` point at `/data/*.pem`, which does not
  exist on your host. **Comment both out.** When both are empty, Akashi generates an ephemeral
  Ed25519 keypair in memory — fine for development, and it means
  tokens do not survive a restart.
- `AKASHI_EMBEDDING_PROVIDER=noop` disables embedding generation. Full-text
  search and declared setting checks still work. See the
  [embedding provider note](#embedding-provider-note).

```sh
make build         # use make build-with-ui for the dashboard
./bin/akashi
# In a second terminal
curl -fsS http://localhost:8080/health | jq .
```

Configuration errors are fatal and accumulate: the server reports every invalid variable at
once, each naming its remedy, rather than starting in a degraded state.

### Running tests

```sh
# Unit tests without Docker
go test -race -count=1 ./...

# A specific package
go test -race ./internal/server/...

# Verbose output
go test -race -v ./internal/storage/...
```

### Disabling Qdrant in tests

When `QDRANT_URL` is unset (the default), Qdrant is not used. Tests that exercise search fall back to PostgreSQL text search. This is the normal local development experience.

If you set `QDRANT_URL` (e.g., `http://localhost:6333`) and Qdrant is unreachable, search tests may fail. Either start Qdrant or unset the variable.

### Running SDK tests

Each SDK lives under `sdk/` and has its own test suite:

```sh
(cd sdk/go && go test -race -count=1 ./...)
# Activate a Python virtual environment first
(cd sdk/python && python -m pip install -e '.[dev]' && python -m pytest)
(cd sdk/typescript && npm ci && npm run typecheck && npm test && npm run build)
```

After building the SDKs, exercise the framework adapters from the root.
Keep the Python virtual environment active and use Node.js 22 for these tests.
The CrewAI suite uses test doubles and needs no running crew or provider key.

```sh
python -m pip install -e "sdk/integrations/langchain[dev]"
python -m pytest -q sdk/integrations/langchain/tests
PYTHONPATH=sdk/integrations/crewai/src python -m pytest -q sdk/integrations/crewai/tests
(cd sdk/integrations/vercel-ai && npm ci && npm run typecheck && npm test && npm run build)
```

SDK integration tests that hit a live server require `AKASHI_URL` and `AKASHI_API_KEY` to be set.

## Writing a migration

```sh
make new-migration name=add_foo_index
```

That picks the next sequential number, writes the `-- NNN: description.` header, and rehashes
`atlas.sum` — the three steps most easily got wrong by hand. Write your SQL into the created
file, then:

```sh
make migrate-hash
make migrate-validate
```

Review the checksum diff and stage both the new SQL file and `migrations/atlas.sum`.

**Never edit an existing migration** — always create a new one. Applied migrations are immutable.

Two mechanisms apply migrations, and they are not the same one. The server runs a simple
forward-only runner over the embedded files at startup, tracking what it has applied in
`schema_migrations` (`internal/storage/migrate.go`); set `AKASHI_SKIP_EMBEDDED_MIGRATIONS=true`
to suppress it. Atlas owns checksum integrity, linting, and production application — `make
migrate-apply` is the operator path, not part of local development.

## Pre-commit checklist

```sh
make preflight
```

The [Makefile](Makefile) defines the preflight gate. It runs without Docker,
a database or API keys. Review and stage intended module changes if
`go mod tidy` updates `go.mod` or `go.sum`. Investigate unexpected checksum
changes before regenerating `migrations/atlas.sum`.

## Before pushing

Run [both required race suites](AGENTS.md#required-checks) from the repository
root. Docker is needed for integration tests. Test the UI, SDKs
and self-contained setup separately as needed. The Go module at the
repository root excludes `sdk/go`.

`make ci` runs preflight, govulncheck and integration-tagged Go tests.
[GitHub Actions](.github/workflows/ci.yml) also covers the `lite` build tag,
maintenance scripts, browser flows, SDKs, coverage and release candidates.

## Running UI tests

The audit dashboard has unit tests (Vitest) and end-to-end tests (Playwright).

```sh
cd ui

# Unit tests
npm ci
npm test

# Browser tests
npx playwright install --only-shell chromium   # first time only
npm run build
npm run test:e2e
```

Vitest runs component-level tests against the React SPA. Playwright tests exercise the
production bundle with mock API responses and the standalone review form.
Playwright starts Vite preview locally. Set `PLAYWRIGHT_BASE_URL` to supply an
existing test server. When adding new UI features, add at least a
Vitest unit test for any non-trivial logic.

## Running fuzz tests

Select one target per invocation. The [nightly matrix](.github/workflows/fuzz-nightly.yml)
lists the names and packages. Use a count budget to avoid a Go 1.26 deadline
race. The following target tests both orders of a conflict pair in the
self-contained setup.

```sh
go test -run='^$' -fuzz='^FuzzLiteConflictOrder$' -fuzztime=10000x ./internal/conflicts
```

Check that the named target ran. Go can exit successfully when no target
matches. Ordinary unit tests replay the checked-in seeds.

## Embedding provider note

Tests for declared settings and self-contained text comparisons run without
embeddings. Server tests that rely on semantic search or similarity-based
conflict checks need Qdrant and an embedding provider. The Compose command
above configures both. For a separate installation, follow the
[self-hosting guide](docs/self-hosting.md#2-with-qdrant-vector-search).

## Architecture reference

For deeper context on the codebase, see:

- [decisions.md](docs/decisions.md) — Decision model, trace flow, bi-temporal data, embeddings
- [conflicts.md](docs/conflicts.md) — Conflict detection pipeline, scoring, resolution
- [subsystems.md](docs/subsystems.md) — Embedding providers, rate limiting, search pipeline
- [diagrams.md](docs/diagrams.md) — Mermaid diagrams of all major data flows
- [configuration.md](docs/configuration.md) — Full environment variable reference
- [faq.md](docs/faq.md) — Concepts, auth, integrity; includes the five-level RBAC role table
- [conflict-detection.md](docs/conflict-detection.md) — The detector's measured operating point,
  how to evaluate a change, and the alternatives already tried and rejected

### Changing conflict detection

`internal/conflicts/` is held to a higher evidence bar than the rest of the repo, because it has
been retuned on intuition before and the retunings did not survive measurement. Read
[conflict-detection.md](docs/conflict-detection.md) and [ADR-017](adrs/ADR-017-conflict-detection-operating-point.md) first.

Two things to know before you start. The gold-label corpus behind the published precision numbers
is **not distributed** — `--mode=gold` will find an empty table on your machine, and the
[evaluation section of conflict-detection.md](docs/conflict-detection.md#3-evaluating-changes)
explains what evidence to bring instead. And the structural suppressors are individually
unit-testable with no database and no API key, which makes them the best entry point:
`go test ./internal/conflicts/...`.

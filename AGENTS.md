# Working on Akashi

Akashi records decisions, checks for conflicts and lets reviewers resolve them.
`CLAUDE.md` links here. Edit this file once for both clients.

## Start here

- Read the relevant tests before changing semantics, including boundary conditions,
  nil handling and errors. Understand failures before changing expectations.
  Update tests in the same commit as the behavior. Use `require.NoError` and
  `assert.*` from testify.
- Scope every tenant query by `org_id`, including joins, counts and mutations.
  Filter current decisions with `valid_to IS NULL`. History uses both business
  time (`valid_from`, `valid_to`) and system time (`transaction_time`).
- **Ask first** before changing an endpoint's RBAC requirements, adding direct
  dependencies to `go.mod`, modifying MCP tool definitions or making schema
  changes that widen access.
- Keep credentials, API keys and `.env` files out of commits. Use synthetic
  decisions in fixtures. Keep private evaluation data outside the repository.

## Use Akashi while building Akashi

Use the connected Akashi MCP with `project="akashi"` throughout development.

1. Before a significant design, review or behavior decision, call `akashi_check`.
   Read relevant precedents and open conflicts. If a specific search is empty,
   check recent project decisions before assuming there is no history.
2. Once decided, call `akashi_trace` with the outcome, rationale, confidence
   and evidence. Cite influential decisions with `precedent_ref`. Skip routine
   edits, test runs and duplicate summaries of the same choice.
3. Verify the saved decision with `akashi_query` by outcome or a follow-up
   check. Report a missing or inconsistent record. If MCP is unavailable,
   say so and continue useful work without claiming a successful trace.

Keep synthetic traces, resolution drills and erasure tests on disposable
instances. Leave real disagreements open for the authorized reviewers.

## Required checks

Run from the repository root. [Setup and tool versions](CONTRIBUTING.md#prerequisites)
are in the contributor guide.

**Before every commit** run `make preflight`. The [Makefile](Makefile) defines
the checks. No Docker or service credentials are needed. Review and stage any
intended `go.mod` and `go.sum` changes, then rerun the gate if needed.

**Before every push** run both suites. The second uses Docker via testcontainers.

```sh
go test -race -count=1 ./...
go test -race -count=1 -tags integration ./...
```

## Find the code and test the change

| Area | Where to look | Focused check |
| --- | --- | --- |
| Go server and trace ingestion | `cmd/akashi`, `internal/server`, `internal/service/decisions`, [trace flow](docs/decisions.md) | `go test ./internal/server ./internal/service/decisions` |
| Conflict detection | `internal/conflicts`, `cmd/eval-conflicts`, [evaluation guide](docs/conflict-detection.md) | `go run ./cmd/eval-conflicts --mode=lite --check-order` |
| Review and undo | [review rules](docs/reviewed-resolutions.md), `internal/storage`, `internal/journey` | `go test -race -count=1 -tags integration ./internal/journey` |
| Self-contained MCP over stdio | `cmd/akashi-local`, `internal/mcp`, `internal/storage/sqlite` | `go test -race -count=1 -tags lite ./internal/journey` |
| React dashboard | `ui/src`, `ui/e2e`, [Chromium setup](CONTRIBUTING.md#running-ui-tests) | `(cd ui && npm ci && npm test && npm run build && npm run test:e2e)` |
| Client SDKs | Separate Go, Python and TypeScript packages in `sdk/` | [SDK checks](CONTRIBUTING.md#running-sdk-tests) |
| CI and releases | [workflows](.github/workflows), [candidate verification](docs/releases.md) | `python3 -m unittest discover -s scripts` |

`make build-local` builds `bin/akashi-local` for self-contained use. To run
Akashi with services and the dashboard, use `make build-with-ui` **after**
preflight. Both `make build` and preflight overwrite `bin/akashi` without UI assets.
`make ci` covers local Go checks. See [CI](.github/workflows/ci.yml) for the
separate browser, SDK, coverage and packaging jobs.

IDE hooks are optional. Read [hook setup](docs/hooks.md) before running
`make install-hooks`. It updates user-level Claude settings and keys, and
syncs the key into an existing project `.env`.

## Work that spans layers

### Detection and review

Read [ADR-017](adrs/ADR-017-conflict-detection-operating-point.md) and the
[quality plan](docs/quality-plan.md) before tuning the detector. Compare misses
and false positives on the same pairs in both orders. The historical gold
labels are private. State which fixtures or cohort you measured.

Check access to both decisions in every affected pair. Test scope, stale
previews and concurrent edits when changing review behavior. Verify what
remains visible after [erasure](docs/erasure.md).

### HTTP endpoints

1. Implement a method on `Handlers` in `internal/server/handlers_*.go`. Use
   `OrgIDFromContext(r.Context())` and `ClaimsFromContext(r.Context()).ActorID()`
   for the tenant and caller. Use `writeJSON(w, r, statusCode, payload)`.
2. Register `METHOD /path` in `internal/server/server.go` inside `New`. Pick
   the least privileged correct wrapper from `readRole`, `writeRole`, `adminOnly`
   and `orgOwnerOnly`. Check [roles](docs/faq.md) and resource grants in
   `internal/server/authz.go`.
3. Keep queries in the relevant entity file under `internal/storage`. Test that
   another organization's resource returns 404. See
   `TestHandlersCritical_GetDecisionCrossOrgReturns404`.
4. Update `api/openapi.yaml`. `internal/server/openapi_test.go` checks route
   coverage. SDK parity is optional for a new endpoint.

### Schema, config and operations

- PostgreSQL migrations are append-only. Run `make new-migration name=add_foo`
  for the next numbered file and `-- NNN: description.` header. After writing
  SQL, run `make migrate-hash` and `make migrate-validate`. Stage the SQL and
  `migrations/atlas.sum`. Investigate unexpected checksum failures before rehashing.
- SQLite has its own schema and upgrade path. Exercise fresh and existing
  databases when changing stored data.
- Use `AKASHI_*` for new config in `internal/config`. Update the
  [reference](docs/configuration.md), [runbook](docs/runbook.md) and
  `.env.example` as applicable. Use `slog` for structured server logging.
  Return errors from `run()` so defers execute. Keep `os.Exit` in `main`.
- Architecture records live in [adrs/](adrs/). Implementation specs live in
  the sibling `internal/` repository.

## Commits and pull requests

Use `feature/*` or `fix/*` branches against `main`. Write a concise imperative
commit subject and explain why in the body. Omit `Co-Authored-By` trailers.

Every PR description must end with a blockquote about Marvel, DC, Harry Potter,
Star Wars, Star Trek or Tolkien. Write an original 5-7-5 haiku about one universe
or a two-to-four sentence argument defending one over another. Aim for a
surprising connection to the change.

# Akashi SDK Examples

Working examples demonstrating the Akashi Python, TypeScript, and Go SDKs.

## Check a proposed setting before editing

[The Python example](python/setting_guard.py) checks one integer setting
using the standard library. The host application supplies a fresh, trusted
concise result from `akashi_check(project="library", query="cache.ttl")`.
If the task only needs the declared value and its source, read them
together. This step makes no model call.

```python
from examples.python.setting_guard import read_setting

candidate = read_setting(check, project="library", parameter="cache.ttl")
if candidate is not None:
    print(candidate.value, candidate.precedent_ref)
```

A candidate is evidence for the setting, not permission to edit a file.
If an agent already proposed a change, pass the decoded JSON from the
MCP client separately from that proposal.

```python
from examples.python.setting_guard import checked_setting

proposal = {"value": 17, "precedent_ref": "8cda51c7-08ff-4977-bbaf-cd676e998a38"}
accepted = checked_setting(check, proposal, project="library", parameter="cache.ttl")
if accepted is None:
    print("Leave the setting unchanged and verify the current rule.")
else:
    print(accepted.value, accepted.precedent_ref)
```

The check requires an exact declared value and a matching citation hint.
A result marked for review, a missing hint, a declaration from another
project or a proposal with the wrong ID returns `None`. Even an equivalent
alias or a different unit requires review. The example makes no further
requests and performs no edits. Apply normal permission, scope and freshness
checks before acting. If an edit actually uses the decision, include
`accepted.precedent_ref` in the next trace.

Run `python3 -m unittest discover -s scripts -p test_setting_guard.py` from
the repository root to replay synthetic checks without starting a server.

## Prerequisites

1. Start the local stack:

```sh
docker compose -f docker-compose.complete.yml up -d
```

2. Wait for the server to be ready:

```sh
curl http://localhost:8080/health
```

3. For conflict detection, wait for Ollama model downloads to finish (10-20 min on first launch):

```sh
docker compose -f docker-compose.complete.yml logs -f ollama-init
```

## Environment variables

| Variable | Default | Description |
|---|---|---|
| `AKASHI_URL` | `http://localhost:8080` | Server base URL |
| `AKASHI_ADMIN_API_KEY` | `admin` | Admin API key (matches docker-compose.complete.yml) |

## Examples

| File | Language | What it demonstrates | Requires full stack? |
|---|---|---|---|
| `python/handoff/write_demo.py` | Python + Go | Offline SQLite handoff demo — host verifies approved setting & citation before writing | No (local SQLite only) |
| `receipts/` | Go | Experimental multi-key Ed25519 action receipts walkthrough | No (local SQLite only) |
| `python/quickstart.py` | Python | Check, trace, query, recent | No (Postgres only) |
| `typescript/quickstart.ts` | TypeScript | Check, trace, query, recent | No (Postgres only) |
| `go/quickstart/main.go` | Go | Check, trace, query, recent | No (Postgres only) |
| `python/middleware.py` | Python | `AkashiSyncMiddleware.wrap()` — automatic check/trace | No (Postgres only) |
| `typescript/middleware.ts` | TypeScript | `withAkashi()` — automatic check/trace | No (Postgres only) |
| `python/multi_agent_conflicts.py` | Python | Two agents, conflicting decisions, conflict detection | Yes (Qdrant + Ollama) |
| `langchain/main.py` | Python | LangChain `AkashiCallbackHandler` — automatic check/trace | No (Postgres only) + `OPENAI_API_KEY` (live mode) |
| `crewai/sdk_example.py` | Python | CrewAI `AkashiCrew` integration (pre-scripted by default, or live with `OPENAI_API_KEY`) | No (Postgres only) |
| `vercel-ai/main.ts` | TypeScript | Vercel AI SDK middleware — automatic check/trace | No (Postgres only) + `OPENAI_API_KEY` |

## Setup by language

### Python

```sh
pip install -e sdk/python       # from repo root
python examples/python/quickstart.py
```

### TypeScript

```sh
cd examples/typescript
npm install
npm run quickstart              # or: npm run middleware
```

### Go

```sh
cd examples/go
go mod tidy
go run ./quickstart
```

### LangChain

```sh
pip install -e sdk/python
pip install -e sdk/integrations/langchain
python examples/langchain/main.py                          # pre-scripted
OPENAI_API_KEY=... python examples/langchain/main.py --live # real LLM
```

### CrewAI

```sh
pip install -e sdk/python
pip install -e sdk/integrations/crewai
OPENAI_API_KEY=... python examples/crewai/sdk_example.py
```

### Vercel AI SDK

```sh
cd examples/vercel-ai
npm install
OPENAI_API_KEY=... npm start
```

## Framework integrations

For LangChain and Vercel AI SDK integrations, see `sdk/integrations/`.
The `examples/langchain/` directory demonstrates `AkashiCallbackHandler` end-to-end.
The existing `examples/crewai/demo.py` demonstrates a conflict detection scenario with live LLM agents.

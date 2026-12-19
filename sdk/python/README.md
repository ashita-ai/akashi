# Akashi Python SDK

Python client for the [Akashi](../../README.md) decision audit API -- version control for AI decisions. Provides both async and sync clients, with middleware for the check-before/record-after pattern.

**Requirements:** Python 3.10+, httpx, pydantic v2

## Install

```bash
pip install "git+https://github.com/ashita-ai/akashi.git#subdirectory=sdk/python"
# or from a local checkout:
pip install -e sdk/python
```

> **API surface:** The quick start below covers the core workflow (`check`, `trace`, `query`, `search`, `recent`). Both `AkashiClient` and `AkashiSyncClient` expose 75+ methods covering assessments, conflicts, agents, grants, runs, integrity verification, retention, and SSE subscriptions — see [`src/akashi/client.py`](src/akashi/client.py) for the full list.

## Quick start

### Async client

```python
import asyncio
from akashi import AkashiClient, TraceBinding, TraceRequest

async def main():
    client = AkashiClient(
        base_url="http://localhost:8080",
        agent_id="my-agent",
        api_key="my-api-key",
    )

    # Check for precedents before deciding.
    check = await client.check("model_selection")
    if check.has_precedent:
        print(f"Found {len(check.decisions)} prior decisions")

    # Record a decision.
    resp = await client.trace(TraceRequest(
        decision_type="model_selection",
        outcome="chose gpt-4o for summarization",
        confidence=0.85,
        reasoning="Best quality-to-cost ratio",
        bindings=[TraceBinding(parameter="summary.model", value="gpt-4o")],
    ))
    print(f"Recorded decision {resp.decision_id}")

asyncio.run(main())
```

### Sync client

```python
from akashi import AkashiSyncClient, TraceRequest

client = AkashiSyncClient(
    base_url="http://localhost:8080",
    agent_id="my-agent",
    api_key="my-api-key",
)

check = client.check("model_selection")
resp = client.trace(TraceRequest(
    decision_type="model_selection",
    outcome="chose gpt-4o",
    confidence=0.9,
))
```

## API

Both `AkashiClient` (async) and `AkashiSyncClient` (sync) expose the same methods:

| Method | Description |
|--------|-------------|
| `check(decision_type, query?, agent_id?, project?, limit?, format?)` | Look up precedents before deciding |
| `trace(request: TraceRequest)` | Record a decision |
| `query(filters?, limit?, offset?, order_by?, order_dir?)` | Structured query with pagination |
| `search(query, limit?)` | Semantic similarity search |
| `recent(limit?, agent_id?, decision_type?)` | Get recent decisions |

### Reading server feedback

Both clients return a `ConciseCheckResponse` for `format="concise"`.
A short check can contain excerpts. Request the full records to verify
exceptions before applying a rule.

```python
page = client.check("policy", "archive.workers", project="library", format="concise")
print(page.summary)
for item in page.decisions:
    print(item.id, item.outcome, item.context_note)
```

Treat `precedent_ref_hint` as optional. A missing hint is normal for
partial matches and recent activity. A hint never substitutes for review.

Before citing a decision from a full `check()`, inspect `scoring_warning` for
unfinished comparisons and `decision.assessment_unavailable` for failed
feedback lookups. A `winner_warning` on a prior resolution means the historical
ruling needs verification. A suggested replacement remains unconfirmed.
Compare its `superseding_outcome` and `superseded_outcome` before acting.

A successful `trace()` can still return `warnings` or mark `embedding_skipped`.
On older servers, if `confidence_adjusted` is true, inspect `original_confidence`,
`stored_confidence` and `confidence_reasons`. These fields describe the
recorded decision. A warning alone does not require another write.

## Middleware

The middleware enforces the check-before/record-after pattern automatically. Your decision function receives precedents and returns a result that implements the `Traceable` protocol (i.e., has a `to_trace()` method).

```python
from dataclasses import dataclass
from akashi import AkashiClient, AkashiMiddleware, CheckResponse, TraceRequest

@dataclass
class ModelChoice:
    model: str
    confidence: float

    def to_trace(self) -> TraceRequest:
        return TraceRequest(
            decision_type="model_selection",
            outcome=f"chose {self.model}",
            confidence=self.confidence,
        )

async def choose_model(precedents: CheckResponse, **kwargs) -> ModelChoice:
    # Only reuse a precedent when there are no open conflicts or scoring warnings.
    if precedents.has_precedent and not precedents.conflicts and not precedents.scoring_warning:
        top = precedents.decisions[0]
        if not top.assessment_unavailable:
            return ModelChoice(model=top.outcome.removeprefix("chose "), confidence=top.confidence)
    return ModelChoice(model="gpt-4o", confidence=0.85)

client = AkashiClient(base_url="...", agent_id="...", api_key="...")
middleware = AkashiMiddleware(client)
result = await middleware.wrap("model_selection", choose_model)
```

A synchronous variant `AkashiSyncMiddleware` works identically with `AkashiSyncClient`.

## Error handling

All errors inherit from `AkashiError`:

```python
from akashi import (
    AkashiError,
    AuthenticationError,   # 401
    AuthorizationError,    # 403
    NotFoundError,         # 404
    ValidationError,       # 400
    ConflictError,         # 409
    ServerError,           # 5xx
    TokenExpiredError,     # token refresh failed
)
```

## Types

All request and response types are Pydantic v2 models. Import them from `akashi`:

```python
from akashi import (
    Decision, Alternative, Evidence, DecisionConflict,
    TraceRequest, TraceAlternative, TraceBinding, TraceEvidence,
    TraceResponse, CheckResponse, QueryResponse,
    SearchResult, SearchResponse, QueryFilters,
)
```

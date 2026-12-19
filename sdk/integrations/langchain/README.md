# akashi-langchain

LangChain callback handler that traces agent decisions to [Akashi](../../../README.md) -- version control for AI decisions.

Check each tool selection reported by the agent and trace tool results and final answers. Pass `on_check` to use the response in the host application.

**Requirements:** Python 3.10+, `langchain-core>=0.3,<1`, `akashi>=0.1.0`

## Install

```bash
pip install "git+https://github.com/ashita-ai/akashi.git#subdirectory=sdk/python" \
            "git+https://github.com/ashita-ai/akashi.git#subdirectory=sdk/integrations/langchain"
# or from a local checkout:
pip install -e sdk/python -e sdk/integrations/langchain
```

## Quick start

### Synchronous agent

```python
from akashi import AkashiSyncClient
from akashi_langchain import AkashiCallbackHandler

client = AkashiSyncClient(
    base_url="http://localhost:8080",
    agent_id="my-agent",
    api_key="my-api-key",
)

handler = AkashiCallbackHandler(client, decision_type="research_agent")

# Pass the handler in the LangChain config — no other changes needed.
result = agent.invoke(
    {"input": "What is the capital of France?"},
    config={"callbacks": [handler]},
)
```

### Async agent

```python
from akashi import AkashiClient
from akashi_langchain import AsyncAkashiCallbackHandler

client = AkashiClient(
    base_url="http://localhost:8080",
    agent_id="my-agent",
    api_key="my-api-key",
)

handler = AsyncAkashiCallbackHandler(client, decision_type="research_agent")

result = await chain.ainvoke(
    {"input": "Summarize the latest AI news"},
    config={"callbacks": [handler]},
)
```

## Flag a result for review

Each successful check passes the original `CheckResponse` to `on_check` once, even when there are no matches. No additional request is made. This example keeps review reasons local to one run.

```python
from akashi import CheckResponse

def run_with_review(agent, client, prompt):
    reasons = set()

    def observe(check: CheckResponse) -> None:
        if check.conflicts:
            reasons.add("conflicting decisions")
        if check.conflicts_unavailable:
            reasons.add("conflict history unavailable")

    handler = AkashiCallbackHandler(client, on_check=observe)
    result = agent.invoke({"input": prompt}, config={"callbacks": [handler]})
    return result, reasons
```

The agent has already chosen a tool when `on_agent_action` fires. The handler ignores the observer's return value, leaves the prompt and tool input unchanged, and never cites a decision automatically. Treat decision text as untrusted data. To inform tool selection, call `client.check()` directly in the planning stage.

Failed and disabled checks skip the observer. An empty set of reasons does not establish that a check ran.

## How it works

The handler maps three LangChain lifecycle events to Akashi calls:

| LangChain event | Akashi call | What it records |
|-----------------|-------------|-----------------|
| `on_agent_action` | `check()` | Looks up precedents for the selected tool and input |
| `on_tool_end` | `trace()` | Records the tool used, its output, and the agent's reasoning |
| `on_agent_finish` | `trace()` | Records the final answer and the agent's log |

Each `check()` query is `tool=<name> input=<input[:200]>`, giving the Akashi server enough context to find relevant prior decisions.

The `trace()` call for tool use sets `metadata={"tool": <name>, "tool_input": <input[:200]>}` so you can filter decisions by tool in the Akashi UI.

When parallel tools share a parent run, the handler uses the tool name and full input at `on_tool_start` to bind each action to its child run ID. Results can arrive in any order. Identical pending calls are ambiguous and skip tracing. Without a start callback, only a single pending action can be matched. Failures and completed runs release pending inputs.

## API

### `AkashiCallbackHandler(client, **options)`

Synchronous handler. Pair with `AkashiSyncClient`.

| Parameter | Type | Default | Description |
|-----------|------|---------|-------------|
| `client` | `AkashiSyncClient` | required | Configured Akashi client |
| `decision_type` | `str` | `"agent_decision"` | Label applied to every trace and check |
| `confidence` | `float` | `0.7` | Default confidence score for traces (0–1) |
| `check_before_action` | `bool` | `True` | Call `check()` on each `on_agent_action` event |
| `on_check` | `Callable[[CheckResponse], None]` | `None` | Receive each successful check response inline |
| `trace_tool_use` | `bool` | `True` | Trace each unambiguously matched tool result |
| `trace_final_answer` | `bool` | `True` | Call `trace()` on each `on_agent_finish` event |

### `AsyncAkashiCallbackHandler(client, **options)`

Use `AkashiClient` with `chain.ainvoke(...)` or `agent.ainvoke(...)`. This handler accepts the same options and awaits all SDK calls. Its `on_check` can also return an awaitable, including from an `async def` function. The handler awaits it before returning.

## Configuring per-invocation

Create multiple handlers with different `decision_type` labels to distinguish agents running in the same process:

```python
planner_handler = AkashiCallbackHandler(client, decision_type="planner_agent")
executor_handler = AkashiCallbackHandler(client, decision_type="executor_agent")

planner_result = planner.invoke({"input": "..."}, config={"callbacks": [planner_handler]})
executor_result = executor.invoke({"input": "..."}, config={"callbacks": [executor_handler]})
```

## Selective tracing

Disable specific hooks to reduce trace volume:

```python
# Only trace final answers, skip per-tool traces.
handler = AkashiCallbackHandler(
    client,
    check_before_action=False,
    trace_tool_use=False,
    trace_final_answer=True,
)

# Only check before tool use; never trace.
handler = AkashiCallbackHandler(
    client,
    check_before_action=True,
    trace_tool_use=False,
    trace_final_answer=False,
)
```

## Error handling

The handler waits for SDK calls and `on_check`, so network delays, retries and observer work can add latency. Keep the observer short and configure the client's `timeout` and `max_retries` for the run. The handler logs SDK and observer failures at `DEBUG` without exception details and continues execution.

```python
import logging
logging.getLogger("akashi_langchain").setLevel(logging.DEBUG)
# DEBUG output: "akashi check failed (non-fatal)"
```

## Truncation

Long values are truncated before being sent to Akashi to prevent oversized payloads:

| Field | Limit |
|-------|-------|
| `outcome` (tool output, final answer) | 500 characters |
| `reasoning` (agent log) | 500 characters |
| Check query (tool input) | 200 characters |

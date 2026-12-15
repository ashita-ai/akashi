# Akashi Framework Integrations

Drop-in integrations that wire [Akashi](../../README.md) decision tracing into popular AI frameworks. Each package is a thin adapter — it maps the framework's native lifecycle events to Akashi `check()` and `trace()` calls, with zero changes to your existing agent code.

## Packages

| Package | Framework | Language | Description |
|---------|-----------|----------|-------------|
| [`akashi-langchain`](langchain/) | LangChain | Python | Callback handler for agent tool use and final answers |
| [`akashi-crewai`](crewai/) | CrewAI | Python | Task and step hooks for multi-agent crews |
| [`akashi-vercel-ai`](vercel-ai/) | Vercel AI SDK | TypeScript | Middleware for `generateText` and `streamText` |

## Design

The adapters call `check()` at framework lifecycle events and `trace()`
after work completes. The timing matters. LangChain has already selected
a tool when its action callback runs. A CrewAI step can arrive after tool
execution. Neither callback automatically changes the prompt or cites a
decision. For a mandatory check, call the client directly before starting
work and decide whether to proceed.

LangChain and CrewAI accept an optional `on_check` observer for successful
checks. The host can surface a dispute or attach evidence to its own
review queue without another network request. A missing observation
does not establish that a check passed.

Akashi calls run inline or are awaited. A slow check can delay the
framework. The adapters catch SDK errors so the primary task can continue.
Treat tool inputs, prompts and outputs as potentially sensitive. Only
enable tracing for information appropriate for the decision history.

## Common setup

All integrations use the same Akashi client credentials:

```python
# Python
from akashi import AkashiSyncClient

client = AkashiSyncClient(
    base_url="http://localhost:8080",   # or your Akashi server URL
    agent_id="my-agent",
    api_key="your-api-key",
)
```

```typescript
// TypeScript
import { AkashiClient } from "akashi";

const client = new AkashiClient({
  baseUrl: "http://localhost:8080",
  agentId: "my-agent",
  apiKey: process.env.AKASHI_API_KEY!,
});
```

See the individual package READMEs for framework-specific setup and options.

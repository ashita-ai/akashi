# akashi-vercel-ai

Record selected model calls in [Akashi](../../../README.md) with
[Vercel AI SDK middleware](https://ai-sdk.dev/docs/ai-sdk-core/middleware).
Wrap a model where its output represents a decision worth recording. A
multi-step agent can make several provider calls per user request.

The default pre-generation check sends the last user message to Akashi.
Its result stays out of the prompt. The middleware does not pick a
precedent or attach a citation. To use a prior decision in generation,
call `client.check()` in the application and verify that the decision
applies. Disable the middleware check to avoid a duplicate request.

To show the host a warning from a successful check, supply an optional
observer. It runs before generation and can add latency. A failed observer
does not stop generation. If a dispute must block a write, enforce that
rule in the host before invoking the model.

```ts
const middleware = createAkashiMiddleware(client, {
  onCheck(result) {
    if (result.scoring_warning || result.conflicts_unavailable) {
      console.warn("Review history is incomplete.");
    }
  },
});
```

## Install

From a checkout of the repository:

```bash
cd sdk/typescript && npm install && npm run build
cd ../integrations/vercel-ai && npm install && npm run build
```

Then add local `"akashi": "file:..."` and `"akashi-vercel-ai": "file:..."` entries alongside `ai` and your model provider (for example `@ai-sdk/openai`) in your project's `package.json`.

The adapter accepts `ai>=4` and `akashi>=0.1.0`. Use a provider package
compatible with the installed AI SDK. AI SDK 7 and the development tests
require Node.js 22 or newer. The adapter itself supports Node.js 18 or
newer with a compatible older SDK.

## Quick start

```typescript
import { generateText, streamText, wrapLanguageModel } from "ai";
import { openai } from "@ai-sdk/openai";
import { AkashiClient } from "akashi";
import { createAkashiMiddleware } from "akashi-vercel-ai";

const client = new AkashiClient({
  baseUrl: "https://your-akashi.example.com",
  agentId: "policy-agent",
  apiKey: process.env.AKASHI_API_KEY!,
});

const model = wrapLanguageModel({
  model: openai("gpt-4o"),
  middleware: createAkashiMiddleware(client, {
    decisionType: "retention",
    onError: (_error, operation) => console.error("Akashi failed", operation),
  }),
});

const { text } = await generateText({
  model,
  prompt: "Choose the retention period for draft invoices.",
});

const result = streamText({
  model,
  prompt: "Choose the retention period for cancelled invoices.",
});
for await (const chunk of result.textStream) {
  process.stdout.write(chunk);
}
```

## Timing and errors

The check finishes before the provider starts. For ordinary generation,
the trace finishes before the caller receives the result. Streaming
forwards each part unchanged and waits for the trace during the final
stream flush. Both calls can add latency, including client retries.
Configure `timeoutMs` and `maxRetries` on the Akashi client to fit the
application's latency budget.

An Akashi failure logs a warning through `console.warn` and invokes the
optional `onError(error, operation)` callback. The model call continues
after a failed check. A failed trace leaves the provider's response
intact. The adapter ignores errors thrown or rejected by the callback.
Provider errors still propagate to the application.

## Data sent to Akashi

- **Check.** Up to 200 characters from the last user message, or a query
  without text when the message has no text.
- **Generation.** Up to 500 characters from the text parts in order, or
  the legacy `text` field. For a tool-only response, the trace records
  names such as `tool:lookup` and omits arguments. No trace is written
  for a result with neither text nor tool calls.
- **Stream.** Up to 500 characters from `text-delta` parts, using `delta`
  or the legacy `textDelta` field. The middleware skips empty streams,
  cancellations, errors and explicit interruptions.

Limits use JavaScript string length. Text can contain sensitive data.
Use separate model wrappers or disable tracing where inputs or outputs
must stay private.

## Options

`createAkashiMiddleware(client, options?)` accepts the following settings.

| Option | Default | Behavior |
| --- | --- | --- |
| `decisionType` | `"llm_call"` | Label for each check and trace |
| `confidence` | `0.7` | Confidence from 0 to 1 for recorded decisions |
| `checkBeforeGenerate` | `true` | Await a check before each provider call |
| `traceGenerations` | `true` | Trace non-streaming generations |
| `traceStreams` | `true` | Trace text during stream flush |
| `onCheck` | Unset | Observe each successful check before the provider call |
| `onError` | Unset | Receive the error and operation (`"check"` or `"trace"`) |

## Local verification

Build the sibling TypeScript SDK first so the local `akashi` dependency
has declarations. Then run the following from this directory.

```bash
npm ci
npm run typecheck
npm test
npm run build
```

Tests exercise AI SDK 7 with its mock provider and keep fixtures for the
[AI SDK 4 middleware](https://v4.ai-sdk.dev/docs/ai-sdk-core/middleware).
The suite also checks that the middleware exposes the literal `"v3"` tag
required by AI SDK 6. The adapter sets it automatically. No service or
API key is needed.

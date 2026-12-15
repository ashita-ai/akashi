import { describe, it, expect, vi, beforeEach } from "vitest";
import { createAkashiMiddleware, type AkashiMiddlewareOptions } from "../src/middleware.js";
import { makeClient } from "./client.js";

// AI SDK 4 provider-shaped fixtures remain independent of the installed
// modern SDK. The modern wrapper itself runs in sdk.test.ts.
type Prompt = Array<{ role: string; content: unknown }>;
type LegacyGeneration = {
  text?: string;
  toolCalls?: Array<{ toolCallType: "function"; toolCallId: string; toolName: string; args: unknown }>;
};
type LegacyPart =
  | { type: "text-delta"; textDelta: string }
  | { type: "finish"; finishReason: string; usage: { promptTokens: number; completionTokens: number } };

it("provides the literal middleware version required by AI SDK 6", () => {
  const version: "v3" = createAkashiMiddleware(makeClient()).specificationVersion;
  expect(version).toBe("v3");
});

function makeTextPrompt(text: string): Prompt {
  return [{ role: "user", content: [{ type: "text", text }] }];
}

function makeStringPrompt(text: string): Prompt {
  // Some messages pass content as a plain string (system messages).
  return [{ role: "user", content: text }];
}

function makeSystemPrompt(text: string): Prompt {
  return [{ role: "system", content: text }];
}

function makeMultiTurnPrompt(userText: string): Prompt {
  return [
    { role: "user", content: [{ type: "text", text: "first message" }] },
    { role: "assistant", content: [{ type: "text", text: "response" }] },
    { role: "user", content: [{ type: "text", text: userText }] },
  ];
}

function generateResult(overrides: Partial<LegacyGeneration> = {}) {
  return {
    text: "the answer",
    toolCalls: [],
    finishReason: "stop",
    usage: { promptTokens: 10, completionTokens: 5 },
    rawCall: { rawPrompt: "", rawSettings: {} },
    rawResponse: undefined,
    warnings: undefined,
    request: undefined,
    response: undefined,
    logprobs: undefined,
    providerMetadata: undefined,
    ...overrides,
  };
}

function streamResult(parts: LegacyPart[]) {
  return {
    stream: new ReadableStream<LegacyPart>({
      start(controller) {
        for (const p of parts) controller.enqueue(p);
        controller.close();
      },
    }),
    rawCall: { rawPrompt: "", rawSettings: {} },
    rawResponse: undefined,
    warnings: undefined,
    request: undefined,
  };
}

async function drain(stream: ReadableStream<LegacyPart>): Promise<LegacyPart[]> {
  const reader = stream.getReader();
  const out: LegacyPart[] = [];
  while (true) {
    const { done, value } = await reader.read();
    if (done) break;
    out.push(value);
  }
  return out;
}

function callParams(prompt: Prompt) {
  return { prompt };
}

// Convenience: run wrapGenerate with a simple text prompt.
async function runGenerate(
  client: ReturnType<typeof makeClient>,
  text: string,
  resultOverrides: Partial<LegacyGeneration> = {},
  options: AkashiMiddlewareOptions = {},
) {
  const mw = createAkashiMiddleware(client, options);
  return mw.wrapGenerate({
    doGenerate: async () => generateResult(resultOverrides),
    params: callParams(makeTextPrompt(text)),
  });
}

// ---------------------------------------------------------------------------
// wrapGenerate — check() behaviour
// ---------------------------------------------------------------------------

describe("check observer", () => {
  it("shows review warnings once per check without changing the prompt or citing a match", async () => {
    const client = makeClient();
    const reply = { has_precedent: false, decisions: [], scoring_warning: "Incomplete" };
    client.check.mockResolvedValue(reply);
    const observed: string[] = [];
    const mw = createAkashiMiddleware(client, {
      onCheck: async (result) => {
        await Promise.resolve();
        if (result.scoring_warning) observed.push(result.scoring_warning);
      },
    });
    const params = callParams(makeTextPrompt("question"));
    await mw.wrapGenerate({
      params,
      doGenerate: async () => {
        expect(observed).toEqual(["Incomplete"]);
        return generateResult();
      },
    });
    const res = await mw.wrapStream({
      params,
      doStream: async () => {
        expect(observed).toEqual(["Incomplete", "Incomplete"]);
        return streamResult([]);
      },
    });
    await drain(res.stream);
    expect(client.check).toHaveBeenCalledTimes(2);
    expect(params.prompt).toEqual(makeTextPrompt("question"));
    expect(client.trace.mock.calls[0]?.[0]).not.toHaveProperty("precedentRef");
  });

  it("keeps the primary call independent of a missing or failed observer", async () => {
    const client = makeClient();
    const onCheck = vi.fn().mockRejectedValue(new Error("private"));
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    try {
      expect((await runGenerate(client, "q", {}, { onCheck })).text).toBe("the answer");
      expect(warn).toHaveBeenCalledWith("[akashi] onCheck failed");
      client.check.mockRejectedValueOnce(new Error("private"));
      await runGenerate(client, "q", {}, { onCheck });
      await runGenerate(client, "q", {}, { onCheck, checkBeforeGenerate: false });
      expect(onCheck).toHaveBeenCalledOnce();
      expect(JSON.stringify(warn.mock.calls)).not.toContain("private");
    } finally {
      warn.mockRestore();
    }
  });
});

describe("wrapGenerate — check", () => {
  it("waits for the check and preserves the original prompt", async () => {
    const client = makeClient();
    const prompt = makeTextPrompt("query");
    let release!: () => void;
    const pending = new Promise<void>((resolve) => { release = resolve; });
    client.check.mockImplementationOnce(async () => {
      await pending;
      return { has_precedent: false, decisions: [] };
    });

    const doGenerate = vi.fn(async () => generateResult());
    const response = createAkashiMiddleware(client).wrapGenerate({
      params: { prompt },
      doGenerate,
    });
    expect(client.check).toHaveBeenCalledOnce();
    expect(doGenerate).not.toHaveBeenCalled();
    release();
    await response;
    expect(doGenerate).toHaveBeenCalledOnce();
    expect(prompt).toEqual(makeTextPrompt("query"));
    expect(client.trace.mock.calls[0]?.[0]).not.toHaveProperty("precedentRef");
  });

  it("does not swallow provider failures or record a failed generation", async () => {
    const client = makeClient();
    const error = new Error("generation failed");
    const response = createAkashiMiddleware(client).wrapGenerate({
      params: { prompt: [] },
      doGenerate: async () => { throw error; },
    });
    await expect(response).rejects.toBe(error);
    expect(client.trace).not.toHaveBeenCalled();
  });

  it("calls check once per generation", async () => {
    const client = makeClient();
    await runGenerate(client, "question");
    expect(client.check).toHaveBeenCalledOnce();
  });

  it("passes decision_type to check", async () => {
    const client = makeClient();
    const mw = createAkashiMiddleware(client, { decisionType: "my_llm_call" });
    await mw.wrapGenerate({
      doGenerate: async () => generateResult(),
      params: callParams(makeTextPrompt("q")),
    });
    const [dt] = client.check.mock.calls[0]!;
    expect(dt).toBe("my_llm_call");
  });

  it("extracts last user message text as query", async () => {
    const client = makeClient();
    await runGenerate(client, "What is the weather?");
    const [, query] = client.check.mock.calls[0]!;
    expect(query).toContain("weather");
  });

  it("extracts last user message from multi-turn prompt", async () => {
    const client = makeClient();
    const mw = createAkashiMiddleware(client);
    await mw.wrapGenerate({
      doGenerate: async () => generateResult(),
      params: callParams(makeMultiTurnPrompt("final question")),
    });
    const [, query] = client.check.mock.calls[0]!;
    expect(query).toContain("final question");
    expect(query).not.toContain("first message");
  });

  it("uses undefined query when prompt has no user message", async () => {
    const client = makeClient();
    const mw = createAkashiMiddleware(client);
    await mw.wrapGenerate({
      doGenerate: async () => generateResult(),
      params: callParams(makeSystemPrompt("be helpful")),
    });
    const [, query] = client.check.mock.calls[0]!;
    expect(query).toBeUndefined();
  });

  it("uses undefined query when prompt is empty", async () => {
    const client = makeClient();
    const mw = createAkashiMiddleware(client);
    await mw.wrapGenerate({
      doGenerate: async () => generateResult(),
      params: callParams([]),
    });
    const [, query] = client.check.mock.calls[0]!;
    expect(query).toBeUndefined();
  });

  it("truncates check query to 200 chars", async () => {
    const client = makeClient();
    await runGenerate(client, "x".repeat(500));
    const [, query] = client.check.mock.calls[0]!;
    expect(query!.length).toBeLessThanOrEqual(200);
  });

  it("skips check when checkBeforeGenerate is false", async () => {
    const client = makeClient();
    await runGenerate(client, "q", {}, { checkBeforeGenerate: false });
    expect(client.check).not.toHaveBeenCalled();
  });

  it("check failure does not interrupt doGenerate", async () => {
    const client = makeClient();
    client.check.mockRejectedValue(new Error("check down"));
    const result = await runGenerate(client, "q", { text: "safe answer" });
    expect(result.text).toBe("safe answer");
  });
});

// ---------------------------------------------------------------------------
// wrapGenerate — trace() behaviour
// ---------------------------------------------------------------------------

describe("wrapGenerate — trace", () => {
  it("calls trace once per generation", async () => {
    const client = makeClient();
    await runGenerate(client, "q");
    expect(client.trace).toHaveBeenCalledOnce();
  });

  it("traces generated text as outcome", async () => {
    const client = makeClient();
    await runGenerate(client, "q", { text: "Paris" });
    const req = client.trace.mock.calls[0]![0];
    expect(req.outcome).toBe("Paris");
  });

  it("traces decision_type from options", async () => {
    const client = makeClient();
    await runGenerate(client, "q", {}, { decisionType: "test_dt" });
    expect(client.trace.mock.calls[0]![0].decisionType).toBe("test_dt");
  });

  it("default decision_type is llm_call", async () => {
    const client = makeClient();
    await runGenerate(client, "q");
    expect(client.trace.mock.calls[0]![0].decisionType).toBe("llm_call");
  });

  it("traces confidence from options", async () => {
    const client = makeClient();
    await runGenerate(client, "q", {}, { confidence: 0.9 });
    expect(client.trace.mock.calls[0]![0].confidence).toBe(0.9);
  });

  it("default confidence is 0.7", async () => {
    const client = makeClient();
    await runGenerate(client, "q");
    expect(client.trace.mock.calls[0]![0].confidence).toBe(0.7);
  });

  it("truncates outcome to 500 chars", async () => {
    const client = makeClient();
    await runGenerate(client, "q", { text: "z".repeat(1000) });
    expect(client.trace.mock.calls[0]![0].outcome.length).toBe(500);
  });

  it("does not truncate outcome under 500 chars", async () => {
    const client = makeClient();
    await runGenerate(client, "q", { text: "short answer" });
    expect(client.trace.mock.calls[0]![0].outcome).toBe("short answer");
  });

  it("traces tool call names when text is absent", async () => {
    const client = makeClient();
    const mw = createAkashiMiddleware(client);
    await mw.wrapGenerate({
      doGenerate: async () => generateResult({
        text: undefined,
        toolCalls: [
          { toolCallType: "function" as const, toolCallId: "1", toolName: "search", args: { q: "hi" } },
          { toolCallType: "function" as const, toolCallId: "2", toolName: "calc", args: {} },
        ],
      }),
      params: callParams([]),
    });
    const outcome = client.trace.mock.calls[0]![0].outcome;
    expect(outcome).toBe("tool:search, tool:calc");
  });

  it("skips trace when traceGenerations is false", async () => {
    const client = makeClient();
    await runGenerate(client, "q", {}, { traceGenerations: false });
    expect(client.trace).not.toHaveBeenCalled();
  });

  it("trace failure does not interrupt generation", async () => {
    const client = makeClient();
    client.trace.mockRejectedValue(new Error("trace down"));
    const result = await runGenerate(client, "q", { text: "still works" });
    expect(result.text).toBe("still works");
  });

  it("returns the exact doGenerate result", async () => {
    const client = makeClient();
    const expected = generateResult({ text: "exact" });
    const mw = createAkashiMiddleware(client);
    const result = await mw.wrapGenerate({
      doGenerate: async () => expected,
      params: callParams([]),
    });
    expect(result).toBe(expected);
  });
});

// ---------------------------------------------------------------------------
// wrapStream — passthrough
// ---------------------------------------------------------------------------

describe("wrapStream — passthrough", () => {
  it("does not record a cancelled stream as a completed answer", async () => {
    const client = makeClient();
    const { stream } = await createAkashiMiddleware(client).wrapStream({
      params: { prompt: [] },
      doStream: async () => streamResult([
        { type: "text-delta", textDelta: "partial" },
        { type: "text-delta", textDelta: "answer" },
      ]),
    });
    const reader = stream.getReader();
    expect((await reader.read()).value).toMatchObject({ textDelta: "partial" });
    await reader.cancel();
    expect(client.trace).not.toHaveBeenCalled();
  });

  it("emits all stream parts unchanged", async () => {
    const client = makeClient();
    const parts: LegacyPart[] = [
      { type: "text-delta", textDelta: "Hello" },
      { type: "text-delta", textDelta: " world" },
      { type: "finish", finishReason: "stop", usage: { promptTokens: 5, completionTokens: 3 } },
    ];
    const mw = createAkashiMiddleware(client);
    const { stream } = await mw.wrapStream({
      doStream: async () => streamResult(parts),
      params: callParams([]),
    });
    const emitted = await drain(stream);
    expect(emitted).toEqual(parts);
  });

  it("preserves all properties of the stream result besides stream", async () => {
    const client = makeClient();
    const original = streamResult([]);
    const mw = createAkashiMiddleware(client);
    const result = await mw.wrapStream({
      doStream: async () => original,
      params: callParams([]),
    });
    // rawCall should be preserved.
    expect(result.rawCall).toBe(original.rawCall);
  });
});

// ---------------------------------------------------------------------------
// wrapStream — check() behaviour
// ---------------------------------------------------------------------------

describe("wrapStream — check", () => {
  it("calls check before stream starts", async () => {
    const client = makeClient();
    const mw = createAkashiMiddleware(client);
    const { stream } = await mw.wrapStream({
      doStream: async () => streamResult([]),
      params: callParams(makeTextPrompt("stream question")),
    });
    // check is called at wrapStream invocation time, before any reading.
    expect(client.check).toHaveBeenCalledOnce();
    await drain(stream);
  });

  it("extracts last user message as check query", async () => {
    const client = makeClient();
    const mw = createAkashiMiddleware(client, { decisionType: "sd" });
    const { stream } = await mw.wrapStream({
      doStream: async () => streamResult([]),
      params: callParams(makeTextPrompt("streaming topic")),
    });
    await drain(stream);
    const [, query] = client.check.mock.calls[0]!;
    expect(query).toContain("streaming topic");
  });

  it("skips check when checkBeforeGenerate is false", async () => {
    const client = makeClient();
    const mw = createAkashiMiddleware(client, { checkBeforeGenerate: false });
    const { stream } = await mw.wrapStream({
      doStream: async () => streamResult([]),
      params: callParams(makeTextPrompt("q")),
    });
    await drain(stream);
    expect(client.check).not.toHaveBeenCalled();
  });

  it("check failure does not interrupt stream", async () => {
    const client = makeClient();
    client.check.mockRejectedValue(new Error("check down"));
    const mw = createAkashiMiddleware(client);
    const { stream } = await mw.wrapStream({
      doStream: async () => streamResult([
        { type: "text-delta", textDelta: "text" },
      ]),
      params: callParams([]),
    });
    const parts = await drain(stream);
    expect(parts).toHaveLength(1);
  });
});

// ---------------------------------------------------------------------------
// wrapStream — trace() behaviour
// ---------------------------------------------------------------------------

describe("wrapStream — trace", () => {
  it("traces accumulated text after stream is drained", async () => {
    const client = makeClient();
    const mw = createAkashiMiddleware(client, { decisionType: "stream_dt" });
    const { stream } = await mw.wrapStream({
      doStream: async () => streamResult([
        { type: "text-delta", textDelta: "Hello " },
        { type: "text-delta", textDelta: "world" },
      ]),
      params: callParams([]),
    });
    await drain(stream);
    expect(client.trace).toHaveBeenCalledOnce();
    const req = client.trace.mock.calls[0]![0];
    expect(req.outcome).toBe("Hello world");
    expect(req.decisionType).toBe("stream_dt");
  });

  it("accumulates text-delta parts in order", async () => {
    const client = makeClient();
    const mw = createAkashiMiddleware(client);
    const { stream } = await mw.wrapStream({
      doStream: async () => streamResult([
        { type: "text-delta", textDelta: "one" },
        { type: "text-delta", textDelta: "two" },
        { type: "text-delta", textDelta: "three" },
      ]),
      params: callParams([]),
    });
    await drain(stream);
    expect(client.trace.mock.calls[0]![0].outcome).toBe("onetwothree");
  });

  it("truncates stream outcome to 500 chars", async () => {
    const client = makeClient();
    const mw = createAkashiMiddleware(client);
    const { stream } = await mw.wrapStream({
      doStream: async () => streamResult([
        { type: "text-delta", textDelta: "a".repeat(1000) },
      ]),
      params: callParams([]),
    });
    await drain(stream);
    expect(client.trace.mock.calls[0]![0].outcome.length).toBe(500);
  });

  it("confidence from options flows through to trace", async () => {
    const client = makeClient();
    const mw = createAkashiMiddleware(client, { confidence: 0.88 });
    const { stream } = await mw.wrapStream({
      doStream: async () => streamResult([
        { type: "text-delta", textDelta: "t" },
      ]),
      params: callParams([]),
    });
    await drain(stream);
    expect(client.trace.mock.calls[0]![0].confidence).toBe(0.88);
  });

  it("does not trace when stream produces no text", async () => {
    const client = makeClient();
    const mw = createAkashiMiddleware(client);
    const { stream } = await mw.wrapStream({
      doStream: async () => streamResult([
        { type: "finish", finishReason: "stop", usage: { promptTokens: 1, completionTokens: 0 } },
      ]),
      params: callParams([]),
    });
    await drain(stream);
    expect(client.trace).not.toHaveBeenCalled();
  });

  it("ignores non-text-delta parts when accumulating", async () => {
    const client = makeClient();
    const mw = createAkashiMiddleware(client);
    const { stream } = await mw.wrapStream({
      doStream: async () => streamResult([
        { type: "text-delta", textDelta: "A" },
        { type: "finish", finishReason: "stop", usage: { promptTokens: 1, completionTokens: 1 } },
        { type: "text-delta", textDelta: "B" },
      ]),
      params: callParams([]),
    });
    await drain(stream);
    expect(client.trace.mock.calls[0]![0].outcome).toBe("AB");
  });

  it("skips trace when traceStreams is false", async () => {
    const client = makeClient();
    const mw = createAkashiMiddleware(client, { traceStreams: false });
    const { stream } = await mw.wrapStream({
      doStream: async () => streamResult([
        { type: "text-delta", textDelta: "text" },
      ]),
      params: callParams([]),
    });
    await drain(stream);
    expect(client.trace).not.toHaveBeenCalled();
  });

  it("trace failure does not corrupt the stream output", async () => {
    const client = makeClient();
    client.trace.mockRejectedValue(new Error("trace down"));
    const mw = createAkashiMiddleware(client);
    const parts: LegacyPart[] = [
      { type: "text-delta", textDelta: "safe" },
    ];
    const { stream } = await mw.wrapStream({
      doStream: async () => streamResult(parts),
      params: callParams([]),
    });
    const emitted = await drain(stream);
    expect(emitted).toEqual(parts);
  });
});

// ---------------------------------------------------------------------------
// Both disabled
// ---------------------------------------------------------------------------

describe("all disabled", () => {
  it("no check and no trace when both are disabled", async () => {
    const client = makeClient();
    await runGenerate(client, "q", {}, {
      checkBeforeGenerate: false,
      traceGenerations: false,
    });
    expect(client.check).not.toHaveBeenCalled();
    expect(client.trace).not.toHaveBeenCalled();
  });
});

// ---------------------------------------------------------------------------
// Error reporting — console.warn + onError callback
// ---------------------------------------------------------------------------

describe("error reporting", () => {
  let warnSpy: ReturnType<typeof vi.spyOn>;

  beforeEach(() => {
    warnSpy = vi.spyOn(console, "warn").mockImplementation(() => {});
  });

  it("logs check errors to console.warn", async () => {
    const client = makeClient();
    const err = new Error("check down");
    client.check.mockRejectedValue(err);
    await runGenerate(client, "q", { text: "ok" });
    expect(warnSpy).toHaveBeenCalledWith("[akashi] check failed");
  });

  it("logs trace errors to console.warn", async () => {
    const client = makeClient();
    const err = new Error("trace down");
    client.trace.mockRejectedValue(err);
    await runGenerate(client, "q", { text: "ok" });
    expect(warnSpy).toHaveBeenCalledWith("[akashi] trace failed");
  });

  it("calls onError with error and operation name on check failure", async () => {
    const client = makeClient();
    const err = new Error("check down");
    client.check.mockRejectedValue(err);
    const onError = vi.fn();
    await runGenerate(client, "q", { text: "ok" }, { onError });
    expect(onError).toHaveBeenCalledWith(err, "check");
  });

  it("calls onError with error and operation name on trace failure", async () => {
    const client = makeClient();
    const err = new Error("trace down");
    client.trace.mockRejectedValue(err);
    const onError = vi.fn();
    await runGenerate(client, "q", { text: "ok" }, { onError });
    expect(onError).toHaveBeenCalledWith(err, "trace");
  });

  it("calls onError on stream check failure", async () => {
    const client = makeClient();
    const err = new Error("check down");
    client.check.mockRejectedValue(err);
    const onError = vi.fn();
    const mw = createAkashiMiddleware(client, { onError });
    const { stream } = await mw.wrapStream({
      doStream: async () => streamResult([
        { type: "text-delta", textDelta: "text" },
      ]),
      params: callParams([]),
    });
    await drain(stream);
    expect(onError).toHaveBeenCalledWith(err, "check");
  });

  it("calls onError on stream trace failure", async () => {
    const client = makeClient();
    const err = new Error("trace down");
    client.trace.mockRejectedValue(err);
    const onError = vi.fn();
    const mw = createAkashiMiddleware(client, { onError });
    const { stream } = await mw.wrapStream({
      doStream: async () => streamResult([
        { type: "text-delta", textDelta: "text" },
      ]),
      params: callParams([]),
    });
    await drain(stream);
    expect(onError).toHaveBeenCalledWith(err, "trace");
  });

  it("does not call onError when no errors occur", async () => {
    const client = makeClient();
    const onError = vi.fn();
    await runGenerate(client, "q", { text: "ok" }, { onError });
    expect(onError).not.toHaveBeenCalled();
  });

  it("a rejected async error reporter does not interrupt the model call", async () => {
    const client = makeClient();
    client.trace.mockRejectedValue(new Error("trace down"));
    const onError = vi.fn().mockRejectedValue(new Error("reporter down"));
    const result = await runGenerate(client, "q", { text: "still works" }, { onError });
    expect(result.text).toBe("still works");
    expect(onError).toHaveBeenCalledOnce();
  });

  it("onError exception does not interrupt the model call", async () => {
    const client = makeClient();
    client.check.mockRejectedValue(new Error("check down"));
    const onError = vi.fn().mockImplementation(() => { throw new Error("callback blew up"); });
    const result = await runGenerate(client, "q", { text: "still works" }, { onError });
    expect(result.text).toBe("still works");
  });
});

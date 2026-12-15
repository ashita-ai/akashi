import { generateText, simulateReadableStream, streamText, wrapLanguageModel } from "ai";
import { MockLanguageModelV4 } from "ai/test";
import { expect, it } from "vitest";

import { createAkashiMiddleware } from "../src/index.js";
import { makeClient } from "./client.js";

const usage = {
  inputTokens: { total: 1, noCache: 1, cacheRead: 0, cacheWrite: 0 },
  outputTokens: { total: 2, text: 2, reasoning: 0 },
};
const finishReason = { unified: "stop", raw: "stop" } as const;

it("traces modern generated text in order and keeps the prompt intact", async () => {
  const client = makeClient();
  const base = new MockLanguageModelV4({
    doGenerate: {
      content: [
        { type: "text", text: "Use " },
        { type: "reasoning", text: "private reasoning" },
        { type: "text", text: "30 days" },
      ],
      finishReason,
      usage,
      warnings: [],
    },
  });
  const model = wrapLanguageModel({ model: base, middleware: createAkashiMiddleware(client) });
  const result = await generateText({ model, prompt: "Retention?" });

  expect(result.text).toBe("Use 30 days");
  expect(client.check).toHaveBeenCalledWith("llm_call", "Retention?");
  expect(client.trace).toHaveBeenCalledOnce();
  expect(client.trace.mock.calls[0]?.[0].outcome).toBe(result.text);
  expect(base.doGenerateCalls[0]?.prompt).toEqual([
    { role: "user", content: [{ type: "text", text: "Retention?" }] },
  ]);
});

it("records only tool names when the model returns no text", async () => {
  const client = makeClient();
  const model = wrapLanguageModel({
    middleware: createAkashiMiddleware(client),
    model: new MockLanguageModelV4({
      doGenerate: {
        content: [{ type: "tool-call", toolCallId: "request", toolName: "lookup", input: '{"value":"private"}' }],
        finishReason: { unified: "tool-calls", raw: "tool-calls" },
        usage,
        warnings: [],
      },
    }),
  });
  const result = await model.doGenerate({ prompt: [] });
  expect(result.content[0]).toMatchObject({ type: "tool-call", input: '{"value":"private"}' });
  expect(client.trace.mock.calls[0]?.[0].outcome).toBe("tool:lookup");
});

it("traces modern streamed text deltas once and ignores reasoning", async () => {
  const client = makeClient();
  const model = wrapLanguageModel({
    middleware: createAkashiMiddleware(client),
    model: new MockLanguageModelV4({
      doStream: {
        stream: simulateReadableStream({
          chunks: [
            { type: "stream-start", warnings: [] },
            { type: "reasoning-start", id: "r" },
            { type: "reasoning-delta", id: "r", delta: "private reasoning" },
            { type: "reasoning-end", id: "r" },
            { type: "text-start", id: "a" },
            { type: "text-delta", id: "a", delta: "Use " },
            { type: "text-delta", id: "a", delta: "30 days" },
            { type: "text-end", id: "a" },
            { type: "finish", usage, finishReason },
          ],
        }),
      },
    }),
  });
  const result = streamText({ model, prompt: "Retention?" });
  const chunks: string[] = [];
  for await (const chunk of result.textStream) chunks.push(chunk);

  expect(chunks.join("")).toBe("Use 30 days");
  expect(client.check).toHaveBeenCalledWith("llm_call", "Retention?");
  expect(client.trace).toHaveBeenCalledOnce();
  expect(client.trace.mock.calls[0]?.[0].outcome).toBe("Use 30 days");
});

it("skips non-text output with no tool calls and returns it unchanged", async () => {
  const client = makeClient();
  const model = wrapLanguageModel({
    middleware: createAkashiMiddleware(client),
    model: new MockLanguageModelV4({
      doGenerate: {
        content: [{ type: "reasoning", text: "private" }],
        finishReason,
        usage,
        warnings: [],
      },
    }),
  });
  const result = await model.doGenerate({ prompt: [] });
  expect(result.content[0]).toEqual({ type: "reasoning", text: "private" });
  expect(client.trace).not.toHaveBeenCalled();
});

it.each(["error", "interrupted"] as const)("passes through %s streams without tracing partial text", async (reason) => {
  const client = makeClient();
  const model = wrapLanguageModel({
    middleware: createAkashiMiddleware(client),
    model: new MockLanguageModelV4({
      doStream: {
        stream: simulateReadableStream({
          chunks: [
            { type: "text-delta", id: "a", delta: "draft" },
            { type: "finish", usage, finishReason: { unified: reason, raw: reason } },
          ],
        }),
      },
    }),
  });
  const result = await model.doStream({ prompt: [] });
  const reader = result.stream.getReader();
  expect((await reader.read()).value).toMatchObject({ type: "text-delta", delta: "draft" });
  expect((await reader.read()).value).toMatchObject({ type: "finish", finishReason: { unified: reason } });
  expect((await reader.read()).done).toBe(true);
  expect(client.trace).not.toHaveBeenCalled();
});

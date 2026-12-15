/**
 * Checks run before provider calls. Results never change the prompt.
 * Traces run before generation returns or the stream finishes closing.
 * Failures are reported without replacing the provider's result.
 */
import type { AkashiClient, CheckResponse } from "akashi";

// AI SDK 4 and 7 expose different middleware types. Describe only the
// fields consumed here and preserve each provider's complete result type.
type Client = Pick<AkashiClient, "check" | "trace">;
type Prompt = ReadonlyArray<{ role: string; content: unknown }>;
type Call = { params: { prompt: Prompt } };
type Generation = {
  text?: string | undefined;
  finishReason?: unknown;
  toolCalls?: ReadonlyArray<{ toolName: string }> | undefined;
  content?: ReadonlyArray<{ type: string; text?: unknown; toolName?: unknown }>;
};
type StreamPart = { type: string; delta?: unknown; textDelta?: unknown; finishReason?: unknown };

const MAX_OUTCOME = 500;
const MAX_QUERY = 200;

/** Options for {@link createAkashiMiddleware}. */
export interface AkashiMiddlewareOptions {
  /**
   * Decision type label recorded for every trace. Defaults to `"llm_call"`.
   */
  decisionType?: string;

  /**
   * Default confidence score (0–1) for traced decisions. Defaults to `0.7`.
   */
  confidence?: number;

  /**
   * If `true`, await `check()` before each generation without changing the prompt.
   * Defaults to `true`.
   */
  checkBeforeGenerate?: boolean;

  /** Observe a successful check before the provider runs. The prompt stays unchanged. */
  onCheck?: (response: CheckResponse) => void | Promise<void>;

  /**
   * If `true`, call `trace()` after each completed non-streaming generation.
   * Defaults to `true`.
   */
  traceGenerations?: boolean;

  /**
   * If `true`, call `trace()` after each completed streaming generation.
   * Defaults to `true`.
   */
  traceStreams?: boolean;

  /**
   * Called when an Akashi `check()` or `trace()` call fails. Receives the
   * thrown error and the operation name (`"check"` or `"trace"`).
   *
   * Errors are always logged via `console.warn` regardless of whether this
   * callback is provided.
   */
  onError?: (error: unknown, operation: "check" | "trace") => void;
}

/**
 * Extract the text of the last user message from the prompt, for use as the
 * `check()` query.  Returns `undefined` if the prompt is empty or the last
 * message has no extractable text.
 */
function extractLastUserQuery(prompt: Prompt): string | undefined {
  for (let i = prompt.length - 1; i >= 0; i--) {
    const msg = prompt[i];
    if (msg?.role !== "user") continue;

    const content = msg.content;
    if (typeof content === "string") {
      return content.slice(0, MAX_QUERY);
    }
    if (Array.isArray(content)) {
      const text = content
        .filter((part) => part?.type === "text" && typeof part.text === "string")
        .map((part) => part.text)
        .join(" ");
      return text.slice(0, MAX_QUERY) || undefined;
    }
  }
  return undefined;
}

// The legacy SDK uses a string. Newer providers report a unified reason.
function failed(reason: unknown): boolean {
  const status = reason && typeof reason === "object" && "unified" in reason
    ? reason.unified
    : reason;
  return status === "error" || status === "interrupted";
}

function generatedOutcome(result: Generation): string {
  if (result.text) return result.text;

  let text = "";
  const tools = result.toolCalls?.map((call) => `tool:${call.toolName}`) ?? [];
  for (const part of result.content ?? []) {
    if (part.type === "text" && typeof part.text === "string") {
      text += part.text.slice(0, MAX_OUTCOME - text.length);
    } else if (part.type === "tool-call" && typeof part.toolName === "string") {
      tools.push(`tool:${part.toolName}`);
    }
  }
  return text || tools.join(", ");
}

async function reportError(
  error: unknown,
  operation: "check" | "trace",
  onError: AkashiMiddlewareOptions["onError"],
): Promise<void> {
  console.warn(`[akashi] ${operation} failed`);
  try {
    await onError?.(error, operation);
  } catch {
    // Failures in an error reporter must not interrupt model output.
  }
}

async function safeCheck(
  client: Client,
  decisionType: string,
  query: string | undefined,
  options: AkashiMiddlewareOptions,
): Promise<void> {
  let response: CheckResponse;
  try {
    response = await client.check(decisionType, query);
  } catch (err: unknown) {
    void reportError(err, "check", options.onError);
    return;
  }
  if (options.onCheck) {
    try {
      await options.onCheck(response);
    } catch {
      console.warn("[akashi] onCheck failed");
    }
  }
}

async function safeTrace(
  client: Client,
  decisionType: string,
  outcome: string,
  confidence: number,
  onError: AkashiMiddlewareOptions["onError"],
): Promise<void> {
  try {
    await client.trace({
      decisionType,
      outcome: outcome.slice(0, MAX_OUTCOME),
      confidence,
    });
  } catch (err: unknown) {
    void reportError(err, "trace", onError);
  }
}

/**
 * Build a Vercel AI SDK middleware that integrates with Akashi.
 *
 * Usage:
 * ```ts
 * import { wrapLanguageModel } from "ai";
 * import { openai } from "@ai-sdk/openai";
 * import { AkashiClient } from "akashi";
 * import { createAkashiMiddleware } from "akashi-vercel-ai";
 *
 * const akashi = new AkashiClient({
 *   baseUrl: "https://your-akashi.example.com",
 *   agentId: "my-agent",
 *   apiKey: process.env.AKASHI_API_KEY!,
 * });
 *
 * const model = wrapLanguageModel({
 *   model: openai("gpt-4o"),
 *   middleware: createAkashiMiddleware(akashi),
 * });
 *
 * // Use model in generateText, streamText, etc. — Akashi tracing is automatic.
 * ```
 */
export function createAkashiMiddleware(
  client: Client,
  options: AkashiMiddlewareOptions = {},
) {
  const {
    decisionType = "llm_call",
    confidence = 0.7,
    checkBeforeGenerate = true,
    traceGenerations = true,
    traceStreams = true,
    onError,
  } = options;

  return {
    // SDK 6 requires a V3 tag. SDK 7 accepts an optional string,
    // and earlier SDKs use the same hooks without consulting this tag.
    specificationVersion: "v3" as const,
    async wrapGenerate<R extends Generation>({
      doGenerate,
      params,
    }: Call & { doGenerate: () => PromiseLike<R> }): Promise<R> {
      if (checkBeforeGenerate) {
        await safeCheck(client, decisionType, extractLastUserQuery(params.prompt), options);
      }

      const result = await doGenerate();
      if (traceGenerations && !failed(result.finishReason)) {
        const outcome = generatedOutcome(result);
        if (outcome) {
          await safeTrace(client, decisionType, outcome, confidence, onError);
        }
      }
      return result;
    },

    async wrapStream<R extends { stream: ReadableStream<StreamPart> }>({
      doStream,
      params,
    }: Call & { doStream: () => PromiseLike<R> }): Promise<R> {
      if (checkBeforeGenerate) {
        await safeCheck(client, decisionType, extractLastUserQuery(params.prompt), options);
      }

      const result = await doStream();
      if (!traceStreams) return result;

      let accumulated = "";
      let incomplete = false;
      const tracingTransform = new TransformStream<StreamPart, StreamPart>({
        transform(chunk, controller) {
          if (chunk.type === "error" || (chunk.type === "finish" && failed(chunk.finishReason))) {
            incomplete = true;
          }
          if (chunk.type === "text-delta" && accumulated.length < MAX_OUTCOME) {
            const text = chunk.delta ?? chunk.textDelta;
            if (typeof text === "string") {
              accumulated += text.slice(0, MAX_OUTCOME - accumulated.length);
            }
          }
          controller.enqueue(chunk);
        },
        async flush() {
          if (accumulated && !incomplete) {
            await safeTrace(client, decisionType, accumulated, confidence, onError);
          }
        },
      });

      return { ...result, stream: result.stream.pipeThrough(tracingTransform) };
    },
  };
}

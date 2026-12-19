import { readFileSync } from "node:fs";
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { AkashiClient, _resetProjectCache } from "../src/client.js";
import { withAkashi } from "../src/middleware.js";
import {
  AkashiError,
  AuthenticationError,
  AuthorizationError,
  ConflictError,
  NotFoundError,
  RateLimitError,
  ServerError,
  ValidationError,
} from "../src/errors.js";
import type {
  AssessResponse,
  CheckResponse,
  Decision,
  TraceRequest,
  TraceResponse,
  AgentRun,
  Agent,
  Grant,
  DecisionConflict,
  HealthResponse,
  PurgeCounts,
  PurgeResponse,
  RetentionHold,
  RetentionPolicy,
} from "../src/types.js";

// Mock fetch globally.
const mockFetch = vi.fn();
vi.stubGlobal("fetch", mockFetch);

// A missing request should fail with its position before inspecting its body.
function fetchCall(index = -1) {
  const call = mockFetch.mock.calls.at(index);
  if (!call) throw new Error(`Expected fetch call at index ${index}, got ${mockFetch.mock.calls.length} calls`);
  return call;
}

// Minimal Headers stub for mock responses.
function mockHeaders(entries: Record<string, string> = {}): Headers {
  return {
    get(name: string) {
      return entries[name.toLowerCase()] ?? null;
    },
  } as Headers;
}

// Helper to create a mock Response.
function mockResponse(
  status: number,
  body: unknown,
  ok = status >= 200 && status < 300,
): Response {
  return {
    ok,
    status,
    headers: mockHeaders(),
    json: () => Promise.resolve(body),
  } as Response;
}

// Helper for 204 No Content responses (DELETE).
function mockNoContent(): Response {
  return {
    ok: true,
    status: 204,
    headers: mockHeaders(),
    json: () => Promise.reject(new Error("no body")),
  } as Response;
}

// Standard token response for auth.
const TOKEN_RESPONSE = {
  data: {
    token: "test-jwt-token",
    expires_at: new Date(Date.now() + 3600_000).toISOString(),
  },
};

function sampleDecision(agent: string): Decision {
  const timestamp = "2024-01-01T00:00:00Z";
  return {
    id: "dec-1",
    org_id: "org-1",
    agent_id: agent,
    run_id: "run-1",
    decision_type: "model",
    outcome: "gpt-4o",
    confidence: 0.9,
    completeness_score: 1,
    metadata: {},
    valid_from: timestamp,
    transaction_time: timestamp,
    created_at: timestamp,
  };
}

describe("AkashiClient", () => {
  let client: AkashiClient;

  beforeEach(() => {
    mockFetch.mockReset();
    // Disable git project auto-detection so tests run deterministically
    // regardless of whether they execute inside a git repo.
    _resetProjectCache("");
    client = new AkashiClient({
      baseUrl: "http://localhost:8080",
      agentId: "test-agent",
      apiKey: "test-key",
      maxRetries: 0,
    });
  });

  afterEach(() => {
    vi.clearAllMocks();
  });

  it("preserves zero precision for labeled scoring methods", async () => {
    const metrics = { precision: 0, true_positives: 0, false_positives: 1, total_labeled: 1 };
    const data = { ...metrics, by_scoring_method: { binding_v1: metrics } };
    mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    mockFetch.mockResolvedValueOnce(mockResponse(200, { data }));
    expect((await client.scorerEval()).by_scoring_method?.binding_v1).toEqual(metrics);
  });

  describe("retention", () => {
    const before = "2025-06-01T00:00:00Z";

    it("reads empty policies and the same hold timestamps after a policy update", async () => {
      const policy: RetentionPolicy = {
        retention_days: null, retention_exclude_types: [], holds: [],
        last_run: null, last_run_deleted: null, next_run: null,
      };
      const hold: RetentionHold = {
        id: "hold-1", org_id: "org-1", reason: "audit",
        from: before, to: "2025-06-02T00:00:00Z", created_at: before, created_by: "admin",
      };
      mockFetch
        .mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE))
        .mockResolvedValueOnce(mockResponse(200, { data: policy }))
        .mockResolvedValueOnce(mockResponse(201, { data: hold }))
        .mockResolvedValueOnce(mockResponse(200, {
          data: { ...policy, retention_days: 90, holds: [hold] },
        }));
      expect(await client.getRetention()).toEqual(policy);
      const created = await client.createHold({ reason: "audit", from: hold.from, to: hold.to });
      expect(created.from).toBe(hold.from);
      expect(created.to).toBe(hold.to);
      const updated = await client.setRetention({ retention_days: 90 });
      expect(updated.holds).toEqual([created]);
      expect(mockFetch).toHaveBeenLastCalledWith(
        "http://localhost:8080/v1/retention",
        expect.objectContaining({ method: "PUT" }),
      );
    });

    it.each([true, false])("preserves only the active purge counts for dry_run=%s", async dry_run => {
      const counts: PurgeCounts = {
        decisions: 1, alternatives: 2, evidence: 3, claims: 4, assessments: 5, events: 6,
      };
      const data: PurgeResponse = dry_run
        ? { dry_run, would_delete: counts }
        : { dry_run, deleted: counts };
      mockFetch
        .mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE))
        .mockResolvedValueOnce(mockResponse(200, { data }));
      const result = await client.purgeDecisions({ before, dry_run });
      expect(result).toStrictEqual(data);
      expect((result.dry_run ? result.would_delete : result.deleted).assessments).toBe(5);
      expect(mockFetch).toHaveBeenLastCalledWith(
        "http://localhost:8080/v1/retention/purge",
        expect.objectContaining({ method: "POST", body: JSON.stringify({ before, dry_run }) }),
      );
    });
  });

  describe("authentication", () => {
    it("fetches token before first request", async () => {
      mockFetch
        .mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE))
        .mockResolvedValueOnce(
          mockResponse(200, {
            data: { has_precedent: false, decisions: [] },
          }),
        );

      await client.check("test-type");

      expect(mockFetch).toHaveBeenCalledTimes(2);
      expect(mockFetch).toHaveBeenNthCalledWith(
        1,
        "http://localhost:8080/auth/token",
        expect.objectContaining({
          method: "POST",
          body: JSON.stringify({ agent_id: "test-agent", api_key: "test-key" }),
        }),
      );
    });

    it("reuses cached token for subsequent requests", async () => {
      mockFetch
        .mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE))
        .mockResolvedValueOnce(
          mockResponse(200, { data: { has_precedent: false, decisions: [] } }),
        )
        .mockResolvedValueOnce(
          mockResponse(200, { data: { has_precedent: true, decisions: [] } }),
        );

      await client.check("first");
      await client.check("second");

      // Only one token request, two API requests.
      expect(mockFetch).toHaveBeenCalledTimes(3);
      const calls = mockFetch.mock.calls.map((c) => c[0]);
      expect(calls.filter((u) => u.includes("/auth/token"))).toHaveLength(1);
    });

    it("deduplicates concurrent token refresh requests", async () => {
      // All 3 concurrent check() calls need a token — only 1 refresh should fire.
      const checkResponse = mockResponse(200, {
        data: { has_precedent: false, decisions: [] },
      });
      mockFetch
        .mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE))
        .mockResolvedValueOnce(checkResponse)
        .mockResolvedValueOnce(checkResponse)
        .mockResolvedValueOnce(checkResponse);

      await Promise.all([
        client.check("a"),
        client.check("b"),
        client.check("c"),
      ]);

      const tokenCalls = mockFetch.mock.calls.filter((c) =>
        (c[0] as string).includes("/auth/token"),
      );
      expect(tokenCalls).toHaveLength(1);
    });

    it("surfaces server error message on auth failure", async () => {
      // Reset the client so no cached token exists.
      client = new AkashiClient({
        baseUrl: "http://localhost:8080",
        agentId: "test-agent",
        apiKey: "test-key",
      });
      mockFetch.mockReset();
      mockFetch.mockResolvedValueOnce({
        ok: false,
        status: 401,
        statusText: "Unauthorized",
        headers: mockHeaders(),
        json: () =>
          Promise.resolve({ error: { message: "invalid api key" } }),
      } as Response);

      await expect(client.check("x")).rejects.toThrow(
        "Token refresh failed (401): invalid api key",
      );
    });

    it("falls back to statusText when auth error body has no message", async () => {
      client = new AkashiClient({
        baseUrl: "http://localhost:8080",
        agentId: "test-agent",
        apiKey: "test-key",
      });
      mockFetch.mockReset();
      mockFetch.mockResolvedValueOnce({
        ok: false,
        status: 503,
        statusText: "Service Unavailable",
        headers: mockHeaders(),
        json: () => Promise.resolve({}),
      } as Response);

      await expect(client.check("x")).rejects.toThrow(
        "Token refresh failed (503): Service Unavailable",
      );
    });
  });

  describe("check", () => {
    beforeEach(() => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    });

    it("preserves the concise handoff and exposes only the returned fields", async () => {
      const path = new URL("../../../examples/python/handoff/cases.jsonl", import.meta.url);
      const rows = readFileSync(path, "utf8").trim().split("\n");
      expect(rows).toHaveLength(96);
      for (const row of rows) {
        const { check, state, id, setting } = JSON.parse(row);
        mockFetch.mockResolvedValueOnce(mockResponse(200, { data: check }));
        const response = await client.check("policy", setting, { format: "concise" });
        const blocked = state === "open" || state === "incorrect";
        expect(response.action_needed).toBe(blocked);
        expect(response.precedent_ref_hint).toBe(blocked ? undefined : id);
        expect(response.relevant_count).toBe(response.decisions.length);
        expect(response.decisions[0]?.bindings?.[0]?.parameter).toBe(setting);
        // @ts-expect-error Concise rows do not promise the full run metadata.
        expect(response.decisions[0]?.run_id).toBeUndefined();
      }
      expect(JSON.parse(fetchCall()[1].body).format).toBe("concise");
    });

    it("returns precedent check result", async () => {
      const expected: CheckResponse = {
        has_precedent: true,
        decisions: [],
      };
      mockFetch.mockResolvedValueOnce(mockResponse(200, { data: expected }));

      const result = await client.check("model_selection", "summarization");

      expect(result).toEqual(expected);
      expect(mockFetch).toHaveBeenLastCalledWith(
        "http://localhost:8080/v1/check",
        expect.objectContaining({
          method: "POST",
          headers: expect.objectContaining({
            Authorization: "Bearer test-jwt-token",
            "Content-Type": "application/json",
          }),
        }),
      );
    });

    it("keeps scoring, assessment and winner warnings at their own scopes", async () => {
      const decision = sampleDecision("planner");
      const resolution = {
        id: "pair-1",
        decision_type: decision.decision_type,
        winning_decision_id: decision.id,
        winning_agent: decision.agent_id,
        winning_outcome: decision.outcome,
        losing_agent: "reviewer",
        losing_outcome: "Use the local model",
        resolved_at: decision.created_at,
      };
      const incomplete: CheckResponse = {
        has_precedent: true,
        scoring_warning: "Some comparisons are pending.",
        decisions: [{ ...decision, assessment_unavailable: true }],
        prior_resolutions: [{
          ...resolution,
          winner_warning: "Feedback unavailable. Verify the recorded winner before use.",
        }],
      };
      const complete: CheckResponse = {
        has_precedent: true,
        decisions: [decision],
        prior_resolutions: [resolution],
      };
      for (const data of [incomplete, complete]) {
        mockFetch.mockResolvedValueOnce(Response.json({ data }));
        const result = await client.check("model", "summarization", { format: "full" });
        expect(result).toStrictEqual(data);
      }
    });

    it("preserves binding provenance and both sides of a proposed replacement", async () => {
      const decision = { ...sampleDecision("planner"), outcome: "Use the hosted model by default." };
      const data: CheckResponse = {
        has_precedent: true,
        decisions: [{
          ...decision,
          bindings: [
            {
              id: "setting-1", decision_id: decision.id, org_id: decision.org_id,
              parameter: "defaultModel", value: "Hosted", provenance: "declared",
              parameter_key: "default.model", value_key: "hosted",
            },
            { parameter: "provider", value: "hosted", provenance: "extracted" },
          ],
        }],
        supersedes_suggestions: [{
          superseding_id: decision.id,
          superseded_id: "dec-old",
          superseding_outcome: decision.outcome,
          superseded_outcome: "Use the local model",
          suggested_by: "detector:same_agent_same_ticket",
          recorded_at: decision.created_at,
        }],
      };
      mockFetch.mockResolvedValueOnce(Response.json({ data }));
      const result = await client.check("model", "hosted", { format: "full" });
      expect(result).toStrictEqual(data);
    });

    it("includes optional parameters in request body", async () => {
      mockFetch.mockResolvedValueOnce(
        mockResponse(200, { data: { has_precedent: false, decisions: [] } }),
      );

      await client.check("arch", "storage", { agentId: "other", limit: 10 });

      const lastCall = fetchCall();
      const body = JSON.parse(lastCall[1].body);
      expect(body).toEqual({
        decision_type: "arch",
        query: "storage",
        agent_id: "other",
        limit: 10,
      });
    });
  });

  describe("trace", () => {
    beforeEach(() => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    });

    it("records a decision trace", async () => {
      const traceResponse: TraceResponse = { run_id: "run-456", decision_id: "dec-789", event_count: 3 };
      mockFetch.mockResolvedValueOnce(
        mockResponse(201, { data: traceResponse }),
      );

      const request: TraceRequest = {
        decisionType: "model_selection",
        outcome: "chose gpt-4o",
        confidence: 0.92,
        reasoning: "best for summarization",
        alternatives: [
          { label: "gpt-4o-mini", rejection_reason: "lower accuracy" },
          { label: "claude-3-haiku", rejection_reason: "lower recall" },
        ],
        evidence: [
          { source_type: "benchmark", content: "94% accuracy on eval set" },
        ],
      };

      const result = await client.trace(request);

      expect(result).toStrictEqual(traceResponse);

      const lastCall = fetchCall();
      const body = JSON.parse(lastCall[1].body);
      expect(body.agent_id).toBe("test-agent");
      expect(body.decision.decision_type).toBe("model_selection");
      expect(body.decision.alternatives).toEqual(request.alternatives);
      expect(body.decision.evidence).toHaveLength(1);
    });

    it("preserves ordered trace warnings independently of confidence adjustments", async () => {
      const recorded: TraceResponse = {
        run_id: "run-1", decision_id: "dec-1", event_count: 3,
        warnings: ["High confidence without evidence.", "Missing rationale."],
      };
      const adjusted: TraceResponse = {
        ...recorded,
        run_id: "run-2", decision_id: "dec-2",
        embedding_skipped: true,
        confidence_adjusted: true,
        original_confidence: 0.95,
        stored_confidence: 0.65,
        confidence_reasons: ["No evidence", "No alternatives"],
      };
      for (const data of [recorded, adjusted]) {
        mockFetch.mockResolvedValueOnce(Response.json({ data }, { status: 201 }));
        const result = await client.trace({
          decisionType: "model", outcome: "Use the local model", confidence: 0.95,
        });
        expect(result).toStrictEqual(data);
      }
    });

    it("sends User-Agent and X-Akashi-Session headers", async () => {
      mockFetch.mockResolvedValueOnce(
        mockResponse(200, { data: { run_id: "r", decision_id: "d" } }),
      );

      await client.trace({
        decisionType: "test",
        outcome: "pass",
        confidence: 1.0,
      });

      const lastCall = fetchCall();
      const headers = lastCall[1].headers;
      expect(headers["User-Agent"]).toBe("akashi-typescript/0.2.0");
      expect(headers["X-Akashi-Session"]).toBeDefined();
      // Should be a valid UUID format.
      expect(headers["X-Akashi-Session"]).toMatch(
        /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/,
      );
    });

    it("sends context field in wire body", async () => {
      mockFetch.mockResolvedValueOnce(
        mockResponse(200, { data: { run_id: "r", decision_id: "d" } }),
      );

      await client.trace({
        decisionType: "model_selection",
        outcome: "gpt-4o",
        confidence: 0.9,
        context: {
          model: "gpt-4o",
          task: "summarization",
          repo: "example/repo",
        },
      });

      const lastCall = fetchCall();
      const body = JSON.parse(lastCall[1].body);
      expect(body.context).toEqual({
        model: "gpt-4o",
        task: "summarization",
        repo: "example/repo",
      });
    });

    it("uses consistent session ID across traces", async () => {
      mockFetch.mockResolvedValueOnce(
        mockResponse(200, { data: { run_id: "r", decision_id: "d" } }),
      );
      mockFetch.mockResolvedValueOnce(
        mockResponse(200, { data: { run_id: "r2", decision_id: "d2" } }),
      );

      await client.trace({
        decisionType: "a",
        outcome: "a",
        confidence: 1.0,
      });
      await client.trace({
        decisionType: "b",
        outcome: "b",
        confidence: 1.0,
      });

      // Skip token call (index 0), trace calls are 1 and 2.
      const session1 =
        fetchCall(1)[1].headers["X-Akashi-Session"];
      const session2 =
        fetchCall(2)[1].headers["X-Akashi-Session"];
      expect(session1).toBe(session2);
    });

    it("handles minimal trace request", async () => {
      mockFetch.mockResolvedValueOnce(
        mockResponse(200, { data: { run_id: "r", decision_id: "d" } }),
      );

      await client.trace({
        decisionType: "simple",
        outcome: "done",
        confidence: 1.0,
      });

      const lastCall = fetchCall();
      const body = JSON.parse(lastCall[1].body);
      expect(body.decision.reasoning).toBeUndefined();
      expect(body.decision.alternatives).toBeUndefined();
      expect(body.decision.evidence).toBeUndefined();
      expect(body.decision.bindings).toBeUndefined();
      expect(body.context).toBeUndefined();
    });

    it("sends correct wire format for trace body", async () => {
      mockFetch.mockResolvedValueOnce(
        mockResponse(200, {
          data: { run_id: "r", decision_id: "d", event_count: 3 },
        }),
      );

      await client.trace({
        decisionType: "model_selection",
        outcome: "gpt-4o",
        confidence: 0.9,
        reasoning: "best option",
        bindings: [{ parameter: "summary.model", value: "gpt-4o" }],
        metadata: { env: "prod" },
      });

      const lastCall = fetchCall();
      const body = JSON.parse(lastCall[1].body);
      expect(body).toEqual({
        agent_id: "test-agent",
        decision: {
          decision_type: "model_selection",
          outcome: "gpt-4o",
          confidence: 0.9,
          reasoning: "best option",
          bindings: [{ parameter: "summary.model", value: "gpt-4o" }],
        },
        metadata: { env: "prod" },
      });
    });
  });

  describe("sessionId override", () => {
    it("uses provided sessionId from config", async () => {
      const fixedClient = new AkashiClient({
        baseUrl: "http://localhost:8080",
        agentId: "test-agent",
        apiKey: "test-key",
        sessionId: "11111111-1111-1111-1111-111111111111",
      });

      mockFetch
        .mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE))
        .mockResolvedValueOnce(
          mockResponse(200, { data: { run_id: "r", decision_id: "d" } }),
        );

      await fixedClient.trace({
        decisionType: "test",
        outcome: "pass",
        confidence: 1.0,
      });

      const lastCall = fetchCall();
      expect(lastCall[1].headers["X-Akashi-Session"]).toBe(
        "11111111-1111-1111-1111-111111111111",
      );
    });
  });

  describe("query", () => {
    beforeEach(() => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    });

    it("queries with filters", async () => {
      const decisions = [sampleDecision("test")];
      mockFetch.mockResolvedValueOnce(
        mockResponse(200, { data: decisions, total: 1, has_more: false, limit: 20, offset: 10 }),
      );

      const result = await client.query(
        { agent_id: ["test"], decision_type: "model", confidence_min: 0.8 },
        { limit: 20, offset: 10 },
      );

      expect(result.decisions).toEqual(decisions);
      expect(result.total).toBe(1);

      const lastCall = fetchCall();
      const body = JSON.parse(lastCall[1].body);
      expect(body.filters).toEqual({ agent_id: ["test"], decision_type: "model", confidence_min: 0.8 });
      expect(body.limit).toBe(20);
      expect(body.offset).toBe(10);
    });

    it("uses defaults for optional parameters", async () => {
      mockFetch.mockResolvedValueOnce(
        mockResponse(200, { data: [], total: 0, has_more: false, limit: 50, offset: 0 }),
      );

      await client.query();

      const lastCall = fetchCall();
      const body = JSON.parse(lastCall[1].body);
      expect(body.limit).toBe(50);
      expect(body.offset).toBe(0);
      expect(body.order_by).toBe("valid_from");
      expect(body.order_dir).toBe("desc");
    });

    it("sends correct wire format for query body", async () => {
      mockFetch.mockResolvedValueOnce(
        mockResponse(200, { data: [], total: 0, has_more: false, limit: 50, offset: 0 }),
      );

      await client.query(
        { decision_type: "arch", confidence_min: 0.5 },
        { orderBy: "created_at", orderDir: "asc" },
      );

      const lastCall = fetchCall();
      expect(lastCall[0]).toBe("http://localhost:8080/v1/query");
      expect(lastCall[1].method).toBe("POST");
      const body = JSON.parse(lastCall[1].body);
      expect(body).toEqual({
        filters: { decision_type: "arch", confidence_min: 0.5 },
        limit: 50,
        offset: 0,
        order_by: "created_at",
        order_dir: "asc",
      });
    });
  });

  describe("search", () => {
    beforeEach(() => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    });

    it("performs semantic search", async () => {
      const results = [
        {
          decision_id: "dec-1",
          decision_type: "model",
          outcome: "gpt-4o",
          confidence: 0.9,
          similarity: 0.95,
        },
      ];
      mockFetch.mockResolvedValueOnce(
        mockResponse(200, { data: results, total: 1, has_more: false, limit: 10, offset: 0 }),
      );

      const response = await client.search("which model for text tasks", 10, true);

      expect(response.results).toEqual(results);

      const lastCall = fetchCall();
      const body = JSON.parse(lastCall[1].body);
      expect(body.query).toBe("which model for text tasks");
      expect(body.limit).toBe(10);
      expect(body.semantic).toBe(true);
    });

    it("sends correct wire format for search body", async () => {
      mockFetch.mockResolvedValueOnce(
        mockResponse(200, { data: [], total: 0, has_more: false, limit: 5, offset: 0 }),
      );

      await client.search("find decisions about storage");

      const lastCall = fetchCall();
      expect(lastCall[0]).toBe("http://localhost:8080/v1/search");
      expect(lastCall[1].method).toBe("POST");
      const body = JSON.parse(lastCall[1].body);
      expect(body).toEqual({
        query: "find decisions about storage",
        limit: 5,
        semantic: false,
      });
    });
  });

  describe("recent", () => {
    beforeEach(() => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    });

    it("fetches recent decisions with query params", async () => {
      const decisions = [sampleDecision("test")];
      mockFetch.mockResolvedValueOnce(
        mockResponse(200, { data: decisions, total: 1, has_more: false, limit: 5, offset: 0 }),
      );

      const result = await client.recent({
        limit: 5,
        agentId: "test",
        decisionType: "model",
      });

      expect(result).toEqual(decisions);
      expect(mockFetch).toHaveBeenLastCalledWith(
        expect.stringContaining("/v1/decisions/recent?"),
        expect.objectContaining({ method: "GET" }),
      );
      const url = fetchCall()[0];
      expect(url).toContain("limit=5");
      expect(url).toContain("agent_id=test");
      expect(url).toContain("decision_type=model");
    });

    it("uses default limit when no options provided", async () => {
      mockFetch.mockResolvedValueOnce(
        mockResponse(200, { data: [], total: 0, has_more: false, limit: 10, offset: 0 }),
      );

      await client.recent();

      const url = fetchCall()[0];
      expect(url).toContain("limit=10");
    });
  });

  // -----------------------------------------------------------------------
  // Run lifecycle
  // -----------------------------------------------------------------------

  describe("createRun", () => {
    beforeEach(() => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    });

    it("creates a run with defaults", async () => {
      const run: AgentRun = {
        id: "run-1",
        agent_id: "test-agent",
        org_id: "org-1",
        status: "running",
        metadata: {},
        started_at: "2024-01-01T00:00:00Z",
        created_at: "2024-01-01T00:00:00Z",
      };
      mockFetch.mockResolvedValueOnce(mockResponse(200, { data: run }));

      const result = await client.createRun();

      expect(result).toEqual(run);
      const lastCall = fetchCall();
      expect(lastCall[0]).toBe("http://localhost:8080/v1/runs");
      expect(lastCall[1].method).toBe("POST");
      const body = JSON.parse(lastCall[1].body);
      expect(body).toEqual({ agent_id: "test-agent" });
    });

    it("creates a run with all options", async () => {
      const run: AgentRun = {
        id: "run-2",
        agent_id: "test-agent",
        org_id: "org-1",
        trace_id: "trace-1",
        parent_run_id: "run-parent",
        status: "running",
        metadata: { env: "staging" },
        started_at: "2024-01-01T00:00:00Z",
        created_at: "2024-01-01T00:00:00Z",
      };
      mockFetch.mockResolvedValueOnce(mockResponse(200, { data: run }));

      const result = await client.createRun({
        traceId: "trace-1",
        parentRunId: "run-parent",
        metadata: { env: "staging" },
      });

      expect(result).toEqual(run);
      const lastCall = fetchCall();
      const body = JSON.parse(lastCall[1].body);
      expect(body).toEqual({
        agent_id: "test-agent",
        trace_id: "trace-1",
        parent_run_id: "run-parent",
        metadata: { env: "staging" },
      });
    });
  });

  describe("appendEvents", () => {
    beforeEach(() => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    });

    it("appends events to a run", async () => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, { data: {} }));

      await client.appendEvents("run-1", [
        { eventType: "tool_call", payload: { tool: "grep" } },
        {
          eventType: "observation",
          occurredAt: "2024-01-01T00:00:00Z",
          payload: { result: "found" },
        },
      ]);

      const lastCall = fetchCall();
      expect(lastCall[0]).toBe(
        "http://localhost:8080/v1/runs/run-1/events",
      );
      expect(lastCall[1].method).toBe("POST");
      const body = JSON.parse(lastCall[1].body);
      expect(body).toEqual({
        events: [
          { event_type: "tool_call", payload: { tool: "grep" } },
          {
            event_type: "observation",
            occurred_at: "2024-01-01T00:00:00Z",
            payload: { result: "found" },
          },
        ],
      });
    });

    it("sends minimal event without optional fields", async () => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, { data: {} }));

      await client.appendEvents("run-1", [{ eventType: "start" }]);

      const lastCall = fetchCall();
      const body = JSON.parse(lastCall[1].body);
      expect(body.events[0]).toEqual({ event_type: "start" });
      expect(body.events[0].occurred_at).toBeUndefined();
      expect(body.events[0].payload).toBeUndefined();
    });
  });

  describe("completeRun", () => {
    beforeEach(() => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    });

    it("completes a run", async () => {
      const run: AgentRun = {
        id: "run-1",
        agent_id: "test-agent",
        org_id: "org-1",
        status: "completed",
        metadata: {},
        started_at: "2024-01-01T00:00:00Z",
        completed_at: "2024-01-01T01:00:00Z",
        created_at: "2024-01-01T00:00:00Z",
      };
      mockFetch.mockResolvedValueOnce(mockResponse(200, { data: run }));

      const result = await client.completeRun("run-1", {
        status: "completed",
        metadata: { duration_ms: 3600 },
      });

      expect(result).toEqual(run);
      const lastCall = fetchCall();
      expect(lastCall[0]).toBe(
        "http://localhost:8080/v1/runs/run-1/complete",
      );
      const body = JSON.parse(lastCall[1].body);
      expect(body).toEqual({
        status: "completed",
        metadata: { duration_ms: 3600 },
      });
    });

    it("completes a run without metadata", async () => {
      const run: AgentRun = {
        id: "run-1",
        agent_id: "test-agent",
        org_id: "org-1",
        status: "failed",
        metadata: {},
        started_at: "2024-01-01T00:00:00Z",
        completed_at: "2024-01-01T00:30:00Z",
        created_at: "2024-01-01T00:00:00Z",
      };
      mockFetch.mockResolvedValueOnce(mockResponse(200, { data: run }));

      await client.completeRun("run-1", { status: "failed" });

      const lastCall = fetchCall();
      const body = JSON.parse(lastCall[1].body);
      expect(body).toEqual({ status: "failed" });
      expect(body.metadata).toBeUndefined();
    });
  });

  describe("getRun", () => {
    beforeEach(() => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    });

    it("gets a run with events and decisions", async () => {
      const runResponse = {
        run: {
          id: "run-1",
          agent_id: "test-agent",
          org_id: "org-1",
          status: "running",
          metadata: {},
          started_at: "2024-01-01T00:00:00Z",
          created_at: "2024-01-01T00:00:00Z",
        },
        events: [],
        decisions: [
          {
            id: "dec-1",
            run_id: "run-1",
            agent_id: "test-agent",
            org_id: "org-1",
            decision_type: "model",
            outcome: "gpt-4o",
            confidence: 0.9,
            metadata: {},
            valid_from: "2024-01-01T00:00:00Z",
            transaction_time: "2024-01-01T00:00:00Z",
            created_at: "2024-01-01T00:00:00Z",
          },
        ],
      };
      mockFetch.mockResolvedValueOnce(
        mockResponse(200, { data: runResponse }),
      );

      const result = await client.getRun("run-1");

      expect(result.run.status).toBe("running");
      expect(result.events).toEqual([]);
      expect(result.decisions).toHaveLength(1);
      const lastCall = fetchCall();
      expect(lastCall[0]).toBe("http://localhost:8080/v1/runs/run-1");
      expect(lastCall[1].method).toBe("GET");
    });
  });

  // -----------------------------------------------------------------------
  // Agent management
  // -----------------------------------------------------------------------

  describe("createAgent", () => {
    beforeEach(() => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    });

    it("creates an agent with all fields", async () => {
      const agent: Agent = {
        id: "uuid-1",
        agent_id: "new-agent",
        org_id: "org-1",
        name: "New Agent",
        role: "agent",
        tags: [],
        metadata: { team: "backend" },
        created_at: "2024-01-01T00:00:00Z",
        updated_at: "2024-01-01T00:00:00Z",
      };
      mockFetch.mockResolvedValueOnce(mockResponse(200, { data: agent }));

      const result = await client.createAgent({
        agentId: "new-agent",
        name: "New Agent",
        role: "agent",
        apiKey: "secret-key-123",
        metadata: { team: "backend" },
      });

      expect(result).toEqual(agent);
      const lastCall = fetchCall();
      expect(lastCall[0]).toBe("http://localhost:8080/v1/agents");
      expect(lastCall[1].method).toBe("POST");
      const body = JSON.parse(lastCall[1].body);
      expect(body).toEqual({
        agent_id: "new-agent",
        name: "New Agent",
        role: "agent",
        api_key: "secret-key-123",
        metadata: { team: "backend" },
      });
    });

    it("creates an agent without optional metadata", async () => {
      const agent: Agent = {
        id: "uuid-2",
        agent_id: "minimal-agent",
        org_id: "org-1",
        name: "Minimal",
        role: "reader",
        tags: [],
        metadata: {},
        created_at: "2024-01-01T00:00:00Z",
        updated_at: "2024-01-01T00:00:00Z",
      };
      mockFetch.mockResolvedValueOnce(mockResponse(200, { data: agent }));

      await client.createAgent({
        agentId: "minimal-agent",
        name: "Minimal",
        role: "reader",
        apiKey: "key-456",
      });

      const lastCall = fetchCall();
      const body = JSON.parse(lastCall[1].body);
      expect(body.metadata).toBeUndefined();
    });
  });

  describe("listAgents", () => {
    beforeEach(() => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    });

    it("lists all agents", async () => {
      const agents: Agent[] = [
        {
          id: "uuid-1",
          agent_id: "agent-a",
          org_id: "org-1",
          name: "Agent A",
          role: "admin",
          tags: [],
          metadata: {},
          created_at: "2024-01-01T00:00:00Z",
          updated_at: "2024-01-01T00:00:00Z",
        },
        {
          id: "uuid-2",
          agent_id: "agent-b",
          org_id: "org-1",
          name: "Agent B",
          role: "reader",
          tags: [],
          metadata: {},
          created_at: "2024-01-02T00:00:00Z",
          updated_at: "2024-01-02T00:00:00Z",
        },
      ];
      mockFetch.mockResolvedValueOnce(mockResponse(200, { data: agents }));

      const result = await client.listAgents();

      expect(result).toEqual(agents);
      const lastCall = fetchCall();
      expect(lastCall[0]).toBe("http://localhost:8080/v1/agents");
      expect(lastCall[1].method).toBe("GET");
    });
  });

  describe("deleteAgent", () => {
    beforeEach(() => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    });

    it("deletes an agent by ID", async () => {
      mockFetch.mockResolvedValueOnce(mockNoContent());

      await client.deleteAgent("agent-to-delete");

      const lastCall = fetchCall();
      expect(lastCall[0]).toBe(
        "http://localhost:8080/v1/agents/agent-to-delete",
      );
      expect(lastCall[1].method).toBe("DELETE");
    });

    it("URL-encodes the agent ID", async () => {
      mockFetch.mockResolvedValueOnce(mockNoContent());

      await client.deleteAgent("agent/with spaces");

      const lastCall = fetchCall();
      expect(lastCall[0]).toBe(
        "http://localhost:8080/v1/agents/agent%2Fwith%20spaces",
      );
    });
  });

  // -----------------------------------------------------------------------
  // Temporal query
  // -----------------------------------------------------------------------

  describe("temporalQuery", () => {
    beforeEach(() => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    });

    it("queries decisions at a point in time", async () => {
      const decisions = [sampleDecision("test")];
      mockFetch.mockResolvedValueOnce(
        mockResponse(200, { data: { as_of: "2024-06-01T00:00:00Z", decisions } }),
      );

      const result = await client.temporalQuery("2024-06-01T00:00:00Z", {
        decision_type: "model",
      });

      expect(result).toEqual(decisions);
      const lastCall = fetchCall();
      expect(lastCall[0]).toBe(
        "http://localhost:8080/v1/query/temporal",
      );
      expect(lastCall[1].method).toBe("POST");
      const body = JSON.parse(lastCall[1].body);
      expect(body).toEqual({
        as_of: "2024-06-01T00:00:00Z",
        filters: { decision_type: "model" },
      });
    });

    it("queries without filters", async () => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, { data: [] }));

      await client.temporalQuery("2024-06-01T00:00:00Z");

      const lastCall = fetchCall();
      const body = JSON.parse(lastCall[1].body);
      expect(body).toEqual({ as_of: "2024-06-01T00:00:00Z" });
      expect(body.filters).toBeUndefined();
    });

    it("accepts a Date object and converts to ISO string", async () => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, { data: [] }));

      const date = new Date("2024-06-01T12:00:00.000Z");
      await client.temporalQuery(date);

      const lastCall = fetchCall();
      const body = JSON.parse(lastCall[1].body);
      expect(body.as_of).toBe("2024-06-01T12:00:00.000Z");
    });
  });

  // -----------------------------------------------------------------------
  // Agent history
  // -----------------------------------------------------------------------

  describe("agentHistory", () => {
    beforeEach(() => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    });

    it("fetches agent history with limit", async () => {
      const decisions = [sampleDecision("coder")];
      mockFetch.mockResolvedValueOnce(
        mockResponse(200, { data: { agent_id: "coder", decisions, total: 1, limit: 25, offset: 0 } }),
      );

      const result = await client.agentHistory("coder", 25);

      expect(result).toEqual(decisions);
      const lastCall = fetchCall();
      expect(lastCall[0]).toBe(
        "http://localhost:8080/v1/agents/coder/history?limit=25",
      );
      expect(lastCall[1].method).toBe("GET");
    });

    it("fetches agent history without limit", async () => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, { data: [] }));

      await client.agentHistory("planner");

      const lastCall = fetchCall();
      expect(lastCall[0]).toBe(
        "http://localhost:8080/v1/agents/planner/history",
      );
    });
  });

  // -----------------------------------------------------------------------
  // Grants
  // -----------------------------------------------------------------------

  describe("createGrant", () => {
    beforeEach(() => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    });

    it("creates a grant with all fields", async () => {
      const grant: Grant = {
        id: "grant-1",
        org_id: "org-1",
        grantor_id: "test-agent",
        grantee_id: "reader-agent",
        resource_type: "decision",
        resource_id: "dec-1",
        permission: "read",
        granted_at: "2024-01-01T00:00:00Z",
        expires_at: "2025-01-01T00:00:00Z",
      };
      mockFetch.mockResolvedValueOnce(mockResponse(200, { data: grant }));

      const result = await client.createGrant({
        granteeAgentId: "reader-agent",
        resourceType: "decision",
        resourceId: "dec-1",
        permission: "read",
        expiresAt: "2025-01-01T00:00:00Z",
      });

      expect(result).toEqual(grant);
      const lastCall = fetchCall();
      expect(lastCall[0]).toBe("http://localhost:8080/v1/grants");
      expect(lastCall[1].method).toBe("POST");
      const body = JSON.parse(lastCall[1].body);
      expect(body).toEqual({
        grantee_agent_id: "reader-agent",
        resource_type: "decision",
        resource_id: "dec-1",
        permission: "read",
        expires_at: "2025-01-01T00:00:00Z",
      });
    });

    it("creates a grant without optional fields", async () => {
      const grant: Grant = {
        id: "grant-2",
        org_id: "org-1",
        grantor_id: "test-agent",
        grantee_id: "other",
        resource_type: "run",
        permission: "write",
        granted_at: "2024-01-01T00:00:00Z",
      };
      mockFetch.mockResolvedValueOnce(mockResponse(200, { data: grant }));

      await client.createGrant({
        granteeAgentId: "other",
        resourceType: "run",
        permission: "write",
      });

      const lastCall = fetchCall();
      const body = JSON.parse(lastCall[1].body);
      expect(body.resource_id).toBeUndefined();
      expect(body.expires_at).toBeUndefined();
    });
  });

  describe("deleteGrant", () => {
    beforeEach(() => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    });

    it("deletes a grant by ID", async () => {
      mockFetch.mockResolvedValueOnce(mockNoContent());

      await client.deleteGrant("grant-123");

      const lastCall = fetchCall();
      expect(lastCall[0]).toBe(
        "http://localhost:8080/v1/grants/grant-123",
      );
      expect(lastCall[1].method).toBe("DELETE");
    });
  });

  // -----------------------------------------------------------------------
  // Conflicts
  // -----------------------------------------------------------------------

  it("preserves explicit cascade opt-out for resolution and adjudication", async () => {
    mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE))
      .mockResolvedValueOnce(mockResponse(200, { data: {} }))
      .mockResolvedValueOnce(mockResponse(200, { data: {} }));

    const winner = { winning_decision_id: "dec-a", cascade: false };
    await client.patchConflict("conflict", { status: "resolved", ...winner });
    await client.adjudicateConflict("conflict", { outcome: "retain A", ...winner });
    for (const [, init] of mockFetch.mock.calls.slice(1)) {
      expect(JSON.parse(init.body)).toMatchObject(winner);
    }
  });

  describe("listConflicts", () => {
    beforeEach(() => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    });

    it("lists conflicts without options", async () => {
      const conflicts: DecisionConflict[] = [
        {
          id: "conflict-1",
          status: "open",
          conflict_kind: "cross_agent",
          decision_a_id: "dec-1",
          decision_b_id: "dec-2",
          org_id: "00000000-0000-0000-0000-000000000000",
          agent_a: "planner",
          agent_b: "coder",
          run_a: "run-1",
          run_b: "run-2",
          decision_type: "architecture",
          outcome_a: "microservices",
          outcome_b: "monolith",
          confidence_a: 0.9,
          confidence_b: 0.85,
          decided_at_a: "2024-01-01T00:00:00Z",
          decided_at_b: "2024-01-02T00:00:00Z",
          detected_at: "2024-01-02T00:01:00Z",
        },
      ];
      mockFetch.mockResolvedValueOnce(
        mockResponse(200, { data: conflicts }),
      );

      const result = await client.listConflicts();

      expect(result).toEqual(conflicts);
      const lastCall = fetchCall();
      expect(lastCall[0]).toBe("http://localhost:8080/v1/conflicts");
      expect(lastCall[1].method).toBe("GET");
    });

    it("lists conflicts with all options", async () => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, { data: [] }));

      await client.listConflicts({
        decisionType: "model",
        limit: 10,
        offset: 5,
      });

      const lastCall = fetchCall();
      const url = lastCall[0] as string;
      expect(url).toContain("decision_type=model");
      expect(url).toContain("limit=10");
      expect(url).toContain("offset=5");
    });
  });

  // -----------------------------------------------------------------------
  // Integrity
  // -----------------------------------------------------------------------

  describe("verifyDecision", () => {
    beforeEach(() => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    });

    it("verifies a decision and returns VerifyResponse", async () => {
      const verifyResp = {
        decision_id: "dec-1",
        status: "verified",
        valid: true,
        content_hash: "sha256:abc123",
      };
      mockFetch.mockResolvedValueOnce(
        mockResponse(200, { data: verifyResp }),
      );

      const result = await client.verifyDecision("dec-1");

      expect(result.status).toBe("verified");
      expect(result.valid).toBe(true);
      expect(result.content_hash).toBe("sha256:abc123");
      const lastCall = fetchCall();
      expect(lastCall[0]).toBe("http://localhost:8080/v1/verify/dec-1");
      expect(lastCall[1].method).toBe("GET");
    });
  });

  describe("getDecisionRevisions", () => {
    beforeEach(() => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    });

    it("returns revision chain", async () => {
      const revisionsResp = {
        decision_id: "dec-1",
        revisions: [
          {
            id: "dec-1",
            run_id: "run-1",
            agent_id: "test",
            decision_type: "arch",
            outcome: "v1",
            confidence: 0.8,
            metadata: {},
            valid_from: "2024-01-01T00:00:00Z",
            transaction_time: "2024-01-01T00:00:00Z",
            created_at: "2024-01-01T00:00:00Z",
          },
          {
            id: "dec-2",
            run_id: "run-1",
            agent_id: "test",
            decision_type: "arch",
            outcome: "v2",
            confidence: 0.9,
            supersedes_id: "dec-1",
            metadata: {},
            valid_from: "2024-01-02T00:00:00Z",
            transaction_time: "2024-01-02T00:00:00Z",
            created_at: "2024-01-02T00:00:00Z",
          },
        ],
        count: 2,
      };
      mockFetch.mockResolvedValueOnce(
        mockResponse(200, { data: revisionsResp }),
      );

      const result = await client.getDecisionRevisions("dec-1");

      expect(result.count).toBe(2);
      expect(result.revisions).toHaveLength(2);
      const lastCall = fetchCall();
      expect(lastCall[0]).toBe(
        "http://localhost:8080/v1/decisions/dec-1/revisions",
      );
    });
  });

  describe("updateAgentTags", () => {
    beforeEach(() => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    });

    it("replaces agent tags and returns Agent", async () => {
      const agent: Agent = {
        id: "uuid-1",
        agent_id: "tagger",
        org_id: "org-1",
        name: "Tagger Agent",
        role: "agent",
        tags: ["backend", "infra"],
        metadata: {},
        created_at: "2024-01-01T00:00:00Z",
        updated_at: "2024-01-01T00:00:00Z",
      };
      mockFetch.mockResolvedValueOnce(mockResponse(200, { data: agent }));

      const result = await client.updateAgentTags("tagger", [
        "backend",
        "infra",
      ]);

      expect(result.tags).toEqual(["backend", "infra"]);
      const lastCall = fetchCall();
      expect(lastCall[0]).toBe(
        "http://localhost:8080/v1/agents/tagger/tags",
      );
      expect(lastCall[1].method).toBe("PATCH");
      const body = JSON.parse(lastCall[1].body);
      expect(body).toEqual({ tags: ["backend", "infra"] });
    });
  });

  // -----------------------------------------------------------------------
  // Health (no auth)
  // -----------------------------------------------------------------------

  describe("health", () => {
    it("returns health without authentication", async () => {
      const healthResp: HealthResponse = {
        status: "healthy",
        version: "0.1.0",
        postgres: "connected",
        qdrant: "connected",
        buffer_depth: 0,
        buffer_status: "ok",
        uptime_seconds: 3600,
      };
      // No token mock — health does not require auth.
      mockFetch.mockResolvedValueOnce(mockResponse(200, { data: healthResp }));

      const result = await client.health();

      expect(result).toEqual(healthResp);
      // Only one fetch call (no auth token request).
      expect(mockFetch).toHaveBeenCalledTimes(1);
      const lastCall = fetchCall(0);
      expect(lastCall[0]).toBe("http://localhost:8080/health");
      expect(lastCall[1].method).toBe("GET");
      // No Authorization header, but User-Agent is still sent.
      expect(lastCall[1].headers).toEqual({ "User-Agent": "akashi-typescript/0.2.0" });
      expect(lastCall[1].headers.Authorization).toBeUndefined();
    });

    it("returns health without qdrant field", async () => {
      const healthResp: HealthResponse = {
        status: "healthy",
        version: "0.1.0",
        postgres: "connected",
        buffer_depth: 12,
        buffer_status: "high",
        uptime_seconds: 120,
      };
      mockFetch.mockResolvedValueOnce(mockResponse(200, { data: healthResp }));

      const result = await client.health();

      expect(result.qdrant).toBeUndefined();
      expect(result.status).toBe("healthy");
    });

    it("throws on server error from health endpoint", async () => {
      mockFetch.mockResolvedValueOnce(
        mockResponse(503, { error: { message: "DB down" } }, false),
      );

      await expect(client.health()).rejects.toThrow(ServerError);
    });
  });

  // -----------------------------------------------------------------------
  // Error handling
  // -----------------------------------------------------------------------

  describe("error handling", () => {
    beforeEach(() => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    });

    it("maps 400 to ValidationError", async () => {
      mockFetch.mockResolvedValueOnce(
        mockResponse(400, { error: { message: "Invalid field" } }, false),
      );

      await expect(client.check("x")).rejects.toSatisfy((err: unknown) => {
        return (
          err instanceof ValidationError && err.message === "Invalid field"
        );
      });
    });

    it("maps 401 to AuthenticationError", async () => {
      mockFetch.mockResolvedValueOnce(
        mockResponse(401, { error: { message: "Bad token" } }, false),
      );

      await expect(client.check("x")).rejects.toThrow(AuthenticationError);
    });

    it("maps 403 to AuthorizationError", async () => {
      mockFetch.mockResolvedValueOnce(
        mockResponse(403, { error: { message: "No access" } }, false),
      );

      await expect(client.check("x")).rejects.toThrow(AuthorizationError);
    });

    it("maps 404 to NotFoundError", async () => {
      mockFetch.mockResolvedValueOnce(
        mockResponse(404, { error: { message: "Not found" } }, false),
      );

      await expect(client.check("x")).rejects.toThrow(NotFoundError);
    });

    it("maps 409 to ConflictError", async () => {
      mockFetch.mockResolvedValueOnce(
        mockResponse(409, { error: { message: "Duplicate" } }, false),
      );

      await expect(client.check("x")).rejects.toThrow(ConflictError);
    });

    it("maps 429 to RateLimitError", async () => {
      mockFetch.mockResolvedValueOnce(
        mockResponse(429, { error: { message: "Too many requests" } }, false),
      );

      await expect(client.check("x")).rejects.toSatisfy((err: unknown) => {
        return (
          err instanceof RateLimitError &&
          err.message === "Too many requests" &&
          err.statusCode === 429
        );
      });
    });

    it("maps 429 with default message", async () => {
      mockFetch.mockResolvedValueOnce(mockResponse(429, {}, false));

      await expect(client.check("x")).rejects.toSatisfy((err: unknown) => {
        return (
          err instanceof RateLimitError &&
          err.message === "Rate limit exceeded"
        );
      });
    });

    it("maps 5xx to ServerError", async () => {
      mockFetch.mockResolvedValueOnce(
        mockResponse(503, { error: { message: "Overloaded" } }, false),
      );

      await expect(client.check("x")).rejects.toThrow(ServerError);
    });

    it("maps unknown 4xx to AkashiError", async () => {
      mockFetch.mockResolvedValueOnce(mockResponse(418, {}, false));

      await expect(client.check("x")).rejects.toThrow(AkashiError);
    });

    it("uses fallback message when body has no error", async () => {
      mockFetch.mockResolvedValueOnce(mockResponse(401, {}, false));

      try {
        await client.check("x");
      } catch (e) {
        expect(e).toBeInstanceOf(AuthenticationError);
        expect((e as Error).message).toBe("Authentication failed");
      }
    });
  });

  // -----------------------------------------------------------------------
  // Assessments (spec 29)
  // -----------------------------------------------------------------------

  describe("assess", () => {
    beforeEach(() => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    });

    it("records an assessment and returns AssessResponse", async () => {
      const resp: AssessResponse = {
        id: "assess-1",
        decision_id: "dec-1",
        org_id: "org-1",
        assessor_agent_id: "test-agent",
        source: "manual",
        outcome: "correct",
        notes: "all tests passed",
        created_at: "2024-01-01T00:00:00Z",
      };
      mockFetch.mockResolvedValueOnce(mockResponse(201, { data: resp }));

      const result = await client.assess("dec-1", {
        outcome: "correct",
        notes: "all tests passed",
      });

      expect(result).toEqual(resp);
      const lastCall = fetchCall();
      expect(lastCall[0]).toBe(
        "http://localhost:8080/v1/decisions/dec-1/assess",
      );
      expect(lastCall[1].method).toBe("POST");
      const body = JSON.parse(lastCall[1].body);
      expect(body).toEqual({ outcome: "correct", notes: "all tests passed" });
    });

    it("sends assess without notes", async () => {
      const resp: AssessResponse = {
        id: "assess-2",
        decision_id: "dec-2",
        org_id: "org-1",
        assessor_agent_id: "test-agent",
        source: "manual",
        outcome: "incorrect",
        created_at: "2024-01-01T00:00:00Z",
      };
      mockFetch.mockResolvedValueOnce(mockResponse(201, { data: resp }));

      await client.assess("dec-2", { outcome: "incorrect" });

      const lastCall = fetchCall();
      const body = JSON.parse(lastCall[1].body);
      expect(body.notes).toBeUndefined();
      expect(body.outcome).toBe("incorrect");
    });

    it("URL-encodes the decision ID", async () => {
      mockFetch.mockResolvedValueOnce(
        mockResponse(201, {
          data: {
            id: "a",
            decision_id: "d",
            org_id: "o",
            assessor_agent_id: "test-agent",
            source: "manual",
            outcome: "correct",
            created_at: "2024-01-01T00:00:00Z",
          },
        }),
      );

      await client.assess("decision/with spaces", { outcome: "correct" });

      const lastCall = fetchCall();
      expect(lastCall[0]).toBe(
        "http://localhost:8080/v1/decisions/decision%2Fwith%20spaces/assess",
      );
    });
  });

  describe("listAssessments", () => {
    beforeEach(() => {
      mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
    });

    it("returns assessment history newest-first", async () => {
      const assessments: AssessResponse[] = [
        {
          id: "assess-1",
          decision_id: "dec-1",
          org_id: "org-1",
          assessor_agent_id: "reviewer",
          source: "manual",
          outcome: "partially_correct",
          notes: "needs more evidence",
          created_at: "2024-01-02T00:00:00Z",
        },
        {
          id: "assess-0",
          decision_id: "dec-1",
          org_id: "org-1",
          assessor_agent_id: "reviewer",
          source: "manual",
          outcome: "correct",
          notes: "updated verdict",
          created_at: "2024-01-01T00:00:00Z",
        },
      ];
      mockFetch.mockResolvedValueOnce(
        mockResponse(200, {
          data: {
            decision_id: "dec-1",
            summary: { total: 1, correct: 0, incorrect: 0, partially_correct: 1 },
            assessments,
            count: 2,
          },
        }),
      );

      const result = await client.listAssessments("dec-1");

      expect(result.map(row => row.outcome)).toEqual(["partially_correct", "correct"]);
      const lastCall = fetchCall();
      expect(lastCall[0]).toBe(
        "http://localhost:8080/v1/decisions/dec-1/assessments",
      );
      expect(lastCall[1].method).toBe("GET");
    });

    it("returns empty array when no assessments", async () => {
      mockFetch.mockResolvedValueOnce(
        mockResponse(200, {
          data: {
            decision_id: "dec-99",
            summary: { total: 0, correct: 0, incorrect: 0, partially_correct: 0 },
            assessments: [],
            count: 0,
          },
        }),
      );

      const result = await client.listAssessments("dec-99");
      expect(result).toEqual([]);
    });
  });

  // -----------------------------------------------------------------------
  // decision_type normalization (issue #254)
  // -----------------------------------------------------------------------

  describe("trace decision_type normalization", () => {
    it("lowercases and trims decision_type before sending", async () => {
      const cases: Array<[string, string]> = [
        ["Architecture", "architecture"],
        ["  SECURITY  ", "security"],
        ["Trade_Off", "trade_off"],
        ["code_review", "code_review"],
      ];

      for (const [raw, want] of cases) {
        mockFetch.mockReset();
        mockFetch
          .mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE))
          .mockResolvedValueOnce(
            mockResponse(200, {
              data: { run_id: "r", decision_id: "d", event_count: 1 },
            }),
          );

        await client.trace({
          decisionType: raw,
          outcome: "chose option",
          confidence: 0.8,
        });

        const traceCall = fetchCall();
        const body = JSON.parse(traceCall[1].body);
        expect(body.decision.decision_type).toBe(want);
      }
    });
  });
});

describe("withAkashi middleware", () => {
  beforeEach(() => {
    mockFetch.mockReset();
  });

  it("calls check, executes function, and traces result", async () => {
    // Token, check, trace.
    mockFetch
      .mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE))
      .mockResolvedValueOnce(
        mockResponse(200, {
          data: { has_precedent: false, decisions: [] },
        }),
      )
      .mockResolvedValueOnce(
        mockResponse(200, { data: { run_id: "r", decision_id: "d" } }),
      );

    const client = new AkashiClient({
      baseUrl: "http://localhost:8080",
      agentId: "agent",
      apiKey: "key",
    });

    const result = await withAkashi(
      client,
      "model_selection",
      async (checkResult: CheckResponse) => {
        expect(checkResult.has_precedent).toBe(false);
        return {
          value: "gpt-4o",
          toTrace: (): TraceRequest => ({
            decisionType: "model_selection",
            outcome: "chose gpt-4o",
            confidence: 0.85,
          }),
        };
      },
    );

    expect(result.value).toBe("gpt-4o");
    expect(mockFetch).toHaveBeenCalledTimes(3);

    // Verify trace was called with correct body.
    const traceCall = fetchCall(2);
    expect(traceCall[0]).toBe("http://localhost:8080/v1/trace");
    const body = JSON.parse(traceCall[1].body);
    expect(body.decision.decision_type).toBe("model_selection");
    expect(body.decision.outcome).toBe("chose gpt-4o");
  });

  it("does not trace if function throws", async () => {
    mockFetch
      .mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE))
      .mockResolvedValueOnce(
        mockResponse(200, { data: { has_precedent: false, decisions: [] } }),
      );

    const client = new AkashiClient({
      baseUrl: "http://localhost:8080",
      agentId: "agent",
      apiKey: "key",
    });

    await expect(
      withAkashi(client, "test", async () => {
        throw new Error("boom");
      }),
    ).rejects.toThrow("boom");

    // Only token + check, no trace.
    expect(mockFetch).toHaveBeenCalledTimes(2);
  });
});

describe("error classes", () => {
  it("AkashiError sets name and statusCode", () => {
    const err = new AkashiError("test", 500);
    expect(err.name).toBe("AkashiError");
    expect(err.statusCode).toBe(500);
    expect(err.message).toBe("test");
  });

  it("AuthenticationError defaults message", () => {
    const err = new AuthenticationError();
    expect(err.message).toBe("Authentication failed");
    expect(err.statusCode).toBe(401);
  });

  it("RateLimitError defaults message", () => {
    const err = new RateLimitError();
    expect(err.message).toBe("Rate limit exceeded");
    expect(err.statusCode).toBe(429);
    expect(err.name).toBe("RateLimitError");
  });

  it("RateLimitError accepts custom message", () => {
    const err = new RateLimitError("slow down");
    expect(err.message).toBe("slow down");
    expect(err.statusCode).toBe(429);
  });

  it("ServerError takes status code", () => {
    const err = new ServerError(502, "Bad gateway");
    expect(err.statusCode).toBe(502);
    expect(err.message).toBe("Bad gateway");
  });
});

describe("lineage, trace health, and review endpoints", () => {
  beforeEach(() => {
    mockFetch.mockReset();
    mockFetch.mockResolvedValueOnce(mockResponse(200, TOKEN_RESPONSE));
  });

  it("parses lineage, trace health, pending assessments, changes, preview, batches, undo, suggestions, and proof", async () => {
    const c = new AkashiClient({
      baseUrl: "http://localhost:8080",
      agentId: "agent-1",
      apiKey: "secret",
      maxRetries: 0,
    });
    mockFetch
      .mockResolvedValueOnce(mockResponse(200, {
        data: {
          decision_id: "dec-1",
          preceded_by: { id: "dec-0", decision_type: "arch", outcome: "old", confidence: 0.8, agent_id: "a", valid_from: "2026-01-01T00:00:00Z" },
          cited_by: [],
          cited_by_has_more: true,
        },
      }))
      .mockResolvedValueOnce(mockResponse(200, {
        data: { status: "healthy", completeness: { total_decisions: 5, avg_completeness: 0.8, below_half: 0, below_third: 0, with_reasoning: 5, reasoning_pct: 100, with_alternatives: 5, alternatives_pct: 100 }, evidence: { total_decisions: 5, total_records: 5, avg_per_decision: 1, with_evidence: 5, without_evidence: 0, coverage_pct: 100 }, gaps: [] },
      }))
      .mockResolvedValueOnce(mockResponse(200, { data: { decisions: [], count: 0 } }))
      .mockResolvedValueOnce(mockResponse(200, { data: { decisions: [] } }))
      .mockResolvedValueOnce(mockResponse(200, { data: { token: "tok-p", related: [] } }))
      .mockResolvedValueOnce(mockResponse(200, { data: [] }))
      .mockResolvedValueOnce(mockResponse(200, { data: { reopened: 1, skipped: 0 } }))
      .mockResolvedValueOnce(mockResponse(200, { data: [] }))
      .mockResolvedValueOnce(mockResponse(200, {
        data: { decision_id: "dec-1", content_hash: "h", proof_id: "p", root_hash: "r", batch_start: "2026-01-01T00:00:00Z", batch_end: "2026-01-01T00:00:00Z", proof_path: [], verified: true },
      }));

    const lineage = await c.getDecisionLineage("dec-1");
    expect(lineage.preceded_by?.id).toBe("dec-0");
    expect(lineage.cited_by_has_more).toBe(true);

    const health = await c.getTraceHealth();
    expect(health.status).toBe("healthy");
    expect(health.completeness?.total_decisions).toBe(5);

    expect((await c.listPendingAssessments({ project: "core" })).count).toBe(0);
    expect(await c.getChanges("2026-01-01T00:00:00Z", "2026-01-02T00:00:00Z")).toEqual({ decisions: [] });
    expect((await c.previewConflictResolution("c-1", { winningDecisionId: "dec-1" })).token).toBe("tok-p");
    expect(await c.listResolutionBatches()).toEqual([]);
    expect((await c.undoResolutionBatch("b-1")).reopened).toBe(1);
    expect(await c.listSupersedesSuggestions({ limit: 5 })).toEqual([]);
    expect((await c.getIntegrityProof("dec-1")).verified).toBe(true);
  });
});

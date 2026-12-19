import userEvent from "@testing-library/user-event";
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { screen, waitFor } from "@testing-library/react";
import { renderWithProviders } from "@/test/test-utils";
import Dashboard from "./Dashboard";

function mockFetchResponses(responses: Record<string, unknown>) {
  vi.stubGlobal(
    "fetch",
    vi.fn().mockImplementation((url: string) => {
      for (const [pattern, data] of Object.entries(responses)) {
        if (url.includes(pattern)) {
          return Promise.resolve({
            ok: true,
            json: () => Promise.resolve(data),
          });
        }
      }
      return Promise.resolve({
        ok: true,
        json: () => Promise.resolve({ data: null }),
      });
    }),
  );
}

describe("Dashboard", () => {
  beforeEach(() => {
    // Auth the user so the API module attaches a token.
    localStorage.setItem("akashi_token", "test-token");
    localStorage.setItem("akashi_agent_id", "admin");
    localStorage.setItem(
      "akashi_expires_at",
      new Date(Date.now() + 3600_000).toISOString(),
    );
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("renders dashboard heading", () => {
    mockFetchResponses({});
    renderWithProviders(<Dashboard />);
    expect(screen.getByText("Dashboard")).toBeInTheDocument();
  });

  it("shows metric cards", () => {
    mockFetchResponses({});
    renderWithProviders(<Dashboard />);
    expect(screen.getByText("Decisions")).toBeInTheDocument();
    expect(screen.getByText("Active Agents")).toBeInTheDocument();
    expect(screen.getByText("Open Conflicts")).toBeInTheDocument();
    expect(screen.getByText("Evidence coverage")).toBeInTheDocument();
  });

  it("shows one-day trends and sub-minute resolution times without requiring hover", async () => {
    const date = "2026-01-04";
    mockFetchResponses({
      "/v1/query": {
        data: [{ created_at: date, decision_type: "test", agent_id: "test-agent", completeness_score: 0.49 }],
        total: 1,
      },
      "/v1/decisions/recent": { data: [] },
      "/v1/conflicts/analytics": {
        data: { summary: { mean_time_to_resolution_hours: 0.005 }, trend: [{ date, detected: 3, resolved: 2 }] },
      },
    });
    renderWithProviders(<Dashboard />);
    expect(await screen.findByText("1 decision")).toBeVisible();
    expect(screen.queryByText("49% complete")).not.toBeInTheDocument();
    expect(screen.getByText("3 detected · 2 resolved")).toBeVisible();
    expect(screen.getByText("18s")).toBeVisible();
    expect(screen.getByRole("link", { name: "Open Conflicts" })).toHaveAttribute("href", "/conflicts");
  });

  it("distinguishes a failed dashboard from empty history and supports retry", async () => {
    const user = userEvent.setup();
    let available = false;
    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      if (!available) return new Response(null, { status: 503 });
      if (url.includes("/analytics")) return Response.json({ data: {
        summary: {}, trend: [
          { date: "2026-01-04", detected: 0, resolved: 0 },
          { date: "2026-01-05", detected: 0, resolved: 0 },
        ],
      } });
      if (url.includes("trace-health")) return Response.json({ data: { conflicts: { open_groups: 0 } } });
      return Response.json({ data: [], total: 0 });
    }));
    renderWithProviders(<Dashboard />);
    expect(await screen.findByRole("alert")).toHaveTextContent(/data is unavailable/);
    await waitFor(() => expect(screen.getByRole("alert")).toHaveTextContent("recent decisions"));
    expect(screen.queryByText("No conflicts detected.")).toBeNull();
    expect(screen.queryByText("No decisions recorded yet.")).toBeNull();
    expect(screen.queryByText("No agent activity yet.")).toBeNull();
    expect(screen.queryByText("No data yet.")).toBeNull();
    available = true;
    await user.click(screen.getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());
    expect(await screen.findByText("No detections or resolutions in these daily totals.")).toBeVisible();
    expect(screen.getByText("No decisions recorded yet.")).toBeVisible();
    const period = screen.getByRole("button", { name: "7d" });
    expect(period).toHaveAttribute("aria-pressed", "false");
    await user.click(period);
    expect(period).toHaveAttribute("aria-pressed", "true");
  });

  it("keeps keyboard focus during a partial retry and treats restricted metrics separately", async () => {
    const user = userEvent.setup();
    let complete!: (response: Response) => void;
    const retry = new Promise<Response>(resolve => { complete = resolve; });
    let recentCalls = 0;
    let healthCalls = 0;
    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      if (url.includes("trace-health")) {
        healthCalls++;
        return new Response(null, { status: 403 });
      }
      if (url.includes("/decisions/recent")) {
        return ++recentCalls === 1 ? new Response(null, { status: 503 }) : retry;
      }
      if (url.includes("/analytics")) return Response.json({ data: { summary: {}, trend: [] } });
      return Response.json({ data: [], total: 42 });
    }));
    renderWithProviders(<Dashboard />);
    expect(await screen.findByText("Admin only")).toBeVisible();
    expect(await screen.findByText("42")).toBeVisible();
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("recent decisions");
    expect(alert).not.toHaveTextContent("trace health");
    const button = screen.getByRole("button", { name: "Retry" });
    button.focus();
    await user.keyboard("{Enter}");
    expect(button).toHaveFocus();
    expect(button).toHaveAttribute("aria-disabled", "true");
    expect(screen.getByRole("status")).toHaveTextContent("Retrying dashboard requests");
    await user.keyboard("{Enter}");
    complete(Response.json({ data: [], total: 0 }));
    expect(await screen.findByText("Dashboard loaded.")).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "Dashboard" })).toHaveFocus();
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
    expect(healthCalls).toBe(1);
    expect(recentCalls).toBe(2);
  });

  it("displays decision count from API", async () => {
    const decision = {
      id: "d1",
      run_id: "r1",
      agent_id: "coder",
      org_id: "org1",
      decision_type: "architecture",
      outcome: "Use PostgreSQL",
      confidence: 0.9,
      reasoning: null,
      completeness_score: 0.8,
      outcome_score: null,
      precedent_ref: null,
      valid_from: "2025-06-01T00:00:00Z",
      valid_to: null,
      transaction_time: "2025-06-01T00:00:00Z",
      created_at: "2025-06-01T00:00:00Z",
      metadata: null,
    };

    mockFetchResponses({
      "/v1/query": {
        data: [decision],
        total: 42,
        has_more: true,
        limit: 500,
        offset: 0,
      },
      "/v1/decisions/recent": {
        data: [decision],
        total: 42,
        has_more: true,
        limit: 10,
        offset: 0,
      },
      "/v1/agents": {
        data: { agents: [{ agent_id: "coder", name: "Coder" }] },
        meta: { request_id: "r1", timestamp: "now" },
      },
      "/v1/trace-health": {
        data: {
          status: "healthy",
          completeness: {
            total_decisions: 42,
            avg_completeness: 0.85,
            below_half: 2,
            below_third: 0,
            with_reasoning: 40,
            reasoning_pct: 95,
            with_alternatives: 30,
            alternatives_pct: 71,
          },
          evidence: {
            total_decisions: 42,
            total_records: 10,
            avg_per_decision: 0.24,
            with_evidence: 10,
            without_evidence: 32,
            coverage_pct: 24,
          },
          gaps: [],
        },
        meta: { request_id: "r1", timestamp: "now" },
      },
    });

    renderWithProviders(<Dashboard />);

    await waitFor(() => {
      expect(screen.getByText("42")).toBeInTheDocument();
    });
  });

  it("displays open_groups from traceHealth.conflicts and open_individual context", async () => {
    mockFetchResponses({
      "/v1/query": {
        data: [],
        total: 10,
        has_more: false,
        limit: 500,
        offset: 0,
      },
      "/v1/decisions/recent": {
        data: [],
        total: 10,
        has_more: false,
        limit: 5,
        offset: 0,
      },
      "/v1/trace-health": {
        data: {
          status: "needs_attention",
          completeness: {
            total_decisions: 10,
            avg_completeness: 0.8,
            below_half: 0,
            below_third: 0,
            with_reasoning: 10,
            reasoning_pct: 100,
            with_alternatives: 8,
            alternatives_pct: 80,
          },
          evidence: {
            total_decisions: 10,
            total_records: 5,
            avg_per_decision: 0.5,
            with_evidence: 5,
            without_evidence: 5,
            coverage_pct: 50,
          },
          conflicts: {
            total_groups: 9,
            open_groups: 7,
            total_individual: 25,
            open_individual: 19,
            resolved: 4,
            false_positive: 2,
            resolved_pct: 24,
          },
          gaps: [],
        },
        meta: { request_id: "r1", timestamp: "now" },
      },
    });

    renderWithProviders(<Dashboard />);

    await waitFor(() => {
      expect(screen.getByText("7")).toBeInTheDocument();
      expect(screen.getByText("19 pairs across groups")).toBeInTheDocument();
    });
  });

  it("does not mutate analytics.by_agent_pair in place during render", async () => {
    const frozenPairs = Object.freeze([
      { agent_a: "alpha", agent_b: "beta", count: 2, open: 1, resolved: 1 },
      { agent_a: "gamma", agent_b: "delta", count: 8, open: 5, resolved: 3 },
    ]);

    mockFetchResponses({
      "/v1/query": {
        data: [],
        total: 0,
        has_more: false,
        limit: 500,
        offset: 0,
      },
      "/v1/decisions/recent": {
        data: [],
        total: 0,
        has_more: false,
        limit: 5,
        offset: 0,
      },
      "/v1/conflicts/analytics": {
        data: {
          period: { start: "2026-01-01", end: "2026-01-31" },
          summary: {
            total_detected: 10,
            total_resolved: 4,
            mean_time_to_resolution_hours: 2.5,
            false_positive_rate: 0.1,
          },
          by_agent_pair: frozenPairs,
          by_decision_type: [],
          by_severity: [],
          trend: [],
        },
        meta: { request_id: "r1", timestamp: "now" },
      },
    });

    renderWithProviders(<Dashboard />);

    await waitFor(() => {
      expect(screen.getByText("gamma")).toBeInTheDocument();
      expect(screen.getByText("alpha")).toBeInTheDocument();
    });
    // Original order in frozenPairs remains untouched.
    expect(frozenPairs[0].agent_a).toBe("alpha");
    expect(frozenPairs[1].agent_a).toBe("gamma");
  });

  it("shows empty state when no decisions exist", async () => {
    mockFetchResponses({
      "/v1/decisions/recent": {
        data: [],
        total: 0,
        has_more: false,
        limit: 10,
        offset: 0,
      },
      "/v1/agents": {
        data: { agents: [] },
        meta: { request_id: "r1", timestamp: "now" },
      },
      "/v1/trace-health": {
        data: {
          status: "insufficient_data",
          completeness: {
            total_decisions: 0,
            avg_completeness: 0,
            below_half: 0,
            below_third: 0,
            with_reasoning: 0,
            reasoning_pct: 0,
            with_alternatives: 0,
            alternatives_pct: 0,
          },
          evidence: {
            total_decisions: 0,
            total_records: 0,
            avg_per_decision: 0,
            with_evidence: 0,
            without_evidence: 0,
            coverage_pct: 0,
          },
          gaps: ["Start tracing decisions to see health metrics"],
        },
        meta: { request_id: "r1", timestamp: "now" },
      },
    });

    renderWithProviders(<Dashboard />);

    await waitFor(() => {
      expect(
        screen.getByText("No decisions recorded yet."),
      ).toBeInTheDocument();
    });
  });

  it("uses server-aggregated traceHealth metrics instead of truncating to the sampled decisions list", async () => {
    const sampleDecision = {
      id: "d1",
      run_id: "r1",
      agent_id: "agent-a",
      org_id: "org1",
      decision_type: "architecture",
      outcome: "Use Postgres",
      confidence: 0.9,
      reasoning: "ACID compliance",
      completeness_score: 0.9,
      outcome_score: null,
      precedent_ref: null,
      valid_from: "2026-06-01T00:00:00Z",
      valid_to: null,
      transaction_time: "2026-06-01T00:00:00Z",
      created_at: "2026-06-01T00:00:00Z",
      metadata: null,
      alternatives: [],
      evidence: [],
    };

    mockFetchResponses({
      "/v1/query": {
        // Only 1 sampled decision returned, even though org has 12,450 total.
        data: [sampleDecision],
        total: 12450,
        has_more: true,
        limit: 500,
        offset: 0,
      },
      "/v1/decisions/recent": {
        data: [sampleDecision],
        total: 12450,
        has_more: true,
        limit: 5,
        offset: 0,
      },
      "/v1/trace-health": {
        data: {
          status: "healthy",
          completeness: {
            total_decisions: 12450,
            avg_completeness: 0.84,
            below_half: 120,
            below_third: 15,
            with_reasoning: 11205,
            reasoning_pct: 90,
            with_alternatives: 8715,
            alternatives_pct: 70,
          },
          evidence: {
            total_decisions: 12450,
            total_records: 9000,
            avg_per_decision: 0.72,
            with_evidence: 6225,
            without_evidence: 6225,
            coverage_pct: 50,
          },
          confidence_distribution: {
            total_decisions: 12450,
            avg_confidence: 0.78,
            median_confidence: 0.8,
            by_agent: [
              {
                agent_id: "agent-a",
                avg_confidence: 0.82,
                min_confidence: 0.4,
                max_confidence: 0.98,
                decision_count: 6500,
              },
              {
                agent_id: "agent-b",
                avg_confidence: 0.75,
                min_confidence: 0.3,
                max_confidence: 0.95,
                decision_count: 3200,
              },
              {
                agent_id: "agent-c",
                avg_confidence: 0.71,
                min_confidence: 0.5,
                max_confidence: 0.9,
                decision_count: 2000,
              },
              {
                agent_id: "agent-d",
                avg_confidence: 0.88,
                min_confidence: 0.6,
                max_confidence: 0.99,
                decision_count: 750,
              },
            ],
          },
          completeness_by_type: [
            {
              decision_type: "architecture",
              count: 7200,
              avg_completeness: 0.88,
              expected_min: 0.7,
              status: "healthy",
            },
            {
              decision_type: "security",
              count: 5250,
              avg_completeness: 0.79,
              expected_min: 0.75,
              status: "healthy",
            },
          ],
          gaps: [],
        },
        meta: { request_id: "r1", timestamp: "now" },
      },
    });

    renderWithProviders(<Dashboard />);

    await waitFor(() => {
      // Total decisions from traceHealth.completeness.total_decisions
      expect(screen.getByText("12,450")).toBeInTheDocument();
      // Active agents count from confidence_distribution.by_agent (4, not 1 from sample)
      expect(screen.getByText("4")).toBeInTheDocument();
      // Recorded context uses server totals, not the one-item sample.
      expect(screen.getByText("11,205/12,450 (90%)")).toBeInTheDocument();
      expect(screen.getByText("8,715/12,450 (70%)")).toBeInTheDocument();
      expect(screen.getByText("6,225 of 12,450 decisions have evidence")).toBeVisible();
      expect(screen.queryByText("Healthy")).not.toBeInTheDocument();
      expect(screen.getByText("6,225/12,450 (50%)")).toBeInTheDocument();
      // Decision Types from completeness_by_type
      expect(screen.getByText("7,200")).toBeInTheDocument();
      expect(screen.getByText("5,250")).toBeInTheDocument();
      // Agent Scorecard includes agents beyond the sample with full counts
      expect(screen.getByText("agent-b")).toBeInTheDocument();
      expect(screen.getByText("agent-d")).toBeInTheDocument();
      expect(screen.getByText("6,500")).toBeInTheDocument();
      expect(screen.getByText("3,200")).toBeInTheDocument();
    });
  });
});

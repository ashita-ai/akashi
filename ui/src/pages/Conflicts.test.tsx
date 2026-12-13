import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";
import { AuthProvider } from "@/lib/auth";
import { renderWithProviders } from "@/test/test-utils";
import Conflicts, { ConflictGroupCard } from "./Conflicts";
import type { ConflictGroup, DecisionConflict } from "@/types/api";

function makeConflict(overrides: Partial<DecisionConflict> = {}): DecisionConflict {
  return {
    id: "c1",
    conflict_kind: "cross_agent",
    decision_a_id: "dec-a",
    decision_b_id: "dec-b",
    org_id: "org-1",
    agent_a: "agent-alpha",
    agent_b: "agent-beta",
    run_a: "run-a",
    run_b: "run-b",
    decision_type: "architecture",
    outcome_a: "Alpha outcome",
    outcome_b: "Beta outcome",
    confidence_a: 0.9,
    confidence_b: 0.85,
    reasoning_a: null,
    reasoning_b: null,
    decided_at_a: "2026-06-01T10:00:00Z",
    decided_at_b: "2026-06-01T11:00:00Z",
    detected_at: "2026-06-01T12:00:00Z",
    explanation: "Agents chose incompatible databases.",
    category: "strategic",
    severity: "high",
    status: "open",
    resolved_by: null,
    resolved_at: null,
    resolution_note: null,
    winning_decision_id: null,
    ...overrides,
  };
}

describe("ConflictGroupCard", () => {
  it("aligns outcomes and links when representative pair has reversed agent order", async () => {
    const user = userEvent.setup();
    // Group order: agent-alpha vs agent-beta
    // Representative stored reversed: agent_a = agent-beta, agent_b = agent-alpha
    const reversedRep = makeConflict({
      agent_a: "agent-beta",
      agent_b: "agent-alpha",
      decision_a_id: "dec-beta",
      decision_b_id: "dec-alpha",
      run_a: "run-beta",
      run_b: "run-alpha",
      outcome_a: "Use DynamoDB (from beta)",
      outcome_b: "Use PostgreSQL (from alpha)",
      status: "resolved",
      disputed_question: "Which primary database should store decisions?",
      scoring_method: "binding_v1",
    });

    const group: ConflictGroup = {
      id: "g1",
      agent_a: "agent-alpha",
      agent_b: "agent-beta",
      conflict_kind: "cross_agent",
      decision_type: "architecture",
      first_detected_at: "2026-06-01T10:00:00Z",
      last_detected_at: "2026-06-01T12:00:00Z",
      conflict_count: 1,
      open_count: 0,
      representative: reversedRep,
      open_conflicts: [],
    };

    renderWithProviders(
      <ConflictGroupCard group={group} onAdjudicate={vi.fn()} />,
    );

    // Disputed question and scoring method badge are surfaced prominently.
    expect(
      screen.getByText("Which primary database should store decisions?"),
    ).toBeInTheDocument();
    expect(screen.getByText("Exact binding")).toBeInTheDocument();

    // Verify summary rows attribute each outcome to the correct agent!
    const alphaOutcome = screen.getByText("Use PostgreSQL (from alpha)");
    const betaOutcome = screen.getByText("Use DynamoDB (from beta)");
    expect(within(alphaOutcome.parentElement!).getByText("agent-alpha")).toBeInTheDocument();
    expect(within(betaOutcome.parentElement!).getByText("agent-beta")).toBeInTheDocument();

    // Expand resolved group card and verify left/right links & agent attribution are aligned too.
    await user.click(screen.getByRole("button", { name: "Expand" }));
    const links = screen.getAllByRole("link");
    expect(links).toHaveLength(2);
    expect(links[0]).toHaveAttribute("href", "/decisions/run-alpha");
    expect(within(links[0]!).getByText("agent-alpha")).toBeInTheDocument();
    expect(within(links[0]!).getByText("Use PostgreSQL (from alpha)")).toBeInTheDocument();
    expect(links[1]).toHaveAttribute("href", "/decisions/run-beta");
    expect(within(links[1]!).getByText("agent-beta")).toBeInTheDocument();
    expect(within(links[1]!).getByText("Use DynamoDB (from beta)")).toBeInTheDocument();
  });

  it("shows LLM badge when scoring_method is llm_v2", () => {
    const rep = makeConflict({ scoring_method: "llm_v2" });
    const group: ConflictGroup = {
      id: "g2",
      agent_a: "agent-alpha",
      agent_b: "agent-beta",
      conflict_kind: "cross_agent",
      decision_type: "architecture",
      first_detected_at: "2026-06-01T10:00:00Z",
      last_detected_at: "2026-06-01T12:00:00Z",
      conflict_count: 1,
      open_count: 1,
      representative: rep,
      open_conflicts: [rep],
    };

    renderWithProviders(
      <ConflictGroupCard group={group} onAdjudicate={vi.fn()} />,
    );

    expect(screen.getByText("LLM")).toBeInTheDocument();
  });
});

describe("Conflicts page", () => {
  beforeEach(() => {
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

  it("shows error state with retry instead of green empty state when API fails", async () => {
    const user = userEvent.setup();
    let callCount = 0;

    vi.stubGlobal(
      "fetch",
      vi.fn().mockImplementation((url: string) => {
        if (url.includes("/v1/conflict-groups")) {
          callCount += 1;
          if (callCount === 1) {
            return Promise.resolve({
              ok: false,
              status: 500,
              json: () =>
                Promise.resolve({
                  error: { code: "INTERNAL_ERROR", message: "Database unavailable" },
                }),
            });
          }
          return Promise.resolve({
            ok: true,
            json: () =>
              Promise.resolve({
                data: [],
                total: 0,
                has_more: false,
                limit: 25,
                offset: 0,
              }),
          });
        }
        return Promise.resolve({
          ok: true,
          json: () => Promise.resolve({ data: { agents: [] } }),
        });
      }),
    );

    renderWithProviders(<Conflicts />);

    await waitFor(() => {
      expect(screen.getByRole("alert")).toBeInTheDocument();
    });
    expect(screen.getByText("Failed to load conflicts")).toBeInTheDocument();
    expect(screen.getByText("Database unavailable")).toBeInTheDocument();
    expect(
      screen.queryByText("All agents are in agreement."),
    ).not.toBeInTheDocument();

    // Clicking Retry refetches and recovers.
    await user.click(screen.getByRole("button", { name: /Retry/i }));
    await waitFor(() => {
      expect(screen.getByText("All agents are in agreement.")).toBeInTheDocument();
    });
  });

  it("guards invalid ?page= query params from producing NaN or negative offsets", async () => {
    const fetchedUrls: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn().mockImplementation((url: string) => {
        fetchedUrls.push(url);
        if (url.includes("/v1/conflict-groups")) {
          return Promise.resolve({
            ok: true,
            json: () =>
              Promise.resolve({
                data: [],
                total: 0,
                has_more: false,
                limit: 25,
                offset: 0,
              }),
          });
        }
        return Promise.resolve({
          ok: true,
          json: () => Promise.resolve({ data: { agents: [] } }),
        });
      }),
    );

    renderWithProviders(<Conflicts />, { initialEntries: ["/conflicts?page=abc"] });

    await waitFor(() => {
      expect(
        fetchedUrls.some((u) => u.includes("/v1/conflict-groups")),
      ).toBe(true);
    });
    const groupUrl = fetchedUrls.find((u) => u.includes("/v1/conflict-groups"))!;
    expect(groupUrl).not.toContain("NaN");
    expect(groupUrl).not.toContain("offset=-");
  });

  it("invalidates dashboard, conflict-detail, conflicts, and conflict-groups after adjudication", async () => {
    const user = userEvent.setup();
    const rep = makeConflict({ id: "c-adj" });
    const group: ConflictGroup = {
      id: "g-adj",
      agent_a: "agent-alpha",
      agent_b: "agent-beta",
      conflict_kind: "cross_agent",
      decision_type: "architecture",
      first_detected_at: "2026-06-01T10:00:00Z",
      last_detected_at: "2026-06-01T12:00:00Z",
      conflict_count: 1,
      open_count: 1,
      representative: rep,
      open_conflicts: [rep],
    };

    vi.stubGlobal(
      "fetch",
      vi.fn().mockImplementation((url: string, init?: RequestInit) => {
        if (url.includes("/v1/conflict-groups")) {
          return Promise.resolve({
            ok: true,
            json: () =>
              Promise.resolve({
                data: [group],
                total: 1,
                has_more: false,
                limit: 25,
                offset: 0,
              }),
          });
        }
        if (url.includes("/v1/conflicts/c-adj") && init?.method === "PATCH") {
          return Promise.resolve({
            ok: true,
            json: () => Promise.resolve({ data: { ...rep, status: "resolved" } }),
          });
        }
        if (url.includes("/v1/conflicts/c-adj")) {
          return Promise.resolve({
            ok: true,
            json: () => Promise.resolve({ data: rep }),
          });
        }
        return Promise.resolve({
          ok: true,
          json: () => Promise.resolve({ data: { agents: [] } }),
        });
      }),
    );

    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: 0 } },
    });
    const invalidateSpy = vi.spyOn(queryClient, "invalidateQueries");

    render(
      <QueryClientProvider client={queryClient}>
        <AuthProvider>
          <MemoryRouter initialEntries={["/conflicts"]}>
            <Conflicts />
          </MemoryRouter>
        </AuthProvider>
      </QueryClientProvider>,
    );

    await waitFor(() => {
      expect(screen.getByRole("button", { name: /Adjudicate/i })).toBeInTheDocument();
    });
    await user.click(screen.getByRole("button", { name: /Adjudicate/i }));
    await user.click(screen.getByRole("button", { name: /Save/i }));

    await waitFor(() => {
      const invalidatedKeys = invalidateSpy.mock.calls.map(
        (call) => (call[0] as { queryKey?: unknown[] })?.queryKey,
      );
      expect(invalidatedKeys).toContainEqual(["conflict-groups"]);
      expect(invalidatedKeys).toContainEqual(["conflicts"]);
      expect(invalidatedKeys).toContainEqual(["conflict-detail"]);
      expect(invalidatedKeys).toContainEqual(["dashboard"]);
    });
  });
});

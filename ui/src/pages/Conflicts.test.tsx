import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Link, MemoryRouter, Route, Routes } from "react-router";
import { AuthProvider } from "@/lib/auth";
import { renderWithProviders } from "@/test/test-utils";
import Conflicts from "./Conflicts";
import { ConflictGroupCard } from "@/components/ConflictGroupCard";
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
    await user.click(screen.getByRole("button", { name: "Evidence" }));
    const links = screen.getAllByRole("link", { name: /View decision/ });
    expect(links).toHaveLength(2);
    expect(links[0]).toHaveAttribute("href", "/decisions/run-alpha");
    expect(within(links[0]!).getByText("agent-alpha")).toBeInTheDocument();
    expect(within(links[0]!).getByText("Use PostgreSQL (from alpha)")).toBeInTheDocument();
    expect(links[1]).toHaveAttribute("href", "/decisions/run-beta");
    expect(within(links[1]!).getByText("agent-beta")).toBeInTheDocument();
    expect(within(links[1]!).getByText("Use DynamoDB (from beta)")).toBeInTheDocument();
  });

  it("shows each pair once and reviews the actual pair behind the selected evidence", async () => {
    const user = userEvent.setup();
    const adjudicate = vi.fn();
    const reconcile = vi.fn();
    const first = makeConflict();
    const second = makeConflict({
      id: "c2", agent_a: first.agent_b, agent_b: first.agent_a, run_a: "run-other",
      outcome_a: "New recommendation", outcome_b: first.outcome_a,
      decision_a_id: "dec-other", decision_b_id: first.decision_a_id,
      claim_text_a: "Nonrelational store", reasoning_a: "Variable schema", project_a: "acme/ledger",
      disputed_question: "Where should invoices live?",
    });
    renderWithProviders(<ConflictGroupCard group={{
      id: "g1", agent_a: first.agent_a, agent_b: first.agent_b,
      decision_type: first.decision_type, conflict_kind: first.conflict_kind,
      first_detected_at: first.detected_at, last_detected_at: second.detected_at,
      conflict_count: 2, open_count: 2, representative: first, open_conflicts: [first, second],
    }} onAdjudicate={adjudicate} onReconcile={reconcile} />);
    const more = screen.getByRole("button", { name: "View 2 pairs" });
    expect(more).toHaveAttribute("aria-expanded", "false");
    await user.click(more);
    expect(more).toHaveAttribute("aria-expanded", "true");
    const decision = screen.getByRole("link", { name: /Nonrelational store/ });
    expect(decision).toHaveAttribute("href", "/decisions/run-other");
    expect(within(decision).getByText("agent-beta")).toBeVisible();
    expect(within(decision).getByText("acme/ledger")).toBeVisible();
    expect(within(decision).getByText("Variable schema")).toBeVisible();
    expect(screen.getAllByRole("link", { name: "Details" })).toHaveLength(2);
    const pair = within(screen.getByText(second.disputed_question!).closest("section")!);
    expect(pair.getByRole("link", { name: "Details" })).toHaveAttribute("href", "/conflicts/c2");
    expect(pair.getByText("Also in an earlier pair")).toBeInTheDocument();
    expect(pair.getByRole("button", { name: "Adjudicate" })).toHaveAccessibleDescription(second.disputed_question!);
    expect(pair.getByRole("button", { name: "Reconcile" })).toHaveAccessibleDescription(second.disputed_question!);
    await user.click(pair.getByRole("button", { name: "Adjudicate" }));
    expect(adjudicate).toHaveBeenCalledWith(second);
    await user.click(pair.getByRole("button", { name: "Reconcile" }));
    expect(reconcile).toHaveBeenCalledWith(second);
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

  it("shows Extracted binding badge when scoring_method is binding_extracted_v1", () => {
    const rep = makeConflict({ scoring_method: "binding_extracted_v1" });
    const group: ConflictGroup = {
      id: "g3",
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

    expect(screen.getByText("Extracted binding")).toBeInTheDocument();
    expect(screen.queryByText("Exact binding")).not.toBeInTheDocument();
    expect(screen.queryByText("LLM")).not.toBeInTheDocument();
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

  it("keeps every filter across tabs, advances using has_more and resets the offset on changes", async () => {
    const user = userEvent.setup();
    const requests: URLSearchParams[] = [];
    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      if (url.includes("/v1/conflict-groups")) {
        const params = new URL(url, "http://localhost").searchParams;
        requests.push(params);
        return Response.json({ data: [], has_more: !params.has("offset") });
      }
      if (url.includes("facets")) {
        return Response.json({ data: { projects: ["alpha/beta", "proj"], types: ["security"] } });
      }
      return Response.json({ data: [] });
    }));
    renderWithProviders(<Conflicts />, {
      initialEntries: ["/conflicts?status=all&agent=worker&project=alpha%2Fbeta&severity=high&decision_type=security&conflict_kind=cross_agent"],
    });
    await user.click(await screen.findByRole("button", { name: "Next page" }));
    const expected = {
      agent_id: "worker", project: "alpha/beta", decision_type: "security", severity: "high",
      conflict_kind: "cross_agent", limit: "25",
    };
    await waitFor(() => expect(Object.fromEntries(requests.at(-1)!)).toEqual({ ...expected, offset: "25" }));
    const groups = screen.getByRole("tab", { name: "Conflict Groups" });
    groups.focus();
    await user.keyboard("{ArrowRight}");
    expect(screen.getByRole("tab", { name: "Supersedes Suggestions" })).toHaveFocus();
    await user.keyboard("{Home}");
    expect(groups).toHaveFocus();
    expect(screen.getByRole("combobox", { name: "Severity" })).toHaveValue("high");
    expect(await screen.findByRole("button", { name: "Back to first page" })).toBeVisible();
    await user.selectOptions(screen.getByRole("combobox", { name: "Project" }), "proj");
    await waitFor(() => expect(Object.fromEntries(requests.at(-1)!)).toEqual({ ...expected, project: "proj" }));
    await user.click(screen.getByRole("button", { name: "Clear filters" }));
    await waitFor(() => expect(Object.fromEntries(requests.at(-1)!)).toEqual({ status: "open", limit: "25" }));
  });

  it("includes closed conflicts on request without dropping the other filters", async () => {
    const user = userEvent.setup();
    const requests: URLSearchParams[] = [];
    const pair = makeConflict({ status: "resolved", project_a: "alpha", agent_a: "worker", scoring_method: "binding_v1" });
    const closed: ConflictGroup = {
      id: "g1", agent_a: pair.agent_a, agent_b: pair.agent_b, conflict_kind: pair.conflict_kind,
      decision_type: pair.decision_type, first_detected_at: pair.detected_at, last_detected_at: pair.detected_at,
      conflict_count: 1, open_count: 0, representative: pair,
    };
    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      if (url.includes("/v1/conflict-groups")) {
        const params = new URL(url, "http://localhost").searchParams;
        requests.push(params);
        if (!params.has("status")) return Response.json({ data: [closed] });
      }
      return Response.json({ data: [] });
    }));
    renderWithProviders(<Conflicts />, {
      initialEntries: ["/conflicts?project=alpha&severity=high&agent=worker"],
    });

    expect(await screen.findByText("No conflicts match the current filters")).toBeVisible();
    expect(screen.queryByText("No open conflicts")).not.toBeInTheDocument();
    expect(screen.getByText(/only when you can view both decisions/)).toBeVisible();
    const scope = { limit: "25", project: "alpha", severity: "high", agent_id: "worker" };
    expect(requests.map(params => Object.fromEntries(params))).toEqual([{ ...scope, status: "open" }]);

    await user.click(screen.getByRole("button", { name: "Include closed conflicts" }));
    expect(await screen.findByText("Exact binding")).toBeVisible();
    expect(screen.getByRole("link", { name: "Details" })).toHaveAttribute("href", "/conflicts/c1");
    expect(Object.fromEntries(requests.at(-1)!)).toEqual(scope);
    expect(screen.getByRole("combobox", { name: "Status" })).toHaveValue("all");
    expect(screen.queryByRole("button", { name: "Include closed conflicts" })).not.toBeInTheDocument();
  });

  it("keeps the failed comparison warning visible when the queue is empty", async () => {
    const warning = "Some visible decisions still need comparison after a failed check.";
    vi.stubGlobal("fetch", vi.fn(async (url: string) =>
      Response.json(url.includes("/v1/conflict-groups")
        ? { data: [], scoring_warning: warning }
        : { data: [] })));
    renderWithProviders(<Conflicts />);
    expect(await screen.findByText("No open conflicts")).toBeVisible();
    expect(screen.getByRole("alert")).toHaveTextContent(warning);
    expect(screen.getByRole("button", { name: "Include closed conflicts" })).toBeEnabled();
  });

  it("distinguishes a failed request from an empty queue and explains detection limits after retry", async () => {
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
    expect(screen.queryByText("No open conflicts")).not.toBeInTheDocument();

    // Clicking Retry refetches and recovers.
    await user.click(screen.getByRole("button", { name: /Retry/i }));
    expect(await screen.findByText("No open conflicts")).toBeVisible();
    expect(screen.getByText(/checks selected pairs and can miss disagreements/)).toBeVisible();
    await user.click(screen.getByRole("button", { name: "Include closed conflicts" }));
    expect(await screen.findByText("No recorded conflicts")).toBeVisible();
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

  it("blocks a duplicate submission when another reviewer has already closed the pair", async () => {
    const user = userEvent.setup();
    const pair = makeConflict();
    const group: ConflictGroup = {
      id: "g1", agent_a: pair.agent_a, agent_b: pair.agent_b, conflict_kind: pair.conflict_kind,
      decision_type: pair.decision_type, first_detected_at: pair.detected_at, last_detected_at: pair.detected_at,
      conflict_count: 1, open_count: 1, representative: pair, open_conflicts: [pair],
    };
    const writes = vi.fn();
    vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
      if (init?.method === "PATCH") writes();
      if (url.includes("conflict-groups")) return Response.json({ data: [group], total: 1 });
      if (url.includes("/conflicts/c1")) return Response.json({ data: { ...pair, status: "resolved" } });
      return Response.json({ data: [] });
    }));
    renderWithProviders(<Conflicts />);
    await user.click(await screen.findByRole("button", { name: "Adjudicate" }));
    const dialog = within(screen.getByRole("dialog"));
    expect(await dialog.findByText(/already been reviewed/)).toBeVisible();
    const save = dialog.getByRole("button", { name: "Save" });
    expect(save).toBeDisabled();
    await user.click(save);
    expect(writes).not.toHaveBeenCalled();
  });

  it("allows retrying inaccessible details before saving and focuses failed saves without losing the note", async () => {
    const user = userEvent.setup();
    const pair = makeConflict();
    const group: ConflictGroup = {
      id: "g1", agent_a: pair.agent_a, agent_b: pair.agent_b, conflict_kind: pair.conflict_kind,
      decision_type: pair.decision_type, first_detected_at: pair.detected_at, last_detected_at: pair.detected_at,
      conflict_count: 1, open_count: 1, representative: pair, open_conflicts: [pair],
    };
    let reads = 0;
    const writes: unknown[] = [];
    vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
      if (url.includes("conflict-groups")) return Response.json({ data: [group], total: 1 });
      if (init?.method === "PATCH") {
        writes.push(JSON.parse(String(init.body)));
        if (writes.length === 1) return Response.json({ error: { message: "Could not save your note" } }, { status: 503 });
        return Response.json({ data: { ...pair, status: "resolved" } });
      }
      if (url.includes("/conflicts/c1")) {
        if (++reads === 1) return new Response(null, { status: 403 });
        return Response.json({ data: pair });
      }
      return Response.json({ data: [] });
    }));
    renderWithProviders(<Conflicts />);
    await user.click(await screen.findByRole("button", { name: "Adjudicate" }));
    const dialog = within(screen.getByRole("dialog"));
    const retry = await dialog.findByRole("button", { name: "Retry details" });
    const save = dialog.getByRole("button", { name: "Save" });
    expect(save).toBeDisabled();
    await user.click(retry);
    await waitFor(() => expect(save).toBeEnabled());
    const note = dialog.getByRole("textbox", { name: "Note (optional)" });
    await user.type(note, "Agreed");
    await user.click(save);
    await waitFor(() => expect(dialog.getByRole("alert")).toHaveFocus());
    expect(dialog.getByRole("alert")).toHaveTextContent("Could not save your note");
    expect(note).toHaveValue("Agreed");
    await user.click(save);
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(writes).toHaveLength(2);
    expect(writes[1]).toMatchObject({ resolution_note: "Agreed" });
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

  it("sends false_positive_label when dismissing a conflict as false positive", async () => {
    const user = userEvent.setup();
    const rep = makeConflict({ id: "c-fp" });
    const group: ConflictGroup = {
      id: "g-fp",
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

    let patchBody: Record<string, unknown> | null = null;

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
        if (url.includes("/v1/conflicts/c-fp") && init?.method === "PATCH") {
          patchBody = JSON.parse(String(init.body)) as Record<string, unknown>;
          return Promise.resolve({
            ok: true,
            json: () =>
              Promise.resolve({ data: { ...rep, status: "false_positive" } }),
          });
        }
        if (url.includes("/v1/conflicts/c-fp")) {
          return Promise.resolve({
            ok: true,
            json: () => Promise.resolve({ data: rep }),
          });
        }
        return Promise.resolve({
          ok: true,
          json: () => Promise.resolve({ data: [] }),
        });
      }),
    );

    renderWithProviders(<Conflicts />);

    await user.click(await screen.findByRole("button", { name: /Adjudicate/i }));
    const dialog = within(await screen.findByRole("dialog"));
    await user.click(dialog.getByRole("button", { name: /False Positive/i }));

    const labelSelect = dialog.getByLabelText("False positive reason");
    expect(labelSelect).toHaveValue("unrelated_false_positive");
    await user.selectOptions(labelSelect, "related_not_contradicting");
    await user.click(dialog.getByRole("button", { name: /Save/i }));

    await waitFor(() => {
      expect(patchBody).toEqual({
        review: { active_ms: expect.any(Number) },
        status: "false_positive",
        false_positive_label: "related_not_contradicting",
      });
    });
  });

  it("opens Reconcile dialog from card, submits to POST /v1/conflicts/{id}/adjudicate, and invalidates queries", async () => {
    const user = userEvent.setup();
    const rep = makeConflict({ id: "c-rec" });
    const group: ConflictGroup = {
      id: "g-rec",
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

    let adjudicateBody: Record<string, unknown> | null = null;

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
        if (
          url.includes("/v1/conflicts/c-rec/adjudicate") &&
          init?.method === "POST"
        ) {
          adjudicateBody = JSON.parse(String(init.body)) as Record<string, unknown>;
          return Promise.resolve({
            ok: true,
            json: () => Promise.resolve({ data: { ...rep, status: "resolved" } }),
          });
        }
        return Promise.resolve({
          ok: true,
          json: () => Promise.resolve({ data: [] }),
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
      expect(screen.getByRole("button", { name: /^Reconcile$/i })).toBeInTheDocument();
    });
    await user.click(screen.getByRole("button", { name: /^Reconcile$/i }));

    await user.click(screen.getByLabelText(/Synthesis outcome/i));
    await user.paste("Standardize on PostgreSQL 18 with pgvector");
    await user.click(screen.getByLabelText(/Reasoning/i));
    await user.paste("Unifies relational and vector queries in one store");

    const reconcileBtns = screen.getAllByRole("button", { name: /^Reconcile$/i });
    await user.click(reconcileBtns[reconcileBtns.length - 1]!);

    await waitFor(() => {
      expect(adjudicateBody).toEqual({
        review: { active_ms: expect.any(Number) },
        outcome: "Standardize on PostgreSQL 18 with pgvector",
        reasoning: "Unifies relational and vector queries in one store",
      });
    });

    const invalidatedKeys = invalidateSpy.mock.calls.map(
      (call) => (call[0] as { queryKey?: unknown[] })?.queryKey,
    );
    expect(invalidatedKeys).toContainEqual(["conflict-groups"]);
    expect(invalidatedKeys).toContainEqual(["conflicts"]);
    expect(invalidatedKeys).toContainEqual(["conflict-detail"]);
    expect(invalidatedKeys).toContainEqual(["dashboard"]);
    expect(invalidatedKeys).toContainEqual(["decisions"]);
  });

  it("displays Supersedes Suggestions tab with count badge and calls confirm/dismiss endpoints", async () => {
    const user = userEvent.setup();
    const calledEndpoints: { method: string; url: string }[] = [];

    let suggestions = [
      {
        superseding_id: "dec-new-1",
        superseded_id: "dec-old-1",
        suggested_by: "detector:same_agent_same_ticket",
        confidence: 0.92,
        reason: 'same agent "claude-code", same ticket "ARD-958"',
        recorded_at: "2026-06-02T12:00:00Z",
        agent_id: "claude-code",
        decision_type: "architecture",
        superseding_outcome: "Use Redis Streams for event buffering",
        superseded_outcome: "Use in-memory channel for event buffering",
      },
      {
        superseding_id: "dec-new-2",
        superseded_id: "dec-old-2",
        suggested_by: "detector:llm_supersession_backdated",
        confidence: 0.87,
        reason: "Replaces the prior rate limit.",
        recorded_at: "2026-06-03T12:00:00Z",
      },
    ];

    vi.stubGlobal(
      "fetch",
      vi.fn().mockImplementation((url: string, init?: RequestInit) => {
        if (url.includes("/v1/supersedes-suggestions/") && init?.method === "POST") {
          calledEndpoints.push({ method: "POST", url });
          suggestions = suggestions.filter(s => !url.includes(`/${s.superseding_id}/${s.superseded_id}/`));
          return Promise.resolve({ ok: true, status: 204 });
        }
        if (url.includes("/v1/supersedes-suggestions")) {
          return Promise.resolve({
            ok: true,
            status: 200,
            json: () => Promise.resolve({ data: suggestions }),
          });
        }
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

    renderWithProviders(<Conflicts />);

    const tab = await screen.findByRole("tab", { name: /Supersedes Suggestions/i });
    await waitFor(() => {
      expect(within(tab).getByText("2")).toBeInTheDocument();
    });

    await user.click(tab);

    expect(
      await screen.findByText('same agent "claude-code", same ticket "ARD-958"'),
    ).toBeInTheDocument();
    expect(screen.getByText("Same agent and ticket")).toHaveAttribute("title", "detector:same_agent_same_ticket");
    expect(screen.getByText("92% topic similarity")).toBeVisible();
    expect(screen.getByText(/earlier start date/)).toBeVisible();
    expect(screen.queryByText(/^(Newer|Older) decision$/)).not.toBeInTheDocument();
    expect(screen.getByText("Use Redis Streams for event buffering")).toBeInTheDocument();
    expect(screen.getByText("Use in-memory channel for event buffering")).toBeInTheDocument();

    await user.click(screen.getAllByRole("button", { name: "Review replacement" })[0]!);
    const review = within(screen.getByRole("dialog", { name: "Review replacement" }));
    expect(review.getByText(/closes all its open conflicts without choosing a winner/)).toBeVisible();
    expect(review.getByRole("region", { name: "Proposed replacement" })).toHaveTextContent("dec-new-1");
    expect(review.getByRole("region", { name: "Decision to retire" })).toHaveTextContent("dec-old-1");
    expect(calledEndpoints).toHaveLength(0);
    await user.click(review.getByRole("button", { name: "Confirm replacement" }));

    await waitFor(() => {
      expect(calledEndpoints).toContainEqual({
        method: "POST",
        url: "/v1/supersedes-suggestions/dec-new-1/dec-old-1/confirm",
      });
    });

    expect(await screen.findByText(/Replacement confirmed/)).toBeVisible();
    expect(screen.queryByText("Use Redis Streams for event buffering")).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Dismiss suggestion" }));

    await waitFor(() => {
      expect(calledEndpoints).toContainEqual({
        method: "POST",
        url: "/v1/supersedes-suggestions/dec-new-2/dec-old-2/dismiss",
      });
    });
    expect(await screen.findByText(/Suggestion dismissed/)).toBeVisible();
  });

  it("focuses the linked replacement, shows full outcomes and lets the reviewer cancel", async () => {
    const user = userEvent.setup();
    const current = "4b82b361-69c7-4f4f-bcaf-bd1dfecfac4b";
    const previous = "ba8b9bc7-5efa-4202-9232-f0c93967e815";
    const request = vi.fn(async () => Response.json({ data: [{
      superseding_id: current, superseded_id: previous,
      superseding_run_id: "run-a", superseded_run_id: "run-b",
      superseding_agent_id: "writer", superseded_agent_id: "reviewer",
      superseding_outcome: "Consider this. ".repeat(15) + "Only for the staging cluster.",
      superseded_outcome: "Stay with the original.",
      suggested_by: "detector:llm_supersession_backdated",
    }] }));
    vi.stubGlobal("fetch", request);
    const changes = "?date=2026-06-01&project=team%2Fapp";
    renderWithProviders(
      <Routes>
        <Route path="/" element={<Link to={`/conflicts?tab=supersedes#suggestion-${current}-${previous}`}
          state={{ changes, changeLink: "change-1" }}>Open</Link>} />
        <Route path="/conflicts" element={<Conflicts />} />
      </Routes>,
    );
    await user.click(screen.getByRole("link", { name: "Open" }));
    const trigger = await screen.findByRole("button", { name: "Review replacement" });
    expect(document.getElementById(`suggestion-${current}-${previous}`)).toHaveFocus();
    expect(request).toHaveBeenCalledWith(`/v1/supersedes-suggestions?focus=${current}%2C${previous}`, expect.anything());
    expect(screen.getByRole("link", { name: "Back to changes" })).toHaveAttribute("href", `/changes${changes}`);
    const proposed = within(screen.getByRole("region", { name: "Proposed replacement" }));
    expect(proposed.getByRole("link")).toHaveAttribute("href", "/decisions/run-a");
    expect(proposed.queryByText(/Only for the staging cluster/)).not.toBeInTheDocument();
    await user.click(trigger);
    const review = within(screen.getByRole("dialog"));
    expect(review.getByText(/Only for the staging cluster/)).toBeVisible();
    expect(review.getByText(/earlier start date/)).toBeVisible();
    expect(review.getByRole("region", { name: "Proposed replacement" })).toHaveTextContent("writer");
    expect(review.getByRole("region", { name: "Decision to retire" })).toHaveTextContent("reviewer");
    await user.click(review.getByRole("button", { name: "Cancel" }));
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    expect(request).toHaveBeenCalledTimes(1);
  });

  it("hides every suggestion involving a retired decision while the refresh is pending", async () => {
    const user = userEvent.setup();
    const request = vi.fn()
      .mockResolvedValueOnce(Response.json({ data: [
        { superseding_id: "left", superseded_id: "right" },
        { superseding_id: "right", superseded_id: "third" },
        { superseding_id: "fourth", superseded_id: "right" },
        { superseding_id: "fifth", superseded_id: "sixth" },
      ] }))
      .mockResolvedValueOnce(new Response(null, { status: 204 }))
      .mockReturnValue(new Promise(() => {}));
    vi.stubGlobal("fetch", request);
    renderWithProviders(<Conflicts />, { initialEntries: ["/conflicts?tab=supersedes"] });
    await user.click((await screen.findAllByRole("button", { name: "Review replacement" }))[0]!);
    await user.click(screen.getByRole("button", { name: "Confirm replacement" }));
    expect(await screen.findByText(/Replacement confirmed/)).toBeVisible();
    expect(screen.getAllByRole("button", { name: "Review replacement" })).toHaveLength(1);
    expect(screen.getByText("fifth")).toBeVisible();
  });

  it("reports a missing suggestion target without selecting a different pair", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => Response.json({ data: [{
      superseding_id: "another", superseded_id: "pair",
    }] })));
    renderWithProviders(<Conflicts />, {
      initialEntries: ["/conflicts?tab=supersedes#suggestion-left-right"],
    });
    expect(await screen.findByText("This suggestion is no longer in the list.")).toBeVisible();
    expect(document.getElementById("suggestion-another-pair")).not.toHaveFocus();
    expect(screen.queryByRole("link", { name: "Back to changes" })).not.toBeInTheDocument();
  });

  it("handles 404 from /v1/supersedes-suggestions gracefully", async () => {
    const user = userEvent.setup();

    vi.stubGlobal(
      "fetch",
      vi.fn().mockImplementation((url: string) => {
        if (url.includes("/v1/supersedes-suggestions")) {
          return Promise.resolve({
            ok: false,
            status: 404,
            json: () =>
              Promise.resolve({ error: { code: "NOT_FOUND", message: "Not found" } }),
          });
        }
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

    renderWithProviders(<Conflicts />);

    await user.click(screen.getByRole("tab", { name: /Supersedes Suggestions/i }));

    await waitFor(() => {
      expect(
        screen.getByText("No pending supersedes suggestions"),
      ).toBeInTheDocument();
    });
  });

  it("supports keyboard triage navigation, winner/FP shortcuts, and help overlay without interfering with inputs", async () => {
    const user = userEvent.setup();
    const g1: ConflictGroup = {
      id: "g-kbd-1",
      agent_a: "agent-alpha",
      agent_b: "agent-beta",
      conflict_kind: "cross_agent",
      decision_type: "architecture",
      first_detected_at: "2026-06-01T10:00:00Z",
      last_detected_at: "2026-06-01T12:00:00Z",
      conflict_count: 1,
      open_count: 1,
      representative: makeConflict({ id: "c-kbd-1", outcome_a: "Use Postgres", outcome_b: "Use MySQL" }),
      open_conflicts: [makeConflict({ id: "c-kbd-1", outcome_a: "Use Postgres", outcome_b: "Use MySQL" })],
    };
    const g2: ConflictGroup = {
      id: "g-kbd-2",
      agent_a: "agent-gamma",
      agent_b: "agent-delta",
      conflict_kind: "cross_agent",
      decision_type: "security",
      first_detected_at: "2026-06-02T10:00:00Z",
      last_detected_at: "2026-06-02T12:00:00Z",
      conflict_count: 1,
      open_count: 1,
      representative: makeConflict({
        id: "c-kbd-2",
        agent_a: "agent-gamma",
        agent_b: "agent-delta",
        decision_a_id: "dec-g",
        decision_b_id: "dec-d",
        outcome_a: "Use Ed25519",
        outcome_b: "Use HS256",
      }),
      open_conflicts: [],
    };

    vi.stubGlobal(
      "fetch",
      vi.fn().mockImplementation((url: string) => {
        if (url.includes("/v1/conflict-groups")) {
          return Promise.resolve(Response.json({ data: [g1, g2], total: 2, has_more: false, limit: 25, offset: 0 }));
        }
        if (url.includes("/review-preview")) {
          return Promise.resolve(Response.json({
            data: { preview_token: "tok", active_count: 1, related_count: 0, blocked_count: 0, conflicts: [] },
          }));
        }
        if (url.includes("/v1/conflicts/c-kbd-")) {
          const target = url.includes("c-kbd-2") ? g2.representative : g1.representative;
          return Promise.resolve(Response.json({ data: { conflict: target, recommendation: null } }));
        }
        if (url.includes("/v1/resolution-batches")) {
          return Promise.resolve(Response.json({ data: [] }));
        }
        return Promise.resolve(Response.json({ data: { agents: [], projects: [], types: [] } }));
      }),
    );

    renderWithProviders(<Conflicts />);
    await screen.findByText("Use Postgres");

    // j selects first group, j again selects second group, k moves back to first.
    await user.keyboard("j");
    expect(document.querySelector('#conflict-group-row-g-kbd-1 [data-selected="true"]')).toBeInTheDocument();
    await user.keyboard("j");
    expect(document.querySelector('#conflict-group-row-g-kbd-2 [data-selected="true"]')).toBeInTheDocument();
    // 'k' moves back to first, 'e' expands and collapses its evidence.
    await user.keyboard("k");
    expect(document.querySelector('#conflict-group-row-g-kbd-1 [data-selected="true"]')).toBeInTheDocument();
    const toggleBtn = document.getElementById("queue-group-g-kbd-1")!;
    expect(toggleBtn).toHaveAttribute("aria-expanded", "false");
    await user.keyboard("e");
    expect(toggleBtn).toHaveAttribute("aria-expanded", "true");
    await user.keyboard("e");
    expect(toggleBtn).toHaveAttribute("aria-expanded", "false");

    // '?' opens keyboard shortcuts help dialog and Escape closes it.
    await user.keyboard("?");
    expect(await screen.findByRole("heading", { name: "Keyboard Shortcuts" })).toBeVisible();
    await user.keyboard("{Escape}");
    await waitFor(() => {
      expect(screen.queryByRole("heading", { name: "Keyboard Shortcuts" })).not.toBeInTheDocument();
    });

    // 'a' opens Adjudicate dialog with Side A pre-selected as winner.
    await user.keyboard("a");
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByRole("button", { name: "Resolve" })).toHaveAttribute("aria-pressed", "true");
    // Typing 'f' or 'j' inside the note textarea does NOT trigger triage shortcuts.
    const note = within(dialog).getByLabelText("Note (optional)");
    await user.type(note, "fj?");
    expect(note).toHaveValue("fj?");
    expect(screen.queryByRole("heading", { name: "Keyboard Shortcuts" })).not.toBeInTheDocument();

    await user.clear(note);
    await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => {
      expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    });

    // 'f' opens Adjudicate dialog pre-set to False Positive.
    await user.keyboard("f");
    const fpDialog = await screen.findByRole("dialog");
    expect(within(fpDialog).getByRole("button", { name: "False Positive" })).toHaveAttribute("aria-pressed", "true");
    await user.click(within(fpDialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => {
      expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    });

    // 'u' jumps to the Your reviews tab for quick undo.
    await user.keyboard("u");
    expect(screen.getByRole("tab", { name: "Your reviews" })).toHaveAttribute("aria-selected", "true");
  });
});

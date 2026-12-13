import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Route, Routes } from "react-router";
import { AuthProvider } from "@/lib/auth";
import ConflictDetail from "./ConflictDetail";
import type { ConflictDetail as ConflictDetailType } from "@/types/api";

function makeConflictDetail(
  overrides: Partial<ConflictDetailType> = {},
): ConflictDetailType {
  return {
    id: "c-detail-1",
    conflict_kind: "cross_agent",
    decision_a_id: "dec-a",
    decision_b_id: "dec-b",
    org_id: "org-1",
    agent_a: "agent-alpha",
    agent_b: "agent-beta",
    run_a: "run-a",
    run_b: "run-b",
    decision_type: "architecture",
    outcome_a: "Use PostgreSQL",
    outcome_b: "Use DynamoDB",
    confidence_a: 0.9,
    confidence_b: 0.85,
    reasoning_a: "Need ACID transactions",
    reasoning_b: "Need serverless scaling",
    decided_at_a: "2026-06-01T10:00:00Z",
    decided_at_b: "2026-06-01T11:00:00Z",
    detected_at: "2026-06-01T12:00:00Z",
    scoring_method: "binding_extracted_v1",
    disputed_question: "Which primary database should we use?",
    explanation: "Incompatible database choices.",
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

function renderDetail(conflictId: string, queryClient?: QueryClient) {
  const qc =
    queryClient ??
    new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: 0 } },
    });
  return {
    queryClient: qc,
    ...render(
      <QueryClientProvider client={qc}>
        <AuthProvider>
          <MemoryRouter initialEntries={[`/conflicts/${conflictId}`]}>
            <Routes>
              <Route path="/conflicts/:conflictId" element={<ConflictDetail />} />
            </Routes>
          </MemoryRouter>
        </AuthProvider>
      </QueryClientProvider>,
    ),
  };
}

describe("ConflictDetail page", () => {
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

  it("renders Extracted binding badge for binding_extracted_v1", async () => {
    const detail = makeConflictDetail({ scoring_method: "binding_extracted_v1" });
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue({
        ok: true,
        json: () => Promise.resolve({ data: detail }),
      }),
    );

    renderDetail("c-detail-1");

    await waitFor(() => {
      expect(screen.getByText("Extracted binding")).toBeInTheDocument();
    });
  });

  it("sends selected false_positive_label when dismissing as False Positive", async () => {
    const user = userEvent.setup();
    const detail = makeConflictDetail();
    let patchBody: Record<string, unknown> | null = null;

    vi.stubGlobal(
      "fetch",
      vi.fn().mockImplementation((url: string, init?: RequestInit) => {
        if (url.includes("/v1/conflicts/c-detail-1") && init?.method === "PATCH") {
          patchBody = JSON.parse(String(init.body)) as Record<string, unknown>;
          return Promise.resolve({
            ok: true,
            json: () =>
              Promise.resolve({ data: { ...detail, status: "false_positive" } }),
          });
        }
        return Promise.resolve({
          ok: true,
          json: () => Promise.resolve({ data: detail }),
        });
      }),
    );

    renderDetail("c-detail-1");

    await waitFor(() => {
      expect(screen.getByLabelText("False positive reason")).toBeInTheDocument();
    });

    const select = screen.getByLabelText("False positive reason");
    expect(select).toHaveValue("unrelated_false_positive");
    await user.selectOptions(select, "related_not_contradicting");
    await user.click(screen.getByRole("button", { name: /False Positive/i }));

    await waitFor(() => {
      expect(patchBody).toEqual({
        status: "false_positive",
        false_positive_label: "related_not_contradicting",
      });
    });
  });

  it("submits synthesis decision via Reconcile dialog to POST /v1/conflicts/{id}/adjudicate and invalidates queries", async () => {
    const user = userEvent.setup();
    const detail = makeConflictDetail();
    let adjudicateUrl = "";
    let adjudicateBody: Record<string, unknown> | null = null;

    vi.stubGlobal(
      "fetch",
      vi.fn().mockImplementation((url: string, init?: RequestInit) => {
        if (
          url.includes("/v1/conflicts/c-detail-1/adjudicate") &&
          init?.method === "POST"
        ) {
          adjudicateUrl = url;
          adjudicateBody = JSON.parse(String(init.body)) as Record<string, unknown>;
          return Promise.resolve({
            ok: true,
            json: () =>
              Promise.resolve({ data: { ...detail, status: "resolved" } }),
          });
        }
        return Promise.resolve({
          ok: true,
          json: () => Promise.resolve({ data: detail }),
        });
      }),
    );

    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: 0 } },
    });
    const invalidateSpy = vi.spyOn(queryClient, "invalidateQueries");

    renderDetail("c-detail-1", queryClient);

    await waitFor(() => {
      expect(screen.getByRole("button", { name: /^Reconcile$/i })).toBeInTheDocument();
    });

    await user.click(screen.getByRole("button", { name: /^Reconcile$/i }));

    const outcomeInput = await screen.findByLabelText(/Synthesis outcome/i);
    const reasoningInput = screen.getByLabelText(/Reasoning/i);

    await user.type(outcomeInput, "Use PostgreSQL for OLTP and DynamoDB for session cache");
    await user.type(reasoningInput, "Balances ACID needs with high-throughput ephemeral reads");
    // Click Side A winner inside dialog
    const dialog = screen.getByRole("dialog");
    const alphaBtn = dialog.querySelectorAll("button");
    const sideABtn = Array.from(alphaBtn).find((b) =>
      b.textContent?.includes("Use PostgreSQL"),
    );
    expect(sideABtn).toBeDefined();
    await user.click(sideABtn!);

    const submitButtons = screen.getAllByRole("button", { name: /^Reconcile$/i });
    const dialogSubmit = submitButtons[submitButtons.length - 1]!;
    await user.click(dialogSubmit);

    await waitFor(() => {
      expect(adjudicateUrl).toContain("/v1/conflicts/c-detail-1/adjudicate");
      expect(adjudicateBody).toEqual({
        outcome: "Use PostgreSQL for OLTP and DynamoDB for session cache",
        reasoning: "Balances ACID needs with high-throughput ephemeral reads",
        winning_decision_id: "dec-a",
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
});

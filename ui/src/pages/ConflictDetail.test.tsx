import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Route, Routes } from "react-router";
import { AuthProvider } from "@/lib/auth";
import { ReconcileConflictDialog } from "@/components/ReconcileConflictDialog";
import { renderWithProviders } from "@/test/test-utils";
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

  it("lets a reviewer retry a temporary failure without reporting a missing conflict", async () => {
    const user = userEvent.setup();
    vi.stubGlobal("fetch", vi.fn()
      .mockResolvedValueOnce(new Response("Unavailable", { status: 503 }))
      .mockResolvedValueOnce(Response.json({ data: makeConflictDetail() })));

    renderDetail("c-detail-1");
    expect(await screen.findByRole("alert")).toHaveTextContent("Could not load this conflict.");
    await user.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByText("Extracted binding")).toBeInTheDocument();
  });

  it("links a recurring disagreement to the previous outcome and rationale", async () => {
    const detail = makeConflictDetail({
      reopens_resolution: {
        id: "earlier",
        winning_agent: "agent-gamma",
        winning_outcome: "Keep the ledger in PostgreSQL",
        resolution_note: "Preserve transaction boundaries",
        resolved_at: "2026-05-01T10:00:00Z",
      },
    });
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(Response.json({ data: detail })));
    renderDetail("c-detail-1");
    const previous = await screen.findByRole("region", { name: "Previous resolution" });
    expect(previous).toHaveTextContent("Keep the ledger in PostgreSQL");
    expect(previous).toHaveTextContent("Preserve transaction boundaries");
    expect(screen.getByRole("link", { name: "Review the earlier decision" }))
      .toHaveAttribute("href", "/conflicts/earlier");
  });

  it("reports missing conflicts separately", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(Response.json({}, { status: 404 })));
    renderDetail("c-detail-1");
    expect(await screen.findByRole("alert")).toHaveTextContent("Conflict not found");
    expect(screen.queryByRole("button", { name: "Retry" })).not.toBeInTheDocument();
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

  it("matches the queue's agent order while keeping the stored winner ID and label", async () => {
    const user = userEvent.setup();
    const pair = makeConflictDetail({
      agent_a: "platform", agent_b: "infrastructure",
      outcome_a: "Use 5 minutes", outcome_b: "Use 30 minutes",
      recommendation: { suggested_winner: "dec-b", confidence: 0.7, reasons: ["B is more recent"] },
    });
    const writes: unknown[] = [];
    vi.stubGlobal("fetch", vi.fn(async (_url: string, init?: RequestInit) => {
      if (init?.method === "PATCH") writes.push(JSON.parse(String(init.body)));
      return Response.json({ data: pair });
    }));
    renderDetail("c-detail-1");
    expect(await screen.findByText("Akashi suggests side B")).toBeVisible();
    const links = screen.getAllByRole("link", { name: "View decision" });
    expect(links[0]).toHaveAttribute("href", "/decisions/run-b");
    const choices = screen.getAllByRole("button", { name: /Side [AB]/ });
    expect(choices[0]).toHaveTextContent(/Side B.*infrastructure.*30 minutes/);
    await user.click(choices[0]!);
    await user.click(screen.getByRole("button", { name: "Resolve" }));
    await waitFor(() => expect(writes).toEqual([
      expect.objectContaining({ winning_decision_id: "dec-b", cascade: false }),
    ]));
  });

  it.each([false, true])("reviews the winner before saving with cascade=%s", async (cascade) => {
    const user = userEvent.setup();
    const detail = makeConflictDetail({
      agent_b: "agent-alpha",
      recommendation: {
        suggested_winner: "dec-b",
        confidence: 0.18,
        reasons: ["Decision B is more recent"],
      },
    });
    const patches: unknown[] = [];
    vi.stubGlobal("fetch", vi.fn(async (_url: string, init?: RequestInit) => {
      if (_url.endsWith("/preview")) return Response.json({ data: { token: "verified", related: [] } });
      if (init?.method === "PATCH") patches.push(JSON.parse(String(init.body)));
      return { ok: true, json: async () => ({ data: detail }) };
    }));
    renderDetail("c-detail-1");
    expect(await screen.findByText("Akashi suggests side B")).toBeInTheDocument();
    const a = screen.getByRole("button", { name: /Side A.*PostgreSQL/i });
    const b = screen.getByRole("button", { name: /Side B.*DynamoDB/i });
    await user.click(a);
    const scope = screen.getByRole("checkbox", { name: /Also resolve similar/i });
    expect(scope).not.toBeChecked();
    await user.click(scope);
    await user.click(b);
    expect(scope).not.toBeChecked();
    expect(b).toHaveAttribute("aria-pressed", "true");
    if (cascade) {
      await user.click(scope);
      expect(await screen.findByText("Only this conflict will close")).toBeVisible();
    }
    expect(patches).toEqual([]);
    await user.click(screen.getByRole("button", { name: /^Resolve$/ }));
    await waitFor(() => expect(patches).toEqual([
      { status: "resolved", winning_decision_id: "dec-b", cascade, review: { active_ms: expect.any(Number), ...(cascade ? { preview_token: "verified" } : {}) } },
    ]));
  });

  it("blocks cascade when its impact is unavailable and supports a fresh preview", async () => {
    const user = userEvent.setup();
    let attempts = 0;
    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      if (url.endsWith("/preview")) {
        if (++attempts === 1) return new Response("Unavailable", { status: 503 });
        return Response.json({ data: { token: "current", related: [] } });
      }
      return Response.json({ data: makeConflictDetail() });
    }));
    renderDetail("c-detail-1");
    await user.click(await screen.findByRole("button", { name: /Side A.*PostgreSQL/i }));
    await user.click(screen.getByRole("checkbox", { name: /Also resolve/ }));
    const retry = await screen.findByRole("button", { name: "Retry" });
    const resolve = screen.getByRole("button", { name: "Resolve" });
    expect(resolve).toBeDisabled();
    await user.click(retry);
    await waitFor(() => expect(resolve).toBeEnabled());
    expect(attempts).toBe(2);
  });

  it("keeps the winner and note when a cascade cannot cross the current review scope", async () => {
    const user = userEvent.setup();
    const patches: unknown[] = [];
    vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
      if (url.endsWith("/preview")) return Response.json({
        error: { code: "REVIEW_SCOPE_CONFLICT", message: "Scope unavailable" },
      }, { status: 409 });
      if (init?.method === "PATCH") patches.push(JSON.parse(String(init.body)));
      return Response.json({ data: makeConflictDetail() });
    }));
    renderDetail("c-detail-1");
    const note = await screen.findByLabelText("Resolution note");
    await user.type(note, "Keep ACID");
    await user.click(screen.getByRole("button", { name: /Side A.*PostgreSQL/i }));
    const cascade = screen.getByRole("checkbox", { name: /Also resolve/ });
    await user.click(cascade);
    const resolve = screen.getByRole("button", { name: "Resolve" });
    expect(await screen.findByRole("alert")).toHaveTextContent("resolve only this pair");
    expect(cascade).toHaveAccessibleDescription(/keep your winner/);
    expect(resolve).toBeDisabled();
    expect(patches).toHaveLength(0);
    await user.keyboard(" ");
    expect(cascade).not.toBeChecked();
    expect(note).toHaveValue("Keep ACID");
    await user.click(resolve);
    await waitFor(() => expect(patches).toEqual([{
      status: "resolved", resolution_note: "Keep ACID", winning_decision_id: "dec-a", cascade: false,
      review: { active_ms: expect.any(Number) },
    }]));
  });

  it("lets a reviewer keep both originals after a replacement is blocked at save", async () => {
    const user = userEvent.setup();
    const saves: unknown[] = [];
    vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
      if (url.endsWith("/preview")) return Response.json({ data: { token: "replace", related: [] } });
      if (url.endsWith("/adjudicate")) {
        saves.push(JSON.parse(String(init?.body)));
        if (saves.length === 1) return Response.json({
          error: { code: "REVIEW_SCOPE_CONFLICT", message: "Scope unavailable" },
        }, { status: 409 });
      }
      return Response.json({ data: makeConflictDetail() });
    }));
    renderDetail("c-detail-1");
    await user.click(await screen.findByRole("button", { name: "Reconcile" }));
    const outcome = screen.getByLabelText(/Synthesis outcome/);
    await user.type(outcome, "Use both");
    const replace = screen.getByRole("checkbox", { name: /Replace both/ });
    await user.click(replace);
    await screen.findByText("Only this conflict will close");
    const save = screen.getByRole("button", { name: "Reconcile" });
    await user.click(save);
    expect(await screen.findByRole("alert")).toHaveTextContent("keep both originals");
    expect(screen.queryByRole("button", { name: "Refresh preview" })).toBeNull();
    expect(save).toBeDisabled();
    expect(replace).toHaveFocus();
    await user.keyboard(" ");
    expect(replace).not.toBeChecked();
    expect(outcome).toHaveValue("Use both");
    await user.click(save);
    await waitFor(() => expect(saves).toEqual([
      { outcome: "Use both", supersedes: ["dec-a", "dec-b"], review: { active_ms: expect.any(Number), preview_token: "replace" } },
      { outcome: "Use both", review: { active_ms: expect.any(Number) } },
    ]));
  });

  it("keeps the draft and requires review of refreshed impact after a rejected token", async () => {
    const user = userEvent.setup();
    const saves: Array<{ review: { preview_token: string }; resolution_note: string }> = [];
    let previews = 0;
    vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
      if (url.endsWith("/preview")) {
        previews++;
        if (previews === 2) return new Response(null, { status: 503 });
        const related = previews === 1 ? [] : [{
          conflict_id: "other", question: "Newly affected conflict",
          decision_a_id: "a", decision_b_id: "b", winning_decision_id: "b",
          outcome_a: "Use MongoDB", outcome_b: "Use PostgreSQL",
        }];
        return Response.json({ data: { token: `token-${previews}`, related } });
      }
      if (init?.method === "PATCH") {
        saves.push(JSON.parse(String(init.body)));
        if (saves.length === 1) return new Response(null, { status: 409 });
      }
      return Response.json({ data: makeConflictDetail() });
    }));
    renderDetail("c-detail-1");
    await user.click(await screen.findByRole("button", { name: /Side A.*PostgreSQL/i }));
    await user.click(screen.getByRole("checkbox", { name: /Also resolve/ }));
    const note = screen.getByLabelText("Resolution note");
    await user.type(note, "Keep the audit trail");
    const save = screen.getByRole("button", { name: "Resolve" });
    await user.click(save);
    const refresh = await screen.findByRole("button", { name: "Refresh preview" });
    expect(save).toBeDisabled();
    expect(screen.queryByText("Only this conflict will close")).toBeNull();
    await user.click(refresh);
    const retry = await screen.findByRole("button", { name: "Retry" });
    expect(save).toBeDisabled();
    await user.click(retry);
    expect(await screen.findByText("Newly affected conflict")).toBeInTheDocument();
    expect(save).toBeDisabled();
    expect(note).toHaveValue("Keep the audit trail");
    expect(saves).toHaveLength(1);
    await user.click(screen.getByRole("button", { name: "Acknowledge updated preview" }));
    await user.click(save);
    await waitFor(() => expect(saves.map(s => s.review.preview_token)).toEqual(["token-1", "token-3"]));
    expect(saves[1]?.resolution_note).toBe("Keep the audit trail");
  });

  it.each(["binding_v1", "binding_extracted_v1", "text_claims"])(
    "explains how to preserve settings only when replacing a binding conflict (%s)",
    async (scoring_method) => {
      const user = userEvent.setup();
      vi.stubGlobal("fetch", vi.fn(async () => Response.json({ data: { token: "replace", related: [] } })));
      renderWithProviders(
        <ReconcileConflictDialog conflict={makeConflictDetail({ scoring_method })} open onOpenChange={vi.fn()} />,
      );
      const replace = screen.getByRole("checkbox", { name: /Replace both decisions/ });
      expect(screen.queryByText("akashi_trace")).toBeNull();
      await user.click(replace);
      await screen.findByText("Only this conflict will close");
      if (scoring_method === "text_claims") {
        expect(screen.queryByText("akashi_trace")).toBeNull();
        return;
      }
      const warning = screen.getByText(/won’t copy the original bindings/);
      expect(warning).toBeVisible();
      expect(warning).toHaveTextContent("akashi_trace in the same project with explicit bindings");
      expect(warning).toHaveTextContent("keep both originals active");
      await user.click(replace);
      expect(screen.queryByText("akashi_trace")).toBeNull();
    },
  );

  it("requires an explicit choice to retire both decisions and clears the old winner", async () => {
    const user = userEvent.setup();
    const detail = makeConflictDetail();
    const posts: unknown[] = [];
    vi.stubGlobal("fetch", vi.fn(async (_url: string, init?: RequestInit) => {
      if (_url.endsWith("/preview")) return Response.json({ data: { token: "replace", related: [] } });
      if (init?.method === "POST") posts.push(JSON.parse(String(init.body)));
      return { ok: true, json: async () => ({ data: detail }) };
    }));
    renderDetail("c-detail-1");
    await user.click(await screen.findByRole("button", { name: /^Reconcile$/ }));
    await user.type(screen.getByLabelText(/Synthesis outcome/), "Use both");
    await user.click(screen.getByRole("button", { name: /Side A.*PostgreSQL/i }));
    await user.click(screen.getByRole("checkbox", { name: /Replace both decisions/ }));
    expect(screen.queryByRole("checkbox", { name: /Also resolve similar/ })).toBeNull();
    expect(await screen.findByText("Only this conflict will close")).toBeVisible();
    await user.click(screen.getByRole("button", { name: /^Reconcile$/ }));
    await waitFor(() => expect(posts).toEqual([
      { outcome: "Use both", supersedes: ["dec-a", "dec-b"], review: { active_ms: expect.any(Number), preview_token: "replace" } },
    ]));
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
        review: { active_ms: expect.any(Number) },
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

    await user.click(outcomeInput);
    await user.paste("Use PostgreSQL for OLTP and DynamoDB for session cache");
    await user.click(reasoningInput);
    await user.paste("Balances ACID needs with high-throughput ephemeral reads");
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
        review: { active_ms: expect.any(Number) },
        outcome: "Use PostgreSQL for OLTP and DynamoDB for session cache",
        reasoning: "Balances ACID needs with high-throughput ephemeral reads",
        winning_decision_id: "dec-a",
        cascade: false,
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
    expect(invalidatedKeys).toContainEqual(["run"]);
    expect(invalidatedKeys).toContainEqual(["search"]);
    expect(invalidatedKeys).toContainEqual(["resolution-batches"]);
  });
});

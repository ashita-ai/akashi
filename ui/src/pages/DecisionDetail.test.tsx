import { afterEach, describe, it, expect, vi } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import { onlineManager, QueryClientProvider } from "@tanstack/react-query";
import userEvent from "@testing-library/user-event";
import { Link, MemoryRouter, Route, Routes, useLocation } from "react-router";
import { createTestQueryClient, renderWithProviders } from "@/test/test-utils";
import DecisionDetail, { RevisionChain, SessionContext } from "./DecisionDetail";
import type { Decision } from "@/types/api";

function makeDecision(overrides: Partial<Decision> = {}): Decision {
  return {
    id: "dec-1",
    run_id: "run-1",
    agent_id: "coder",
    org_id: "org-1",
    decision_type: "architecture",
    outcome: "Use Postgres",
    confidence: 0.9,
    reasoning: null,
    metadata: null,
    completeness_score: 0.8,
    outcome_score: null,
    precedent_ref: null,
    valid_from: "2026-06-01T00:00:00Z",
    valid_to: null,
    transaction_time: "2026-06-01T00:00:00Z",
    created_at: "2026-06-01T00:00:00Z",
    ...overrides,
  };
}

describe("SessionContext", () => {
  it("renders top-level session_id, tool, model, and project even when metadata is null", () => {
    const decision = makeDecision({
      metadata: null,
      session_id: "12345678-abcd-ef00-1111-222233334444",
      tool: "claude-code",
      model: "claude-opus-4-6",
      project: "ashita/akashi",
    });

    renderWithProviders(<SessionContext decision={decision} />);

    expect(screen.getByText("Session Context")).toBeInTheDocument();
    const sessionLink = screen.getByRole("link", { name: /12345678/ });
    expect(sessionLink).toHaveAttribute(
      "href",
      "/sessions/12345678-abcd-ef00-1111-222233334444",
    );
    expect(screen.getByText("claude-code")).toBeInTheDocument();
    expect(screen.getByText("claude-opus-4-6")).toBeInTheDocument();
    expect(screen.getByText("ashita/akashi")).toBeInTheDocument();
  });

  it("reads namespaced top-level agent_context when dedicated columns are absent", () => {
    const decision = makeDecision({
      metadata: null,
      agent_context: {
        client: {
          tool: "cursor",
          repo: "org/repo-x",
        },
        server: {
          model: "gpt-5",
        },
      },
    });

    renderWithProviders(<SessionContext decision={decision} />);

    expect(screen.getByText("cursor")).toBeInTheDocument();
    expect(screen.getByText("gpt-5")).toBeInTheDocument();
    expect(screen.getByText("org/repo-x")).toBeInTheDocument();
  });

  it("falls back to legacy metadata.agent_context for older records", () => {
    const decision = makeDecision({
      metadata: {
        agent_context: {
          session_id: "abcdef12-0000-0000-0000-000000000000",
          tool: "legacy-cli",
          model: "legacy-model",
          project: "legacy-proj",
        },
      },
    });

    renderWithProviders(<SessionContext decision={decision} />);

    expect(screen.getByRole("link", { name: /abcdef12/ })).toHaveAttribute(
      "href",
      "/sessions/abcdef12-0000-0000-0000-000000000000",
    );
    expect(screen.getByText("legacy-cli")).toBeInTheDocument();
    expect(screen.getByText("legacy-model")).toBeInTheDocument();
    expect(screen.getByText("legacy-proj")).toBeInTheDocument();
  });

  it("renders nothing when no session context fields are present", () => {
    const { container } = renderWithProviders(
      <SessionContext decision={makeDecision()} />,
    );
    expect(container.firstChild).toBeNull();
  });
});

describe("RevisionChain", () => {
  const historical = makeDecision({ valid_to: "2026-06-12T00:00:00Z" });

  it("marks current versions by validity even when the oldest revision comes first", () => {
    const active = makeDecision({ id: "next", valid_from: historical.valid_to!, outcome: "Use SQLite" });
    const items = [historical, active];
    renderWithProviders(<RevisionChain revisions={{ items, count: items.length }} />);
    const [first, last] = screen.getAllByRole("listitem");
    expect(first).toHaveTextContent("Historical");
    expect(first).toHaveTextContent("until");
    expect(last).toHaveTextContent("Current");
    expect(last).toHaveTextContent("Use SQLite");
    expect(screen.queryByText(/^v[0-9]+$/)).not.toBeInTheDocument();
  });

  it("supports backdated and tied timestamps with omitted or null valid_to", () => {
    const items = [
      makeDecision({ id: "backdated", valid_from: "2026-05-01T00:00:00Z", valid_to: undefined }),
      historical,
      makeDecision({ id: "parallel" }),
    ];
    renderWithProviders(<RevisionChain revisions={{ items, count: items.length }} />);
    expect(screen.getAllByText("Current")).toHaveLength(2);
    expect(within(screen.getAllByRole("listitem")[1]!).getByText("Historical")).toBeVisible();
  });

  it("does not invent a current version in an incomplete history", () => {
    renderWithProviders(<RevisionChain revisions={{ items: [historical], count: 1, degraded: true }} />);
    expect(screen.getByText("Historical")).toBeVisible();
    expect(screen.getByText(/may be incomplete/)).toBeVisible();
    expect(screen.queryByText("Current")).not.toBeInTheDocument();
  });
});

describe("DecisionDetail navigation", () => {
  afterEach(() => vi.unstubAllGlobals());

  it.each([
    { conflictId: undefined, label: "Back to changes", path: "/changes?date=2026-06-01&project=team%2Fapp" },
    { conflictId: "conflict-1", label: "Conflict details", path: "/conflicts/conflict-1" },
  ])("preserves change navigation through $label", async ({ conflictId, label, path }) => {
    const user = userEvent.setup();
    vi.stubGlobal("fetch", vi.fn(async () => Response.json({ data: {
      run: { id: "run-1", agent_id: "agent", status: "completed", started_at: "2026-06-01T00:00:00Z" },
      decisions: [makeDecision(), makeDecision({ id: "dec-2", outcome: "Use SQLite" })],
    } })));
    const changes = "?date=2026-06-01&project=team%2Fapp";
    function Origin() {
      const { state } = useLocation();
      return <p>{state.changeLink} {state.changes}</p>;
    }
    renderWithProviders(
      <Routes>
        <Route path="/" element={<Link to="/decisions/run-1"
          state={{ changes, conflictId, decision: "dec-2", changeLink: "change-1" }}>Open</Link>} />
        <Route path="/decisions/:runId" element={<DecisionDetail />} />
        <Route path="*" element={<Origin />} />
      </Routes>,
    );
    await user.click(screen.getByRole("link", { name: "Open" }));
    const back = await screen.findByRole("link", { name: label });
    expect(back).toHaveAttribute("href", path);
    expect(document.getElementById("decision-dec-2")).toHaveFocus();
    await user.click(back);
    expect(screen.getByText(`change-1 ${changes}`)).toBeVisible();
  });
});

describe("linked decisions outside the current run list", () => {
  const id = "a5e5b492-8342-4f67-a105-da90cfbff344";
  const run = { id: "run-1", org_id: "org-1", agent_id: "coder", status: "completed", started_at: "2026-06-01T00:00:00Z" };
  const retired = makeDecision({ id, outcome: "Historical choice", valid_to: "2026-06-10T00:00:00Z" });
  const runResponse = (decisions: Decision[] = []) => Response.json({ data: { run, decisions } });

  function openDecision(hash = `#decision-${id}`, state?: object, client = createTestQueryClient()) {
    return render(
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={[{ pathname: "/decisions/run-1", hash, state }]}>
          <Routes>
            <Route path="/decisions/:runId" element={<DecisionDetail />} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    );
  }

  afterEach(() => vi.unstubAllGlobals());

  it("recovers a retired decision from the URL on reload, even for a run with no current decisions", async () => {
    const request = vi.fn().mockResolvedValueOnce(runResponse())
      .mockResolvedValueOnce(Response.json({ data: retired }));
    vi.stubGlobal("fetch", request);
    openDecision();
    expect(await screen.findByText(retired.outcome)).toBeVisible();
    expect(screen.getByText("Historical")).toBeVisible();
    expect(screen.getByText("Valid To")).toBeVisible();
    expect(document.getElementById(`decision-${id}`)).toHaveFocus();
    expect(request.mock.calls.map(([url]) => url)).toEqual([
      "/v1/runs/run-1?include=enrichments", `/v1/decisions/${id}`,
    ]);
  });

  it("recovers a selected current decision omitted by the run list and preserves the other cards", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValueOnce(runResponse([makeDecision()]))
      .mockResolvedValueOnce(Response.json({ data: makeDecision({ id, outcome: "Use SQLite" }) })));
    openDecision("", { decision: id });
    expect(await screen.findByText("Use SQLite")).toBeVisible();
    expect(screen.getByText("Current")).toBeVisible();
    expect(screen.getByText("Use Postgres")).toBeVisible();
    expect(document.getElementById(`decision-${id}`)).toHaveFocus();
  });

  it("keeps focus on the return link for a single current record from the queue", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValueOnce(runResponse([makeDecision({ id })])));
    openDecision("", { decision: id, queue: "?project=ledger" });
    const back = await screen.findByRole("link", { name: "Conflicts" });
    expect(back).toHaveAttribute("href", "/conflicts?project=ledger");
    expect(back).toHaveFocus();
  });

  it("does not fetch or render a selected decision twice when it is already present", async () => {
    const request = vi.fn().mockResolvedValueOnce(runResponse([makeDecision({ id })]));
    vi.stubGlobal("fetch", request);
    openDecision();
    expect(await screen.findByText("Use Postgres")).toBeVisible();
    expect(request).toHaveBeenCalledTimes(1);
    expect(document.getElementById(`decision-${id}`)).toHaveFocus();
  });

  it.each([
    { id: "other-decision" }, { run_id: "other-run" }, { org_id: "other-org" },
  ])("does not display a mismatched response %o", async (mismatch) => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValueOnce(runResponse())
      .mockResolvedValueOnce(Response.json({ data: { ...retired, ...mismatch } })));
    openDecision();
    expect(await screen.findByRole("alert")).toHaveTextContent("unavailable for this run");
    expect(screen.queryByText(retired.outcome)).not.toBeInTheDocument();
  });

  it.each(["../agents", "recent", "bad%2Fid", "abc?include=other"])("rejects a malformed selector %s locally", async (value) => {
    const request = vi.fn().mockResolvedValueOnce(runResponse());
    vi.stubGlobal("fetch", request);
    openDecision(`#decision-${value}`);
    expect(await screen.findByRole("alert")).toHaveTextContent("unavailable for this run");
    expect(request).toHaveBeenCalledTimes(1);
  });

  it.each([403, 404])("hides cached text and server details when access fails with %s", async (status) => {
    const client = createTestQueryClient();
    client.setDefaultOptions({ queries: { staleTime: Infinity, retry: false } });
    client.setQueryData(["run", "run-1"], { ...run, decisions: [{ ...retired, valid_to: null }] });
    client.setQueryData(["run", "run-1", "linked-decision", id], retired);
    const request = vi.fn().mockResolvedValueOnce(runResponse())
      .mockResolvedValueOnce(Response.json({ error: { message: "private details" } }, { status }));
    vi.stubGlobal("fetch", request);
    openDecision(`#decision-${id}`, undefined, client);
    expect(screen.queryByText(retired.outcome)).not.toBeInTheDocument();
    const notice = await screen.findByRole("alert");
    expect(notice).toHaveTextContent("unavailable for this run");
    expect(notice).toHaveFocus();
    expect(screen.queryByText("private details")).not.toBeInTheDocument();
    expect(screen.queryByText(retired.outcome)).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Retry" })).not.toBeInTheDocument();
  });

  it("does not look up a decision if the enclosing run is inaccessible", async () => {
    const request = vi.fn().mockResolvedValueOnce(Response.json({ error: { message: "private details" } }, { status: 403 }));
    vi.stubGlobal("fetch", request);
    openDecision();
    expect(await screen.findByRole("alert")).toHaveTextContent("The selected run is unavailable.");
    expect(screen.queryByText("private details")).not.toBeInTheDocument();
    expect(request).toHaveBeenCalledTimes(1);
  });

  it("does not show a cached selection while the permission check is paused offline", () => {
    const client = createTestQueryClient();
    client.setQueryData(["run", "run-1"], { ...run, decisions: [retired] });
    onlineManager.setOnline(false);
    const view = openDecision(`#decision-${id}`, undefined, client);
    try {
      expect(screen.queryByText(retired.outcome)).not.toBeInTheDocument();
      expect(screen.getByRole("status")).toHaveTextContent(/connection/);
    } finally {
      view.unmount();
      client.clear();
      onlineManager.setOnline(true);
    }
  });

  it("retries a transient decision failure without dropping the run or reloading it", async () => {
    const user = userEvent.setup();
    const request = vi.fn().mockResolvedValueOnce(runResponse([makeDecision()]))
      .mockResolvedValueOnce(new Response("Unavailable", { status: 503 }))
      .mockResolvedValueOnce(Response.json({ data: retired }));
    vi.stubGlobal("fetch", request);
    openDecision();
    await user.click(await screen.findByRole("button", { name: "Retry" }));
    expect(await screen.findByText(retired.outcome)).toBeVisible();
    expect(screen.getByText("Use Postgres")).toBeVisible();
    await waitFor(() => expect(document.getElementById(`decision-${id}`)).toHaveFocus());
    expect(request.mock.calls.slice(1).map(([url]) => url)).toEqual(Array(2).fill(`/v1/decisions/${id}`));
  });
});

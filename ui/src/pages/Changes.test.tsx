import { afterEach, describe, expect, it, vi } from "vitest";
import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { Route, Routes, useLocation } from "react-router";
import type { Change, ChangeSource } from "@/lib/api";
import { renderWithProviders } from "@/test/test-utils";
import Changes, { dayWindow } from "./Changes";
import ConflictDetail from "./ConflictDetail";

const current: ChangeSource = {
  id: "d1", run_id: "r1", agent_id: "zeta", project: "api/v2", decision_type: "policy",
  outcome: "Retry once", active: true,
};
const other: ChangeSource = {
  ...current, id: "d2", run_id: "r2", agent_id: "alpha", outcome: "Never retry", active: false,
};
const at = "2024-09-12T12:00:00Z";
const pair = { at, decision: current, peer: other };
const conflict: Change = { ...pair, kind: "conflict", conflict_id: "pair" };

function snapshot(changes: Change[], truncated = false) {
  return Response.json({ data: { changes, truncated } });
}

function mockChanges(load: (url: URL) => Response | Promise<Response>) {
  vi.stubGlobal("fetch", vi.fn(async (path: string) => {
    const url = new URL(path, "http://localhost");
    if (url.pathname.endsWith("/facets")) return Response.json({ data: { projects: ["api/v2", "billing"] } });
    return load(url);
  }));
}

function Origin() {
  return <p>{JSON.stringify(useLocation().state)}</p>;
}

function show(path = "/changes?date=2024-09-12&project=api%2Fv2") {
  renderWithProviders(
    <Routes>
      <Route path="/changes" element={<Changes />} />
      <Route path="/decisions/:runId" element={<Origin />} />
      <Route path="/conflicts/:conflictId" element={<ConflictDetail />} />
    </Routes>,
    { initialEntries: [path] },
  );
}

afterEach(() => vi.unstubAllGlobals());

describe("Changes", () => {
  it("uses consecutive local midnights, including DST changes and year boundaries", () => {
    const now = new Date(2025, 0, 3);
    for (const date of [new Date(2024, 2, 10), new Date(2024, 10, 3), new Date(2024, 11, 31)]) {
      const day = dayWindow(null, date).day;
      const next = new Date(date.getFullYear(), date.getMonth(), date.getDate() + 1);
      expect(dayWindow(day, now)).toMatchObject({ from: date.toISOString(), to: next.toISOString() });
    }
    expect(dayWindow("2024-12-31", now).next).toBe("2025-01-01");
    expect(dayWindow("2024-02-30", now).day).toBe("2025-01-03");
    expect(dayWindow("2025-01-05", now).day).toBe("2025-01-03");
  });

  it("keeps a small change visible after a long shared opening and preserves qualifiers", async () => {
    const prefix = "For customer accounts approved by the finance team, keep all linked statements for";
    const rule = (days: number) => `${prefix} ${days} days only in staging.`;
    mockChanges(() => snapshot([{
      kind: "suggested", at, decision: { ...current, outcome: rule(7) }, peer: { ...other, outcome: rule(30), active: true },
    }]));
    show();
    const previous = await screen.findByRole("link", { name: /Earlier decision/ });
    const proposed = screen.getByRole("link", { name: /Possible replacement/ });
    expect(previous.querySelector("mark")).toHaveTextContent("30");
    expect(proposed.querySelector("mark")).toHaveTextContent("7");
    expect(proposed).toHaveTextContent("… finance team, keep all linked statements for 7 days only in staging.");
    expect(proposed).toHaveAttribute("href", "/decisions/r1#decision-d1");
  });

  it("prioritizes pending reviews and limits counts to the visible snapshot", async () => {
    mockChanges(() => snapshot([
      { at, decision: other, kind: "recorded" },
      { ...pair, kind: "supersedes" },
      { ...pair, kind: "reconciles" },
      { ...pair, kind: "resolved", conflict_id: "resolved", winning_decision_id: other.id },
      { ...pair, kind: "resolved", conflict_id: "automatic" },
      { ...pair, kind: "false_positive", conflict_id: "dismissed" },
      conflict, { ...pair, kind: "suggested" },
    ], true));
    show();
    expect(await screen.findByRole("note")).toHaveTextContent("Showing 8 changes");
    const sections = screen.getAllByRole("heading", { level: 2 });
    expect(sections).toHaveLength(4);
    expect(sections[0]).toHaveAccessibleName("Needs review 2");
    expect(sections[1]).toHaveAccessibleName("Decision changes 2");
    expect(sections[2]).toHaveAccessibleName("Closed conflicts 3");
    expect(sections[3]).toHaveAccessibleName("Recorded decisions 1");
  });

  it("links the requested proposal and keeps conflict sides in review order", async () => {
    mockChanges(() => snapshot([conflict, { ...pair, kind: "suggested" }]));
    show();
    expect(await screen.findByRole("link", { name: "Review suggestion" })).toHaveAttribute(
      "href", "/conflicts?tab=supersedes#suggestion-d1-d2",
    );
    const review = within(screen.getByRole("region", { name: /Needs review/ }));
    const sources = review.getAllByRole("link", { name: /Open decision/ });
    // Keep agents in the same columns as the conflict detail page.
    expect(sources[0]).toHaveAttribute("href", "/decisions/r2#decision-d2");
    expect(sources[1]).toHaveAttribute("href", "/decisions/r1#decision-d1");
  });

  it("shows the original before its replacement and preserves the day on navigation", async () => {
    mockChanges(() => snapshot([{ ...pair, kind: "supersedes" }, { at, decision: other, kind: "recorded" }]));
    show();
    const revisions = within(await screen.findByRole("region", { name: /Decision changes/ }));
    expect(revisions.getByRole("link", { name: /Original/ })).toHaveTextContent("Never retry");
    expect(revisions.getByRole("link", { name: /Replacement/ })).toHaveTextContent("Retry once");
    const recorded = within(screen.getByRole("region", { name: /Recorded decisions/ }));
    expect(recorded.getByText("Retired")).toBeVisible();
    fireEvent.click(recorded.getByRole("link"));
    expect(await screen.findByText(/"decision":"d2"/)).toHaveTextContent("?date=2024-09-12&project=api%2Fv2");
  });

  it("shows a retraction with only the withdrawn decision and no replacement", async () => {
    mockChanges(() => snapshot([{ at, kind: "retracted", decision: other }]));
    show();
    const revisions = within(await screen.findByRole("region", { name: /Decision changes/ }));
    expect(revisions.getByText("Retracted")).toBeVisible();
    const source = revisions.getByRole("link");
    expect(source).toHaveTextContent("Never retry");
    expect(source).toHaveTextContent("Retired");
    expect(source).toHaveAttribute("href", "/decisions/r2#decision-d2");
    expect(revisions.queryByText("Replacement")).toBeNull();
  });

  it("ties a winner to its decision and leaves automatic closures without a winner", async () => {
    mockChanges(() => snapshot([
      { ...pair, kind: "resolved", conflict_id: "resolved", winning_decision_id: other.id },
      { ...pair, kind: "resolved", conflict_id: "automatic" },
      { ...pair, kind: "false_positive", conflict_id: "dismissed" },
    ]));
    show();
    expect((await screen.findByText("Winner")).closest("a")).toHaveAttribute("href", "/decisions/r2#decision-d2");
    expect(screen.getByText("Dismissed as false positive")).toBeVisible();
  });

  it("restores the original day, project and keyboard focus after review moves the pair to Closed", async () => {
    let closed = false;
    mockChanges(url => {
      if (url.pathname === "/v1/conflicts/pair") {
        closed = true;
        return Response.json({ data: {
          id: "pair", status: "resolved", decision_type: current.decision_type,
          agent_a: current.agent_id, agent_b: other.agent_id, run_a: current.run_id, run_b: other.run_id,
          outcome_a: current.outcome, outcome_b: other.outcome, confidence_a: 0.9, confidence_b: 0.8,
          decision_a_id: current.id, decision_b_id: other.id, detected_at: at, decided_at_a: at, decided_at_b: at,
        } });
      }
      return snapshot([closed ? { ...conflict, kind: "resolved" } : conflict]);
    });
    show();
    fireEvent.click(await screen.findByRole("link", { name: "Review conflict" }));
    await screen.findByRole("heading", { name: "Conflict details" });
    const back = await screen.findByRole("link", { name: "Back to changes" });
    expect(back).toHaveAttribute("href", "/changes?date=2024-09-12&project=api%2Fv2");
    fireEvent.click(back);
    expect(await screen.findByRole("link", { name: "View details" })).toHaveFocus();
  });

  it("changes day without losing scope and clears previous project data immediately", async () => {
    const requests: URLSearchParams[] = [];
    let finish!: (response: Response) => void;
    const pending = new Promise<Response>(resolve => { finish = resolve; });
    mockChanges(url => {
      expect(url.pathname).toBe("/v1/changes");
      requests.push(url.searchParams);
      return url.searchParams.get("project") === "billing" ? pending : snapshot([conflict]);
    });
    show();
    await screen.findByText("Retry once");
    fireEvent.click(screen.getByRole("button", { name: "Previous day" }));
    await waitFor(() => expect(requests).toHaveLength(2));
    expect(Object.fromEntries(requests[1]!)).toEqual({
      from: new Date(2024, 8, 11).toISOString(), to: new Date(2024, 8, 12).toISOString(), project: "api/v2",
    });
    await screen.findByText("Retry once");
    fireEvent.change(screen.getByLabelText("Project"), { target: { value: "billing" } });
    expect(screen.queryByText("Retry once")).toBeNull();
    expect(screen.getByRole("status")).toHaveTextContent("Loading changes");
    finish(snapshot([]));
    expect(await screen.findByText("No changes to show for this day in billing.")).toBeVisible();
    expect(screen.getByRole("link", { name: /open conflict queue/ })).toHaveAttribute("href", "/conflicts?project=billing");
    fireEvent.click(screen.getByRole("button", { name: "Today" }));
    expect(screen.getByRole("button", { name: "Next day" })).toBeDisabled();
  });

  it("distinguishes unavailable data from an empty day and allows retry", async () => {
    let failed = true;
    mockChanges(() => failed ? new Response(null, { status: 503 }) : snapshot([]));
    show("/changes");
    expect(await screen.findByRole("alert")).toHaveTextContent("Could not load changes");
    expect(screen.queryByText(/No changes/)).toBeNull();
    failed = false;
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByText("No changes to show for this day.")).toBeVisible();
  });
});

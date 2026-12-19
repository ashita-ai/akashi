import { test, expect } from "@playwright/test";

const EXPIRES_AT = new Date(Date.now() + 24 * 60 * 60 * 1000).toISOString();

function setupAuth(page: import("@playwright/test").Page) {
  return page.evaluate((expiresAt: string) => {
    localStorage.setItem("akashi_token", "tok_test_123");
    localStorage.setItem("akashi_agent_id", "admin");
    localStorage.setItem("akashi_expires_at", expiresAt);
  }, EXPIRES_AT);
}

const sampleDecision = {
  id: "d-001",
  run_id: "r-001",
  agent_id: "coder",
  org_id: "org-1",
  decision_type: "architecture",
  outcome: "Use PostgreSQL for persistence layer",
  confidence: 0.92,
  reasoning: "Best fit for relational + vector queries",
  completeness_score: 0.85,
  outcome_score: null,
  precedent_ref: null,
  valid_from: "2025-06-01T00:00:00Z",
  valid_to: null,
  transaction_time: "2025-06-01T00:00:00Z",
  created_at: "2025-06-01T00:00:00Z",
  metadata: null,
};

test.describe("Decisions list", () => {
  test("displays decisions in a table with pagination", async ({ page }) => {
    // Seed localStorage auth before navigating.
    await page.goto("/login");
    await setupAuth(page);

    // Mock API routes.
    await page.route("**/v1/query", (route) =>
      route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          data: [sampleDecision],
          total: 1,
          has_more: false,
          limit: 25,
          offset: 0,
        }),
      }),
    );
    await page.route("**/v1/agents*", (route) =>
      route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          data: { agents: [{ agent_id: "coder", name: "Coder" }] },
          meta: { request_id: "r1", timestamp: new Date().toISOString() },
        }),
      }),
    );
    await page.route("**/v1/subscribe*", (route) => route.abort());

    await page.goto("/decisions");

    // Table should render with the decision.
    await expect(page.getByText("Use PostgreSQL for persistence")).toBeVisible();
    await expect(page.getByRole("table").getByText("coder")).toBeVisible();
    await expect(page.getByRole("table").getByText("architecture")).toBeVisible();

    // Pagination info.
    await expect(page.getByText(/Showing 1/)).toBeVisible();
  });

  test("keeps the dashboard queue and individual outcomes reachable on narrow screens", async ({ page }) => {
    await page.setViewportSize({ width: 375, height: 812 });
    await page.goto("/login");
    await setupAuth(page);
    const decision = { ...sampleDecision, agent_id: "infrastructure" };
    await page.route("**/v1/**", route => {
      const path = new URL(route.request().url()).pathname;
      if (path.endsWith("/subscribe")) return route.abort();
      if (path.endsWith("/trace-health")) return route.fulfill({ json: { data: {
        status: "needs_attention", completeness: {
          total_decisions: 1, avg_completeness: 0.85, with_reasoning: 1, with_alternatives: 0,
        }, conflicts: { open_groups: 1, open_individual: 1 }, gaps: [],
      } } });
      if (path.endsWith("/analytics")) return route.fulfill({ json: { data: {
        summary: {}, by_agent_pair: [{ agent_a: "platform", agent_b: "infrastructure", count: 1, open: 1, resolved: 0 }],
        trend: [{ date: "2025-06-01", detected: 1, resolved: 0 }],
      } } });
      if (path.endsWith("/query") || path.endsWith("/recent")) {
        return route.fulfill({ json: { data: [decision], total: 1, limit: 5, offset: 0, has_more: false } });
      }
      return route.fulfill({ json: { data: [], total: 0, limit: 25, offset: 0, has_more: false } });
    });
    await page.goto("/");
    const main = page.getByRole("main");
    await expect(main.getByText("1 detected · 0 resolved")).toBeVisible();
    await expect(main.getByText("1 decision", { exact: true })).toBeVisible();
    const outcome = main.getByText(decision.outcome);
    await expect(outcome).toBeVisible();
    expect(await outcome.evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true);
    expect(await main.evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true);
    await main.getByRole("link", { name: "Open Conflicts" }).click();
    await expect(page).toHaveURL(/\/conflicts$/);
  });

  test("keeps filtered decisions readable on a phone and links a run to conflict review", async ({ page }) => {
    await page.setViewportSize({ width: 375, height: 812 });
    await page.goto("/login");
    await setupAuth(page);
    const pair = {
      id: "c-01", decision_a_id: "d-002", decision_b_id: sampleDecision.id,
      agent_a: "reviewer", agent_b: sampleDecision.agent_id,
      run_a: "r-002", run_b: sampleDecision.run_id,
      decision_type: sampleDecision.decision_type, conflict_kind: "cross_agent",
      outcome_a: "Use MongoDB", outcome_b: sampleDecision.outcome,
      confidence_a: 0.73, confidence_b: sampleDecision.confidence,
      status: "open", severity: "high", detected_at: sampleDecision.created_at,
      decided_at_a: sampleDecision.created_at, decided_at_b: sampleDecision.created_at,
    };
    await page.route("**/v1/**", route => {
      const path = new URL(route.request().url()).pathname;
      if (path.endsWith("/subscribe")) return route.abort();
      if (path.endsWith("/query")) return route.fulfill({ json: {
        data: [{ ...sampleDecision, project: "demo" }], total: 1, has_more: false, limit: 25, offset: 0,
      } });
      if (path.endsWith("/facets")) return route.fulfill({ json: { data: { types: ["architecture"], projects: ["demo"] } } });
      if (path.endsWith("/runs/r-001")) return route.fulfill({ json: { data: {
        run: { id: sampleDecision.run_id, agent_id: sampleDecision.agent_id, started_at: sampleDecision.created_at, status: "completed" },
        decisions: [{ ...sampleDecision, outcome_score: 1,
          assessment_summary: { total: 1, correct: 0, partially_correct: 0, incorrect: 1 } }],
        events: Array.from({ length: 51 }, (_, i) => ({
          id: `event-${i}`, sequence_num: i + 1, event_type: "tool_call",
          occurred_at: sampleDecision.created_at, payload: { file: `batch-${i + 1}.csv` },
        })),
        truncated_events: true,
        decision_enrichments: {
          [sampleDecision.id]: {
            integrity: { status: "verified" }, revisions: { count: 0, items: [] },
            lineage: {}, conflicts: { count: 1, items: [pair] },
          },
        },
      } } });
      if (path.endsWith("/conflicts/c-01")) return route.fulfill({ json: { data: pair } });
      return route.fulfill({ json: { data: [] } });
    });
    await page.goto("/decisions?project=demo&agent=coder&sort=confidence&dir=desc");
    const decision = page.getByRole("link", { name: sampleDecision.outcome });
    await expect(decision).toBeInViewport({ ratio: 1 });
    await decision.click();
    const back = page.getByRole("main").getByRole("link", { name: "Decisions", exact: true });
    await back.click();
    await expect(page.getByRole("combobox", { name: "Project" })).toHaveValue("demo");
    await expect(page.getByRole("combobox", { name: "Sort by" })).toHaveValue("confidence");
    await expect(page.getByRole("button", { name: "Sort ascending" })).toBeVisible();
    await decision.click();
    await expect(page.getByText("Hash matches")).toBeVisible();
    await expect(page.getByText("1 incorrect")).toBeVisible();
    await expect(page.getByText("Outcome Score")).toHaveCount(0);
    await expect(page.getByText(sampleDecision.reasoning)).toBeInViewport();
    await expect(page.getByText("The event list may be incomplete.")).toBeVisible();
    await page.getByText("Event timeline (51)").click();
    await expect(page.getByText(/batch-1\.csv/)).toBeVisible();
    await expect(page.getByText(/batch-51\.csv/)).toHaveCount(0);
    await page.getByRole("button", { name: "Next events" }).click();
    await expect(page.getByText(/batch-51\.csv/)).toBeVisible();
    await page.getByRole("button", { name: "Previous events" }).click();
    await expect(page.getByText(/batch-1\.csv/)).toBeVisible();
    await page.getByText("Event timeline (51)").click();
    const review = page.getByRole("link", { name: /Review conflict/ });
    await expect(review).toBeVisible();
    expect(await page.getByRole("main").evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true);
    await review.click();
    await expect(page.getByRole("heading", { name: "Conflict details" })).toBeVisible();
    await expect(page.getByRole("button", { name: /Side [AB]/ }).first()).toContainText(sampleDecision.outcome);
    await page.getByRole("link", { name: "View decision" }).first().click();
    await page.getByRole("link", { name: "Conflict details" }).click();
    await expect(page).toHaveURL(/\/conflicts\/c-01$/);
  });

  test("shows empty state when no decisions exist", async ({ page }) => {
    await page.goto("/login");
    await setupAuth(page);

    await page.route("**/v1/query", (route) =>
      route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          data: [],
          total: 0,
          has_more: false,
          limit: 25,
          offset: 0,
        }),
      }),
    );
    await page.route("**/v1/agents*", (route) =>
      route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          data: { agents: [] },
          meta: { request_id: "r1", timestamp: new Date().toISOString() },
        }),
      }),
    );
    await page.route("**/v1/subscribe*", (route) => route.abort());

    await page.goto("/decisions");

    await expect(page.getByText("No decisions found")).toBeVisible();
  });
});

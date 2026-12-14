import { test, expect } from "@playwright/test";

const EXPIRES_AT = new Date(Date.now() + 24 * 60 * 60 * 1000).toISOString();

function setupAuth(page: import("@playwright/test").Page) {
  return page.evaluate((expiresAt: string) => {
    localStorage.setItem("akashi_token", "tok_test_123");
    localStorage.setItem("akashi_agent_id", "admin");
    localStorage.setItem("akashi_expires_at", expiresAt);
  }, EXPIRES_AT);
}

const sampleConflictGroup = {
  id: "cg-001",
  agent_a: "coder",
  agent_b: "reviewer",
  conflict_kind: "cross_agent",
  decision_type: "architecture",
  first_detected_at: "2025-06-01T00:00:00Z",
  last_detected_at: "2025-06-15T00:00:00Z",
  conflict_count: 2,
  open_count: 1,
  representative: {
    id: "c-001",
    conflict_kind: "cross_agent",
    decision_a_id: "d-001",
    decision_b_id: "d-002",
    org_id: "org-1",
    agent_a: "coder",
    agent_b: "reviewer",
    run_a: "r-001",
    run_b: "r-002",
    decision_type: "architecture",
    outcome_a: "Use PostgreSQL",
    outcome_b: "Use MongoDB",
    confidence_a: 0.9,
    confidence_b: 0.7,
    reasoning_a: null,
    reasoning_b: null,
    decided_at_a: "2025-06-01T00:00:00Z",
    decided_at_b: "2025-06-02T00:00:00Z",
    detected_at: "2025-06-02T01:00:00Z",
    explanation: "Agents disagree on the database choice",
    category: "strategic",
    severity: "high",
    status: "open",
    resolved_by: null,
    resolved_at: null,
    resolution_note: null,
  },
  open_conflicts: [
    {
      id: "c-001",
      conflict_kind: "cross_agent",
      decision_a_id: "d-001",
      decision_b_id: "d-002",
      org_id: "org-1",
      agent_a: "coder",
      agent_b: "reviewer",
      run_a: "r-001",
      run_b: "r-002",
      decision_type: "architecture",
      outcome_a: "Use PostgreSQL",
      outcome_b: "Use MongoDB",
      confidence_a: 0.9,
      confidence_b: 0.7,
      reasoning_a: null,
      reasoning_b: null,
      decided_at_a: "2025-06-01T00:00:00Z",
      decided_at_b: "2025-06-02T00:00:00Z",
      detected_at: "2025-06-02T01:00:00Z",
      explanation: "Agents disagree on the database choice",
      category: "strategic",
      severity: "high",
      status: "open",
      resolved_by: null,
      resolved_at: null,
      resolution_note: null,
    },
  ],
};

test.describe("Conflicts page", () => {
  test("displays conflict groups", async ({ page }) => {
    await page.goto("/login");
    await setupAuth(page);

    await page.route("**/v1/conflict-groups*", (route) =>
      route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          data: [sampleConflictGroup],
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
          data: { agents: [] },
          meta: { request_id: "r1", timestamp: new Date().toISOString() },
        }),
      }),
    );
    await page.route("**/v1/subscribe*", (route) => route.abort());

    await page.goto("/conflicts");

    await expect(page.getByRole("heading", { name: "Conflicts" })).toBeVisible();
    await expect(page.getByText("coder", { exact: true })).toHaveCount(2);
    await expect(page.getByText("reviewer", { exact: true })).toHaveCount(2);
    await expect(
      page.getByText("Agents disagree on the database choice"),
    ).toBeVisible();
    await expect(page.getByText("High", { exact: true })).toBeVisible();
  });

  test("shows empty state when no conflicts", async ({ page }) => {
    await page.goto("/login");
    await setupAuth(page);

    await page.route("**/v1/conflict-groups*", (route) =>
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

    await page.goto("/conflicts");

    await expect(
      page.getByText("No open conflicts", { exact: true }),
    ).toBeVisible();
  });

  test("resolves only the selected conflict by default", async ({ page }) => {
    await page.goto("/login");
    await setupAuth(page);

    await page.route("**/v1/conflict-groups*", (route) =>
      route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          data: [sampleConflictGroup],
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
          data: { agents: [] },
          meta: { request_id: "r1", timestamp: new Date().toISOString() },
        }),
      }),
    );
    await page.route("**/v1/subscribe*", (route) => route.abort());

    await page.route("**/v1/conflicts/c-001", (route) =>
      route.fulfill({ json: { data: sampleConflictGroup.representative } }),
    );
    await page.goto("/conflicts");
    await page.getByRole("button", { name: "Adjudicate" }).click();

    const dialog = page.getByRole("dialog", { name: "Adjudicate Conflict" });
    await dialog.getByRole("button", { name: /Side A.*PostgreSQL/ }).click();
    await expect(dialog.getByRole("checkbox", { name: /Also resolve/ })).not.toBeChecked();
    const saved = page.waitForRequest((request) =>
      request.method() === "PATCH" && request.url().endsWith("/v1/conflicts/c-001"),
    );
    await dialog.getByRole("button", { name: "Save" }).click();
    expect((await saved).postDataJSON()).toMatchObject({
      status: "resolved",
      winning_decision_id: "d-001",
      cascade: false,
    });
    await expect(dialog).toBeHidden();
  });
  test("previews a cascade and undoes the unchanged members", async ({ page }) => {
    await page.goto("/login");
    await setupAuth(page);
    await page.route("**/v1/agents*", (route) => route.fulfill({ json: { data: [] } }));
    await page.route("**/v1/subscribe*", (route) => route.abort());
    await page.route("**/v1/conflict-groups*", (route) =>
      route.fulfill({ json: { data: [sampleConflictGroup], total: 1, limit: 25, offset: 0 } }));
    const record = {
      id: "batch-1", conflict_id: "c-001", mode: "cascade", active_ms: 80000,
      question: "Where should invoices live?", resolution_ms: 690000,
      reviewed_at: "2025-06-20T12:00:00Z", count: 2, confirmed: true, changed: 0,
    };
    await page.route("**/v1/conflicts/c-001", (route) => route.fulfill({
      json: { data: { ...sampleConflictGroup.representative, resolution_batch_id: record.id } },
    }));
    await page.route("**/v1/conflicts/c-001/preview", (route) =>
      route.fulfill({ json: { data: {
        token: "preview-1",
        related: [{
          conflict_id: "c-002", decision_a_id: "d3", decision_b_id: "d4",
          agent_a: "coder", agent_b: "reviewer", similarity_a: 0.91, similarity_b: 0.58,
          outcome_a: "Store invoices in PostgreSQL", outcome_b: "Store invoices in MongoDB",
          winning_decision_id: "d3", question: "Where should invoices live?",
        }],
      } } }));
    let undone = false;
    await page.route("**/v1/resolution-batches", (route) =>
      route.fulfill({ json: { data: [{ ...record, undone_at: undone ? new Date().toISOString() : undefined }] } }));
    await page.route("**/v1/resolution-batches/batch-1/undo", (route) => {
      undone = true;
      return route.fulfill({ json: { data: { reopened: 2, skipped: 0 } } });
    });
    await page.goto("/conflicts");
    await page.getByRole("button", { name: "Adjudicate" }).click();
    const dialog = page.getByRole("dialog");
    await dialog.getByRole("button", { name: /Side A.*PostgreSQL/ }).click();
    await dialog.getByRole("checkbox", { name: /Also resolve/ }).check();
    await expect(dialog.getByText("Proposed winner")).toBeVisible();
    await expect(dialog.getByText("91.0%")).toBeVisible();
    await expect(dialog.getByText("Where should invoices live?")).toBeVisible();
    await page.setViewportSize({ width: 375, height: 810 });
    const save = dialog.getByRole("button", { name: "Save" });
    const evidence = dialog.getByText("Store invoices in MongoDB");
    await evidence.evaluate((node) => node.scrollIntoView({ block: "center" }));
    await expect(evidence).toBeInViewport({ ratio: 1 });
    await expect(save).toBeInViewport({ ratio: 1 });
    const actionBar = await save.evaluate((button) => {
      const footer = button.parentElement!.getBoundingClientRect();
      const modal = button.closest('[role="dialog"]')!.getBoundingClientRect();
      return { top: footer.top, bottomGap: modal.bottom - footer.bottom };
    });
    expect(actionBar.bottomGap).toBeLessThanOrEqual(2);
    expect(await evidence.evaluate((node) => node.getBoundingClientRect().bottom)).toBeLessThan(actionBar.top);
    const saved = page.waitForRequest((request) => request.method() === "PATCH");
    await dialog.getByRole("button", { name: "Save" }).click();
    expect((await saved).postDataJSON()).toMatchObject({
      cascade: true, winning_decision_id: "d-001", review: { preview_token: "preview-1" },
    });
    await page.getByRole("link", { name: "View or undo" }).click();
    await expect(page.getByText("2 conflicts", { exact: true })).toBeVisible();
    await page.getByRole("button", { name: "Undo", exact: true }).click();
    expect(undone).toBe(false);
    await page.getByRole("button", { name: "Confirm undo" }).click();
    await expect(page.getByText("Reopened 2. Skipped 0.")).toBeVisible();
    expect(undone).toBe(true);
  });
});

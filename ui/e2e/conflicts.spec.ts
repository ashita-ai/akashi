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
    await expect(page.locator("section").getByText("High", { exact: true })).toBeVisible();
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

  test("navigates filtered evidence at phone width and refreshes a stale synthesis without losing work", async ({ page }) => {
    await page.setViewportSize({ width: 320, height: 700 });
    await page.goto("/login");
    await setupAuth(page);
    const pair = {
      ...sampleConflictGroup.representative,
      disputed_question: "Where do we store invoices?",
      claim_text_a: "Only relational storage meets the reporting requirement.",
      project_a: "alpha/beta", project_b: "alpha/beta",
      reasoning_a: "invoice_".repeat(45),
    };
    let previews = 0;
    const saved: Array<{ review: { preview_token: string }; outcome: string }> = [];
    await page.route("**/v1/**", async (route) => {
      const url = new URL(route.request().url());
      if (url.pathname.includes("/subscribe")) return route.abort();
      if (url.pathname.endsWith("/facets")) {
        return route.fulfill({ json: { data: { projects: ["alpha/beta"], types: [] } } });
      }
      if (url.pathname.endsWith("/conflict-groups")) {
        return route.fulfill({ json: {
          data: [{ ...sampleConflictGroup, representative: pair, open_conflicts: [pair] }],
          total: 1, has_more: false, limit: 25, offset: 0,
        } });
      }
      if (url.pathname.endsWith("/preview")) {
        return route.fulfill({ json: { data: { token: `preview-${++previews}`, related: [] } } });
      }
      if (url.pathname.endsWith("/adjudicate")) {
        saved.push(route.request().postDataJSON());
        if (saved.length === 1) {
          return route.fulfill({ status: 409, json: { error: { code: "CONFLICT", message: "Impact changed" } } });
        }
        return route.fulfill({ json: { data: { ...pair, status: "resolved" } } });
      }
      if (url.pathname.endsWith("/c-001")) return route.fulfill({ json: { data: pair } });
      return route.fulfill({ json: { data: [] } });
    });

    await page.goto("/conflicts");
    const menu = page.getByRole("button", { name: "Open sidebar" });
    await menu.click();
    await expect(page.getByRole("button", { name: "Close sidebar" })).toBeFocused();
    await page.keyboard.press("Escape");
    await expect(menu).toBeFocused();
    await expect(page.getByRole("navigation")).toHaveCount(0);
    await page.getByRole("button", { name: "More filters" }).click();
    await page.keyboard.press("Tab");
    const project = page.getByRole("combobox", { name: "Project" });
    await expect(project).toBeFocused();
    await project.selectOption("alpha/beta");
    await page.getByRole("button", { name: "Evidence" }).click();
    await expect(page.getByText(pair.claim_text_a)).toBeVisible();
    const main = page.getByRole("main");
    expect(await main.evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true);
    await page.getByRole("link", { name: "Details" }).click();
    await expect(page.getByText(pair.claim_text_a)).toBeVisible();
    expect(await main.evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true);
    await page.getByRole("link", { name: "Back to conflicts" }).click();
    await expect(project).toHaveValue("alpha/beta");
    await page.getByRole("button", { name: "Reconcile" }).click();
    const modal = page.getByRole("dialog");
    const outcome = modal.getByLabel(/Synthesis outcome/);
    await outcome.fill("Archive invoices in PostgreSQL.");
    await modal.getByRole("checkbox", { name: /Replace both/ }).check();
    const submit = modal.getByRole("button", { name: "Reconcile", exact: true });
    await submit.click();
    const refresh = modal.getByRole("button", { name: "Refresh preview" });
    await expect(refresh).toBeInViewport();
    await expect(submit).toBeDisabled();
    await refresh.click();
    const acknowledge = modal.getByRole("button", { name: "Acknowledge updated preview" });
    await expect(acknowledge).toBeVisible();
    await expect(modal.getByRole("heading", { name: "Reconcile Conflict" })).toBeInViewport({ ratio: 1 });
    await expect(submit).toBeDisabled();
    await expect(outcome).toHaveValue("Archive invoices in PostgreSQL.");
    await acknowledge.click();
    await submit.click();
    await expect(modal).toBeHidden();
    expect(saved.map(row => row.review.preview_token)).toEqual(["preview-1", "preview-2"]);
    expect(saved[1]?.outcome).toBe("Archive invoices in PostgreSQL.");
  });

  test("returns keyboard focus to the expanded pair on a narrow filtered queue", async ({ page }) => {
    await page.setViewportSize({ width: 320, height: 668 });
    await page.goto("/login");
    await setupAuth(page);

    const pairs = [1, 2, 3].map(i => ({
      ...sampleConflictGroup.representative, id: `pair-${i}`,
      decision_a_id: `d-a-${i}`, decision_b_id: `d-b-${i}`,
      run_a: `r-a-${i}`, run_b: `r-b-${i}`,
      disputed_question: `Retention for account ${i}?`,
    }));
    const earlier = [1, 2, 3, 4, 5].map(i => {
      const pair = { ...sampleConflictGroup.representative, id: `other-${i}` };
      return { ...sampleConflictGroup, id: `group-${i}`, representative: pair, open_conflicts: [pair] };
    });
    const group = { ...sampleConflictGroup, representative: pairs[0], open_count: 3, conflict_count: 3, open_conflicts: pairs };
    let resolved = false;
    let release!: () => void;
    const loading = new Promise<void>(resolve => { release = resolve; });
    await page.route("**/v1/**", async route => {
      const path = new URL(route.request().url()).pathname;
      if (path.endsWith("/subscribe")) return route.abort();
      if (path.endsWith("/facets")) {
        return route.fulfill({ json: { data: { projects: ["ledgers"], types: [] } } });
      }
      if (path.endsWith("/conflict-groups")) {
        const data = resolved ? earlier : [...earlier, group];
        return route.fulfill({ json: { data, total: data.length, has_more: false } });
      }
      if (path.endsWith("/runs/r-a-3")) {
        return route.fulfill({ json: { data: {
          run: { id: "r-a-3", agent_id: "coder", status: "completed", started_at: pairs[2].decided_at_a },
          decisions: [{ id: "d-a-3", run_id: "r-a-3", agent_id: "coder", decision_type: "architecture",
            outcome: pairs[2].outcome_a, confidence: 0.9, created_at: pairs[2].decided_at_a }],
        } } });
      }
      if (path.endsWith("/conflicts/pair-3")) {
        await loading;
        if (route.request().method() === "PATCH") resolved = true;
        return route.fulfill({ json: { data: { ...pairs[2], status: resolved ? "resolved" : "open" } } });
      }
      return route.fulfill({ json: { data: [] } });
    });

    await page.goto("/conflicts?severity=high&project=ledgers");
    await page.getByRole("button", { name: "View 3 pairs" }).press("Enter");
    const details = page.locator('a[href="/conflicts/pair-3"]');
    const back = page.getByRole("link", { name: "Back to conflicts" });
    await details.press("Enter");
    try {
      await expect(back).toBeFocused();
      await expect(page.getByText("Loading conflict details…")).toBeAttached();
    } finally {
      release();
    }
    await expect(page.getByRole("heading", { name: "Conflict details" })).toBeVisible();
    await expect(back).toBeFocused();
    await page.keyboard.press("Enter");
    await expect(details).toBeFocused();
    await expect(details).toBeInViewport();
    await expect(page.getByRole("combobox", { name: "Project" })).toHaveValue("ledgers");

    await page.keyboard.press("Enter");
    await expect(back).toBeFocused();
    await page.goBack();
    await expect(details).toBeFocused();
    await expect(details).toBeInViewport();

    const evidence = page.locator('a[href="/decisions/r-a-3"]');
    await evidence.press("Enter");
    await expect(page.getByRole("main").getByRole("link", { name: "Conflicts", exact: true })).toBeFocused();
    await page.keyboard.press("Enter");
    await expect(evidence).toBeFocused();
    await expect(evidence).toBeInViewport();

    // If the group disappears during review, avoid a stale link or a destructive action.
    await details.press("Enter");
    await page.getByRole("button", { name: "Resolve", exact: true }).press("Enter");
    await expect(page.getByText("Resolved", { exact: true })).toBeVisible();
    await back.press("Enter");
    const closestGroup = page.getByRole("button", { name: "Evidence" }).last();
    await expect(closestGroup).toBeFocused();
    await expect(closestGroup).toBeInViewport();
    await expect(details).toHaveCount(0);
  });

  test("keeps unsaved reviews across Escape and backdrop taps until explicitly discarded", async ({ page }) => {
    await page.setViewportSize({ width: 320, height: 640 });
    await page.goto("/login");
    await setupAuth(page);
    const writes: string[] = [];
    await page.route("**/v1/**", route => {
      const url = new URL(route.request().url());
      if (route.request().method() !== "GET") writes.push(url.pathname);
      if (url.pathname.includes("/subscribe")) return route.abort();
      if (url.pathname.endsWith("/conflict-groups")) {
        return route.fulfill({ json: { data: [sampleConflictGroup], total: 1, has_more: false } });
      }
      if (url.pathname.endsWith("/c-001")) {
        return route.fulfill({ json: { data: sampleConflictGroup.representative } });
      }
      return route.fulfill({ json: { data: [] } });
    });

    await page.goto("/conflicts");
    const modal = page.getByRole("dialog");
    const prompts: string[] = [];
    let discard = false;
    page.on("dialog", async dialog => {
      prompts.push(dialog.message());
      if (discard) await dialog.accept();
      else await dialog.dismiss();
    });

    const adjudicate = page.getByRole("button", { name: "Adjudicate" });
    await adjudicate.press("Enter");
    const note = modal.getByLabel("Note (optional)");
    await note.fill("Keep the payroll data in the EU.");
    await note.press("Escape");
    await expect.poll(() => prompts.length).toBe(1);
    await expect(note).toHaveValue("Keep the payroll data in the EU.");
    await expect(note).toBeFocused();
    discard = true;
    await modal.getByRole("button", { name: "Cancel" }).click();
    await expect(adjudicate).toBeFocused();

    discard = false;
    const reconcile = page.getByRole("button", { name: "Reconcile" });
    await reconcile.press("Enter");
    const reasoning = modal.getByLabel("Reasoning (optional)");
    await reasoning.fill("The audit policy changed.");
    // Let Playwright verify the new backdrop is stable and receives the
    // pointer event, even when the previous dialog has just closed.
    const backdrop = page.locator('[data-slot="dialog-overlay"][data-state="open"]');
    await backdrop.click({ position: { x: 8, y: 8 } });
    await expect.poll(() => prompts.length).toBe(3);
    await expect(reasoning).toHaveValue("The audit policy changed.");
    discard = true;
    await modal.getByRole("button", { name: "Close" }).click();
    await expect(reconcile).toBeFocused();
    await reconcile.press("Enter");
    await expect(reasoning).toHaveValue("");
    await page.keyboard.press("Escape");
    await expect(reconcile).toBeFocused();
    expect(prompts).toHaveLength(4);
    expect(writes).toEqual([]);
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
    const heading = dialog.getByRole("heading", { name: "Adjudicate Conflict" });
    await expect(heading).toBeInViewport({ ratio: 1 });
    const close = dialog.getByRole("button", { name: "Close", exact: true });
    await expect(close).toBeInViewport({ ratio: 1 });
    const headerBottom = await heading.evaluate((node) => node.getBoundingClientRect().bottom);
    expect(await close.evaluate((node) => node.getBoundingClientRect().bottom)).toBeLessThanOrEqual(headerBottom);
    expect(await evidence.evaluate((node) => node.getBoundingClientRect().top)).toBeGreaterThan(headerBottom);
    await expect(save).toBeInViewport({ ratio: 1 });
    const actionBar = await save.evaluate((button) => {
      const footer = button.parentElement!.getBoundingClientRect();
      const modal = button.closest('[role="dialog"]')!.getBoundingClientRect();
      return { top: footer.top, bottomGap: modal.bottom - footer.bottom };
    });
    expect(actionBar.bottomGap).toBeLessThanOrEqual(2);
    expect(await evidence.evaluate((node) => node.getBoundingClientRect().bottom)).toBeLessThan(actionBar.top);

    // Focus immediately after rotating. Any transition of the dialog's
    // height would scroll against the old layout and hide the note again.
    const note = dialog.getByRole("textbox", { name: "Note (optional)" });
    await page.setViewportSize({ width: 667, height: 375 });
    await note.evaluate((node) => {
      node.focus();
      node.scrollIntoView({ block: "center", behavior: "instant" });
    });
    await dialog.evaluate(async (node) => {
      await Promise.allSettled(node.getAnimations().map(animation => animation.finished));
    });
    await expect(note).toBeInViewport({ ratio: 1 });
    const noteBottom = await note.evaluate(node => node.getBoundingClientRect().bottom);
    expect(noteBottom).toBeLessThan(await save.evaluate(node => node.parentElement!.getBoundingClientRect().top));
    await page.setViewportSize({ width: 375, height: 810 });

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

  test("keyboard shortcuts navigate queue, open help, and preselect false positive", async ({ page }) => {
    await page.goto("/login");
    await setupAuth(page);
    await page.route("**/v1/conflict-groups*", (route) =>
      route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({ data: [sampleConflictGroup], total: 1, has_more: false, limit: 25, offset: 0 }),
      }),
    );
    await page.route("**/v1/conflicts/c-001/review-preview*", (route) =>
      route.fulfill({ json: { data: { preview_token: "p-kbd", active_count: 1, related_count: 0, blocked_count: 0, conflicts: [] } } }),
    );
    await page.route("**/v1/conflicts/c-001*", (route) =>
      route.fulfill({ json: { data: { conflict: sampleConflictGroup.representative, recommendation: null } } }),
    );
    await page.route("**/v1/agents*", (route) => route.fulfill({ json: { data: { agents: [] } } }));
    await page.route("**/v1/decisions/facets*", (route) => route.fulfill({ json: { data: { projects: [], types: [] } } }));
    await page.route("**/v1/subscribe*", (route) => route.abort());

    await page.goto("/conflicts");
    await expect(page.getByText("Agents disagree on the database choice")).toBeVisible();

    await page.keyboard.press("j");
    await expect(page.locator('#conflict-group-row-cg-001 [data-selected="true"]')).toBeVisible();

    await page.keyboard.press("e");
    await expect(page.locator("#queue-group-cg-001")).toHaveAttribute("aria-expanded", "true");
    await page.keyboard.press("e");
    await expect(page.locator("#queue-group-cg-001")).toHaveAttribute("aria-expanded", "false");

    await page.keyboard.press("?");
    await expect(page.getByRole("heading", { name: "Keyboard Shortcuts" })).toBeVisible();
    await page.keyboard.press("Escape");
    await expect(page.getByRole("heading", { name: "Keyboard Shortcuts" })).toBeHidden();

    await page.keyboard.press("f");
    const dialog = page.getByRole("dialog");
    await expect(dialog.getByRole("button", { name: "False Positive" })).toHaveAttribute("aria-pressed", "true");
  });
});

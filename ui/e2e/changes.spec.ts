import { expect, test } from "@playwright/test";

test.use({ timezoneId: "America/Los_Angeles", viewport: { width: 375, height: 780 } });

test("review a replacement and return to the same 25-hour day and project", async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem("akashi_token", "test-token");
    localStorage.setItem("akashi_agent_id", "admin");
    localStorage.setItem("akashi_expires_at", new Date(Date.now() + 86400000).toISOString());
  });
  const common = { agent_id: "ops", decision_type: "policy", project: "billing", active: true };
  const next = { ...common, id: "8c998221-20a4-4fb5-8db4-a08efdaf4c99", run_id: "next", outcome: "Export on demand." };
  const old = { ...common, id: "aaef08f1-bb57-46ba-8d06-454268ff9df3", run_id: "old", outcome: "Export hourly." };
  let confirmed = false;
  let focusedPair: string | null = null;
  const requests: string[] = [];
  await page.route("**/v1/**", route => {
    const req = route.request();
    const { pathname, searchParams } = new URL(req.url());
    const send = (data: unknown) => route.fulfill({ json: { data } });
    if (pathname === "/v1/subscribe") return route.abort();
    if (pathname === "/v1/decisions/facets") return send({ projects: ["billing"] });
    if (pathname === "/v1/changes") {
      requests.push([searchParams.get("project"), searchParams.get("from"), searchParams.get("to")].join(" "));
      return send({ truncated: false, changes: [{
        kind: confirmed ? "supersedes" : "suggested", at: "2025-11-02T10:00:00Z",
        decision: next, peer: { ...old, active: !confirmed },
      }] });
    }
    if (pathname === "/v1/supersedes-suggestions") {
      focusedPair = searchParams.get("focus");
      return send(confirmed ? [] : [{
        superseding_id: next.id, superseded_id: old.id, suggested_by: "detector:cited_replacement",
        superseding_agent_id: "ops", superseded_agent_id: "ops",
        superseding_outcome: next.outcome, superseded_outcome: old.outcome,
        recorded_at: "2025-11-02T10:00:00Z",
      }]);
    }
    if (pathname === `/v1/supersedes-suggestions/${next.id}/${old.id}/confirm` && req.method() === "POST") {
      confirmed = true;
      return send({ status: "confirmed" });
    }
    return send([]);
  });

  await page.goto("/changes?date=2025-11-02&project=billing");
  await page.getByRole("link", { name: "Review suggestion" }).click();
  await page.getByRole("button", { name: "Review replacement" }).click();
  expect(focusedPair).toBe(`${next.id},${old.id}`);
  expect(confirmed).toBe(false);
  const dialog = page.getByRole("dialog");
  await expect(dialog).toContainText(old.outcome);
  await expect(dialog).toContainText(next.outcome);
  await dialog.getByRole("button", { name: "Confirm replacement" }).click();
  await expect(page.getByText("No pending supersedes suggestions")).toBeVisible();
  await page.getByRole("link", { name: "Back to changes" }).click();
  await expect(page.getByText("Replaced", { exact: true })).toBeVisible();
  await expect(page.getByText("Retired", { exact: true })).toBeVisible();
  await expect(page.getByLabel("Local date")).toHaveValue("2025-11-02");
  expect(requests.length).toBeGreaterThanOrEqual(2);
  expect(new Set(requests)).toEqual(new Set(["billing 2025-11-02T07:00:00.000Z 2025-11-03T08:00:00.000Z"]));
  expect(await page.locator("main").evaluate(el => el.scrollWidth - el.clientWidth)).toBeLessThanOrEqual(1);
});

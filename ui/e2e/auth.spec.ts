import { test, expect } from "@playwright/test";

test.describe("Authentication flow", () => {
  test("redirects unauthenticated users to /login", async ({ page }) => {
    await page.goto("/");
    await expect(page).toHaveURL(/\/login/);
  });

  test("login page renders sign-in form", async ({ page }) => {
    await page.goto("/login");
    await expect(page.getByRole("heading", { name: "Sign in" })).toBeVisible();
    await expect(page.getByLabel("Agent ID")).toBeVisible();
    await expect(page.getByLabel("API Key")).toBeVisible();
    await expect(page.getByRole("button", { name: /sign in/i })).toBeVisible();
  });

  test("shows error on invalid credentials", async ({ page }) => {
    await page.goto("/login");

    // Mock the auth endpoint to return 401.
    await page.route("**/auth/token", (route) =>
      route.fulfill({
        status: 401,
        contentType: "application/json",
        body: JSON.stringify({
          error: { code: "UNAUTHORIZED", message: "Invalid credentials" },
          meta: { request_id: "r1", timestamp: new Date().toISOString() },
        }),
      }),
    );

    await page.getByLabel("Agent ID").fill("bad-agent");
    await page.getByLabel("API Key").fill("bad-key");
    await page.getByRole("button", { name: /sign in/i }).click();

    await expect(page.getByRole("alert")).toContainText("Invalid credentials");
  });

  test("successful login opens the dashboard without a reload or waiting for data", async ({ page }) => {
    await page.emulateMedia({ reducedMotion: "reduce" });
    const documents: string[] = [];
    page.on("request", request => {
      if (request.isNavigationRequest()) documents.push(new URL(request.url()).pathname);
    });
    const token = "tok_test_123";
    await page.route("**/auth/token", route => route.fulfill({
      json: { data: { token, expires_at: new Date(Date.now() + 86_400_000).toISOString() } },
    }));

    // Hold every data response until the authenticated page is usable. A
    // sidebar link alone must not satisfy the heading assertion.
    let release!: () => void;
    const ready = new Promise<void>(resolve => { release = resolve; });
    const requests: string[] = [];
    const responses: Record<string, unknown> = {
      "/v1/decisions/recent": { data: [], total: 0, has_more: false, limit: 5, offset: 0 },
      "/v1/query": { data: [], total: 0, has_more: false, limit: 500, offset: 0 },
      "/v1/conflicts/analytics": { data: { summary: {}, trend: [] } },
      "/v1/trace-health": { data: { status: "insufficient_data", conflicts: { open_groups: 0 }, gaps: [] } },
    };
    await page.route("**/v1/**", async route => {
      const request = route.request();
      const path = new URL(request.url()).pathname;
      if (path === "/v1/subscribe") return route.abort();
      requests.push(path);
      expect(request.headers().authorization).toBe(`Bearer ${token}`);
      await ready;
      return route.fulfill({ json: responses[path] });
    });

    await page.goto("/login");
    await page.getByLabel("Agent ID").fill("admin");
    await page.getByLabel("API Key").fill("valid-key");
    await page.getByRole("button", { name: /sign in/i }).click();
    const dashboard = page.getByRole("main");
    const heading = dashboard.getByRole("heading", { level: 1, name: "Dashboard" });
    try {
      await expect(heading).toBeVisible();
      await expect(heading).toBeFocused();
      await expect(page).toHaveURL("/");
      await expect(dashboard.getByRole("status")).toHaveText("Loading dashboard…");
      await expect(dashboard.locator(".shimmer").first()).toHaveCSS("animation-name", "none");
      await expect.poll(() => [...requests].sort()).toEqual(Object.keys(responses).sort());
    } finally {
      release();
    }

    await expect(dashboard.getByRole("status")).toHaveText("Dashboard loaded.");
    await expect(dashboard.getByText("No decisions recorded yet.")).toBeVisible();
    await expect(dashboard.getByRole("alert")).toHaveCount(0);
    await page.getByRole("button", { name: "Logout" }).click();
    await expect(page.getByLabel("Agent ID")).toBeFocused();
    await expect(page).toHaveURL("/login");
    expect(documents).toEqual(["/login"]);
  });
});

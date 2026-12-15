import { expect, test } from "@playwright/test";

const site = new URL("../../site/index.html", import.meta.url).href;

// Exercise the same static file published to Pages, without contacting GitHub or any API.
test.use({ offline: true });
test.beforeEach(async ({ page }) => {
  await page.route(/^https?:/, route => route.abort());
});

test("quick start supports keyboard navigation and keeps setup commands in order", async ({ page }) => {
  await page.goto(site + "#quick-start");
  const local = page.getByRole("tab", { name: "Local MCP" });
  const complete = page.getByRole("tab", { name: "Complete stack" });
  const selfHosted = page.getByRole("tab", { name: "Self-hosted" });
  const panel = page.getByRole("tabpanel");
  await expect(local).toHaveAttribute("aria-selected", "true");
  await expect(panel).toHaveAccessibleName("Local MCP");
  await expect(panel).toContainText("make build-local");

  await local.press("ArrowRight");
  await expect(complete).toBeFocused();
  await expect(panel).toHaveAccessibleName("Complete stack");
  await expect(panel).toContainText("docker compose -f docker-compose.complete.yml up -d");

  await complete.press("End");
  await expect(selfHosted).toBeFocused();
  await expect(panel).toHaveAccessibleName("Self-hosted");
  const [env, commands] = await panel.locator("pre").allInnerTexts();
  expect(env).toContain("AKASHI_JWT_PRIVATE_KEY=/data/jwt_private.pem");
  expect(env).toContain("AKASHI_JWT_PUBLIC_KEY=/data/jwt_public.pem");
  expect(commands).toMatch(/docker compose -f docker-compose\.complete\.yml run --rm keygen[\s\S]+docker compose up -d --build akashi[\s\S]+\/readyz/);
  await page.keyboard.press("Tab");
  await expect(panel).toBeFocused();

  await selfHosted.press("ArrowRight");
  await expect(local).toBeFocused();
  await local.press("ArrowLeft");
  await expect(selfHosted).toBeFocused();
  await selfHosted.press("Home");
  await expect(local).toBeFocused();
});

test("small screens keep setup and SDK commands readable and copyable", async ({ page }) => {
  await page.setViewportSize({ width: 320, height: 720 });
  await page.emulateMedia({ reducedMotion: "reduce" });
  await page.goto(site);
  await expect(page.locator(".terminal-body .tl").first()).toHaveCSS("opacity", "1");
  await page.getByRole("link", { name: "Get started" }).click();
  for (const tab of await page.getByRole("tab").all()) {
    await tab.click();
    await expect(tab).toHaveAttribute("aria-selected", "true");
    const clipped = await page.locator(".hero-grid, .qs-tabs, .qs-pane pre, .sdk-install").evaluateAll(
      nodes => nodes.filter(node => node.clientWidth && node.scrollWidth > node.clientWidth + 1)
        .map(node => node.className || node.tagName),
    );
    expect(clipped).toEqual([]);
  }
  const python = page.locator(".sdk-install").filter({ hasText: "pip install" });
  expect(await python.innerText()).toBe("pip install git+https://github.com/ashita-ai/akashi.git#subdirectory=sdk/python");
});

test("review outcome changes the recorded implementation, citation and result", async ({ page }) => {
  await page.goto(site);
  const demo = page.locator(".terminal-body");
  const result = demo.locator(".run:visible");
  for (const [choice, code, outcome, evidence] of [
    ["17 min", "return age_minutes <= 17", "Reject the estimate", "cited the 17-minute decision"],
    ["43 min", "return age_minutes <= 43", "Use the estimate", "cited the 43-minute decision"],
    ["Undecided", "raise NotImplementedError", "Ask for a decision", "no implementation recorded"],
  ]) {
    const button = demo.getByRole("button", { name: choice });
    await button.press("Enter");
    await expect(button).toHaveAttribute("aria-pressed", "true");
    await expect(demo.getByRole("button", { pressed: true })).toHaveCount(1);
    await expect(result.locator("code")).toHaveText(code);
    await expect(result).toContainText(outcome);
    await expect(result).toContainText(evidence);
  }
  await demo.getByRole("link", { name: "How we tested this" }).click();
  await expect(page.locator("#experiment")).toBeInViewport();
});

test.describe("static HTML fallback", () => {
  test.use({ javaScriptEnabled: false });

  test("all setups and documentation remain visible without JavaScript", async ({ page }) => {
    await page.goto(site);
    await expect(page.getByRole("tablist")).toHaveCount(0);
    await expect(page.locator(".run:visible")).toHaveCount(3);
    await expect(page.getByRole("group", { name: "Review outcome" })).toHaveCount(0);
    for (const name of ["Local MCP", "Complete stack", "Self-hosted"]) {
      await expect(page.getByRole("heading", { name })).toBeVisible();
    }
    // Playwright's visibility check alone treats opacity: 0 as visible.
    const transparent = await page.locator("[data-reveal]").evaluateAll(
      nodes => nodes.filter(node => getComputedStyle(node).opacity === "0").length,
    );
    expect(transparent).toBe(0);
    await expect(page.getByRole("link", { name: "self-hosting guide" })).toBeVisible();
  });
});

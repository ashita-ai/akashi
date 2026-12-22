import { expect, test } from "@playwright/test";

const site = new URL("../../site/index.html", import.meta.url).href;

// Exercise the same static file published to Pages, without contacting GitHub or any API.
test.use({ offline: true });
test.beforeEach(async ({ page }) => {
  await page.route(/^https?:/, route => route.abort());
});

test("quick start supports keyboard navigation and keeps setup commands in order", async ({ page }) => {
  await page.goto(site + "#quick-start");
  const local = page.getByRole("tab", { name: "Self-contained" });
  const complete = page.getByRole("tab", { name: "With services" });
  await expect(page.getByRole("tab")).toHaveCount(2);
  const panel = page.getByRole("tabpanel");
  await expect(local).toHaveAttribute("aria-selected", "true");
  await expect(panel).toHaveAccessibleName("Self-contained");
  await expect(panel).toContainText("make build-local");

  await local.press("ArrowRight");
  await expect(complete).toBeFocused();
  await expect(panel).toHaveAccessibleName("With services");
  await expect(panel).toContainText("docker compose -f docker-compose.complete.yml up -d");

  const alternate = panel.locator("details");
  await alternate.locator("summary").click();
  const [env, commands] = await alternate.locator("pre").allInnerTexts();
  expect(env).toContain("AKASHI_JWT_PRIVATE_KEY=/data/jwt_private.pem");
  expect(env).toContain("AKASHI_JWT_PUBLIC_KEY=/data/jwt_public.pem");
  expect(commands).toMatch(/docker compose -f docker-compose\.complete\.yml run --rm keygen[\s\S]+docker compose up -d --build akashi[\s\S]+\/readyz/);
  await complete.press("Tab");
  await expect(panel).toBeFocused();

  await complete.press("ArrowRight");
  await expect(local).toBeFocused();
  await local.press("ArrowLeft");
  await expect(complete).toBeFocused();
  await local.press("End");
  await expect(complete).toBeFocused();
  await complete.press("Home");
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
    if (await tab.innerText() === "With services") await page.locator("#qs-cloud summary").click();
    const clipped = await page.locator(".hero-grid, .qs-tabs, .qs-pane pre, .sdk-install").evaluateAll(
      nodes => nodes.filter(node => node.clientWidth && node.scrollWidth > node.clientWidth + 1)
        .map(node => node.className || node.tagName),
    );
    expect(clipped).toEqual([]);
  }
  const installs = await page.locator(".sdk-install").allInnerTexts();
  expect(installs).toEqual([
    "go get github.com/ashita-ai/akashi/sdk/go/akashi",
    "pip install git+https://github.com/ashita-ai/akashi.git#subdirectory=sdk/python",
    "cd sdk/typescript && npm install && npm run build",
  ]);
  await expect(page.locator("nav a", { hasText: "Docs" })).toHaveAttribute("href", "docs/");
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
    const selected = page.locator(".route[aria-current=true]");
    await expect(selected).toHaveCount(1);
    const route = choice === "17 min" ? "7164c1a6 → 835ce872"
      : choice === "43 min" ? "2b64d826 → acbc8624" : "No implementation recorded";
    await expect(selected).toContainText(route);
  }
  await demo.getByRole("link", { name: "See both implementations" }).click();
  await expect(page.locator("#experiment")).toBeInViewport();
});

test("the citation replay separates model proposals from client checks", async ({ page }) => {
  await page.goto(site + "#citation-test");
  const proof = page.locator("#citation-test");
  await expect(proof.getByRole("meter", { name: "Correct with records alone" })).toHaveAttribute("value", "24");
  await expect(proof.getByRole("meter", { name: "Correct with review history" })).toHaveAttribute("value", "48");
  await expect(proof.getByRole("meter", { name: "Withheld by the model" })).toHaveAttribute("value", "0");
  await expect(proof.getByRole("meter", { name: "Withheld by the client check" })).toHaveAttribute("value", "48");
  await expect(proof.getByRole("link")).toHaveAttribute("href", /examples\/python\/handoff$/);
  await expect(proof).toContainText("96 synthetic cases");
  await expect(proof).toContainText("That step needed no model call.");
  await expect(proof).toContainText("example host allows 4 of 32 writes");
});

test("compare approved policies across every tested minute", async ({ page }) => {
  await page.goto(site + "#experiment");
  const age = page.getByRole("slider", { name: "Age of arrival estimate" });
  await expect(age).toHaveValue("30");
  await expect(age).toHaveAttribute("aria-valuetext", /17 minute limit rejects.*43 minute limit accepts/);
  await age.press("Home");
  await expect(age).toHaveValue("0");
  await age.press("ArrowRight");
  await expect(age).toHaveValue("1");
  const outcomes = await age.evaluate(control => {
    const input = control as HTMLInputElement;
    return Array.from({ length: 101 }, (_, minute) => {
      input.value = String(minute);
      input.dispatchEvent(new Event("input"));
      return Array.from(document.querySelectorAll(".series strong"), node => node.textContent);
    });
  });
  for (const [minute, result] of outcomes.entries()) {
    expect(result).toEqual([minute <= 17 ? "Use" : "Reject", minute <= 43 ? "Use" : "Reject"]);
  }
  expect(outcomes.filter(([a, b]) => a !== b)).toHaveLength(26);
  await expect(page.locator("#age-value")).toHaveText("100 min");
});

test("the diagrams fit a phone and explain the two ways to run Akashi", async ({ page }) => {
  await page.setViewportSize({ width: 320, height: 720 });
  await page.goto(site);
  const diagram = page.getByRole("figure", { name: "Where does Qdrant fit?" });
  await expect(diagram).toContainText("SQLite alone");
  await expect(diagram).toContainText("PostgreSQL");
  await expect(diagram).toContainText("Qdrant and an embedding provider");
  const example = page.locator("#search-example");
  await expect(example.getByRole("meter", { name: "Semantic, rephrased" })).toHaveAttribute("value", "6");
  await expect(example.getByRole("meter", { name: "Text, rephrased" })).toHaveAttribute("value", "0");
  await example.getByText("Inspect the six searches").click();
  await expect(example.locator("tbody tr")).toHaveCount(6);
  await expect(example.locator("tbody tr").nth(1)).toContainText("money back");
  const clipped = await page.locator(".proof, .route, .route div, .track").evaluateAll(
    nodes => nodes.filter(node => node.scrollWidth > node.clientWidth + 1).map(node => node.className),
  );
  expect(clipped).toEqual([]);
});

test.describe("static HTML fallback", () => {
  test.use({ javaScriptEnabled: false });

  test("all setups and documentation remain visible without JavaScript", async ({ page }) => {
    await page.goto(site);
    await expect(page.getByRole("tablist")).toHaveCount(0);
    await expect(page.locator(".run:visible")).toHaveCount(3);
    await expect(page.getByRole("slider")).toBeDisabled();
    await expect(page.locator("#range-description")).toContainText("26 of 101");
    await expect(page.getByRole("group", { name: "Review outcome" })).toHaveCount(0);
    for (const name of ["Self-contained", "With services"]) {
      await expect(page.getByRole("heading", { name })).toBeVisible();
    }
    // Playwright's visibility check alone treats opacity: 0 as visible.
    const transparent = await page.locator("[data-reveal]").evaluateAll(
      nodes => nodes.filter(node => getComputedStyle(node).opacity === "0").length,
    );
    expect(transparent).toBe(0);
    await page.locator("#qs-cloud summary").click();
    await expect(page.getByRole("link", { name: "self-hosting guide" })).toBeVisible();
  });
});

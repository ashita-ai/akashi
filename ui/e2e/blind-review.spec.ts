import { readFile } from "node:fs/promises";
import { expect, test } from "@playwright/test";

const url = new URL("../../scripts/conflict_review.html", import.meta.url).href;
const outcome = '<img src="https://example.invalid/private" onerror="alert(1)"> use Redis';
const text = (outcome: string) => ({ type: "architecture", created: "2026-10-10", outcome });
const row = (id: string) => ({
  id: id.repeat(64),
  text: [text(outcome), text("Use Memcached instead")],
  label: "",
  rationale: "",
});
const packet = { slot: "a", study: "d".repeat(64), reviewer: "", rows: [row("a"), row("b")] };
const file = (data: unknown) => ({
  name: "review.json",
  mimeType: "application/json",
  buffer: Buffer.from(JSON.stringify(data)),
});

test("blind packet supports offline draft download and resume without rendering decision HTML", async ({ page }) => {
  const remote: string[] = [];
  page.on("request", (req) => {
    if (req.url().startsWith("http")) remote.push(req.url());
  });
  await page.goto(url);
  await page.locator("#file").setInputFiles(file(packet));
  await expect(page.getByText(outcome)).toBeVisible();
  await expect(page.locator("img")).toHaveCount(0);
  await page.getByLabel("Reviewer ID").fill("R1");
  await page.getByRole("heading", { name: "Pair 1 of 2" }).focus();
  await page.keyboard.press("1");
  await page.keyboard.type("Only one cache is allowed.");
  await expect(page.getByText("1 of 2 rated")).toBeVisible();
  const draft = page.waitForEvent("download");
  await page.keyboard.press("Control+s");
  const saved = JSON.parse(await readFile(await (await draft).path(), "utf8"));
  expect(saved.reviewer).toEqual("R1");
  expect(saved.rows[0].label).toEqual("contradiction");
  expect(saved.rows[0].text).toEqual(packet.rows[0].text);

  await page.reload();
  await page.locator("#file").setInputFiles(file(saved));
  await expect(page.getByRole("heading", { name: "Pair 2 of 2" })).toBeVisible();
  await page.getByRole("radio", { name: /Supersession/ }).check();
  await page.getByLabel("What supports your judgment?").fill("This decision explicitly replaces the first.");
  await expect(page.getByText("2 of 2 rated")).toBeVisible();
  const final = page.waitForEvent("download");
  await page.getByRole("button", { name: "Download review" }).click();
  const result = JSON.parse(await readFile(await (await final).path(), "utf8"));
  expect(result.rows[0]).toEqual(saved.rows[0]);
  expect(result.rows[1].label).toEqual("supersession");
  expect(remote).toEqual([]);
});

test("keeps unsaved ratings on invalid import or canceled replacement", async ({ page }) => {
  await page.setViewportSize({ width: 375, height: 780 });
  await page.goto(url);
  await page.locator("#file").setInputFiles(file({ ...packet, slot: "c" }));
  await page.getByRole("radio", { name: /Insufficient/ }).check();
  await page.getByLabel("What supports your judgment?").fill("Missing context.");
  await page.locator("#file").setInputFiles(file({ ...packet, gold: "unrelated" }));
  await expect(page.getByRole("alert")).toContainText("Could not open");
  const confirmation = page.waitForEvent("dialog");
  await page.locator("#file").setInputFiles(file({ ...packet, slot: "b" }));
  await (await confirmation).dismiss();
  await expect(page.getByLabel("What supports your judgment?")).toHaveValue("Missing context.");
  await expect(page.getByText("Blind review · Packet C")).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBeTruthy();
});

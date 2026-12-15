import { describe, it, expect } from "vitest";
import type { ReviewRecord } from "@/lib/api";
import { reviewStats } from "./ReviewHistory";

const now = Date.UTC(2026, 10, 15);
const month = 30 * 86400000;
const sample: ReviewRecord = {
  id: "b1", conflict_id: "a", mode: "cascade", question: "Where do invoices live?",
  active_ms: 60000, resolution_ms: 120000, reviewed_at: new Date(now - month).toISOString(),
  count: 7, changed: 0, reopened: false, confirmed: true, synthesis: false,
};

describe("review quality", () => {
  it("counts one directly confirmed pair per conflict and includes time spent on corrections", () => {
    const stats = reviewStats([
      sample, { ...sample, id: "b2", undone_at: new Date(now).toISOString() },
      { ...sample, id: "b3", conflict_id: "b", changed: 1 },
      { ...sample, id: "b4", conflict_id: "c", mode: "dismiss", confirmed: false },
    ], now);
    expect(stats).toMatchObject({ active: 240000, confirmed: 1, eligible: 2, changes: 1, undos: 1 });
  });

  it("gives new reviews a full follow-up period and omits reopened pairs from durable time", () => {
    const recent = { ...sample, reviewed_at: new Date(now - month + 1).toISOString() };
    expect(reviewStats([recent], now)).toMatchObject({ eligible: 0, median: null });
    const stats = reviewStats([
      recent, sample,
      { ...sample, id: "b2", conflict_id: "b", reopened: true, resolution_ms: 6000000 },
      { ...sample, id: "b3", conflict_id: "c", resolution_ms: 180000 },
    ], now);
    expect(stats).toMatchObject({ eligible: 3, reopen: 1, median: 150000 });
  });
});

import { vi } from "vitest";
import type { AkashiClient } from "akashi";

export function makeClient() {
  return {
    check: vi.fn<AkashiClient["check"]>().mockResolvedValue({
      has_precedent: false,
      decisions: [],
    }),
    trace: vi.fn<AkashiClient["trace"]>().mockResolvedValue({
      run_id: "r1",
      decision_id: "d1",
      event_count: 1,
    }),
  };
}

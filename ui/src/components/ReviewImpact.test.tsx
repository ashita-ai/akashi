import { afterEach, expect, it, vi } from "vitest";
import { renderHook } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { useReview } from "./ReviewImpact";

afterEach(() => {
  vi.restoreAllMocks();
});

it("excludes idle and background time and starts a new clock for the next review", () => {
  const client = new QueryClient({ defaultOptions: { queries: { gcTime: 0 } } });
  let elapsed = 0;
  let focused = true;
  vi.spyOn(performance, "now").mockImplementation(() => elapsed);
  vi.spyOn(document, "hasFocus").mockImplementation(() => focused);
  const hidden = vi.spyOn(document, "hidden", "get").mockReturnValue(false);
  const { result, rerender } = renderHook((id) => useReview(id, null), {
    initialProps: "first",
    wrapper: ({ children }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>,
  });
  elapsed += 90_000;
  window.dispatchEvent(new Event("pointerdown"));
  expect(result.current.input().active_ms).toBe(60_000);
  elapsed += 1500;
  focused = false;
  window.dispatchEvent(new Event("blur"));
  elapsed += 30_000;
  focused = true;
  hidden.mockReturnValue(true);
  window.dispatchEvent(new Event("focus"));
  elapsed += 40_000;
  hidden.mockReturnValue(false);
  document.dispatchEvent(new Event("visibilitychange"));
  elapsed += 500;
  expect(result.current.input().active_ms).toBe(62_000);
  rerender("second");
  expect(result.current.input().active_ms).toBe(0);
});

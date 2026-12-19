import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, act } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { useSSE, handleSSEEvent } from "./sse";

function TestSSEHarness({
  token,
  onAuthError,
}: {
  token: string | null;
  onAuthError?: () => void;
}) {
  const status = useSSE(token, onAuthError);
  return <span data-testid="sse-status">{status}</span>;
}

describe("useSSE", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.spyOn(console, "warn").mockImplementation(() => {});
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it("clears pending reconnect timer on unmount so no zombie reconnect fires", async () => {
    const fetchMock = vi.fn().mockRejectedValue(new Error("network down"));
    vi.stubGlobal("fetch", fetchMock);

    const queryClient = new QueryClient();
    const { unmount } = render(
      <QueryClientProvider client={queryClient}>
        <TestSSEHarness token="token-1" />
      </QueryClientProvider>,
    );

    // Flush microtasks so fetch rejects and finally schedules the reconnect timeout.
    await act(async () => {
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(fetchMock).toHaveBeenCalledTimes(1);

    // Unmount before the reconnect timer fires.
    unmount();

    // Advance well past MAX_RETRY_MS — no second fetch should ever happen.
    await act(async () => {
      vi.advanceTimersByTime(60_000);
      await Promise.resolve();
    });

    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("clears pending reconnect timer on logout (token becomes null)", async () => {
    const fetchMock = vi.fn().mockRejectedValue(new Error("network down"));
    vi.stubGlobal("fetch", fetchMock);

    const queryClient = new QueryClient();
    const { rerender } = render(
      <QueryClientProvider client={queryClient}>
        <TestSSEHarness token="stale-token" />
      </QueryClientProvider>,
    );

    await act(async () => {
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(fetchMock).toHaveBeenCalledTimes(1);

    // Logout sets token to null before the reconnect timer fires.
    rerender(
      <QueryClientProvider client={queryClient}>
        <TestSSEHarness token={null} />
      </QueryClientProvider>,
    );

    await act(async () => {
      vi.advanceTimersByTime(60_000);
      await Promise.resolve();
    });

    // Must never fire a zombie reconnect with stale-token.
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("resumes at a complete frame and ignores duplicate IDs after reconnect", async () => {
    const encoder = new TextEncoder();
    const frame = (id: string) =>
      `id: ${id}\nevent: akashi_conflicts\ndata: {"conflict_id":"c1"}\n\n`;
    const response = (text: string) => new Response(encoder.encode(text), { status: 200 });
    const fetchMock = vi.fn()
      .mockResolvedValueOnce(response(frame("first") + "id: partial\n"))
      .mockResolvedValueOnce(response(frame("first") + frame("reopened") + frame("first")))
      .mockResolvedValueOnce(response("event: akashi_resync\ndata: {}\n\n"));
    vi.stubGlobal("fetch", fetchMock);
    const client = new QueryClient();
    const spy = vi.spyOn(client, "invalidateQueries");
    const { unmount } = render(
      <QueryClientProvider client={client}>
        <TestSSEHarness token="live-token" />
      </QueryClientProvider>,
    );
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    await act(async () => { await vi.advanceTimersToNextTimerAsync(); });
    expect(fetchMock.mock.calls[1][1].headers["Last-Event-ID"]).toBe("first");
    expect(spy.mock.calls.filter(([opts]) => opts?.queryKey?.[0] === "conflicts")).toHaveLength(2);
    await act(async () => { await vi.advanceTimersToNextTimerAsync(); });
    expect(fetchMock.mock.calls[2][1].headers["Last-Event-ID"]).toBe("reopened");
    expect(spy).toHaveBeenCalledWith();
    unmount();
  });

  it.each([
    ["legacy payload", ['data: {"event":"conflict_detected","id":"c1"}\n\n']],
    ["broker frame", [
      "event: akashi_con",
      'flicts\r\ndata: {"source":"binding",\r\ndata: "conflict_id":"c1"}\r\n',
      "\r\n:keepalive\n\n",
    ]],
    ["reopened conflict", [
      'event: akashi_conflicts\ndata: {"event":"conflict_reopened","conflict_id":"c1"}\n\n',
    ]],
  ] as const)("invalidates conflict queries from a %s", async (_, frames) => {
    const encoder = new TextEncoder();
    const chunks = frames.map((frame) => encoder.encode(frame));
    let idx = 0;

    const fetchMock = vi.fn().mockResolvedValue({
      ok: true,
      status: 200,
      body: {
        getReader: () => ({
          read: () => {
            if (idx < chunks.length) {
              return Promise.resolve({ done: false, value: chunks[idx++] });
            }
            // Keep stream open until unmount/abort.
            return new Promise(() => {});
          },
        }),
      },
    });
    vi.stubGlobal("fetch", fetchMock);

    const queryClient = new QueryClient();
    const invalidateSpy = vi.spyOn(queryClient, "invalidateQueries");

    const { unmount } = render(
      <QueryClientProvider client={queryClient}>
        <TestSSEHarness token="live-token" />
      </QueryClientProvider>,
    );

    await act(async () => {
      await Promise.resolve();
      await Promise.resolve();
      await Promise.resolve();
    });

    const invalidatedKeys = invalidateSpy.mock.calls.map(
      (call) => (call[0] as { queryKey?: unknown[] })?.queryKey,
    );
    expect(invalidatedKeys).toContainEqual(["dashboard"]);
    expect(invalidatedKeys).toContainEqual(["analytics"]);
    expect(invalidatedKeys).toContainEqual(["conflict-groups"]);
    expect(invalidatedKeys).toContainEqual(["conflicts"]);
    expect(invalidatedKeys).toContainEqual(["conflict-detail", "c1"]);
    expect(invalidatedKeys.filter((key) => key?.[0] === "dashboard")).toHaveLength(1);

    unmount();
  });
});

describe("handleSSEEvent", () => {
  it("invalidates conflict-groups and conflicts when conflict_detected arrives", () => {
    const queryClient = new QueryClient();
    const invalidateSpy = vi.spyOn(queryClient, "invalidateQueries");

    handleSSEEvent(JSON.stringify({ event: "conflict_detected" }), queryClient);

    const invalidatedKeys = invalidateSpy.mock.calls.map(
      (call) => (call[0] as { queryKey?: unknown[] })?.queryKey,
    );
    expect(invalidatedKeys).toEqual([
      ["dashboard"],
      ["analytics"],
      ["changes"],
      ["supersedes-suggestions"],
      ["resolution-batches"],
      ["conflict-groups"],
      ["conflicts"],
    ]);
  });
});

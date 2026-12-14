import { afterEach, describe, expect, it, vi } from "vitest";
import { act, renderHook } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { AuthProvider, useAuth } from "./auth";

function session(lifetime = 60_000) {
  localStorage.setItem("akashi_token", "old-token");
  localStorage.setItem("akashi_agent_id", "first-agent");
  localStorage.setItem("akashi_expires_at", new Date(Date.now() + lifetime).toISOString());
  const client = new QueryClient();
  client.setQueryData(["dashboard", "recent"], ["first-agent decision"]);
  const { result } = renderHook(useAuth, {
    wrapper: ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={client}>
        <AuthProvider>{children}</AuthProvider>
      </QueryClientProvider>
    ),
  });
  return { client, result };
}

describe("session isolation", () => {
  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it("discards the previous session's data on logout", () => {
    const { result, client } = session();
    act(() => result.current.logout());
    expect(result.current.isAuthenticated).toBe(false);
    expect(client.getQueryData(["dashboard", "recent"])).toBeUndefined();
  });

  it("clears cached data before a new login can reuse the same query key", async () => {
    const { result, client } = session();
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue({
      ok: true,
      json: async () => ({
        data: { token: "new-token", expires_at: new Date(Date.now() + 60_000).toISOString() },
      }),
    }));
    await act(() => result.current.login("second-agent", "test-key"));
    expect(result.current.agentId).toBe("second-agent");
    expect(client.getQueryData(["dashboard", "recent"])).toBeUndefined();
  });

  it.each([
    { token: "", expires_at: "2099-01-01T00:00:00Z" },
    { token: "expired", expires_at: "2001-01-01T00:00:00Z" },
    { token: "missing-expiry" },
  ])("stays signed out on an unusable session ($token)", async (data) => {
    const { result } = session();
    act(() => result.current.logout());
    vi.stubGlobal("fetch", vi.fn(async () => Response.json({ data })));
    await expect(result.current.login("admin", "test-key")).rejects.toThrow(/invalid or expired/);
    expect(result.current.isAuthenticated).toBe(false);
    expect(localStorage.getItem("akashi_token")).toBeNull();
  });

  it("switches sessions and clears cached data when another tab logs in or out", () => {
    const { result, client } = session();
    act(() => {
      localStorage.setItem("akashi_agent_id", "second-agent");
      localStorage.setItem("akashi_token", "new-token");
      window.dispatchEvent(new StorageEvent("storage", { key: "akashi_token" }));
    });
    expect(result.current.agentId).toBe("second-agent");
    expect(result.current.token).toBe("new-token");
    expect(client.getQueryData(["dashboard", "recent"])).toBeUndefined();
    client.setQueryData(["dashboard", "recent"], ["second-agent decision"]);
    act(() => {
      localStorage.clear();
      window.dispatchEvent(new StorageEvent("storage", { key: null }));
    });
    expect(result.current.isAuthenticated).toBe(false);
    expect(client.getQueryData(["dashboard", "recent"])).toBeUndefined();
  });

  it("rearms the expiry timer for tokens lasting longer than a browser timeout", () => {
    vi.useFakeTimers();
    const max = 2_147_483_647;
    const { result, client } = session(max + 10_000);
    act(() => vi.advanceTimersByTime(max));
    expect(result.current.isAuthenticated).toBe(true);
    act(() => vi.advanceTimersByTime(10_000));
    expect(result.current.isAuthenticated).toBe(false);
    expect(client.getQueryData(["dashboard", "recent"])).toBeUndefined();
    expect(localStorage.getItem("akashi_token")).toBeNull();
  });
});

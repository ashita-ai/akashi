import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { renderWithProviders } from "@/test/test-utils";
import Decisions from "./Decisions";

describe("Decisions page", () => {
  beforeEach(() => {
    localStorage.setItem("akashi_token", "test-token");
    localStorage.setItem("akashi_agent_id", "admin");
    localStorage.setItem(
      "akashi_expires_at",
      new Date(Date.now() + 3600_000).toISOString(),
    );
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("shows error UI with retry instead of empty state when API fails", async () => {
    const user = userEvent.setup();
    let queryCalls = 0;

    vi.stubGlobal(
      "fetch",
      vi.fn().mockImplementation((url: string) => {
        if (url.includes("/v1/query")) {
          queryCalls += 1;
          if (queryCalls === 1) {
            return Promise.resolve({
              ok: false,
              status: 500,
              json: () =>
                Promise.resolve({
                  error: { code: "INTERNAL_ERROR", message: "Query engine down" },
                }),
            });
          }
          return Promise.resolve({
            ok: true,
            json: () =>
              Promise.resolve({
                data: [],
                total: 0,
                has_more: false,
                limit: 25,
                offset: 0,
              }),
          });
        }
        if (url.includes("/v1/decisions/facets")) {
          return Promise.resolve({
            ok: true,
            json: () => Promise.resolve({ data: { types: [], projects: [] } }),
          });
        }
        return Promise.resolve({
          ok: true,
          json: () => Promise.resolve({ data: { agents: [] } }),
        });
      }),
    );

    renderWithProviders(<Decisions />);

    await waitFor(() => {
      expect(screen.getByRole("alert")).toBeInTheDocument();
    });
    expect(screen.getByText("Failed to load decisions")).toBeInTheDocument();
    expect(screen.getByText("Query engine down")).toBeInTheDocument();
    expect(screen.queryByText("No decisions found")).not.toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: /Retry/i }));
    await waitFor(() => {
      expect(screen.getByText("No decisions found")).toBeInTheDocument();
    });
  });

  it("guards invalid ?page= params so offset is never NaN or negative", async () => {
    const requestBodies: Array<Record<string, unknown>> = [];

    vi.stubGlobal(
      "fetch",
      vi.fn().mockImplementation((url: string, init?: RequestInit) => {
        if (url.includes("/v1/query")) {
          if (typeof init?.body === "string") {
            requestBodies.push(JSON.parse(init.body));
          }
          return Promise.resolve({
            ok: true,
            json: () =>
              Promise.resolve({
                data: [],
                total: 0,
                has_more: false,
                limit: 25,
                offset: 0,
              }),
          });
        }
        if (url.includes("/v1/decisions/facets")) {
          return Promise.resolve({
            ok: true,
            json: () => Promise.resolve({ data: { types: [], projects: [] } }),
          });
        }
        return Promise.resolve({
          ok: true,
          json: () => Promise.resolve({ data: { agents: [] } }),
        });
      }),
    );

    renderWithProviders(<Decisions />, { initialEntries: ["/decisions?page=0"] });

    await waitFor(() => {
      expect(requestBodies.length).toBeGreaterThan(0);
    });
    expect(requestBodies[0]!.offset).toBe(0);
  });
});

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

  it("recovers an empty page without clearing filters and sorts in both directions", async () => {
    const user = userEvent.setup();
    const requests: unknown[] = [];
    vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
      if (url.includes("/v1/query")) {
        const body = JSON.parse(String(init?.body));
        requests.push(body);
        const row = {
          id: "d-1", run_id: "r-1", outcome: "Archive invoices", agent_id: "platform", project: "demo",
          decision_type: "configuration", confidence: 0.7, completeness_score: 0.3, created_at: "2026-01-01T00:00:00Z",
        };
        return Response.json({ data: body.offset ? [] : [row], has_more: false, limit: 25, offset: body.offset });
      }
      return Response.json({ data: [] });
    }));
    renderWithProviders(<Decisions />, { initialEntries: ["/decisions?agent=platform&project=demo&page=2"] });
    await user.click(await screen.findByRole("button", { name: "Back to first page" }));
    const link = await screen.findByRole("link", { name: "Archive invoices" });
    expect(link).toHaveAttribute("href", "/decisions/r-1");
    expect(screen.getByText("Page 1")).toBeVisible();
    const filters = { agent_id: ["platform"], project: "demo" };
    for (const direction of ["asc", "desc"]) {
      await user.click(await screen.findByRole("button", { name: "Confidence" }));
      await waitFor(() => expect(requests.at(-1)).toMatchObject({
        filters, order_by: "confidence", order_dir: direction, offset: 0,
      }));
    }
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

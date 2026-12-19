import { afterEach, describe, expect, it, vi } from "vitest";
import { screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { renderWithProviders } from "@/test/test-utils";
import SearchPage from "./SearchPage";

describe("SearchPage", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("distinguishes an unavailable search from no matches and can retry the submitted query", async () => {
    const user = userEvent.setup();
    const fetchMock = vi.fn()
      .mockRejectedValueOnce(new Error("offline"))
      .mockResolvedValueOnce({ ok: true, json: async () => ({ data: [], total: 0 }) });
    vi.stubGlobal("fetch", fetchMock);
    renderWithProviders(<SearchPage />);

    const input = screen.getByRole("textbox", { name: "Search decisions" });
    await user.type(input, "cache policy{enter}");
    expect(await screen.findByRole("alert")).toHaveTextContent("Search failed");
    expect(screen.queryByText(/No results found/)).not.toBeInTheDocument();
    await user.clear(input);
    await user.type(input, "draft");
    await user.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByText(/No results found for "cache policy"/)).toBeInTheDocument();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(fetchMock.mock.calls[1]?.[1].body).toEqual(fetchMock.mock.calls[0]?.[1].body);
  });

  it("allows switching to keyword search mode", async () => {
    const user = userEvent.setup();
    const fetchMock = vi.fn()
      .mockResolvedValue({ ok: true, json: async () => ({ data: [], total: 0 }) });
    vi.stubGlobal("fetch", fetchMock);
    renderWithProviders(<SearchPage />);

    await user.click(screen.getByRole("button", { name: "Keyword" }));
    const input = screen.getByRole("textbox", { name: "Search decisions" });
    await user.type(input, "cache.ttl{enter}");
    expect(await screen.findByText(/No results found for "cache\.ttl"/)).toBeInTheDocument();
    expect(JSON.parse(fetchMock.mock.calls[0]?.[1].body as string)).toEqual({
      query: "cache.ttl",
      semantic: false,
      limit: 20,
    });
  });
});

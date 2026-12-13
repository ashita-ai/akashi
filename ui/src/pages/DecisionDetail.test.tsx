import { describe, it, expect } from "vitest";
import { screen } from "@testing-library/react";
import { renderWithProviders } from "@/test/test-utils";
import { SessionContext } from "./DecisionDetail";
import type { Decision } from "@/types/api";

function makeDecision(overrides: Partial<Decision> = {}): Decision {
  return {
    id: "dec-1",
    run_id: "run-1",
    agent_id: "coder",
    org_id: "org-1",
    decision_type: "architecture",
    outcome: "Use Postgres",
    confidence: 0.9,
    reasoning: null,
    metadata: null,
    completeness_score: 0.8,
    outcome_score: null,
    precedent_ref: null,
    valid_from: "2026-06-01T00:00:00Z",
    valid_to: null,
    transaction_time: "2026-06-01T00:00:00Z",
    created_at: "2026-06-01T00:00:00Z",
    ...overrides,
  };
}

describe("SessionContext", () => {
  it("renders top-level session_id, tool, model, and project even when metadata is null", () => {
    const decision = makeDecision({
      metadata: null,
      session_id: "12345678-abcd-ef00-1111-222233334444",
      tool: "claude-code",
      model: "claude-opus-4-6",
      project: "ashita/akashi",
    });

    renderWithProviders(<SessionContext decision={decision} />);

    expect(screen.getByText("Session Context")).toBeInTheDocument();
    const sessionLink = screen.getByRole("link", { name: /12345678/ });
    expect(sessionLink).toHaveAttribute(
      "href",
      "/sessions/12345678-abcd-ef00-1111-222233334444",
    );
    expect(screen.getByText("claude-code")).toBeInTheDocument();
    expect(screen.getByText("claude-opus-4-6")).toBeInTheDocument();
    expect(screen.getByText("ashita/akashi")).toBeInTheDocument();
  });

  it("reads namespaced top-level agent_context when dedicated columns are absent", () => {
    const decision = makeDecision({
      metadata: null,
      agent_context: {
        client: {
          tool: "cursor",
          repo: "org/repo-x",
        },
        server: {
          model: "gpt-5",
        },
      },
    });

    renderWithProviders(<SessionContext decision={decision} />);

    expect(screen.getByText("cursor")).toBeInTheDocument();
    expect(screen.getByText("gpt-5")).toBeInTheDocument();
    expect(screen.getByText("org/repo-x")).toBeInTheDocument();
  });

  it("falls back to legacy metadata.agent_context for older records", () => {
    const decision = makeDecision({
      metadata: {
        agent_context: {
          session_id: "abcdef12-0000-0000-0000-000000000000",
          tool: "legacy-cli",
          model: "legacy-model",
          project: "legacy-proj",
        },
      },
    });

    renderWithProviders(<SessionContext decision={decision} />);

    expect(screen.getByRole("link", { name: /abcdef12/ })).toHaveAttribute(
      "href",
      "/sessions/abcdef12-0000-0000-0000-000000000000",
    );
    expect(screen.getByText("legacy-cli")).toBeInTheDocument();
    expect(screen.getByText("legacy-model")).toBeInTheDocument();
    expect(screen.getByText("legacy-proj")).toBeInTheDocument();
  });

  it("renders nothing when no session context fields are present", () => {
    const { container } = renderWithProviders(
      <SessionContext decision={makeDecision()} />,
    );
    expect(container.firstChild).toBeNull();
  });
});

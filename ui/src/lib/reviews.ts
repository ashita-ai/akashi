import type { FalsePositiveLabel } from "@/types/api";
import type { QueryClient } from "@tanstack/react-query";

// Keep each agent in the same column from the queue through adjudication.
// A/B refer to the stored decision, including in recommendation explanations.
// A self-contradiction keeps its original order.
export function displaySides(pair: { agent_a: string; agent_b: string }) {
  return pair.agent_a <= pair.agent_b ? ["a", "b"] as const : ["b", "a"] as const;
}

export const FALSE_POSITIVE_LABEL_OPTIONS: {
  value: FalsePositiveLabel;
  label: string;
}[] = [
  { value: "unrelated_false_positive", label: "Unrelated false positive" },
  { value: "related_not_contradicting", label: "Related, not contradicting" },
];

// Run detail embeds conflict status. Reconciliations can also change which
// decisions are current, searchable, or valid as precedents.
export function refreshAfterReview(client: QueryClient, decisionsChanged = false) {
  const keys = [
    "resolution-batches", "conflict-detail", "conflict-groups", "conflicts",
    "dashboard", "analytics", "run", "changes",
  ];
  if (decisionsChanged) {
    keys.push("decisions", "decision-facets", "precedent", "search", "supersedes-suggestions");
  }
  for (const key of keys) {
    void client.invalidateQueries({ queryKey: [key] });
  }
}

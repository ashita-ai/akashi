import type { FalsePositiveLabel } from "@/types/api";
import type { QueryClient } from "@tanstack/react-query";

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
    "dashboard", "analytics", "run",
  ];
  if (decisionsChanged) {
    keys.push("decisions", "decision-facets", "precedent", "search", "supersedes-suggestions");
  }
  for (const key of keys) {
    void client.invalidateQueries({ queryKey: [key] });
  }
}

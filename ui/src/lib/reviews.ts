import type { QueryClient } from "@tanstack/react-query";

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

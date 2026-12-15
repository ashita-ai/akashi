import { displaySides } from "@/lib/reviews";
import { useEffect, useRef, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { ArrowUpRight, Check, Layers, RefreshCw } from "lucide-react";
import { Button } from "@/components/ui/button";
import { ApiError, previewResolution, type ReviewInput } from "@/lib/api";
import type { WinnerChoice } from "./ConflictWinner";

// Measure only the current review. Hidden tabs, focus loss and more than
// a minute without interaction are excluded. Never capture input contents.
function useActiveTime(id?: string) {
  const elapsed = useRef<() => number>(() => 0);
  useEffect(() => {
    if (!id) return;
    let total = 0;
    let start = performance.now();
    let active = !document.hidden && document.hasFocus();
    const read = () => total + (active ? Math.min(performance.now() - start, 60_000) : 0);
    const update = () => {
      total = read();
      start = performance.now();
      active = !document.hidden && document.hasFocus();
    };
    const events = ["focus", "blur", "keydown", "pointerdown", "wheel"];
    events.forEach((event) => window.addEventListener(event, update));
    document.addEventListener("visibilitychange", update);
    elapsed.current = () => Math.min(Math.round(read()), 86_400_000);
    return () => {
      events.forEach((event) => window.removeEventListener(event, update));
      document.removeEventListener("visibilitychange", update);
      elapsed.current = () => 0;
    };
  }, [id]);
  return elapsed;
}

function isScopeConflict(error: unknown) {
  return error instanceof ApiError && error.status === 409 && error.code === "REVIEW_SCOPE_CONFLICT";
}

export function useReview(id: string | undefined, winner: WinnerChoice | null, replace = false) {
  const time = useActiveTime(id);
  const scope = replace ? "replace" : winner?.cascade ? winner.winning_decision_id : null;
  const enabled = Boolean(id && scope);
  const [recovery, setRecovery] = useState<"stale" | "review" | "blocked">();
  useEffect(() => setRecovery(undefined), [id, scope]);
  const query = useQuery({
    queryKey: ["resolution-preview", id, scope],
    queryFn: () => previewResolution(id!, replace ? undefined : winner!.winning_decision_id),
    enabled,
    retry: false,
    // A background resync must not replace the preview the user reviewed.
    staleTime: "static",
    gcTime: 0,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  });
  // A rejected token must never be reused after a retry or a failed refresh.
  // Leave the surrounding draft intact while the reviewer checks the changes.
  function handleConflict(error: unknown) {
    if (!enabled || !(error instanceof ApiError) || error.status !== 409) return false;
    setRecovery(isScopeConflict(error) ? "blocked" : "stale");
    return true;
  }
  function refresh() {
    if (recovery === "stale") setRecovery("review");
    void query.refetch();
  }
  // Only the server knows the current projects, owners and activity of all
  // related decisions. A new preview token cannot fix an invalid scope.
  const scopeBlocked = enabled && (recovery === "blocked" || isScopeConflict(query.error));
  const ready = !enabled || (!recovery && Boolean(query.data?.token) && !query.isFetching && !query.isError);
  function input(): ReviewInput {
    return { active_ms: time.current(), ...(enabled && ready ? { preview_token: query.data?.token } : {}) };
  }
  return { enabled, query, ready, input, replace, recovery, scopeBlocked, handleConflict, refresh, acknowledge: () => setRecovery(undefined) };
}

export function ReviewImpact({ review }: { review: ReturnType<typeof useReview> }) {
  const { query, enabled, replace, recovery, refresh } = review;
  const notice = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (recovery && !query.isFetching) notice.current?.focus();
  }, [recovery, query.isFetching]);
  if (!enabled || review.scopeBlocked) return null;
  if (recovery === "stale") {
    return (
      <div ref={notice} tabIndex={-1} role="alert" className="space-y-2 rounded-md border border-amber-500/50 bg-amber-500/10 p-3 text-sm">
        <p className="font-medium">The conflict or its impact changed. Nothing was saved.</p>
        <p>Your draft is still here. Refresh to check which conflicts would close.</p>
        <Button type="button" size="sm" variant="outline" onClick={refresh}>
          <RefreshCw className="size-4" /> Refresh preview
        </Button>
      </div>
    );
  }
  if (query.isFetching) {
    return <p role="status" className="animate-pulse text-sm text-muted-foreground">Checking affected conflicts…</p>;
  }
  if (query.error || !query.data?.token) {
    return (
      <div ref={notice} tabIndex={-1} role="alert" className="flex flex-wrap items-center justify-between gap-3 rounded-md border border-destructive/40 p-3 text-xs">
        <p>{query.error?.message ?? "Impact preview unavailable. Refresh before saving."}</p>
        <Button size="sm" type="button" variant="outline" onClick={refresh}>Retry</Button>
      </div>
    );
  }
  const rows = query.data.related ?? [];
  return (
    <section aria-label="Resolution impact" className="overflow-hidden rounded-lg border border-amber-500/40 text-xs [overflow-wrap:anywhere]">
      {recovery === "review" && (
        <div ref={notice} tabIndex={-1} role="status" className="bg-amber-500/10 px-3 pt-3 text-sm font-medium">
          Check the updated preview before saving.
        </div>
      )}
      <header className="flex items-center gap-2 bg-amber-500/10 px-3 py-2">
        <Layers className="size-4 shrink-0 text-amber-600 dark:text-amber-400" />
        <strong aria-live="polite" className="flex-1">
          {rows.length === 0 ? "Only this conflict will close" :
            `This conflict and ${rows.length} more will close`}
        </strong>
        <Button variant="ghost" type="button" size="sm" onClick={refresh}>
          <RefreshCw className="size-3" /> Refresh
        </Button>
      </header>
      <p className="px-3 py-2 leading-relaxed text-muted-foreground">
        {replace ? "Both original decisions will retire. Conflicts that depend on them will close without a winner."
          : "Scores compare outcomes with your pick. A winner needs at least 80% similarity and a 10-point lead."}
      </p>
      <ol className="max-h-72 divide-y overflow-y-auto">
        {rows.map((row) => (
          <li className="space-y-2 border-t p-3" key={row.conflict_id}>
            <a target="_blank" rel="noreferrer" className="inline-flex items-center gap-1 font-medium hover:underline"
              href={`/conflicts/${row.conflict_id}`}>
              {row.question || `Conflict ${row.conflict_id.slice(0, 8)}`} <ArrowUpRight className="size-3" />
            </a>
            {displaySides(row).map((side) => {
              const selected = row.winning_decision_id === row[`decision_${side}_id`];
              const similarity = row[`similarity_${side}`];
              return (
                <div key={side} className={`space-y-1 rounded-md px-2.5 py-2 ${selected ? "bg-emerald-500/10" : "bg-muted/50"}`}>
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="font-mono">{row[`agent_${side}`]}</span>
                    {selected && <span className="flex shrink-0 items-center gap-1 font-medium text-emerald-700 dark:text-emerald-300"><Check className="size-3" /> Proposed winner</span>}
                    {similarity != null && <span className="ml-auto tabular-nums">{(similarity * 100).toFixed(1)}%</span>}
                  </div>
                  <p className="whitespace-pre-wrap leading-relaxed [overflow-wrap:anywhere]">{row[`outcome_${side}`]}</p>
                </div>
              );
            })}
          </li>
        ))}
      </ol>
      {recovery === "review" && (
        <div className="border-t p-3">
          <Button type="button" size="sm" variant="outline" onClick={review.acknowledge}>
            Acknowledge updated preview
          </Button>
        </div>
      )}
    </section>
  );
}

import { ActionError } from "@/components/ActionError";
import { refreshAfterReview } from "@/lib/reviews";
import { useEffect, useState } from "react";
import { Link, useLocation } from "react-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { ArrowRight, CheckCircle2, Clock3, History, Undo2 } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Badge } from "@/components/ui/badge";
import { reviewHistory, undoReview, type ReviewRecord } from "@/lib/api";
import { formatDate } from "@/lib/utils";

const names = {
  single: "Single review",
  cascade: "Cascade",
  replace: "Replaced both",
  synthesis: "Reconciled",
  dismiss: "False positive",
};

function Undo({ review }: { review: ReviewRecord }) {
  const [confirm, setConfirm] = useState(false);
  const client = useQueryClient();
  const mutation = useMutation({
    mutationFn: () => undoReview(review.id),
    onSuccess: () => {
      refreshAfterReview(client, review.synthesis);
    },
  });
  if (mutation.data) {
    return <p role="status" className="text-xs">Reopened {mutation.data.reopened}. Skipped {mutation.data.skipped}.</p>;
  }
  if (review.undone_at) return <Badge variant="outline">Undone</Badge>;
  if (review.changed === review.count || (review.synthesis && review.changed > 0)) {
    return <span className="text-xs text-muted-foreground">Updated since review</span>;
  }
  if (!confirm) {
    return <Button size="sm" variant="outline" aria-describedby={`review-link-${review.id}`} onClick={() => setConfirm(true)}><Undo2 className="size-3.5" /> Undo</Button>;
  }
  return (
    <div className="max-w-xs space-y-2 text-xs">
      <p>{review.synthesis
        ? `Retract the synthesis${review.mode === "replace" ? ", restore both originals" : ""} and reopen the full batch? Later edits will block undo.`
        : "Reopen unchanged conflicts? Later edits and independent labels will be preserved."}</p>
      {mutation.error && <ActionError message={mutation.error.message} />}
      <div className="flex gap-2">
        <Button size="sm" disabled={mutation.isPending} onClick={() => mutation.mutate()}>Confirm undo</Button>
        <Button size="sm" variant="ghost" disabled={mutation.isPending} onClick={() => { mutation.reset(); setConfirm(false); }}>Cancel</Button>
      </div>
    </div>
  );
}

function duration(ms: number) {
  if (ms >= 86400000) return `${(ms / 86400000).toFixed(1)} days`;
  if (ms >= 3600000) return `${(ms / 3600000).toFixed(1)}h`;
  const seconds = Math.round(ms / 1000);
  return seconds < 60 ? `${seconds}s` : `${Math.floor(seconds / 60)}m ${seconds % 60}s`;
}

export function reviewStats(records: ReviewRecord[], now = Date.now()) {
  const active = records.reduce((sum, item) => sum + item.active_ms, 0);
  const current = records.filter((r) => !r.undone_at && r.mode !== "dismiss");
  const genuine = new Set(current.filter((r) => r.confirmed && !r.changed && r.active_ms > 0).map((r) => r.conflict_id));
  const mature = current.filter((r) => now - Date.parse(r.reviewed_at) >= 30 * 86400000);
  const durable = mature.filter((r) => !r.reopened && !r.changed)
    .map((r) => r.resolution_ms).sort((a, b) => a - b);
  const middle = Math.floor(durable.length / 2);
  const median = durable.length
    ? (durable[middle]! + durable[Math.floor((durable.length - 1) / 2)]!) / 2 : null;
  return {
    median,
    active,
    confirmed: genuine.size,
    reopen: mature.filter((r) => r.reopened).length,
    eligible: mature.length,
    undos: records.filter((r) => r.undone_at).length,
    changes: current.filter((r) => r.changed > 0).length,
  };
}

export function ReviewHistory() {
  const { hash, search } = useLocation();
  const [mode, setMode] = useState("all");
  const query = useQuery({ queryKey: ["resolution-batches"], queryFn: reviewHistory });
  const rows = Array.isArray(query.data) ? query.data : [];
  // The target of a receipt link mounts only after its history request resolves.
  const target = rows.find(row => hash === `#review-${row.id}`)?.id;
  useEffect(() => {
    if (target) document.getElementById(`review-${target}`)?.focus();
  }, [target]);
  if (query.isPending) return <p role="status">Loading review history…</p>;
  if (query.error) {
    return <div role="alert">Could not load review history. <Button variant="outline" size="sm" onClick={() => void query.refetch()}>Retry</Button></div>;
  }
  if (!rows.length) {
    return (
      <div className="rounded-xl border border-dashed py-14 text-center text-sm">
        <History className="mx-auto mb-3 size-7 text-muted-foreground" />
        <h2 className="font-medium">Your review history starts here</h2>
        <p className="mx-auto mt-2 max-w-sm text-muted-foreground">Resolve or dismiss a conflict to see its impact and undo unchanged decisions here.</p>
        <Button variant="link" asChild><Link to="/conflicts">Open review queue <ArrowRight className="size-4" /></Link></Button>
      </div>
    );
  }
  const records = rows.filter((r) => mode === "all" || mode === r.mode);
  const stats = reviewStats(records);
  return (
    <div className="space-y-5">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h2 className="font-medium">{records.length} recent review{records.length === 1 ? "" : "s"}</h2>
        <select className="rounded-md border bg-background px-3 py-2 text-xs" aria-label="Review type" value={mode} onChange={(e) => setMode(e.target.value)}>
          <option value="all">All review types</option>
          {Object.entries(names).map(([id, label]) => <option key={id} value={id}>{label}</option>)}
        </select>
      </div>
      <div className="grid grid-cols-2 gap-px overflow-hidden rounded-xl border bg-border sm:grid-cols-4">
        {[
          ["Active review", duration(stats.active)],
          ["Confirmed pairs", stats.confirmed],
          ["Reopened in 30 days", stats.eligible ? `${stats.reopen} of ${stats.eligible}` : "Pending"],
          ["Time to lasting resolution", stats.median == null ? "Pending" : duration(stats.median)],
        ].map(([label, value]) => (
          <div key={label} className="bg-card px-4 py-4">
            <p className="text-xs text-muted-foreground">{label}</p>
            <p className="mt-2 text-xl font-semibold tabular-nums">{value}</p>
          </div>
        ))}
      </div>
      <p className="text-xs leading-relaxed text-muted-foreground">
        {stats.active >= 60_000 && <strong className="text-foreground">{(stats.confirmed * 3600000 / stats.active).toFixed(1)} confirmed pairs per active hour. </strong>}
        {stats.undos} undone · {stats.changes} edited. Only directly reviewed, confirmed pairs count.
        Reopening rates and median time from detection to a lasting resolution require 30 days of follow-up.
      </p>
      <div className="divide-y rounded-xl border bg-card">
        {!records.length && <p className="p-5 text-sm text-muted-foreground">No reviews of this type.</p>}
        {records.map((r) => (
          <div key={r.id} id={`review-${r.id}`} tabIndex={-1} className="flex scroll-mt-4 flex-wrap items-center justify-between gap-3 px-4 py-4 target:bg-primary/5 target:ring-1 target:ring-inset target:ring-primary/40">
            <div className="min-w-0 flex-1 space-y-1.5">
              <Link id={`review-link-${r.id}`} to={`/conflicts/${r.conflict_id}`} state={{ queue: search }} className="block text-sm font-medium hover:underline [overflow-wrap:anywhere]">
                {r.question || "Conflict"}
                <span className="ml-2 font-mono text-xs text-muted-foreground">#{r.conflict_id.slice(0, 8)}</span>
              </Link>
              <div className="flex flex-wrap items-center gap-2 text-sm font-medium">
                <Badge variant={r.mode === "dismiss" || r.undone_at ? "outline" : "success"}>{names[r.mode]}</Badge>
                <Badge variant="secondary">{r.count} conflict{r.count === 1 ? "" : "s"}</Badge>
                {r.reopened && <Badge variant="warning">Reopened</Badge>}
              </div>
              <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
                {formatDate(r.reviewed_at)} <Clock3 className="ml-1 size-3" /> {duration(r.active_ms)}
                {!r.undone_at && r.changed > 0 && <span>· {r.changed} changed</span>}
              </div>
            </div>
            <Undo review={r} />
          </div>
        ))}
      </div>
    </div>
  );
}

export function ReviewReceipt({ batch }: { batch?: string }) {
  const { search, state } = useLocation();
  if (!batch) return null;
  const params = new URLSearchParams(search || (typeof state?.queue === "string" ? state.queue : ""));
  params.set("tab", "reviews");
  return (
    <div role="status" className="flex flex-wrap items-center gap-2 rounded-lg border border-emerald-500/30 bg-emerald-500/5 px-4 py-3 text-sm">
      <CheckCircle2 className="size-4 text-emerald-600" />
      Review saved
      <Link to={`/conflicts?${params}#review-${batch}`} className="ml-auto inline-flex items-center gap-1 font-medium hover:underline">
        View or undo <ArrowRight className="size-3.5" />
      </Link>
    </div>
  );
}

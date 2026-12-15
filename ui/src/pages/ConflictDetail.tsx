import { ActionError } from "@/components/ActionError";
import { displaySides, FALSE_POSITIVE_LABEL_OPTIONS, refreshAfterReview } from "@/lib/reviews";
import { ReviewReceipt } from "@/components/ReviewHistory";
import { useReview, ReviewImpact } from "@/components/ReviewImpact";
import { ConflictWinner, type WinnerChoice } from "@/components/ConflictWinner";
import { useLocation, useParams, Link } from "react-router";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { getConflictDetail, patchConflict, ApiError } from "@/lib/api";
import type { DecisionConflict, FalsePositiveLabel } from "@/types/api";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Badge, decisionTypeBadgeVariant } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { Textarea } from "@/components/ui/textarea";
import { ReconcileConflictDialog } from "@/components/ReconcileConflictDialog";
import { formatDate, formatRelativeTime } from "@/lib/utils";
import {
  ArrowLeft,
  CheckCircle2,
  GitMerge,
  HelpCircle,
  Swords,
  XCircle,
} from "lucide-react";
import { ScoringMethodBadge, SeverityBadge } from "@/components/ConflictGroupCard";
import { useLayoutEffect, useRef, useState } from "react";

const statusConfig: Record<string, { label: string; variant: "default" | "secondary" | "destructive" | "success" | "warning" | "outline" }> = {
  open: { label: "Open", variant: "warning" },
  resolved: { label: "Resolved", variant: "success" },
  false_positive: { label: "False Positive", variant: "secondary" },
};

function DecisionSide({ conflict, side, queue }: {
  conflict: DecisionConflict;
  side: "a" | "b";
  queue: string;
}) {
  const { state } = useLocation();
  const label = `Side ${side.toUpperCase()}`;
  const agent = conflict[`agent_${side}`];
  const project = conflict[`project_${side}`];
  const outcome = conflict[`outcome_${side}`];
  const claim = conflict[`claim_text_${side}`];
  const reasoning = conflict[`reasoning_${side}`];
  const confidence = conflict[`confidence_${side}`];
  const decidedAt = conflict[`decided_at_${side}`];
  const runId = conflict[`run_${side}`];
  const decision = conflict[`decision_${side}_id`];
  const isWinner = conflict.winning_decision_id === decision;
  return (
    <Card className={isWinner ? "ring-1 ring-emerald-500/50" : ""}>
      <CardHeader className="pb-2">
        <div className="flex flex-wrap gap-2 items-center justify-between">
          <div className="flex flex-wrap items-center gap-2">
            <span className="text-xs font-medium text-muted-foreground uppercase tracking-wider">{label}</span>
            <Badge variant="outline" className="font-mono text-xs">
              {agent}
            </Badge>
            {isWinner && (
              <Badge variant="success" className="text-[10px]">
                Winner
              </Badge>
            )}
          </div>
          {confidence != null && <span className="text-xs text-muted-foreground">
            Agent confidence {Math.round(confidence * 100)}%
          </span>}
        </div>
      </CardHeader>
      <CardContent className="space-y-3">
        {project && <p className="text-xs text-muted-foreground">{project}</p>}
        <p className="whitespace-pre-wrap text-sm leading-relaxed">{outcome}</p>
        {claim && (
          <div className="space-y-1">
            <h4 className="text-xs font-medium">Disputed claim</h4>
            <blockquote className="whitespace-pre-wrap border-l-2 border-primary/50 pl-3 text-sm">{claim}</blockquote>
          </div>
        )}
        {reasoning && (
          <div className="border-l-2 border-muted pl-3">
            <p className="whitespace-pre-wrap text-sm text-muted-foreground leading-snug">{reasoning}</p>
          </div>
        )}
        <div className="flex flex-wrap items-center gap-3 text-xs text-muted-foreground">
          <span>{formatDate(decidedAt)}</span>
          {runId && (
            <Link to={`/decisions/${runId}`} state={{ conflictId: conflict.id, queue, decision, changes: state?.changes, changeLink: state?.changeLink }} className="text-primary hover:underline">
              View decision
            </Link>
          )}
        </div>
      </CardContent>
    </Card>
  );
}

export default function ConflictDetail() {
  const { conflictId } = useParams<{ conflictId: string }>();
  return <ConflictReview key={conflictId} conflictId={conflictId!} />;
}

function ConflictReview({ conflictId }: { conflictId: string }) {
  const queryClient = useQueryClient();
  const { state } = useLocation();
  const search = state?.queue;
  const fromChanges = typeof state?.changes === "string" && (state.changes === "" || state.changes.startsWith("?"));
  const queue = { pathname: "/conflicts", search: typeof search === "string" && search.startsWith("?") ? search : "" };
  const [savedBatch, setSavedBatch] = useState<string>();
  const [resolveNote, setResolveNote] = useState("");
  const [resolveWinner, setResolveWinner] = useState<WinnerChoice | null>(null);
  const [falsePositiveLabel, setFalsePositiveLabel] =
    useState<FalsePositiveLabel>("unrelated_false_positive");
  const [reconcileOpen, setReconcileOpen] = useState(false);
  const [resolveError, setResolveError] = useState<string | null>(null);

  const { data: conflict, isPending, error, refetch } = useQuery({
    queryKey: ["conflict-detail", conflictId],
    queryFn: () => getConflictDetail(conflictId),
    enabled: !!conflictId,
  });

  const review = useReview(conflict?.status === "open" && !reconcileOpen ? conflict.id : undefined, resolveWinner);
  const resolveMutation = useMutation({
    onMutate: () => setResolveError(null),
    mutationFn: (params: {
      status: string;
      resolution_note?: string;
      winning_decision_id?: string;
      cascade?: boolean;
      false_positive_label?: FalsePositiveLabel;
    }) => patchConflict(conflictId, { ...params, review: params.status === "resolved" ? review.input() : { active_ms: review.input().active_ms } }),
    onSuccess: (result) => {
      setSavedBatch(result.resolution_batch_id);
      refreshAfterReview(queryClient);
      setResolveNote("");
      setResolveWinner(null);
      setFalsePositiveLabel("unrelated_false_positive");
      setResolveError(null);
    },
    onError: (err, params) => {
      if (params.status === "resolved" && review.handleConflict(err)) return setResolveError(null);
      setResolveError(err instanceof ApiError ? err.message : "Failed to update conflict");
    },
  });

  const back = useRef<HTMLAnchorElement>(null);
  useLayoutEffect(() => {
    if (document.activeElement === document.body) back.current?.focus();
  }, []);
  const backLink = (
    <Link ref={back} to={fromChanges ? { pathname: "/changes", search: state.changes } : queue}
      state={fromChanges ? { changeLink: state.changeLink } : undefined} className="inline-flex min-h-10 items-center gap-1 text-sm text-muted-foreground hover:text-foreground">
      <ArrowLeft className="h-4 w-4" /> Back to {fromChanges ? "changes" : "conflicts"}
    </Link>
  );

  if (isPending) {
    return (
      <div className="space-y-6 animate-page [overflow-wrap:anywhere]">
        <div>{backLink}</div>
        <p className="sr-only" role="status">Loading conflict details…</p>
        <Skeleton className="h-8 w-64" />
        <Skeleton className="h-48 w-full" />
        <div className="grid grid-cols-2 gap-4">
          <Skeleton className="h-64" />
          <Skeleton className="h-64" />
        </div>
      </div>
    );
  }

  if (error || !conflict) {
    const missing = error instanceof ApiError && error.status === 404;
    return (
      <div className="space-y-4 animate-page">
        <div>{backLink}</div>
        <div className="text-center py-14">
          <XCircle className="h-10 w-10 text-destructive/30 mx-auto mb-3" />
          <p role="alert" className="text-sm text-muted-foreground">
            {missing ? "Conflict not found" : "Could not load this conflict."}
          </p>
          {!missing && (
            <Button className="mt-3" variant="outline" onClick={() => void refetch()}>
              Retry
            </Button>
          )}
        </div>
      </div>
    );
  }

  const rec = conflict.recommendation;
  const statusCfg = statusConfig[conflict.status] ?? { label: conflict.status, variant: "outline" as const };
  const isOpen = conflict.status === "open";
  const [first, second] = displaySides(conflict);

  return (
    <div className="space-y-6 animate-page [overflow-wrap:anywhere]">
      {/* Header */}
      <div>
        {backLink}
        <h1 className="mb-3 text-2xl font-semibold">Conflict details</h1>
        <div className="flex flex-wrap items-start justify-between gap-4">
          <div className="space-y-1">
            <div className="flex items-center gap-2 flex-wrap">
              <Badge variant={statusCfg.variant}>{statusCfg.label}</Badge>
              <SeverityBadge severity={conflict.severity} />
              <span className="font-semibold">{conflict[`agent_${first}`]}</span>
              <Swords className="h-3.5 w-3.5 text-muted-foreground/40" />
              <span className="font-semibold">{conflict[`agent_${second}`]}</span>
              <Badge variant={decisionTypeBadgeVariant(conflict.decision_type)} className="font-mono text-xs">
                {conflict.decision_type}
              </Badge>
              <ScoringMethodBadge method={conflict.scoring_method} />
            </div>
            {conflict.category && (
              <span className="text-xs text-muted-foreground">Category · {conflict.category}</span>
            )}
          </div>
          <span className="text-xs text-muted-foreground shrink-0">
            Detected {formatRelativeTime(conflict.detected_at)}
          </span>
        </div>
      </div>

      {conflict.reopens_resolution && (
        <section aria-label="Previous resolution" className="space-y-2 rounded-xl border border-amber-500/40 bg-amber-500/5 p-4">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <h2 className="text-sm font-semibold">This disagreement has come up again</h2>
            <Link to={`/conflicts/${conflict.reopens_resolution.id}`} state={{ queue: queue.search, changes: state?.changes, changeLink: state?.changeLink }} className="text-xs text-primary hover:underline">
              Review the earlier decision
            </Link>
          </div>
          <p className="text-xs text-muted-foreground">
            {conflict.reopens_resolution.winning_agent} prevailed on {formatDate(conflict.reopens_resolution.resolved_at)}
          </p>
          <p className="text-sm [overflow-wrap:anywhere]">{conflict.reopens_resolution.winning_outcome}</p>
          {conflict.reopens_resolution.resolution_note && (
            <blockquote className="border-l-2 border-amber-500/50 pl-3 text-sm text-muted-foreground [overflow-wrap:anywhere]">
              {conflict.reopens_resolution.resolution_note}
            </blockquote>
          )}
        </section>
      )}

      {/* Disputed question & Explanation */}
      {(conflict.disputed_question || conflict.explanation) && (
        <Card>
          <CardContent className="pt-5 space-y-2.5">
            {conflict.disputed_question && (
              <div className="flex items-start gap-2">
                <HelpCircle className="h-4 w-4 text-amber-500 shrink-0 mt-0.5" />
                <div>
                  <p className="text-[11px] font-medium uppercase tracking-wider text-muted-foreground mb-0.5">
                    Disputed Question
                  </p>
                  <p className="text-sm font-medium leading-snug">{conflict.disputed_question}</p>
                </div>
              </div>
            )}
            {conflict.explanation && (
              <p className="text-sm leading-relaxed text-foreground/90">
                {!isOpen && <span className="font-medium">At detection · </span>}
                {conflict.explanation}
              </p>
            )}
          </CardContent>
        </Card>
      )}

      {/* Side-by-side decisions */}
      <div className="grid grid-cols-1 md:grid-cols-[minmax(0,1fr)_auto_minmax(0,1fr)] gap-4 items-start">
        <DecisionSide conflict={conflict} side={first} queue={queue.search} />
        <div className="hidden md:flex items-center justify-center self-center">
          <span className="text-xs font-medium text-muted-foreground px-2">vs</span>
        </div>
        <DecisionSide conflict={conflict} side={second} queue={queue.search} />
      </div>

      <ReviewReceipt batch={isOpen ? undefined : savedBatch} />

      {/* Resolution info (for resolved/false_positive conflicts) */}
      {!isOpen && (
        <Card>
          <CardHeader className="pb-2">
            <CardTitle className="text-sm flex items-center gap-1.5">
              <CheckCircle2 className="h-4 w-4 text-emerald-500" />
              Resolution
            </CardTitle>
          </CardHeader>
          <CardContent className="text-sm space-y-1">
            {conflict.resolved_by && (
              <p className="text-xs text-muted-foreground">Resolved by: {conflict.resolved_by}</p>
            )}
            {conflict.resolved_at && (
              <p className="text-xs text-muted-foreground">Resolved: {formatRelativeTime(conflict.resolved_at)}</p>
            )}
            {conflict.resolution_note && (
              <p className="text-sm mt-2">{conflict.resolution_note}</p>
            )}
          </CardContent>
        </Card>
      )}

      {/* Resolve actions (for open conflicts) */}
      {isOpen && (
        <Card>
          <CardHeader className="pb-2">
            <CardTitle className="text-sm">Resolve this conflict</CardTitle>
          </CardHeader>
          <CardContent>
            <fieldset disabled={resolveMutation.isPending} className="min-w-0 space-y-4">
              <ConflictWinner
                scopeBlocked={review.scopeBlocked}
                conflict={conflict}
                recommendation={rec}
                value={resolveWinner}
                onChange={setResolveWinner}
              />
              <ReviewImpact review={review} />
              <div>
                <label
                  htmlFor="detail-fp-label"
                  className="text-xs text-muted-foreground mb-1 block"
                >
                  False positive reason
                </label>
                <select
                  id="detail-fp-label"
                  value={falsePositiveLabel}
                  onChange={(e) =>
                    setFalsePositiveLabel(e.target.value as FalsePositiveLabel)
                  }
                  className="flex h-9 w-full max-w-xs rounded-md border border-input bg-background px-3 py-1 text-sm shadow-sm focus:outline-none focus:ring-2 focus:ring-ring"
                >
                  {FALSE_POSITIVE_LABEL_OPTIONS.map((opt) => (
                    <option key={opt.value} value={opt.value}>
                      {opt.label}
                    </option>
                  ))}
                </select>
              </div>
              <div>
                <label htmlFor="detail-note" className="text-xs text-muted-foreground mb-1 block">Resolution note</label>
                <Textarea
                  id="detail-note"
                  value={resolveNote}
                  onChange={(e) => setResolveNote(e.target.value)}
                  placeholder="Why are you resolving this conflict?"
                  className="text-sm"
                  rows={2}
                />
              </div>
              {resolveError && (
                <ActionError key={resolveMutation.submittedAt} message={resolveError} />
              )}
              <div className="flex flex-wrap gap-2">
                <Button
                  size="sm"
                  onClick={() =>
                    resolveMutation.mutate({
                      status: "resolved",
                      ...(resolveNote.trim() ? { resolution_note: resolveNote.trim() } : {}),
                      ...resolveWinner,
                    })
                  }
                  disabled={resolveMutation.isPending || !review.ready}
                >
                  <CheckCircle2 className="h-3 w-3 mr-1" />
                  {resolveMutation.isPending && resolveMutation.variables?.status === "resolved" ? "Resolving…" : "Resolve"}
                </Button>
                <Button
                  variant="secondary"
                  size="sm"
                  onClick={() => setReconcileOpen(true)}
                  disabled={resolveMutation.isPending}
                >
                  <GitMerge className="h-3 w-3 mr-1" />
                  Reconcile
                </Button>
                <Button
                  variant="outline"
                  size="sm"
                  onClick={() =>
                    resolveMutation.mutate({
                      status: "false_positive",
                      false_positive_label: falsePositiveLabel,
                      ...(resolveNote.trim() ? { resolution_note: resolveNote.trim() } : {}),
                    })
                  }
                  disabled={resolveMutation.isPending}
                >
                  <XCircle className="h-3 w-3 mr-1" />
                  {resolveMutation.isPending && resolveMutation.variables?.status === "false_positive" ? "Dismissing…" : "False Positive"}
                </Button>
              </div>
            </fieldset>
          </CardContent>
        </Card>
      )}

      <ReconcileConflictDialog
        onSaved={setSavedBatch}
        conflict={conflict}
        open={reconcileOpen}
        onOpenChange={setReconcileOpen}
      />

      {/* Metadata */}
      <Card>
        <CardHeader className="pb-2">
          <CardTitle className="text-sm text-muted-foreground">Details</CardTitle>
        </CardHeader>
        <CardContent>
          <dl className="grid grid-cols-2 gap-x-6 gap-y-2 text-xs">
            <div>
              <dt className="text-muted-foreground">Conflict ID</dt>
              <dd className="font-mono">{conflict.id}</dd>
            </div>
            <div>
              <dt className="text-muted-foreground">Conflict kind</dt>
              <dd>{conflict.conflict_kind}</dd>
            </div>
            {conflict.scoring_method && (
              <div>
                <dt className="text-muted-foreground">Scoring method</dt>
                <dd className="font-mono">{conflict.scoring_method}</dd>
              </div>
            )}
            <div>
              <dt className="text-muted-foreground">Decision A</dt>
              <dd className="font-mono">{conflict.decision_a_id.slice(0, 8)}…</dd>
            </div>
            <div>
              <dt className="text-muted-foreground">Decision B</dt>
              <dd className="font-mono">{conflict.decision_b_id.slice(0, 8)}…</dd>
            </div>
            <div>
              <dt className="text-muted-foreground">Detected</dt>
              <dd>{formatDate(conflict.detected_at)}</dd>
            </div>
            {conflict.resolved_at && (
              <div>
                <dt className="text-muted-foreground">Resolved</dt>
                <dd>{formatDate(conflict.resolved_at)}</dd>
              </div>
            )}
          </dl>
        </CardContent>
      </Card>
    </div>
  );
}

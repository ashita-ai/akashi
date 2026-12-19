import { useEffect, useRef, useState } from "react";
import { useLocation, useParams, Link } from "react-router";
import { useQuery } from "@tanstack/react-query";
import { ApiError, getRun, getDecision } from "@/lib/api";
import type { AgentEvent, Decision, DecisionConflict, DecisionEnrichments, LineageEntry } from "@/types/api";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Badge, decisionTypeBadgeVariant } from "@/components/ui/badge";
import { Skeleton } from "@/components/ui/skeleton";
import { Button } from "@/components/ui/button";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { cn, formatDate, formatRelativeTime, truncate } from "@/lib/utils";
import {
  AlertTriangle,
  ArrowLeft,
  GitBranch,
  Hash,
  Shield,
  ShieldCheck,
  ShieldX,
} from "lucide-react";

// ---------------------------------------------------------------------------
// Precedent link — still fetches individually (single lookup, not per-decision)
// ---------------------------------------------------------------------------

function PrecedentLink({ decisionId }: { decisionId: string }) {
  const { data, isPending, error } = useQuery({
    queryKey: ["precedent", decisionId],
    queryFn: () => getDecision(decisionId),
    staleTime: 60_000,
    retry: false,
  });

  if (isPending) return <Skeleton className="h-4 w-32 inline-block" />;

  if (error || !data) {
    return (
      <span className="font-mono text-xs text-muted-foreground" title="Referenced decision not found">
        {decisionId.slice(0, 8)}… <span className="text-destructive">(not found)</span>
      </span>
    );
  }

  return (
    <Link
      to={`/decisions/${data.run_id}`}
      className="font-mono text-xs text-primary hover:underline inline-flex items-center gap-1"
    >
      <GitBranch className="h-3 w-3" />
      {decisionId.slice(0, 8)}…
    </Link>
  );
}

// ---------------------------------------------------------------------------
// Evidence source colors
// ---------------------------------------------------------------------------

const evidenceSourceColors: Record<string, string> = {
  tool_output: "border-l-cyan-500/60",
  api_response: "border-l-blue-500/60",
  document: "border-l-purple-500/60",
  agent_output: "border-l-emerald-500/60",
  user_input: "border-l-amber-500/60",
  search_result: "border-l-blue-400/60",
  memory: "border-l-pink-500/60",
  database_query: "border-l-cyan-600/60",
};

// ---------------------------------------------------------------------------
// Render event payloads only on demand. A run can have 10,000 of them.
// ---------------------------------------------------------------------------

function EventTimeline({ events, truncated, initiallyOpen }: {
  events: AgentEvent[];
  truncated?: boolean;
  initiallyOpen: boolean;
}) {
  const [open, setOpen] = useState(initiallyOpen);
  const [offset, setOffset] = useState(0);
  const size = 50;
  const start = offset < events.length ? offset : 0;
  const end = Math.min(start + size, events.length);
  return (
    <section className="space-y-2">
      {truncated && <p className="text-sm text-amber-700 dark:text-amber-300">The event list may be incomplete.</p>}
      <details className="rounded-lg border bg-card" open={open} onToggle={e => setOpen(e.currentTarget.open)}>
        <summary className="cursor-pointer px-4 py-3 text-sm font-medium">
          Event timeline ({events.length})
        </summary>
        {open && events.length > size && (
          <div className="flex flex-wrap items-center gap-2 px-4 pb-2">
            <Button variant="outline" size="sm" disabled={!start} onClick={() => setOffset(start - size)}>
              Previous events
            </Button>
            <Button variant="outline" size="sm" disabled={end === events.length} onClick={() => setOffset(end)}>
              Next events
            </Button>
            <span className="text-xs text-muted-foreground" aria-live="polite">
              {start + 1}–{end} of {events.length}
            </span>
          </div>
        )}
        {open && (
          <ol className="divide-y px-4">
            {events.slice(start, end).map(event => (
              <li key={event.id} className="space-y-2 py-3">
                <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
                  #{event.sequence_num}
                  <Badge variant="outline">{event.event_type}</Badge>
                  <time dateTime={event.occurred_at}>{formatDate(event.occurred_at)}</time>
                </div>
                {event.payload && Object.keys(event.payload).length > 0 && (
                  <pre className="overflow-x-auto rounded-md bg-muted p-2 text-xs">
                    {JSON.stringify(event.payload, null, 2)}
                  </pre>
                )}
              </li>
            ))}
          </ol>
        )}
      </details>
    </section>
  );
}

// ---------------------------------------------------------------------------
// Integrity badge — reads from pre-fetched enrichments
// ---------------------------------------------------------------------------

function IntegrityBadge({ enrichments }: { enrichments?: DecisionEnrichments }) {
  if (!enrichments) return null;
  const { status } = enrichments.integrity;

  if (status === "verified") {
    return (
      <Badge variant="success" className="text-xs gap-1">
        <ShieldCheck className="h-3 w-3" />
        Hash matches
      </Badge>
    );
  }
  if (status === "tampered") {
    return (
      <Badge variant="destructive" className="text-xs gap-1">
        <ShieldX className="h-3 w-3" />
        Hash mismatch
      </Badge>
    );
  }
  return (
    <Badge variant="outline" className="text-xs gap-1">
      <Shield className="h-3 w-3" />
      No hash
    </Badge>
  );
}

// ---------------------------------------------------------------------------
// Revision chain — reads from pre-fetched enrichments
// ---------------------------------------------------------------------------

export function RevisionChain({ revisions }: { revisions?: DecisionEnrichments["revisions"] }) {
  if (!revisions) return null;
  const { items, count, degraded } = revisions;
  if (count <= 1 && !degraded) return null;

  return (
    <Card>
      <CardHeader>
        <CardTitle className="flex items-center gap-2 text-sm font-medium">
          <GitBranch className="h-4 w-4" />
          Revision History ({count} visible)
        </CardTitle>
      </CardHeader>
      <CardContent>
        {degraded && (
          <p className="text-xs text-amber-600 dark:text-amber-400 flex items-center gap-1 mb-3">
            <AlertTriangle className="h-3 w-3" />
            Revision history may be incomplete.
          </p>
        )}
        <ol aria-label="Revisions" className="relative space-y-3 pl-6 before:absolute before:left-[11px] before:top-2 before:h-[calc(100%-16px)] before:w-px before:bg-gradient-to-b before:from-primary/60 before:to-border">
          {/* Visibility and backdating can change order. Only validity determines current status. */}
          {items.map((rev) => (
            <li key={rev.id} className="relative">
              <div className="absolute -left-6 top-1 h-2.5 w-2.5 rounded-full border-2 border-background bg-primary" />
              <div className="space-y-1">
                <div className="flex flex-wrap items-center gap-2">
                  <Badge variant={rev.valid_to == null ? "default" : "outline"} className="text-xs">
                    {rev.valid_to == null ? "Current" : "Historical"}
                  </Badge>
                  <span className="text-xs text-muted-foreground">
                    From {formatDate(rev.valid_from)}{rev.valid_to && ` until ${formatDate(rev.valid_to)}`}
                  </span>
                  <Badge variant="secondary" className="text-xs">
                    {(rev.confidence * 100).toFixed(0)}%
                  </Badge>
                </div>
                <p className="text-sm">{rev.outcome}</p>
              </div>
            </li>
          ))}
        </ol>
      </CardContent>
    </Card>
  );
}

// ---------------------------------------------------------------------------
// Conflict status helpers
// ---------------------------------------------------------------------------

const conflictStatusLabel: Record<string, string> = {
  open: "Open",
  resolved: "Resolved",
  false_positive: "False Positive",
};

const conflictStatusVariant: Record<string, "warning" | "secondary" | "success" | "outline"> = {
  open: "warning",
  resolved: "success",
  false_positive: "outline",
};

// ---------------------------------------------------------------------------
// Decision conflicts — reads from pre-fetched enrichments
// ---------------------------------------------------------------------------

function DecisionConflicts({ decisionId, enrichments }: { decisionId: string; enrichments?: DecisionEnrichments }) {
  const { state } = useLocation();
  if (!enrichments) return null;
  const { items, count, has_more, degraded } = enrichments.conflicts;
  if (count === 0 && !degraded) return null;

  return (
    <Card>
      <CardHeader>
        <CardTitle className="flex items-center gap-2 text-sm font-medium">
          <AlertTriangle className="h-4 w-4 text-amber-500" />
          Related Conflicts ({count}{has_more ? "+" : ""})
        </CardTitle>
      </CardHeader>
      <CardContent>
        {degraded && (
          <p className="text-xs text-amber-600 dark:text-amber-400 flex items-center gap-1 mb-3">
            <AlertTriangle className="h-3 w-3" />
            Conflict data may be incomplete due to an authorization error.
          </p>
        )}
        <div className="space-y-3">
          {items.map((c: DecisionConflict) => {
            const isA = c.decision_a_id === decisionId;
            const otherAgent = isA ? c.agent_b : c.agent_a;
            const otherOutcome = isA ? c.outcome_b : c.outcome_a;
            const otherDecision = isA ? c.decision_b_id : c.decision_a_id;
            const otherRunId = isA ? c.run_b : c.run_a;
            return (
              <div
                key={c.id ?? `${c.decision_a_id}-${c.decision_b_id}`}
                className="rounded-md border p-3 text-sm space-y-2"
              >
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="text-xs text-muted-foreground">conflicts with</span>
                    <Badge variant="outline" className="font-mono text-xs">
                      {otherAgent}
                    </Badge>
                    {c.conflict_kind === "self_contradiction" && (
                      <Badge variant="outline" className="text-[10px] px-1.5 py-0">self</Badge>
                    )}
                  </div>
                  <div className="flex flex-wrap items-center gap-2">
                    <Badge
                      variant={conflictStatusVariant[c.status] ?? "secondary"}
                      className="text-xs"
                    >
                      {conflictStatusLabel[c.status] ?? c.status}
                    </Badge>
                    <span className="text-xs text-muted-foreground">
                      {formatRelativeTime(c.detected_at)}
                    </span>
                  </div>
                </div>
                {c.disputed_question && <p className="font-medium">{c.disputed_question}</p>}
                <p className="text-sm text-muted-foreground leading-relaxed">
                  {truncate(otherOutcome, 160)}
                </p>
                <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-sm font-medium text-primary">
                  {c.id && (
                    <Link to={`/conflicts/${c.id}`} state={{ queue: state?.queue }} className="py-1 hover:underline">
                      {c.status === "open" ? "Review conflict" : "View resolution"} →
                    </Link>
                  )}
                  {otherRunId && (
                    <Link to={`/decisions/${otherRunId}`} state={{ ...state, decision: otherDecision }}
                      className="py-1 hover:underline">
                      View conflicting decision →
                    </Link>
                  )}
                </div>
              </div>
            );
          })}
          {has_more && (
            <p className="text-xs text-muted-foreground italic text-center pt-2">
              More conflicts exist than are shown here.
            </p>
          )}
        </div>
      </CardContent>
    </Card>
  );
}

// ---------------------------------------------------------------------------
// Lineage entry row
// ---------------------------------------------------------------------------

function LineageEntryRow({ entry }: { entry: LineageEntry }) {
  return (
    <Link
      to={`/decisions/${entry.run_id}`}
      className="flex items-start gap-3 rounded-md border p-3 text-sm hover:bg-accent/50 transition-colors"
    >
      <GitBranch className="h-4 w-4 mt-0.5 shrink-0 text-muted-foreground" />
      <div className="min-w-0 flex-1 space-y-1">
        <div className="flex items-center gap-2 flex-wrap">
          <Badge variant={decisionTypeBadgeVariant(entry.decision_type)} className="text-xs">
            {entry.decision_type}
          </Badge>
          <Badge variant="secondary" className="text-xs">
            {(entry.confidence * 100).toFixed(0)}%
          </Badge>
          <span className="font-mono text-xs text-muted-foreground">
            {entry.agent_id}
          </span>
          {entry.project && (
            <span className="font-mono text-xs text-muted-foreground">
              {entry.project}
            </span>
          )}
          <span className="text-xs text-muted-foreground ml-auto shrink-0">
            {formatRelativeTime(entry.created_at)}
          </span>
        </div>
        <p className="text-xs text-muted-foreground leading-relaxed">
          {truncate(entry.outcome, 200)}
        </p>
      </div>
    </Link>
  );
}

// ---------------------------------------------------------------------------
// Decision lineage — reads from pre-fetched enrichments
// ---------------------------------------------------------------------------

function DecisionLineageSection({ enrichments }: { enrichments?: DecisionEnrichments }) {
  if (!enrichments) return null;
  const lineage = enrichments.lineage;
  if (!lineage.preceded_by && (!lineage.cited_by || lineage.cited_by.length === 0)) return null;

  return (
    <Card>
      <CardHeader>
        <CardTitle className="flex items-center gap-2 text-sm font-medium">
          <GitBranch className="h-4 w-4" />
          Lineage
        </CardTitle>
      </CardHeader>
      <CardContent className="space-y-4">
        <div>
          <h4 className="text-xs font-medium text-muted-foreground mb-2">Preceded by</h4>
          {lineage.preceded_by ? (
            <LineageEntryRow entry={lineage.preceded_by} />
          ) : (
            <p className="text-xs text-muted-foreground italic">No precedents recorded</p>
          )}
        </div>

        <div>
          <h4 className="text-xs font-medium text-muted-foreground mb-2">
            Cited by
            {lineage.cited_by && lineage.cited_by.length > 0 && (
              <span className="ml-1 text-foreground">({lineage.cited_by.length}{lineage.cited_by_has_more ? "+" : ""})</span>
            )}
          </h4>
          {lineage.cited_by && lineage.cited_by.length > 0 ? (
            <div className="space-y-2">
              {lineage.cited_by.map((entry) => (
                <LineageEntryRow key={entry.id} entry={entry} />
              ))}
              {lineage.cited_by_has_more && (
                <p className="text-xs text-muted-foreground italic text-center pt-1">
                  More citations exist
                </p>
              )}
            </div>
          ) : (
            <p className="text-xs text-muted-foreground italic">Not yet cited</p>
          )}
        </div>
      </CardContent>
    </Card>
  );
}

// ---------------------------------------------------------------------------
// Session context
// ---------------------------------------------------------------------------

function readString(
  obj: Record<string, unknown> | null | undefined,
  key: string,
): string | undefined {
  const val = obj?.[key];
  return typeof val === "string" && val.length > 0 ? val : undefined;
}

function asRecord(val: unknown): Record<string, unknown> | undefined {
  return val && typeof val === "object" && !Array.isArray(val)
    ? (val as Record<string, unknown>)
    : undefined;
}

export function SessionContext({ decision }: { decision: Decision }) {
  const metadata = asRecord(decision.metadata);
  const agentContext =
    asRecord(decision.agent_context) ?? asRecord(metadata?.agent_context);
  const clientCtx = asRecord(agentContext?.client);
  const serverCtx = asRecord(agentContext?.server);

  const sessionId =
    (decision.session_id || undefined) ??
    readString(agentContext, "session_id") ??
    readString(clientCtx, "session_id") ??
    readString(metadata, "session_id");
  const tool =
    (decision.tool || undefined) ??
    readString(clientCtx, "tool") ??
    readString(serverCtx, "tool") ??
    readString(agentContext, "tool");
  const model =
    (decision.model || undefined) ??
    readString(clientCtx, "model") ??
    readString(serverCtx, "model") ??
    readString(agentContext, "model");
  const project =
    (decision.project || undefined) ??
    readString(clientCtx, "project") ??
    readString(clientCtx, "repo") ??
    readString(agentContext, "project") ??
    readString(agentContext, "repo") ??
    readString(metadata, "project");

  if (!sessionId && !tool && !model && !project) return null;

  return (
    <div className="space-y-2">
      <h4 className="text-xs font-medium text-muted-foreground mb-1">
        {sessionId || tool || model ? "Session Context" : "Project"}
      </h4>
      <div className="flex flex-wrap gap-2">
        {sessionId && (
          <Link
            to={`/sessions/${sessionId}`}
            className="inline-flex items-center gap-1 text-xs bg-muted rounded px-2 py-1 hover:bg-accent transition-colors"
          >
            <Hash className="h-3 w-3" />
            {sessionId.slice(0, 8)}...
          </Link>
        )}
        {tool && (
          <Badge variant="outline" className="text-xs">
            {tool}
          </Badge>
        )}
        {model && (
          <Badge variant="outline" className="text-xs">
            {model}
          </Badge>
        )}
        {project && (
          <Badge variant="outline" className="text-xs font-mono">
            {project}
          </Badge>
        )}
      </div>
    </div>
  );
}

// ---------------------------------------------------------------------------
// Feedback and review history
// ---------------------------------------------------------------------------

function Feedback({ decision }: { decision: Decision }) {
  const { assessment_summary: summary, conflict_fate: fate, supersession_velocity_hours: hours } = decision;
  const assessments = [];
  if (summary?.correct) assessments.push(`${summary.correct} correct`);
  if (summary?.partially_correct) assessments.push(`${summary.partially_correct} partially correct`);
  if (summary?.incorrect) assessments.push(`${summary.incorrect} incorrect`);

  const history = [];
  const reviews = (n: number) => `${n} review${n === 1 ? "" : "s"}`;
  if (fate?.won) history.push(`Selected in ${reviews(fate.won)}`);
  if (fate?.lost) history.push(`Another decision selected in ${reviews(fate.lost)}`);
  if (fate?.resolved_no_winner) history.push(`${reviews(fate.resolved_no_winner)} with no winner`);
  const { precedent_citation_count: citations, agreement_count: similar, conflict_count: conflicts } = decision;
  if (citations) history.push(`Cited ${citations} time${citations === 1 ? "" : "s"}`);
  if (similar) history.push(`${similar} other agent${similar === 1 ? "" : "s"} with similar outcomes`);
  if (conflicts) history.push(`${conflicts} open conflict${conflicts === 1 ? "" : "s"}`);
  if (hours != null && hours >= 0) {
    const duration = hours < 1 ? `${Math.round(hours * 60)}m` : `${hours.toFixed(1)}h`;
    history.push(hours < 1 / 60 ? "Superseded within a minute" : `Superseded after ${duration}`);
  }
  const showFeedback = summary && (summary.total > 0 || decision.outcome_score != null);
  if (!showFeedback && !decision.assessment_unavailable && !history.length) return null;

  return (
    <div className="space-y-1 text-xs">
      <h4 className="font-medium text-muted-foreground">Feedback and review</h4>
      {decision.assessment_unavailable ? (
        <p>Direct feedback unavailable</p>
      ) : summary && (
        <p>{assessments.join(", ") || "No direct assessments"}</p>
      )}
      {history.map(item => <p className="text-muted-foreground" key={item}>{item}</p>)}
    </div>
  );
}

// ---------------------------------------------------------------------------
// Main page component
// ---------------------------------------------------------------------------

const decisionUUID = /^[a-f0-9]{8}-(?:[a-f0-9]{4}-){3}[a-f0-9]{12}$/i;

export default function DecisionDetail() {
  const { runId: routeRunId } = useParams<{ runId: string }>();
  const runId = routeRunId?.toLowerCase();
  const { state, hash } = useLocation();
  const requested: string | undefined = hash.startsWith("#decision-") ? hash.slice("#decision-".length)
    : typeof state?.decision === "string" ? state.decision : undefined;
  const selected = requested && decisionUUID.test(requested) ? requested.toLowerCase() : requested;
  // Keep routes local and preserve the originating list through a conflict round trip.
  const changes = typeof state?.changes === "string" && (!state.changes || state.changes.startsWith("?"))
    ? state.changes : undefined;
  const queue = typeof state?.queue === "string" ? state.queue : undefined;
  const suggestion = typeof state?.suggestion === "string" && state.suggestion.startsWith("#suggestion-")
    ? state.suggestion : undefined;
  const origin = typeof state?.conflictId === "string"
    ? { label: "Conflict details", to: { pathname: `/conflicts/${encodeURIComponent(state.conflictId)}` } }
    : queue !== undefined
      ? { label: "Conflicts", to: { pathname: "/conflicts", search: queue, hash: suggestion } }
      : changes !== undefined
        ? { label: "Changes", to: { pathname: "/changes", search: changes } }
        : { label: "Decisions", to: { pathname: "/decisions", search: state?.decisionFilters } };
  const backState = { queue, changes, changeLink: state?.changeLink };

  const { data: run, isPending, fetchStatus, error } = useQuery({
    queryKey: ["run", runId],
    queryFn: () => {
      if (!runId || !/^[a-z0-9_-]+$/i.test(runId)) throw new Error("Invalid run link");
      return getRun(runId, { includeEnrichments: true });
    },
    // A recently cached run may still show a retired decision as current.
    refetchOnMount: selected ? "always" : true,
  });

  // Run results include only current decisions and may be truncated. Load a
  // missing selection through the authorized detail endpoint without adding
  // the historical record to the current run's cache.
  const loadingRun = isPending || (!!selected && fetchStatus !== "idle");
  const missing = !loadingRun && !error && run?.id === runId && !!selected &&
    !run?.decisions?.some(decision => decision.id === selected);
  const linkedId = missing && decisionUUID.test(selected) ? selected : undefined;
  const linked = useQuery({
    queryKey: ["run", runId, "linked-decision", linkedId],
    queryFn: async () => {
      const record = await getDecision(linkedId!);
      return record?.id === linkedId && record.run_id === runId && record.org_id === run?.org_id
        ? record : null;
    },
    enabled: !!linkedId,
    retry: false,
    staleTime: 0,
    gcTime: 0,
  });
  const loadingDecision = !!linkedId && (linked.isPending || linked.fetchStatus !== "idle");
  const extra = linkedId && linked.isSuccess && !loadingDecision ? linked.data : null;
  const unavailable = missing && !loadingDecision && !extra;
  const canRetry = linked.isError && (!(linked.error instanceof ApiError) ||
    linked.error.status >= 500 || linked.error.status === 429);
  const back = useRef<HTMLAnchorElement>(null);
  const notice = useRef<HTMLDivElement>(null);
  // A single current record reached from the queue needs no disambiguation.
  // Keep the return link ready for the reviewer's next Enter key.
  const focusBack = queue !== undefined && !hash && !missing && run?.decisions?.length === 1;
  useEffect(() => {
    if (loadingRun || loadingDecision) return;
    const decision = !focusBack && selected && document.getElementById(`decision-${selected}`);
    if (decision) decision.focus();
    else if (unavailable) notice.current?.focus();
    else if ((queue !== undefined || changes !== undefined) && document.activeElement === document.body) back.current?.focus();
  }, [loadingRun, loadingDecision, unavailable, selected, queue, changes, focusBack]);

  if (loadingRun) {
    return (
      <div className="space-y-4">
        {fetchStatus === "paused" && <p role="status">Waiting for a connection to load this run.</p>}
        <Skeleton className="h-8 w-48" />
        <Skeleton className="h-64 w-full" />
      </div>
    );
  }

  if (error || !run || run.id !== runId) {
    return (
      <div className="space-y-4">
        <Link ref={back} to={origin.to} state={backState} className="inline-flex min-h-10 items-center gap-2 text-sm text-muted-foreground hover:text-foreground">
          <ArrowLeft className="h-4 w-4" />
          Back to {origin.label.toLowerCase()}
        </Link>
        <p role="alert" className="text-destructive">
          {selected ? "The selected run is unavailable." : error instanceof Error ? error.message : "Run not found"}
        </p>
      </div>
    );
  }

  const enrichmentsMap = run.decision_enrichments;
  const decisions = extra ? [extra, ...(run.decisions ?? [])] : run.decisions;

  return (
    <div className="space-y-5 sm:space-y-8 animate-page [overflow-wrap:anywhere]">
      <header className="page-header space-y-1">
        <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
          <Link ref={back} to={origin.to} state={backState} className="inline-flex min-h-10 items-center gap-1.5 text-sm text-muted-foreground hover:text-foreground transition-colors">
            <ArrowLeft className="h-3.5 w-3.5" />
            {origin.label === "Changes" ? "Back to changes" : origin.label}
          </Link>
          <span className="text-muted-foreground/30">/</span>
          <h1 className="text-2xl font-semibold">Agent Run</h1>
          <Badge variant={run.status === "completed" ? "success" : run.status === "failed" ? "destructive" : "warning"}>
            {run.status}
          </Badge>
        </div>
        <p className="text-sm text-muted-foreground">
          <span className="font-medium text-foreground">{run.agent_id}</span>
          {" · Started "}{formatDate(run.started_at)}
          {run.completed_at && ` · Completed ${formatDate(run.completed_at)}`}
        </p>
        <div className="flex flex-wrap gap-x-4 text-xs text-muted-foreground">
          <span>Run <code>{run.id}</code></span>
          {run.trace_id && <span>Trace <code>{run.trace_id}</code></span>}
        </div>
      </header>

      {/* Decision truncation warning */}
      {run.truncated_decisions && (
        <div className="rounded-md border border-amber-200 bg-amber-50 dark:border-amber-800 dark:bg-amber-950 p-3 flex items-center gap-2 text-sm text-amber-700 dark:text-amber-300">
          <AlertTriangle className="h-4 w-4 shrink-0" />
          The run list includes {run.decisions?.length ?? 0} of {run.total_decisions} current decisions. The full set exceeds the display limit.
        </div>
      )}

      {/* Enrichment truncation warning */}
      {run.truncated_enrichments && (
        <div className="rounded-md border border-amber-200 bg-amber-50 dark:border-amber-800 dark:bg-amber-950 p-3 flex items-center gap-2 text-sm text-amber-700 dark:text-amber-300">
          <AlertTriangle className="h-4 w-4 shrink-0" />
          Enrichments were computed for the first {run.enriched_count} of {run.total_decisions ?? run.decisions?.length} decisions.
        </div>
      )}

      {loadingDecision && (
        <p role="status">
          {linked.fetchStatus === "paused" ? "Waiting for a connection to load the selected decision." : "Loading the selected decision…"}
        </p>
      )}
      {unavailable && (
        <div role="alert" ref={notice} tabIndex={-1} className="flex flex-wrap items-center gap-2 rounded-md border p-4 text-sm">
          {canRetry ? (
            <>
              Could not load the selected decision.
              <Button variant="outline" size="sm" onClick={() => void linked.refetch()}>Retry</Button>
            </>
          ) : "The selected decision is unavailable for this run."}
        </div>
      )}

      {/* Decisions */}
      {decisions && decisions.length > 0 && (
        <>
          {decisions.map((decision) => {
            const enrichments = enrichmentsMap?.[decision.id];
            return (
              <Card key={decision.id} id={`decision-${decision.id}`} tabIndex={-1}
                className={selected === decision.id ? "scroll-mt-4 ring-1 ring-primary/60" : undefined}>
                <CardHeader>
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <CardTitle className="text-sm font-medium">
                      Decision: {decision.decision_type}
                    </CardTitle>
                    <div className="flex flex-wrap items-center gap-2">
                      {selected === decision.id && (
                        <Badge variant="outline">{decision.valid_to == null ? "Current" : "Historical"}</Badge>
                      )}
                      <IntegrityBadge enrichments={enrichments} />
                      <Badge variant={decisionTypeBadgeVariant(decision.decision_type)}>
                        {(decision.confidence * 100).toFixed(0)}% confidence
                      </Badge>
                    </div>
                  </div>
                </CardHeader>
                <CardContent className="space-y-4">
                  <div>
                    <h4 className="text-xs font-medium text-muted-foreground mb-1">
                      Outcome
                    </h4>
                    <p className="whitespace-pre-wrap text-base font-medium leading-relaxed">{decision.outcome}</p>
                  </div>

                  {enrichments?.integrity.status === "tampered" && enrichments.integrity.message && (
                    <p className="text-sm text-destructive">{enrichments.integrity.message}</p>
                  )}
                  {enrichments?.legacy_reported_confidence != null && (
                    <p className="text-sm text-muted-foreground">
                      Run metadata records {Number((enrichments.legacy_reported_confidence * 100).toFixed(4))}% confidence before automatic adjustment.
                      The stored value is used for filtering.
                    </p>
                  )}

                  {decision.reasoning && (
                    <div>
                      <h4 className="text-xs font-medium text-muted-foreground mb-1">
                        Reasoning
                      </h4>
                      <p className="text-sm whitespace-pre-wrap">
                        {decision.reasoning}
                      </p>
                    </div>
                  )}

                  <Feedback decision={decision} />

                  <dl className="grid grid-cols-2 gap-x-6 gap-y-2 text-sm sm:grid-cols-4">
                    <div>
                      <dt className="text-xs text-muted-foreground">Valid From</dt>
                      <dd className="text-xs">{formatDate(decision.valid_from)}</dd>
                    </div>
                    {decision.valid_to && (
                      <div>
                        <dt className="text-xs text-muted-foreground">Valid To</dt>
                        <dd className="text-xs">{formatDate(decision.valid_to)}</dd>
                      </div>
                    )}
                    <div>
                      <dt className="text-xs text-muted-foreground">Transaction Time</dt>
                      <dd className="text-xs">{formatDate(decision.transaction_time)}</dd>
                    </div>
                    {enrichments?.integrity.content_hash && (
                      <div className="col-span-2">
                        <dt className="text-xs text-muted-foreground">Content Hash</dt>
                        <dd className="font-mono text-[10px] text-muted-foreground break-all">{enrichments.integrity.content_hash}</dd>
                        <dd className="mt-1 text-xs text-muted-foreground">
                          <details>
                            <summary className="cursor-pointer w-fit">What does this hash cover?</summary>
                            <p className="mt-1 max-w-prose">
                              The check covers the decision ID, type, outcome, confidence, reasoning and validity start.
                              Evidence, agent identity and project are outside this hash.
                              A match alone cannot establish authorization or execution.
                            </p>
                          </details>
                        </dd>
                      </div>
                    )}
                    {decision.precedent_ref && (
                      <div className="col-span-2">
                        <dt className="text-xs text-muted-foreground">Precedent</dt>
                        <dd><PrecedentLink decisionId={decision.precedent_ref} /></dd>
                      </div>
                    )}
                    {decision.precedent_reason && (
                      <div className="col-span-2">
                        <dt className="text-xs text-muted-foreground">Precedent Reason</dt>
                        <dd className="text-xs">{decision.precedent_reason}</dd>
                      </div>
                    )}
                  </dl>

                  <SessionContext decision={decision} />

                  {/* Alternatives */}
                  {decision.alternatives && decision.alternatives.length > 0 && (
                    <div>
                      <h4 className="text-xs font-medium text-muted-foreground mb-2">
                        Alternatives
                      </h4>
                      <Table>
                        <TableHeader>
                          <TableRow>
                            <TableHead>Option</TableHead>
                            <TableHead>Rejection Reason</TableHead>
                          </TableRow>
                        </TableHeader>
                        <TableBody>
                          {decision.alternatives.map((alt) => (
                            <TableRow key={alt.id}>
                              <TableCell className="font-medium">
                                {alt.label}
                              </TableCell>
                              <TableCell className="text-sm text-muted-foreground">
                                {alt.rejection_reason ?? "\u2014"}
                              </TableCell>
                            </TableRow>
                          ))}
                        </TableBody>
                      </Table>
                    </div>
                  )}

                  {/* Evidence */}
                  {decision.evidence && decision.evidence.length > 0 && (
                    <div>
                      <h4 className="text-xs font-medium text-muted-foreground mb-2">
                        Evidence
                      </h4>
                      <div className="space-y-2">
                        {decision.evidence.map((ev) => (
                          <div
                            key={ev.id}
                            className={cn("rounded-md border border-l-[3px] p-3 text-sm", evidenceSourceColors[ev.source_type] ?? "border-l-border")}
                          >
                            <div className="flex items-center gap-2 mb-1">
                              <Badge variant="outline" className="text-xs">
                                {ev.source_type}
                              </Badge>
                              {ev.relevance_score != null && (
                                <span className="text-xs text-muted-foreground">
                                  relevance:{" "}
                                  {(ev.relevance_score * 100).toFixed(0)}%
                                </span>
                              )}
                            </div>
                            {["tool_output", "api_response", "database_query"].includes(ev.source_type)
                              ? (
                                <pre className="mt-2 rounded-md bg-muted px-3 py-2 text-xs font-mono overflow-x-auto whitespace-pre-wrap leading-relaxed">
                                  {ev.content}
                                </pre>
                              )
                              : (
                                <p className="mt-1 whitespace-pre-wrap text-sm">{ev.content}</p>
                              )
                            }
                            {ev.source_uri && (
                              <p className="mt-1 text-xs text-muted-foreground font-mono">
                                {ev.source_uri}
                              </p>
                            )}
                          </div>
                        ))}
                      </div>
                    </div>
                  )}

                  {/* Revision chain */}
                  <RevisionChain revisions={enrichments?.revisions} />

                  {/* Lineage */}
                  <DecisionLineageSection enrichments={enrichments} />

                  {/* Related conflicts */}
                  <DecisionConflicts decisionId={decision.id} enrichments={enrichments} />
                </CardContent>
              </Card>
            );
          })}
        </>
      )}
      {run.events && run.events.length > 0 && (
        <EventTimeline key={run.id} events={run.events} truncated={run.truncated_events} initiallyOpen={!decisions?.length} />
      )}
    </div>
  );
}

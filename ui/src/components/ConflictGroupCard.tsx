import { displaySides } from "@/lib/reviews";
import { useId, useState } from "react";
import { Link, useLocation } from "react-router";
import { ChevronDown, ChevronUp, GitMerge, Swords } from "lucide-react";
import { Badge, decisionTypeBadgeVariant } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import { formatDate, truncate } from "@/lib/utils";
import type { ConflictGroup, DecisionConflict } from "@/types/api";

export const severityConfig: Record<
  string,
  {
    variant:
      | "default"
      | "secondary"
      | "destructive"
      | "success"
      | "warning"
      | "outline";
    label: string;
  }
> = {
  critical: { variant: "destructive", label: "Critical" },
  high: { variant: "warning", label: "High" },
  medium: { variant: "secondary", label: "Medium" },
  low: { variant: "outline", label: "Low" },
};

export function SeverityBadge({ severity }: { severity?: string | null }) {
  if (!severity) return null;
  const cfg = severityConfig[severity] ?? {
    variant: "secondary" as const,
    label: severity,
  };
  return (
    <Badge variant={cfg.variant} className="text-xs font-semibold uppercase tracking-wide shrink-0">
      {cfg.label}
    </Badge>
  );
}

export function ScoringMethodBadge({ method }: { method?: string | null }) {
  if (!method) return null;
  if (method === "binding_v1") {
    return (
      <Badge
        variant="default"
        className="text-xs font-medium"
        title="Exact parameter binding conflict (binding_v1)"
      >
        Exact binding
      </Badge>
    );
  }
  if (method === "binding_extracted_v1") {
    return (
      <Badge
        variant="outline"
        className="text-xs font-medium border-indigo-500/30 bg-indigo-500/10 text-indigo-700 dark:text-indigo-300"
        title="Extracted binding conflict (binding_extracted_v1)"
      >
        Extracted binding
      </Badge>
    );
  }
  if (method.startsWith("llm")) {
    return (
      <Badge
        variant="outline"
        className="text-xs font-medium text-muted-foreground"
        title={`Detected by LLM judge (${method})`}
      >
        LLM
      </Badge>
    );
  }
  return (
    <Badge
      variant="outline"
      className="text-xs font-mono text-muted-foreground"
      title={`Scoring method: ${method}`}
    >
      {method}
    </Badge>
  );
}

type PairActions = {
  onAdjudicate: (conflict: DecisionConflict) => void;
  onReconcile?: (conflict: DecisionConflict) => void;
};

function PairEvidence({ pair, side, expanded, repeated }: {
  pair: DecisionConflict;
  side: "a" | "b";
  expanded: boolean;
  repeated: boolean;
}) {
  // Keep each field attached to the same stored decision when the display
  // order differs from the order in which this pair was detected.
  const { search } = useLocation();
  const agent = pair[`agent_${side}`];
  const project = pair[`project_${side}`];
  const claim = pair[`claim_text_${side}`];
  const outcome = pair[`outcome_${side}`];
  const reasoning = pair[`reasoning_${side}`];
  const decided = pair[`decided_at_${side}`];
  const run = pair[`run_${side}`];
  const confidence = pair[`confidence_${side}`];
  const winner = pair.winning_decision_id && pair.winning_decision_id === pair[`decision_${side}_id`];
  const content = (
    <>
      <div className="flex flex-wrap items-center gap-x-2 gap-y-1 text-xs">
        <span className="font-mono font-semibold">{agent}</span>
        {expanded && <span className="text-muted-foreground">Side {side.toUpperCase()}</span>}
        {winner && <Badge variant="success">Winner</Badge>}
        {project && <span className="text-muted-foreground">{project}</span>}
        {decided && (expanded || pair.agent_a === pair.agent_b) && (
          <time dateTime={decided} className="text-muted-foreground sm:ml-auto">{formatDate(decided)}</time>
        )}
      </div>
      <p className="whitespace-pre-wrap text-sm">{expanded ? outcome : truncate(outcome, 160)}</p>
      {expanded && (
        <>
          {claim && (
            <blockquote className="whitespace-pre-wrap border-l-2 border-primary/50 pl-2 text-sm">
              <span className="mb-1 block text-xs font-medium text-muted-foreground">Disputed claim</span>
              {claim}
            </blockquote>
          )}
          {reasoning && <p className="whitespace-pre-wrap text-sm text-muted-foreground">{reasoning}</p>}
          <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted-foreground">
            {confidence != null && <span>Agent confidence {Math.round(confidence * 100)}%</span>}
            {repeated && <span>Also in an earlier pair</span>}
            {run && <span className="font-medium text-primary group-hover:underline sm:ml-auto">View decision →</span>}
          </div>
        </>
      )}
    </>
  );
  const style = "min-w-0 space-y-2 rounded-md bg-muted/50 p-3";
  return expanded && run ? (
    <Link id={`queue-evidence-${pair.id}-${side}`} to={`/decisions/${run}`} state={{ queue: search, decision: pair[`decision_${side}_id`] }} className={`group hover:bg-muted ${style}`}>{content}</Link>
  ) : <div className={style}>{content}</div>;
}

function ConflictPair({ pair, expanded, repeated, onAdjudicate, onReconcile }: PairActions & {
  pair: DecisionConflict;
  expanded: boolean;
  repeated: Set<string>;
}) {
  const { search } = useLocation();
  const label = useId();
  const sides = displaySides(pair);
  return (
    <section className="space-y-3 p-3 sm:px-5 sm:py-4">
      <div className="flex flex-wrap items-center gap-2">
        <SeverityBadge severity={pair.severity} />
        <Badge variant={decisionTypeBadgeVariant(pair.decision_type)}>{pair.decision_type}</Badge>
        <ScoringMethodBadge method={pair.scoring_method} />
        {pair.reopens_resolution_id && <Badge variant="warning">Reopened</Badge>}
        {pair.status === "resolved" && <Badge variant="success">Resolved</Badge>}
        {pair.status === "false_positive" && <Badge variant="secondary">False positive</Badge>}
        {pair.detected_at && <time dateTime={pair.detected_at} className="text-xs text-muted-foreground sm:ml-auto">
          Detected {formatDate(pair.detected_at)}
        </time>}
      </div>
      {pair.disputed_question ? (
        <h3 id={label} className="font-semibold leading-snug">{pair.disputed_question}</h3>
      ) : (
        <span id={label} className="sr-only">
          {pair.agent_a} and {pair.agent_b}, {pair.decision_type}, conflict {pair.id.slice(0, 8)}
        </span>
      )}
      {pair.explanation && <p className="text-sm text-muted-foreground">
        {pair.status !== "open" && <span className="font-medium">At detection · </span>}
        {expanded ? pair.explanation : truncate(pair.explanation, 220)}
      </p>}
      <div className="grid gap-2 sm:grid-cols-2">
        {sides.map((side) => (
          <PairEvidence key={side} pair={pair} side={side} expanded={expanded}
            repeated={repeated.has(pair[`decision_${side}_id`])} />
        ))}
      </div>
      {expanded && pair.resolution_note && <p className="whitespace-pre-wrap text-sm">{pair.resolution_note}</p>}
      <div className="flex flex-wrap items-center gap-2">
        <Link id={`queue-details-${pair.id}`} to={`/conflicts/${pair.id}`} state={{ queue: search }} aria-describedby={label}
          className="inline-flex min-h-9 items-center text-sm font-medium text-primary hover:underline">
          Details
        </Link>
        {pair.status === "open" && (
          <div className="flex flex-1 flex-wrap justify-end gap-2 sm:ml-auto sm:flex-none">
            {onReconcile && <Button variant="outline" size="sm" className="max-sm:h-10" aria-describedby={label} onClick={() => onReconcile(pair)}>
              <GitMerge className="size-4" /> Reconcile
            </Button>}
            <Button size="sm" className="max-sm:h-10" aria-describedby={label} onClick={() => onAdjudicate(pair)}>Adjudicate</Button>
          </div>
        )}
      </div>
    </section>
  );
}

export function ConflictGroupCard({ group, initiallyExpanded = false, selected = false, onInspect, ...actions }: PairActions & {
  group: ConflictGroup;
  initiallyExpanded?: boolean;
  selected?: boolean;
  onInspect?: (linkId: string, expanded: boolean) => void;
}) {
  const [expanded, setExpanded] = useState(initiallyExpanded);
  const evidenceId = useId();
  const groupLabel = useId();
  const [first, second] = displaySides(group);
  const open = group.open_conflicts ?? [];
  const rep = group.representative ?? open[0];
  const others = open.filter(pair => pair.id !== rep?.id);
  const decisions = new Set(open.flatMap(pair => [pair.decision_a_id, pair.decision_b_id]));
  const traces = new Set(open.flatMap(pair => [pair.run_a, pair.run_b]).filter(Boolean));
  const seen = new Set([rep?.decision_a_id, rep?.decision_b_id]);
  return (
    <Card
      data-selected={selected ? "true" : undefined}
      className={`divide-y [overflow-wrap:anywhere]${selected ? " ring-2 ring-primary/60" : ""}`}
      onClickCapture={event => {
      // Modified clicks open another tab and must not move this queue.
      if (event.button || event.metaKey || event.ctrlKey || event.altKey || event.shiftKey) return;
      const link = (event.target as Element).closest<HTMLAnchorElement>("a[id]");
      if (link) onInspect?.(link.id, expanded);
    }}>
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 px-3 py-1 sm:px-5">
        <h2 id={groupLabel} className="flex flex-wrap items-center gap-2 text-sm font-semibold">
          <span>{group[`agent_${first}`]}</span>
          {group.agent_a !== group.agent_b ? (
            <><Swords className="size-3.5 text-muted-foreground" aria-label="versus" /><span>{group[`agent_${second}`]}</span></>
          ) : <span className="text-xs font-normal text-muted-foreground">Same agent</span>}
        </h2>
        <div className="ml-auto flex flex-wrap items-center gap-x-2 gap-y-1 text-xs text-muted-foreground">
          {open.length > 1 && <span>{decisions.size} decisions · {traces.size} {traces.size === 1 ? "trace" : "traces"}</span>}
          {group.open_count > 0 && <span className="font-medium text-foreground">{group.open_count} open</span>}
          {rep && (
            <Button variant="ghost" size="sm" className="px-1.5 text-foreground max-sm:h-10"
              id={`queue-group-${group.id}`} aria-expanded={expanded} aria-controls={evidenceId} aria-describedby={groupLabel} onClick={() => setExpanded(!expanded)}>
              {expanded ? "Collapse" : others.length ? `View ${others.length + 1} pairs` : "Evidence"}
              {expanded ? <ChevronUp className="size-4" /> : <ChevronDown className="size-4" />}
            </Button>
          )}
        </div>
      </div>
      {rep && (
        <div id={evidenceId} className="divide-y">
          <ConflictPair pair={rep} expanded={expanded} repeated={new Set()} {...actions} />
          {expanded && others.map(pair => {
            const ids = [pair.decision_a_id, pair.decision_b_id];
            const repeated = new Set(ids.filter(id => seen.has(id)));
            ids.forEach(id => seen.add(id));
            return <ConflictPair key={pair.id} pair={pair}
              expanded repeated={repeated} {...actions} />;
          })}
        </div>
      )}
    </Card>
  );
}

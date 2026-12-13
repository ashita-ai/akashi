import { Link, useSearchParams } from "react-router";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import {
  listConflictGroups,
  patchConflict,
  getConflictDetail,
  listAgents,
  listSupersedesSuggestions,
  confirmSupersedesSuggestion,
  dismissSupersedesSuggestion,
  ApiError,
} from "@/lib/api";
import type {
  ConflictGroup,
  DecisionConflict,
  FalsePositiveLabel,
  SupersedesSuggestion,
} from "@/types/api";
import { ReconcileConflictDialog } from "@/components/ReconcileConflictDialog";
import { Card, CardContent, CardHeader } from "@/components/ui/card";
import { Badge, decisionTypeBadgeVariant } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { formatDate } from "@/lib/utils";
import {
  AlertTriangle,
  ArrowRight,
  Check,
  CheckCircle2,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  ChevronUp,
  Eye,
  GitMerge,
  HelpCircle,
  Lightbulb,
  RefreshCw,
  Swords,
  XCircle,
} from "lucide-react";
import { useState } from "react";

function truncate(text: string, maxLen: number): string {
  if (text.length <= maxLen) return text;
  return text.slice(0, maxLen).trimEnd() + "\u2026";
}

const severityConfig: Record<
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

function SeverityBadge({ severity }: { severity: string | null }) {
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

export const FALSE_POSITIVE_LABEL_OPTIONS: {
  value: FalsePositiveLabel;
  label: string;
}[] = [
  { value: "unrelated_false_positive", label: "Unrelated false positive" },
  { value: "related_not_contradicting", label: "Related, not contradicting" },
];

export function ScoringMethodBadge({ method }: { method?: string | null }) {
  if (!method) return null;
  if (method === "binding_v1") {
    return (
      <Badge
        variant="default"
        className="text-[10px] font-medium shrink-0"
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
        className="text-[10px] font-medium shrink-0 border-indigo-500/30 bg-indigo-500/10 text-indigo-700 dark:text-indigo-300"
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
        className="text-[10px] font-medium text-muted-foreground shrink-0"
        title={`Detected by LLM judge (${method})`}
      >
        LLM
      </Badge>
    );
  }
  return (
    <Badge
      variant="outline"
      className="text-[10px] font-mono text-muted-foreground shrink-0"
      title={`Scoring method: ${method}`}
    >
      {method}
    </Badge>
  );
}

// ── Conflict pair helpers ────────────────────────────────────────────────────

/** Count distinct run IDs across all conflict pairs. */
function countDistinctTraces(conflicts: DecisionConflict[]): number {
  const runs = new Set<string>();
  for (const c of conflicts) {
    if (c.run_a) runs.add(c.run_a);
    if (c.run_b) runs.add(c.run_b);
  }
  return runs.size;
}

/** Count distinct decision IDs across all conflict pairs. */
function countDistinctDecisions(conflicts: DecisionConflict[]): number {
  const ids = new Set<string>();
  for (const c of conflicts) {
    if (c.decision_a_id) ids.add(c.decision_a_id);
    if (c.decision_b_id) ids.add(c.decision_b_id);
  }
  return ids.size;
}

// ── Conflict pair row ────────────────────────────────────────────────────────
//
// Shows one explicit conflict: which exact decision from agent A is paired
// against which exact decision from agent B. groupAgentA normalises the
// display so the same agent always appears on the same side regardless of
// how the conflict was stored internally. repeatedLeft/repeatedRight flag
// decisions that already appeared in an earlier pair in this group.

function ConflictPairRow({
  c,
  groupAgentA,
  repeatedLeft,
  repeatedRight,
  onAdjudicate,
  onReconcile,
}: {
  c: DecisionConflict;
  groupAgentA: string;
  repeatedLeft: boolean;
  repeatedRight: boolean;
  onAdjudicate: (c: DecisionConflict) => void;
  onReconcile?: (c: DecisionConflict) => void;
}) {
  const [showReasoning, setShowReasoning] = useState(false);

  // Normalise: always show groupAgentA on the left.
  const flip = c.agent_a !== groupAgentA;
  const left = {
    agent: flip ? c.agent_b : c.agent_a,
    decidedAt: flip ? c.decided_at_b : c.decided_at_a,
    confidence: flip ? c.confidence_b : c.confidence_a,
    outcome: flip ? c.outcome_b : c.outcome_a,
    reasoning: flip ? c.reasoning_b : c.reasoning_a,
    runId: flip ? c.run_b : c.run_a,
  };
  const right = {
    agent: flip ? c.agent_a : c.agent_b,
    decidedAt: flip ? c.decided_at_a : c.decided_at_b,
    confidence: flip ? c.confidence_a : c.confidence_b,
    outcome: flip ? c.outcome_a : c.outcome_b,
    reasoning: flip ? c.reasoning_a : c.reasoning_b,
    runId: flip ? c.run_a : c.run_b,
  };

  const hasReasoning = !!(left.reasoning || right.reasoning);

  const canAdjudicate = c.status === "open";

  function Side({
    side,
    repeated,
  }: {
    side: typeof left;
    repeated: boolean;
  }) {
    return (
      <Link
        to={`/decisions/${side.runId}`}
        className={`p-3 block transition-colors hover:bg-muted/50 min-w-0 ${repeated ? "opacity-50" : ""}`}
      >
        <div className="flex items-center gap-1.5 mb-1.5 flex-wrap">
          <Badge variant="outline" className="font-mono text-[10px] shrink-0">
            {side.agent}
          </Badge>
          <span className="text-[10px] text-muted-foreground tabular-nums">
            {formatDate(side.decidedAt)}
          </span>
          {repeated && (
            <span className="text-[10px] text-muted-foreground italic shrink-0">
              same as above
            </span>
          )}
          <Badge variant="secondary" className="text-[10px] shrink-0 ml-auto">
            {(side.confidence * 100).toFixed(0)}%
          </Badge>
        </div>
        <p className={`leading-snug ${repeated ? "text-muted-foreground" : "text-foreground/80"}`}>
          {truncate(side.outcome, 120)}
        </p>
        {showReasoning && side.reasoning && (
          <p className="mt-1.5 text-[11px] text-muted-foreground leading-snug italic border-l-2 border-muted pl-2">
            {truncate(side.reasoning, 200)}
          </p>
        )}
      </Link>
    );
  }

  return (
    <div className="rounded border overflow-hidden text-xs">
      {(c.disputed_question || c.scoring_method) && (
        <div className="flex items-center justify-between gap-2 border-b px-3 py-1.5 bg-muted/20">
          {c.disputed_question ? (
            <p className="flex items-center gap-1.5 text-[11px] font-medium text-foreground/90 min-w-0">
              <HelpCircle className="h-3 w-3 text-amber-500 shrink-0" />
              <span className="truncate">{c.disputed_question}</span>
            </p>
          ) : (
            <span />
          )}
          <ScoringMethodBadge method={c.scoring_method} />
        </div>
      )}
      <div className="grid grid-cols-[1fr,auto,1fr]">
        <Side side={left} repeated={repeatedLeft} />
        <div className="flex items-center justify-center px-2 border-x bg-muted/30">
          <span className="text-[10px] font-medium text-muted-foreground">vs</span>
        </div>
        <Side side={right} repeated={repeatedRight} />
      </div>

      {(canAdjudicate || hasReasoning) && (
        <div className="flex justify-between border-t px-3 py-1.5 bg-muted/20">
          <div>
            {hasReasoning && (
              <Button
                variant="ghost"
                size="sm"
                className="h-6 text-[10px]"
                onClick={() => setShowReasoning(!showReasoning)}
              >
                {showReasoning ? (
                  <ChevronUp className="h-3 w-3 mr-1" />
                ) : (
                  <ChevronDown className="h-3 w-3 mr-1" />
                )}
                {showReasoning ? "Hide reasoning" : "Show reasoning"}
              </Button>
            )}
          </div>
          <div className="flex items-center gap-1">
            <Link to={`/conflicts/${c.id}`} className="inline-flex items-center h-6 px-2 text-[10px] text-muted-foreground hover:text-foreground transition-colors">
              Details
            </Link>
            {canAdjudicate && onReconcile && (
              <Button
                variant="ghost"
                size="sm"
                className="h-6 text-[10px]"
                onClick={() => onReconcile(c)}
              >
                <GitMerge className="h-3 w-3 mr-1" />
                Reconcile
              </Button>
            )}
            {canAdjudicate && (
              <Button
                variant="ghost"
                size="sm"
                className="h-6 text-[10px]"
                onClick={() => onAdjudicate(c)}
              >
                <Eye className="h-3 w-3 mr-1" />
                Adjudicate this pair
              </Button>
            )}
          </div>
        </div>
      )}
    </div>
  );
}

// ── Group card ──────────────────────────────────────────────────────────────

export function ConflictGroupCard({
  group,
  onAdjudicate,
  onReconcile,
}: {
  group: ConflictGroup;
  onAdjudicate: (conflict: DecisionConflict) => void;
  onReconcile?: (conflict: DecisionConflict) => void;
}) {
  const [expanded, setExpanded] = useState(false);

  const rep = group.representative;
  const openConflicts = group.open_conflicts ?? [];
  const isSelf = group.conflict_kind === "self_contradiction";

  // Normalise representative pair to match group.agent_a / group.agent_b ordering
  // so Agent A's outcome and decision ID are never attributed to Agent B.
  const flipRep = rep ? rep.agent_a !== group.agent_a : false;
  const alignedRep = rep
    ? {
        agentA: flipRep ? rep.agent_b : rep.agent_a,
        agentB: flipRep ? rep.agent_a : rep.agent_b,
        outcomeA: flipRep ? rep.outcome_b : rep.outcome_a,
        outcomeB: flipRep ? rep.outcome_a : rep.outcome_b,
        decisionAId: flipRep ? rep.decision_b_id : rep.decision_a_id,
        decisionBId: flipRep ? rep.decision_a_id : rep.decision_b_id,
        runA: flipRep ? rep.run_b : rep.run_a,
        runB: flipRep ? rep.run_a : rep.run_b,
        decidedAtA: flipRep ? rep.decided_at_b : rep.decided_at_a,
        decidedAtB: flipRep ? rep.decided_at_a : rep.decided_at_b,
      }
    : null;

  const traceCount = countDistinctTraces(openConflicts);
  const decisionCount = countDistinctDecisions(openConflicts);

  const canAdjudicate =
    rep && rep.status === "open";

  return (
    <Card>
      <CardHeader className="pb-3">
        {/* ── Row 1: severity · agents · topic ── */}
        <div className="flex items-start justify-between gap-4">
          <div className="space-y-1.5 min-w-0">
            <div className="flex items-center gap-2 flex-wrap">
              {rep?.severity && <SeverityBadge severity={rep.severity} />}
              <span className="font-semibold text-sm">{group.agent_a}</span>
              {!isSelf ? (
                <>
                  <Swords className="h-3.5 w-3.5 text-muted-foreground/40 shrink-0" />
                  <span className="font-semibold text-sm">{group.agent_b}</span>
                </>
              ) : (
                <Badge variant="outline" className="text-[10px]">
                  self
                </Badge>
              )}
              <Badge variant={decisionTypeBadgeVariant(group.decision_type)} className="font-mono text-xs">
                {group.decision_type}
              </Badge>
              <ScoringMethodBadge method={rep?.scoring_method} />
            </div>

            {/* ── Row 2: counts ── */}
            <div className="flex items-center gap-3 text-xs text-muted-foreground flex-wrap">
              {group.open_count > 0 && (
                <Badge variant="warning" className="text-xs">
                  {group.open_count} open
                </Badge>
              )}
              {decisionCount > 0 && (
                <span>
                  {decisionCount} decision{decisionCount !== 1 ? "s" : ""} in
                  conflict
                </span>
              )}
              {traceCount > 0 && (
                <span>
                  {traceCount} trace{traceCount !== 1 ? "s" : ""}
                </span>
              )}
              <span className="text-muted-foreground/60">
                Last {formatDate(group.last_detected_at)}
              </span>
            </div>
          </div>

          {/* ── Actions ── */}
          <div className="flex items-center gap-1 shrink-0">
            {canAdjudicate && onReconcile && (
              <Button
                variant="ghost"
                size="sm"
                className="h-7 text-xs"
                onClick={() => onReconcile(rep)}
              >
                <GitMerge className="h-3 w-3 mr-1" />
                Reconcile
              </Button>
            )}
            {canAdjudicate && (
              <Button
                variant="ghost"
                size="sm"
                className="h-7 text-xs"
                onClick={() => onAdjudicate(rep)}
              >
                <Eye className="h-3 w-3 mr-1" />
                Adjudicate
              </Button>
            )}
            <Button
              variant="ghost"
              size="sm"
              className="h-7 w-7 p-0"
              onClick={() => setExpanded(!expanded)}
              aria-label={expanded ? "Collapse" : "Expand"}
            >
              {expanded ? (
                <ChevronUp className="h-3.5 w-3.5" />
              ) : (
                <ChevronDown className="h-3.5 w-3.5" />
              )}
            </Button>
          </div>
        </div>

        {/* ── Conflict summary — disputed question & explanation first, outcomes as context ── */}
        {rep && alignedRep && (rep.disputed_question || rep.explanation || alignedRep.outcomeA || alignedRep.outcomeB) && (
          <div className="space-y-2 text-xs">
            {rep.disputed_question && (
              <p className="flex items-start gap-1.5 text-sm font-medium text-foreground leading-snug">
                <HelpCircle className="h-3.5 w-3.5 text-amber-500 shrink-0 mt-0.5" />
                <span>{rep.disputed_question}</span>
              </p>
            )}
            {rep.explanation && (
              <p className="text-sm text-foreground/80 leading-snug">
                {truncate(rep.explanation, 220)}
              </p>
            )}
            <div className="space-y-1">
              {alignedRep.outcomeA && (
                <div className="flex gap-2 items-start">
                  <Badge variant="outline" className="font-mono text-[10px] shrink-0 mt-0.5">
                    {group.agent_a}
                  </Badge>
                  <span className="text-muted-foreground leading-snug">
                    {truncate(alignedRep.outcomeA, 140)}
                  </span>
                </div>
              )}
              {alignedRep.outcomeB && (
                <div className="flex gap-2 items-start">
                  <Badge variant="outline" className="font-mono text-[10px] shrink-0 mt-0.5">
                    {!isSelf ? group.agent_b : group.agent_a}
                  </Badge>
                  <span className="text-muted-foreground leading-snug">
                    {truncate(alignedRep.outcomeB, 140)}
                  </span>
                </div>
              )}
            </div>
          </div>
        )}
      </CardHeader>

      {/* ── Expanded: explicit conflict pairs ── */}
      {expanded && (
        <CardContent className="pt-0">
          <div className="border-t pt-4 space-y-3">
            {openConflicts.length === 0 ? (
              <div className="space-y-2">
                <p className="text-xs text-muted-foreground italic">
                  All conflicts in this group have been resolved.
                </p>
                {rep && alignedRep && (
                  <div className="rounded border overflow-hidden text-xs">
                    <div className="grid grid-cols-[1fr,auto,1fr]">
                      <Link
                        to={`/decisions/${alignedRep.runA ?? alignedRep.decisionAId}`}
                        className="p-3 block transition-colors hover:bg-muted/50 min-w-0"
                      >
                        <div className="flex items-center gap-1.5 mb-1.5 flex-wrap">
                          <Badge variant="outline" className="font-mono text-[10px] shrink-0">
                            {alignedRep.agentA}
                          </Badge>
                          {alignedRep.decidedAtA && (
                            <span className="text-[10px] text-muted-foreground tabular-nums">
                              {formatDate(alignedRep.decidedAtA)}
                            </span>
                          )}
                        </div>
                        <p className="leading-snug text-foreground/80">
                          {truncate(alignedRep.outcomeA, 120)}
                        </p>
                      </Link>
                      <div className="flex items-center justify-center px-2 border-x bg-muted/30">
                        <span className="text-[10px] font-medium text-muted-foreground">vs</span>
                      </div>
                      <Link
                        to={`/decisions/${alignedRep.runB ?? alignedRep.decisionBId}`}
                        className="p-3 block transition-colors hover:bg-muted/50 min-w-0"
                      >
                        <div className="flex items-center gap-1.5 mb-1.5 flex-wrap">
                          <Badge variant="outline" className="font-mono text-[10px] shrink-0">
                            {alignedRep.agentB}
                          </Badge>
                          {alignedRep.decidedAtB && (
                            <span className="text-[10px] text-muted-foreground tabular-nums">
                              {formatDate(alignedRep.decidedAtB)}
                            </span>
                          )}
                        </div>
                        <p className="leading-snug text-foreground/80">
                          {truncate(alignedRep.outcomeB, 120)}
                        </p>
                      </Link>
                    </div>
                    {rep.resolution_note && (
                      <div className="border-t px-3 py-2 bg-muted/20">
                        <span className="text-[10px] text-muted-foreground">
                          <CheckCircle2 className="h-3 w-3 inline mr-1 text-emerald-500" />
                          {rep.resolution_note}
                        </span>
                      </div>
                    )}
                  </div>
                )}
              </div>
            ) : (
              <>
                <p className="text-[10px] text-muted-foreground">
                  {isSelf
                    ? `${openConflicts.length} self-contradicting decision pair${openConflicts.length !== 1 ? "s" : ""}`
                    : `${openConflicts.length} conflicting pair${openConflicts.length !== 1 ? "s" : ""} — each row is one specific decision vs one specific decision`}
                </p>
                {(() => {
                  const sorted = [...openConflicts].sort((a, b) => {
                    const latestA = Math.max(
                      new Date(a.decided_at_a).getTime(),
                      new Date(a.decided_at_b).getTime(),
                    );
                    const latestB = Math.max(
                      new Date(b.decided_at_a).getTime(),
                      new Date(b.decided_at_b).getTime(),
                    );
                    return latestB - latestA;
                  });

                  // Track which decision IDs have already been shown on each
                  // side so we can mark repeats.
                  const seenLeft = new Set<string>();
                  const seenRight = new Set<string>();

                  return sorted.map((c) => {
                    const flip = c.agent_a !== group.agent_a;
                    const leftId = flip ? c.decision_b_id : c.decision_a_id;
                    const rightId = flip ? c.decision_a_id : c.decision_b_id;
                    const repeatedLeft = seenLeft.has(leftId);
                    const repeatedRight = seenRight.has(rightId);
                    seenLeft.add(leftId);
                    seenRight.add(rightId);
                    return (
                      <ConflictPairRow
                        key={c.id}
                        c={c}
                        groupAgentA={group.agent_a}
                        repeatedLeft={repeatedLeft}
                        repeatedRight={repeatedRight}
                        onAdjudicate={onAdjudicate}
                        onReconcile={onReconcile}
                      />
                    );
                  });
                })()}
              </>
            )}
          </div>
        </CardContent>
      )}
    </Card>
  );
}

// ── Supersedes suggestion card ───────────────────────────────────────────────

function SupersedesSuggestionCard({
  suggestion,
  isBusy,
  onConfirm,
  onDismiss,
}: {
  suggestion: SupersedesSuggestion;
  isBusy: boolean;
  onConfirm: (decisionId: string, supersededId: string) => void;
  onDismiss: (decisionId: string, supersededId: string) => void;
}) {
  const decisionId = suggestion.superseding_id || suggestion.decision_id || "";
  const source = suggestion.suggested_by || suggestion.source || "detector";
  const displayAgent =
    suggestion.superseding_agent_id ||
    suggestion.superseded_agent_id ||
    suggestion.agent_id;
  const displayDecisionType =
    suggestion.superseding_decision_type ||
    suggestion.superseded_decision_type ||
    suggestion.decision_type;

  return (
    <Card>
      <CardHeader className="pb-3">
        <div className="flex items-start justify-between gap-4">
          <div className="space-y-1.5 min-w-0">
            <div className="flex items-center gap-2 flex-wrap">
              {displayAgent && (
                <Badge variant="outline" className="font-mono text-xs">
                  {displayAgent}
                </Badge>
              )}
              {suggestion.superseded_agent_id &&
                suggestion.superseding_agent_id &&
                suggestion.superseded_agent_id !== suggestion.superseding_agent_id && (
                  <Badge variant="outline" className="font-mono text-xs">
                    {suggestion.superseded_agent_id}
                  </Badge>
                )}
              {displayDecisionType && (
                <Badge
                  variant={decisionTypeBadgeVariant(displayDecisionType)}
                  className="font-mono text-xs"
                >
                  {displayDecisionType}
                </Badge>
              )}
              <Badge
                variant="outline"
                className="text-[10px] font-mono text-muted-foreground"
                title={`Suggestion source: ${source}`}
              >
                {source}
              </Badge>
              {suggestion.confidence != null && (
                <Badge variant="secondary" className="text-[10px]">
                  {(suggestion.confidence * 100).toFixed(0)}% match
                </Badge>
              )}
              {suggestion.recorded_at && (
                <span className="text-xs text-muted-foreground/70">
                  {formatDate(suggestion.recorded_at)}
                </span>
              )}
            </div>
            {suggestion.reason && (
              <p className="text-sm text-foreground/85 leading-snug">
                {suggestion.reason}
              </p>
            )}
          </div>
          <div className="flex items-center gap-2 shrink-0">
            <Button
              size="sm"
              className="h-7 text-xs"
              disabled={isBusy || !decisionId}
              onClick={() => onConfirm(decisionId, suggestion.superseded_id)}
            >
              <Check className="h-3 w-3 mr-1" />
              Confirm
            </Button>
            <Button
              variant="outline"
              size="sm"
              className="h-7 text-xs"
              disabled={isBusy || !decisionId}
              onClick={() => onDismiss(decisionId, suggestion.superseded_id)}
            >
              <XCircle className="h-3 w-3 mr-1" />
              Dismiss
            </Button>
          </div>
        </div>
      </CardHeader>
      <CardContent className="pt-0">
        <div className="rounded border overflow-hidden text-xs">
          <div className="grid grid-cols-[1fr,auto,1fr]">
            <div className="p-3 min-w-0">
              <div className="flex items-center justify-between gap-2 mb-1">
                <span className="text-[10px] font-medium uppercase tracking-wider text-emerald-600 dark:text-emerald-400">
                  Newer decision
                </span>
                <span className="font-mono text-[10px] text-muted-foreground truncate">
                  {decisionId.slice(0, 8)}
                </span>
              </div>
              {suggestion.superseding_outcome ? (
                <p className="leading-snug text-foreground/85">
                  {truncate(suggestion.superseding_outcome, 160)}
                </p>
              ) : (
                <p className="font-mono text-[11px] text-muted-foreground break-all">
                  {decisionId}
                </p>
              )}
              {suggestion.superseding_run_id && (
                <Link
                  to={`/decisions/${suggestion.superseding_run_id}`}
                  className="inline-block mt-1.5 text-[10px] text-primary hover:underline"
                >
                  View decision
                </Link>
              )}
            </div>
            <div className="flex flex-col items-center justify-center px-2.5 border-x bg-muted/30 gap-0.5">
              <ArrowRight className="h-3.5 w-3.5 text-muted-foreground" />
              <span className="text-[9px] uppercase tracking-wider text-muted-foreground">
                supersedes
              </span>
            </div>
            <div className="p-3 min-w-0">
              <div className="flex items-center justify-between gap-2 mb-1">
                <span className="text-[10px] font-medium uppercase tracking-wider text-muted-foreground">
                  Older decision
                </span>
                <span className="font-mono text-[10px] text-muted-foreground truncate">
                  {suggestion.superseded_id.slice(0, 8)}
                </span>
              </div>
              {suggestion.superseded_outcome ? (
                <p className="leading-snug text-muted-foreground">
                  {truncate(suggestion.superseded_outcome, 160)}
                </p>
              ) : (
                <p className="font-mono text-[11px] text-muted-foreground break-all">
                  {suggestion.superseded_id}
                </p>
              )}
              {suggestion.superseded_run_id && (
                <Link
                  to={`/decisions/${suggestion.superseded_run_id}`}
                  className="inline-block mt-1.5 text-[10px] text-primary hover:underline"
                >
                  View decision
                </Link>
              )}
            </div>
          </div>
        </div>
      </CardContent>
    </Card>
  );
}

// ── Page ────────────────────────────────────────────────────────────────────

const PAGE_SIZE = 25;
const ALL_AGENTS = "__all__";
type ConflictsTab = "conflicts" | "supersedes";

export default function Conflicts() {
  const queryClient = useQueryClient();
  const [searchParams, setSearchParams] = useSearchParams();

  const activeTab: ConflictsTab =
    searchParams.get("tab") === "supersedes" ? "supersedes" : "conflicts";
  const page = Math.max(1, Number.parseInt(searchParams.get("page") ?? "1", 10) || 1);
  const agentFilter = searchParams.get("agent") ?? "";
  // Default to "open" so the page loads showing actionable conflicts.
  // "all" is an explicit param value; absence of the param means "open".
  const statusFilter = searchParams.get("status") ?? "open";

  const { data: agentsData } = useQuery({
    queryKey: ["agents"],
    queryFn: listAgents,
    staleTime: 60_000,
  });

  const [adjudicateTarget, setAdjudicateTarget] =
    useState<DecisionConflict | null>(null);
  const [adjudicateStatus, setAdjudicateStatus] =
    useState<string>("resolved");
  const [adjudicateNote, setAdjudicateNote] = useState("");
  const [adjudicateWinner, setAdjudicateWinner] = useState<string | null>(null);
  const [falsePositiveLabel, setFalsePositiveLabel] =
    useState<FalsePositiveLabel>("unrelated_false_positive");
  const [adjudicateError, setAdjudicateError] = useState<string | null>(null);

  const [reconcileTarget, setReconcileTarget] =
    useState<DecisionConflict | null>(null);
  const [suggestionError, setSuggestionError] = useState<string | null>(null);
  const [pendingSuggestionKey, setPendingSuggestionKey] = useState<string | null>(null);

  const { data: conflictDetail, isFetching: isLoadingDetail } = useQuery({
    queryKey: ["conflict-detail", adjudicateTarget?.id],
    queryFn: () => getConflictDetail(adjudicateTarget!.id),
    enabled: adjudicateTarget !== null,
    staleTime: 30_000,
  });
  const recommendation = conflictDetail?.recommendation ?? null;

  const { data, isPending, isError, error, refetch } = useQuery({
    queryKey: ["conflict-groups", page, agentFilter, statusFilter],
    queryFn: () =>
      listConflictGroups({
        limit: PAGE_SIZE,
        offset: (page - 1) * PAGE_SIZE,
        ...(agentFilter ? { agent_id: agentFilter } : {}),
        // "all" is the UI sentinel for no filter; don't forward it to the API.
        ...(statusFilter && statusFilter !== "all" ? { status: statusFilter } : {}),
      }),
  });

  const {
    data: supersedesSuggestions = [],
    isPending: isSuggestionsPending,
    isError: isSuggestionsError,
    error: suggestionsError,
    refetch: refetchSuggestions,
  } = useQuery({
    queryKey: ["supersedes-suggestions"],
    queryFn: listSupersedesSuggestions,
    staleTime: 30_000,
  });

  const groups = data?.conflict_groups;
  const totalPages = data ? Math.ceil(data.total / PAGE_SIZE) : 0;

  const adjudicateMutation = useMutation({
    mutationFn: (params: {
      id: string;
      status: string;
      resolution_note?: string;
      winning_decision_id?: string;
      false_positive_label?: FalsePositiveLabel;
    }) =>
      patchConflict(params.id, {
        status: params.status,
        resolution_note: params.resolution_note,
        winning_decision_id: params.winning_decision_id,
        false_positive_label: params.false_positive_label,
      }),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["conflict-groups"] });
      queryClient.invalidateQueries({ queryKey: ["conflicts"] });
      queryClient.invalidateQueries({ queryKey: ["conflict-detail"] });
      queryClient.invalidateQueries({ queryKey: ["dashboard"] });
      setAdjudicateTarget(null);
      setAdjudicateNote("");
      setAdjudicateWinner(null);
      setFalsePositiveLabel("related_not_contradicting");
      setAdjudicateError(null);
    },
    onError: (err) => {
      setAdjudicateError(
        err instanceof ApiError ? err.message : "Failed to update conflict",
      );
    },
  });

  const suggestionActionMutation = useMutation({
    mutationFn: async (params: {
      action: "confirm" | "dismiss";
      decisionId: string;
      supersededId: string;
    }) => {
      if (params.action === "confirm") {
        await confirmSupersedesSuggestion(params.decisionId, params.supersededId);
      } else {
        await dismissSupersedesSuggestion(params.decisionId, params.supersededId);
      }
    },
    onMutate: (params) => {
      setSuggestionError(null);
      setPendingSuggestionKey(`${params.decisionId}:${params.supersededId}`);
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["supersedes-suggestions"] });
      queryClient.invalidateQueries({ queryKey: ["conflict-groups"] });
      queryClient.invalidateQueries({ queryKey: ["conflicts"] });
      queryClient.invalidateQueries({ queryKey: ["dashboard"] });
      queryClient.invalidateQueries({ queryKey: ["decisions"] });
    },
    onError: (err) => {
      setSuggestionError(
        err instanceof ApiError
          ? err.message
          : "Failed to process supersedes suggestion",
      );
    },
    onSettled: () => {
      setPendingSuggestionKey(null);
    },
  });

  function setTab(nextTab: ConflictsTab) {
    const params: Record<string, string> = {};
    if (nextTab === "supersedes") {
      params.tab = "supersedes";
    } else {
      if (agentFilter) params.agent = agentFilter;
      if (statusFilter !== "open") params.status = statusFilter;
    }
    setSearchParams(params);
  }

  function selectAgent(value: string) {
    const agent = value === ALL_AGENTS ? "" : value;
    const params: Record<string, string> = {};
    if (agent) params.agent = agent;
    if (statusFilter) params.status = statusFilter;
    setSearchParams(params);
  }

  function setStatus(value: string) {
    const params: Record<string, string> = {};
    if (agentFilter) params.agent = agentFilter;
    // Always write status to the URL so "all" can be distinguished from the
    // default "open" (absence of the param means open, not all).
    params.status = value;
    setSearchParams(params);
  }

  function goToPage(p: number) {
    const nextPage = Math.max(1, p);
    const params: Record<string, string> = {};
    if (agentFilter) params.agent = agentFilter;
    if (statusFilter) params.status = statusFilter;
    if (nextPage > 1) params.page = String(nextPage);
    setSearchParams(params);
  }

  function openAdjudicateDialog(conflict: DecisionConflict) {
    setAdjudicateTarget(conflict);
    setAdjudicateStatus("resolved");
    setAdjudicateNote("");
    setAdjudicateWinner(null);
    setFalsePositiveLabel("unrelated_false_positive");
    setAdjudicateError(null);
  }

  function openReconcileDialog(conflict: DecisionConflict) {
    setReconcileTarget(conflict);
  }

  function handleAdjudicate() {
    if (!adjudicateTarget) return;
    adjudicateMutation.mutate({
      id: adjudicateTarget.id,
      status: adjudicateStatus,
      ...(adjudicateNote.trim() ? { resolution_note: adjudicateNote.trim() } : {}),
      ...(adjudicateStatus === "resolved" && adjudicateWinner
        ? { winning_decision_id: adjudicateWinner }
        : {}),
      ...(adjudicateStatus === "false_positive"
        ? { false_positive_label: falsePositiveLabel }
        : {}),
    });
  }

  return (
    <div className="space-y-8 animate-page">
      <div className="page-header flex items-start justify-between gap-4">
        <div>
          <h1 className="text-2xl font-semibold">Conflicts</h1>
          <p className="mt-1 text-sm text-muted-foreground">Contradictions detected between agent decisions</p>
        </div>
        {activeTab === "conflicts" && data?.total != null && data.total > 0 && (
          <Badge variant="outline" className="shrink-0 mt-1 text-[11px]">
            {data.total} group{data.total !== 1 ? "s" : ""}
          </Badge>
        )}
      </div>

      {/* Tabs */}
      <div
        role="tablist"
        aria-label="Conflict triage views"
        className="flex items-center gap-1 border-b"
      >
        <button
          type="button"
          role="tab"
          aria-selected={activeTab === "conflicts"}
          onClick={() => setTab("conflicts")}
          className={`px-3 py-2 text-sm font-medium border-b-2 -mb-px transition-colors ${
            activeTab === "conflicts"
              ? "border-primary text-foreground"
              : "border-transparent text-muted-foreground hover:text-foreground"
          }`}
        >
          Conflict Groups
        </button>
        <button
          type="button"
          role="tab"
          aria-selected={activeTab === "supersedes"}
          onClick={() => setTab("supersedes")}
          className={`inline-flex items-center gap-2 px-3 py-2 text-sm font-medium border-b-2 -mb-px transition-colors ${
            activeTab === "supersedes"
              ? "border-primary text-foreground"
              : "border-transparent text-muted-foreground hover:text-foreground"
          }`}
        >
          Supersedes Suggestions
          {supersedesSuggestions.length > 0 && (
            <Badge variant="warning" className="text-[10px] px-1.5 py-0">
              {supersedesSuggestions.length}
            </Badge>
          )}
        </button>
      </div>

      {activeTab === "supersedes" ? (
        <div role="tabpanel" aria-label="Supersedes Suggestions" className="space-y-4">
          {suggestionError && (
            <p role="alert" className="text-sm text-destructive">
              {suggestionError}
            </p>
          )}
          {isSuggestionsPending ? (
            <div className="space-y-3">
              {Array.from({ length: 3 }).map((_, i) => (
                <Skeleton key={i} className="h-28 w-full" />
              ))}
            </div>
          ) : isSuggestionsError ? (
            <div role="alert" className="flex flex-col items-center py-14 text-center">
              <AlertTriangle className="h-10 w-10 text-destructive/60 mb-3" />
              <p className="text-sm font-medium text-foreground">
                Failed to load supersedes suggestions
              </p>
              <p className="text-xs text-muted-foreground mt-1 max-w-md">
                {suggestionsError instanceof Error
                  ? suggestionsError.message
                  : "An unexpected error occurred."}
              </p>
              <Button
                variant="outline"
                size="sm"
                className="mt-4"
                onClick={() => refetchSuggestions()}
              >
                <RefreshCw className="h-3.5 w-3.5 mr-1.5" />
                Retry
              </Button>
            </div>
          ) : supersedesSuggestions.length === 0 ? (
            <div className="flex flex-col items-center py-14 text-center">
              <CheckCircle2 className="h-10 w-10 text-emerald-500/30 mb-3" />
              <p className="text-sm font-medium text-muted-foreground">
                No pending supersedes suggestions
              </p>
              <p className="text-xs text-muted-foreground/60 mt-1 max-w-md">
                When the detector identifies a newer decision refining an older one, suggestions appear here for confirmation.
              </p>
            </div>
          ) : (
            <div className="space-y-3">
              {supersedesSuggestions.map((suggestion) => {
                const decisionId =
                  suggestion.superseding_id || suggestion.decision_id || "";
                const rowKey = `${decisionId}:${suggestion.superseded_id}`;
                return (
                  <SupersedesSuggestionCard
                    key={rowKey}
                    suggestion={suggestion}
                    isBusy={
                      suggestionActionMutation.isPending &&
                      pendingSuggestionKey === rowKey
                    }
                    onConfirm={(dId, sId) =>
                      suggestionActionMutation.mutate({
                        action: "confirm",
                        decisionId: dId,
                        supersededId: sId,
                      })
                    }
                    onDismiss={(dId, sId) =>
                      suggestionActionMutation.mutate({
                        action: "dismiss",
                        decisionId: dId,
                        supersededId: sId,
                      })
                    }
                  />
                );
              })}
            </div>
          )}
        </div>
      ) : (
        <>

      {/* Filters */}
      <div className="flex flex-wrap items-end gap-3">
        <div className="space-y-1">
          <label className="text-xs text-muted-foreground">Agent</label>
          <Select value={agentFilter || ALL_AGENTS} onValueChange={selectAgent}>
            <SelectTrigger className="w-44">
              <SelectValue placeholder="All agents" />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={ALL_AGENTS}>All agents</SelectItem>
              {agentsData?.map((a) => (
                <SelectItem key={a.agent_id} value={a.agent_id}>
                  {a.agent_id}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
        <div className="space-y-1">
          <label className="text-xs text-muted-foreground">Status</label>
          <Select value={statusFilter || "all"} onValueChange={setStatus}>
            <SelectTrigger className="w-40">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="open">Open</SelectItem>
              <SelectItem value="resolved">Resolved</SelectItem>
              <SelectItem value="false_positive">False Positive</SelectItem>
              <SelectItem value="all">All statuses</SelectItem>
            </SelectContent>
          </Select>
        </div>
        {(agentFilter || statusFilter !== "open") && (
          <Button
            variant="ghost"
            size="sm"
            className="self-end"
            onClick={() => setSearchParams({})}
          >
            Clear
          </Button>
        )}
      </div>

      {isPending ? (
        <div className="space-y-4">
          {Array.from({ length: 3 }).map((_, i) => (
            <Skeleton key={i} className="h-32 w-full" />
          ))}
        </div>
      ) : isError ? (
        <div role="alert" className="flex flex-col items-center py-14 text-center">
          <div className="relative mb-4">
            <div className="absolute inset-0 rounded-full blur-xl bg-destructive/10" />
            <AlertTriangle className="relative h-10 w-10 text-destructive/60" />
          </div>
          <p className="text-sm font-medium text-foreground">
            Failed to load conflicts
          </p>
          <p className="text-xs text-muted-foreground mt-1 max-w-md">
            {error instanceof Error
              ? error.message
              : "An unexpected error occurred while fetching conflicts."}
          </p>
          <Button
            variant="outline"
            size="sm"
            className="mt-4"
            onClick={() => refetch()}
          >
            <RefreshCw className="h-3.5 w-3.5 mr-1.5" />
            Retry
          </Button>
        </div>
      ) : !groups?.length ? (
        <div className="flex flex-col items-center py-14 text-center">
          <div className="relative mb-4">
            <div className={`absolute inset-0 rounded-full blur-xl ${agentFilter || statusFilter !== "open" ? "bg-primary/8" : "bg-emerald-500/10"}`} />
            <AlertTriangle className={`relative h-10 w-10 ${agentFilter || statusFilter !== "open" ? "text-primary/25" : "text-emerald-500/30"}`} />
          </div>
          <p className="text-sm font-medium text-muted-foreground">
            {agentFilter || statusFilter !== "open"
              ? "No conflicts match the current filters"
              : "No open conflicts"}
          </p>
          <p className="text-xs text-muted-foreground/50 mt-1">
            {agentFilter || statusFilter !== "open"
              ? "Try adjusting your filters."
              : "All agents are in agreement."}
          </p>
        </div>
      ) : (
        <>
          <div className="space-y-3">
            {groups.map((group) => (
              <div key={group.id} className="animate-list-item">
                <ConflictGroupCard
                  group={group}
                  onAdjudicate={openAdjudicateDialog}
                  onReconcile={openReconcileDialog}
                />
              </div>
            ))}
          </div>

          {data && data.total > PAGE_SIZE && (
            <div className="flex items-center justify-between">
              <p className="text-sm text-muted-foreground">
                Showing {(page - 1) * PAGE_SIZE + 1}&ndash;
                {Math.min(page * PAGE_SIZE, data.total)} of{" "}
                {data.total.toLocaleString()}
              </p>
              <div className="flex gap-2">
                <Button
                  variant="outline"
                  size="sm"
                  disabled={page <= 1}
                  onClick={() => goToPage(page - 1)}
                >
                  <ChevronLeft className="h-4 w-4" />
                  Prev
                </Button>
                <Button
                  variant="outline"
                  size="sm"
                  disabled={page >= totalPages}
                  onClick={() => goToPage(page + 1)}
                >
                  Next
                  <ChevronRight className="h-4 w-4" />
                </Button>
              </div>
            </div>
          )}
        </>
      )}
        </>
      )}

      {/* Adjudication dialog */}
      <Dialog
        open={adjudicateTarget !== null}
        onOpenChange={(open) => !open && setAdjudicateTarget(null)}
      >
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Adjudicate Conflict</DialogTitle>
            <DialogDescription>
              Update the status of this conflict between{" "}
              <strong>{adjudicateTarget?.agent_a}</strong>
              {adjudicateTarget?.agent_a !== adjudicateTarget?.agent_b && (
                <>
                  {" "}
                  and <strong>{adjudicateTarget?.agent_b}</strong>
                </>
              )}{" "}
              on <strong>{adjudicateTarget?.decision_type}</strong>.
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-4 py-2">
            {/* Disputed question */}
            {adjudicateTarget?.disputed_question && (
              <div className="rounded-md border bg-amber-500/5 border-amber-500/20 p-3 flex items-start gap-2">
                <HelpCircle className="h-4 w-4 text-amber-500 shrink-0 mt-0.5" />
                <p className="text-sm font-medium text-foreground leading-snug">
                  {adjudicateTarget.disputed_question}
                </p>
              </div>
            )}

            {/* Recommendation */}
            {isLoadingDetail && (
              <div className="rounded-md border border-dashed p-3">
                <Skeleton className="h-4 w-48 mb-2" />
                <Skeleton className="h-3 w-full" />
              </div>
            )}
            {recommendation && (
              <div className="rounded-md border bg-primary/5 p-3 space-y-2">
                <div className="flex items-center gap-2">
                  <Lightbulb className="h-4 w-4 text-primary shrink-0" />
                  <span className="text-sm font-medium">Recommendation</span>
                  <Badge variant="secondary" className="text-[10px] ml-auto">
                    {(recommendation.confidence * 100).toFixed(0)}% confidence
                  </Badge>
                </div>
                <p className="text-sm text-muted-foreground">
                  Suggested winner:{" "}
                  <Badge variant="outline" className="font-mono text-[10px]">
                    {recommendation.suggested_winner === adjudicateTarget?.decision_a_id
                      ? adjudicateTarget?.agent_a
                      : adjudicateTarget?.agent_b}
                  </Badge>
                </p>
                <ul className="text-xs text-muted-foreground space-y-0.5 list-disc pl-4">
                  {recommendation.reasons.map((reason, i) => (
                    <li key={i}>{reason}</li>
                  ))}
                </ul>
                <Button
                  variant="outline"
                  size="sm"
                  className="h-6 text-[10px] mt-1"
                  onClick={() => {
                    setAdjudicateWinner(recommendation.suggested_winner);
                    setAdjudicateStatus("resolved");
                  }}
                >
                  <Check className="h-3 w-3 mr-1" />
                  Accept recommendation
                </Button>
              </div>
            )}

            {/* Reasoning context */}
            {adjudicateTarget &&
              (adjudicateTarget.reasoning_a || adjudicateTarget.reasoning_b) && (
                <div className="rounded-md border p-3 space-y-2">
                  <span className="text-xs font-medium text-muted-foreground">Reasoning context</span>
                  {adjudicateTarget.reasoning_a && (
                    <div>
                      <Badge variant="outline" className="font-mono text-[10px] mb-1">
                        {adjudicateTarget.agent_a}
                      </Badge>
                      <p className="text-xs text-muted-foreground italic leading-snug border-l-2 border-muted pl-2">
                        {truncate(adjudicateTarget.reasoning_a, 300)}
                      </p>
                    </div>
                  )}
                  {adjudicateTarget.reasoning_b && (
                    <div>
                      <Badge variant="outline" className="font-mono text-[10px] mb-1">
                        {adjudicateTarget.agent_b}
                      </Badge>
                      <p className="text-xs text-muted-foreground italic leading-snug border-l-2 border-muted pl-2">
                        {truncate(adjudicateTarget.reasoning_b, 300)}
                      </p>
                    </div>
                  )}
                </div>
              )}

            <div className="space-y-2">
              <label className="text-sm font-medium">Action</label>
              <div className="flex gap-2">
                <Button
                  variant={
                    adjudicateStatus === "resolved" ? "default" : "outline"
                  }
                  size="sm"
                  onClick={() => setAdjudicateStatus("resolved")}
                >
                  <CheckCircle2 className="h-3.5 w-3.5 mr-1.5" />
                  Resolve
                </Button>
                <Button
                  variant={
                    adjudicateStatus === "false_positive" ? "default" : "outline"
                  }
                  size="sm"
                  onClick={() => setAdjudicateStatus("false_positive")}
                >
                  <XCircle className="h-3.5 w-3.5 mr-1.5" />
                  False Positive
                </Button>
              </div>
            </div>
            {adjudicateStatus === "resolved" && adjudicateTarget && (
              <div className="space-y-2">
                <label className="text-sm font-medium">
                  Winner (optional)
                </label>
                <div className="grid grid-cols-2 gap-2">
                  {(
                    [
                      {
                        id: adjudicateTarget.decision_a_id,
                        agent: adjudicateTarget.agent_a,
                        outcome: adjudicateTarget.outcome_a,
                      },
                      {
                        id: adjudicateTarget.decision_b_id,
                        agent: adjudicateTarget.agent_b,
                        outcome: adjudicateTarget.outcome_b,
                      },
                    ] as const
                  ).map((side) => (
                    <button
                      key={side.id}
                      type="button"
                      onClick={() =>
                        setAdjudicateWinner(
                          adjudicateWinner === side.id ? null : side.id,
                        )
                      }
                      className={`text-left rounded-md border p-3 text-xs transition-colors ${
                        adjudicateWinner === side.id
                          ? "border-primary bg-primary/5"
                          : "hover:border-primary/50 hover:bg-muted/50"
                      }`}
                    >
                      <div className="flex items-center justify-between mb-1.5">
                        <Badge
                          variant="outline"
                          className="font-mono text-[10px]"
                        >
                          {side.agent}
                        </Badge>
                        {adjudicateWinner === side.id && (
                          <Check className="h-3 w-3 text-primary" />
                        )}
                      </div>
                      <p className="leading-snug text-muted-foreground">
                        {truncate(side.outcome, 80)}
                      </p>
                    </button>
                  ))}
                </div>
              </div>
            )}
            {adjudicateStatus === "false_positive" && (
              <div className="space-y-2">
                <label
                  htmlFor="adjudicate-fp-label"
                  className="text-sm font-medium"
                >
                  False positive reason
                </label>
                <select
                  id="adjudicate-fp-label"
                  value={falsePositiveLabel}
                  onChange={(e) =>
                    setFalsePositiveLabel(e.target.value as FalsePositiveLabel)
                  }
                  className="flex h-9 w-full rounded-md border border-input bg-background px-3 py-1 text-sm shadow-sm focus:outline-none focus:ring-2 focus:ring-ring"
                >
                  {FALSE_POSITIVE_LABEL_OPTIONS.map((opt) => (
                    <option key={opt.value} value={opt.value}>
                      {opt.label}
                    </option>
                  ))}
                </select>
              </div>
            )}
            <div className="space-y-2">
              <label className="text-sm font-medium">Note (optional)</label>
              <textarea
                className="w-full rounded-md border bg-background px-3 py-2 text-sm min-h-[80px] resize-none focus:outline-none focus:ring-2 focus:ring-ring"
                placeholder="Describe why this conflict was adjudicated this way..."
                value={adjudicateNote}
                onChange={(e) => setAdjudicateNote(e.target.value)}
              />
            </div>
            {adjudicateError && (
              <p className="text-sm text-destructive">{adjudicateError}</p>
            )}
          </div>
          <DialogFooter>
            <Button
              variant="outline"
              onClick={() => setAdjudicateTarget(null)}
            >
              Cancel
            </Button>
            <Button
              onClick={handleAdjudicate}
              disabled={adjudicateMutation.isPending}
            >
              <Check className="h-4 w-4 mr-1.5" />
              {adjudicateMutation.isPending ? "Saving\u2026" : "Save"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Reconcile (ADR-016 Synthesis) dialog */}
      <ReconcileConflictDialog
        conflict={reconcileTarget}
        open={reconcileTarget !== null}
        onOpenChange={(open) => !open && setReconcileTarget(null)}
      />
    </div>
  );
}

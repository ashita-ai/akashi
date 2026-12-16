import { Link, useLocation } from "react-router";
import { AlertTriangle, ArrowRight, Check } from "lucide-react";
import { ActionError } from "@/components/ActionError";
import { Badge, decisionTypeBadgeVariant } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader } from "@/components/ui/card";
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogTrigger,
} from "@/components/ui/dialog";
import { ApiError } from "@/lib/api";
import { formatDate, truncate } from "@/lib/utils";
import type { SupersedesSuggestion } from "@/types/api";

export function replacementId(suggestion: SupersedesSuggestion) {
  return suggestion.superseding_id || suggestion.decision_id || "";
}

export function suggestionAnchor(suggestion: SupersedesSuggestion) {
  return `suggestion-${replacementId(suggestion)}-${suggestion.superseded_id}`;
}

export function SupersedesSuggestionCard({
  suggestion,
  isBusy,
  failure,
  onConfirm,
  onDismiss,
}: {
  suggestion: SupersedesSuggestion;
  isBusy: boolean;
  failure?: Error | null;
  onConfirm: (decisionId: string, supersededId: string) => void;
  onDismiss: (decisionId: string, supersededId: string) => void;
}) {
  const decisionId = replacementId(suggestion);
  const source = suggestion.suggested_by || suggestion.source || "detector";
  const { state, search } = useLocation();
  const disabled = isBusy || !decisionId || !suggestion.superseded_id || decisionId === suggestion.superseded_id;
  const backdated = source === "detector:llm_supersession_backdated";
  const clockOnly = source === "detector:same_agent_same_ticket";
  const sides = [
    {
      label: "Proposed replacement",
      id: decisionId,
      outcome: suggestion.superseding_outcome,
      agent: suggestion.superseding_agent_id || suggestion.agent_id,
      type: suggestion.superseding_decision_type || suggestion.decision_type,
      run: suggestion.superseding_run_id,
    },
    {
      label: "Decision to retire",
      id: suggestion.superseded_id,
      outcome: suggestion.superseded_outcome,
      agent: suggestion.superseded_agent_id,
      type: suggestion.superseded_decision_type,
      run: suggestion.superseded_run_id,
    },
  ];

  function comparison(full: boolean) {
    return (
      <div className={full ? "space-y-3" : "grid rounded-md border sm:grid-cols-[1fr_auto_1fr]"}>
        {sides.map((side, index) => (
          <div key={side.label} className="contents">
            {index === 1 && !full && (
              <div className="flex flex-col items-center justify-center gap-1 bg-muted/30 p-2 text-muted-foreground">
                <ArrowRight className="size-4 rotate-90 sm:rotate-0" />
                <span className="text-xs">would replace</span>
              </div>
            )}
            <section aria-label={side.label} className={full ? "space-y-1.5 rounded-md border p-3" : "min-w-0 space-y-1.5 p-3"}>
              <h3 className="text-sm font-medium">{side.label}</h3>
              <div className="flex flex-wrap items-center gap-2 text-xs">
                {side.agent && <span className="font-mono">{side.agent}</span>}
                {side.type && <Badge variant={decisionTypeBadgeVariant(side.type)}>{side.type}</Badge>}
                <span className="font-mono text-muted-foreground">
                  {full || !side.outcome ? side.id : side.id?.slice(0, 8)}
                </span>
              </div>
              {side.outcome && (
                <p className="whitespace-pre-wrap text-sm leading-relaxed">
                  {full ? side.outcome : truncate(side.outcome, 160)}
                </p>
              )}
              {side.run && !full && (
                <Link
                  to={`/decisions/${encodeURIComponent(side.run)}`}
                  state={{
                    decision: side.id, queue: search, suggestion: `#${suggestionAnchor(suggestion)}`,
                    changes: state?.changes, changeLink: state?.changeLink,
                  }}
                  className="inline-block text-xs text-primary hover:underline"
                >
                  View decision
                </Link>
              )}
            </section>
          </div>
        ))}
      </div>
    );
  }

  const warning = backdated
    ? "The proposed replacement has an earlier start date. Check which decision should remain active."
    : clockOnly
      ? "The suggested direction comes from the dates alone. Check that the replacement covers the entire decision."
      : null;

  return (
    <Card id={suggestionAnchor(suggestion)} tabIndex={-1}
      className="scroll-mt-4 [overflow-wrap:anywhere] focus:ring-2 focus:ring-primary/60">
      <CardHeader className="space-y-2 pb-3">
        <div className="flex flex-wrap items-center gap-2">
          <Badge variant="outline" title={source}>
            {source === "detector:cited_replacement" ? "Cited decision" : clockOnly ? "Same agent and ticket" : backdated || source === "detector:llm_supersession" ? "Validator" : source}
          </Badge>
          {suggestion.confidence != null && (
            <Badge variant="secondary">{(suggestion.confidence * 100).toFixed(0)}% topic similarity</Badge>
          )}
          {suggestion.recorded_at && (
            <span className="text-xs text-muted-foreground">Suggested {formatDate(suggestion.recorded_at)}</span>
          )}
        </div>
        {suggestion.reason && <p className="text-sm leading-relaxed">{suggestion.reason}</p>}
        {warning && (
          <p className="flex items-start gap-2 text-xs leading-relaxed text-amber-800 dark:text-amber-300">
            <AlertTriangle className="mt-0.5 size-3.5 shrink-0" /> {warning}
          </p>
        )}
      </CardHeader>
      <CardContent className="space-y-3 pt-0">
        {comparison(false)}
        {failure && <ActionError message={failure instanceof ApiError ? failure.message : "Could not update this suggestion. Try again."} />}
        <div className="flex flex-wrap justify-end gap-2">
          <Button size="sm" variant="outline" disabled={disabled}
            onClick={() => onDismiss(decisionId, suggestion.superseded_id)}>
            Dismiss suggestion
          </Button>
          <Dialog>
            <DialogTrigger asChild>
              <Button size="sm" disabled={disabled}>Review replacement</Button>
            </DialogTrigger>
            <DialogContent heading="Review replacement" className="[overflow-wrap:anywhere]">
              <DialogDescription>
                Confirming retires decision {suggestion.superseded_id?.slice(0, 8)} and closes all its open conflicts without choosing a winner.
              </DialogDescription>
              {warning && <p className="text-sm font-medium">{warning}</p>}
              {comparison(true)}
              <DialogFooter>
                <DialogClose asChild><Button variant="outline">Cancel</Button></DialogClose>
                <DialogClose asChild>
                  <Button disabled={disabled} onClick={() => onConfirm(decisionId, suggestion.superseded_id)}>
                    <Check className="size-4" /> Confirm replacement
                  </Button>
                </DialogClose>
              </DialogFooter>
            </DialogContent>
          </Dialog>
        </div>
      </CardContent>
    </Card>
  );
}

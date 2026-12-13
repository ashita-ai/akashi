import { useEffect, useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { adjudicateConflict, ApiError } from "@/lib/api";
import type { DecisionConflict } from "@/types/api";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Textarea } from "@/components/ui/textarea";
import { Check, GitMerge, HelpCircle } from "lucide-react";

function truncate(text: string, maxLen: number): string {
  if (text.length <= maxLen) return text;
  return text.slice(0, maxLen).trimEnd() + "\u2026";
}

interface ReconcileConflictDialogProps {
  conflict: DecisionConflict | null;
  open: boolean;
  onOpenChange: (open: boolean) => void;
}

export function ReconcileConflictDialog({
  conflict,
  open,
  onOpenChange,
}: ReconcileConflictDialogProps) {
  const queryClient = useQueryClient();
  const [outcome, setOutcome] = useState("");
  const [reasoning, setReasoning] = useState("");
  const [winningDecisionId, setWinningDecisionId] = useState<string | null>(null);
  const [errorMsg, setErrorMsg] = useState<string | null>(null);

  useEffect(() => {
    if (open) {
      setOutcome("");
      setReasoning("");
      setWinningDecisionId(null);
      setErrorMsg(null);
    }
  }, [open, conflict?.id]);

  const reconcileMutation = useMutation({
    mutationFn: (params: {
      id: string;
      outcome: string;
      reasoning?: string;
      winning_decision_id?: string;
    }) =>
      adjudicateConflict(params.id, {
        outcome: params.outcome,
        ...(params.reasoning ? { reasoning: params.reasoning } : {}),
        ...(params.winning_decision_id
          ? { winning_decision_id: params.winning_decision_id }
          : {}),
      }),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["conflict-groups"] });
      queryClient.invalidateQueries({ queryKey: ["conflicts"] });
      queryClient.invalidateQueries({ queryKey: ["conflict-detail"] });
      queryClient.invalidateQueries({ queryKey: ["dashboard"] });
      queryClient.invalidateQueries({ queryKey: ["decisions"] });
      setOutcome("");
      setReasoning("");
      setWinningDecisionId(null);
      setErrorMsg(null);
      onOpenChange(false);
    },
    onError: (err) => {
      setErrorMsg(
        err instanceof ApiError ? err.message : "Failed to reconcile conflict",
      );
    },
  });

  function handleSubmit() {
    if (!conflict || !outcome.trim()) return;
    reconcileMutation.mutate({
      id: conflict.id,
      outcome: outcome.trim(),
      ...(reasoning.trim() ? { reasoning: reasoning.trim() } : {}),
      ...(winningDecisionId ? { winning_decision_id: winningDecisionId } : {}),
    });
  }

  return (
    <Dialog open={open && conflict !== null} onOpenChange={onOpenChange}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            <GitMerge className="h-4 w-4 text-primary" />
            Reconcile Conflict
          </DialogTitle>
          <DialogDescription>
            Record a synthesis decision that resolves the conflict between{" "}
            <strong>{conflict?.agent_a}</strong>
            {conflict?.agent_a !== conflict?.agent_b && (
              <>
                {" "}
                and <strong>{conflict?.agent_b}</strong>
              </>
            )}{" "}
            on <strong>{conflict?.decision_type}</strong>.
          </DialogDescription>
        </DialogHeader>

        {conflict && (
          <div className="space-y-4 py-2">
            {conflict.disputed_question && (
              <div className="rounded-md border bg-amber-500/5 border-amber-500/20 p-3 flex items-start gap-2">
                <HelpCircle className="h-4 w-4 text-amber-500 shrink-0 mt-0.5" />
                <p className="text-sm font-medium text-foreground leading-snug">
                  {conflict.disputed_question}
                </p>
              </div>
            )}

            <div className="space-y-1.5">
              <label
                htmlFor="reconcile-outcome"
                className="text-sm font-medium"
              >
                Synthesis outcome <span className="text-destructive">*</span>
              </label>
              <Textarea
                id="reconcile-outcome"
                value={outcome}
                onChange={(e) => setOutcome(e.target.value)}
                placeholder="State the binding decision that synthesizes or resolves both sides..."
                rows={3}
                className="text-sm"
              />
            </div>

            <div className="space-y-1.5">
              <label
                htmlFor="reconcile-reasoning"
                className="text-sm font-medium"
              >
                Reasoning (optional)
              </label>
              <Textarea
                id="reconcile-reasoning"
                value={reasoning}
                onChange={(e) => setReasoning(e.target.value)}
                placeholder="Explain why this synthesis resolves the contradiction..."
                rows={2}
                className="text-sm"
              />
            </div>

            <div className="space-y-2">
              <label className="text-sm font-medium">
                Winning decision (optional)
              </label>
              <div className="grid grid-cols-2 gap-2">
                {(
                  [
                    {
                      id: conflict.decision_a_id,
                      agent: conflict.agent_a,
                      outcome: conflict.outcome_a,
                    },
                    {
                      id: conflict.decision_b_id,
                      agent: conflict.agent_b,
                      outcome: conflict.outcome_b,
                    },
                  ] as const
                ).map((side) => (
                  <button
                    key={side.id}
                    type="button"
                    onClick={() =>
                      setWinningDecisionId(
                        winningDecisionId === side.id ? null : side.id,
                      )
                    }
                    className={`text-left rounded-md border p-3 text-xs transition-colors ${
                      winningDecisionId === side.id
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
                      {winningDecisionId === side.id && (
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

            {errorMsg && (
              <p role="alert" className="text-sm text-destructive">
                {errorMsg}
              </p>
            )}
          </div>
        )}

        <DialogFooter>
          <Button
            variant="outline"
            onClick={() => onOpenChange(false)}
            disabled={reconcileMutation.isPending}
          >
            Cancel
          </Button>
          <Button
            onClick={handleSubmit}
            disabled={!outcome.trim() || reconcileMutation.isPending}
          >
            <GitMerge className="h-4 w-4 mr-1.5" />
            {reconcileMutation.isPending ? "Reconciling\u2026" : "Reconcile"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

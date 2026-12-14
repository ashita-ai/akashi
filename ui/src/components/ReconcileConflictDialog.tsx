import { useReviewDialog } from "@/components/useReviewDialog";
import { ActionError } from "@/components/ActionError";
import { refreshAfterReview } from "@/lib/reviews";
import { useReview, ReviewImpact } from "@/components/ReviewImpact";
import { ConflictAgents, ConflictWinner, ReviewScopeToggle, type WinnerChoice } from "@/components/ConflictWinner";
import { useEffect, useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { adjudicateConflict, ApiError } from "@/lib/api";
import type { DecisionConflict } from "@/types/api";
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
import { GitMerge, HelpCircle } from "lucide-react";

interface ReconcileConflictDialogProps {
  conflict: DecisionConflict | null;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onSaved?: (batch?: string) => void;
}

export function ReconcileConflictDialog({
  conflict,
  open,
  onOpenChange,
  onSaved,
}: ReconcileConflictDialogProps) {
  const queryClient = useQueryClient();
  const [outcome, setOutcome] = useState("");
  const [reasoning, setReasoning] = useState("");
  const [winner, setWinner] = useState<WinnerChoice | null>(null);
  const [replaceBoth, setReplaceBoth] = useState(false);
  const [errorMsg, setErrorMsg] = useState<string | null>(null);

  useEffect(() => {
    if (open) {
      setOutcome("");
      setReasoning("");
      setWinner(null);
      setReplaceBoth(false);
      setErrorMsg(null);
    }
  }, [open, conflict?.id]);

  const review = useReview(open ? conflict?.id : undefined, winner, replaceBoth);
  const replacingBindings = replaceBoth && !review.scopeBlocked &&
    (conflict?.scoring_method === "binding_v1" || conflict?.scoring_method === "binding_extracted_v1");
  const reconcileMutation = useMutation({
    onMutate: () => setErrorMsg(null),
    mutationFn: ({ id, ...body }: { id: string } & Parameters<typeof adjudicateConflict>[1]) =>
      adjudicateConflict(id, body),
    onSuccess: (result) => {
      onSaved?.(result.resolution_batch_id);
      refreshAfterReview(queryClient, true);
      setOutcome("");
      setReasoning("");
      setWinner(null);
      setReplaceBoth(false);
      setErrorMsg(null);
      onOpenChange(false);
    },
    onError: (err) => {
      if (review.handleConflict(err)) return setErrorMsg(null);
      setErrorMsg(
        err instanceof ApiError ? err.message : "Failed to reconcile conflict",
      );
    },
  });

  const dialog = useReviewDialog({
    dirty: Boolean(outcome.trim() || reasoning.trim()),
    pending: reconcileMutation.isPending,
    onDismiss: () => onOpenChange(false),
  });

  function handleSubmit() {
    if (!conflict || !outcome.trim() || !review.ready) return;
    reconcileMutation.mutate({
      id: conflict.id,
      review: review.input(),
      outcome: outcome.trim(),
      ...(reasoning.trim() ? { reasoning: reasoning.trim() } : {}),
      ...(replaceBoth
        ? { supersedes: [conflict.decision_a_id, conflict.decision_b_id] }
        : winner),
    });
  }

  return (
    <Dialog open={open && conflict !== null} onOpenChange={dialog.onOpenChange}>
      <DialogContent {...dialog.focusProps} className="[overflow-wrap:anywhere]">
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            <GitMerge className="h-4 w-4 text-primary" />
            Reconcile Conflict
          </DialogTitle>
          <DialogDescription>
            Record a synthesis decision that resolves the conflict between{" "}
            {conflict && <ConflictAgents conflict={conflict} />}{" "}
            on <strong>{conflict?.decision_type}</strong>.
          </DialogDescription>
        </DialogHeader>

        {conflict && (
          <fieldset disabled={reconcileMutation.isPending} className="min-w-0 space-y-4 py-2">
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

            <ReviewScopeToggle
              replace
              checked={replaceBoth}
              blocked={replaceBoth && review.scopeBlocked}
              onChange={checked => {
                setReplaceBoth(checked);
                setWinner(null);
              }}
            />
            {replacingBindings && (
              <p role="status" className="rounded-md border border-amber-500/50 bg-amber-500/10 p-3 text-sm">
                The synthesis won’t copy the original bindings. For future checks, use{" "}
                <code>akashi_trace</code> in the same project with explicit <code>bindings</code> for the new settings.
                Uncheck “Replace both decisions” to keep both originals active.
              </p>
            )}
            {!replaceBoth && (
              <ConflictWinner
                conflict={conflict}
                scopeBlocked={review.scopeBlocked}
                value={winner}
                onChange={setWinner}
              />
            )}

            <ReviewImpact review={review} />
            {errorMsg && <ActionError key={reconcileMutation.submittedAt} message={errorMsg} />}
          </fieldset>
        )}

        <DialogFooter>
          <Button
            variant="outline"
            onClick={dialog.dismiss}
            disabled={reconcileMutation.isPending}
          >
            Cancel
          </Button>
          <Button
            onClick={handleSubmit}
            disabled={!outcome.trim() || reconcileMutation.isPending || !review.ready}
          >
            <GitMerge className="h-4 w-4 mr-1.5" />
            {reconcileMutation.isPending ? "Reconciling\u2026" : "Reconcile"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

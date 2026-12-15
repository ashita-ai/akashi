import { useEffect, useId, useRef } from "react";
import { displaySides } from "@/lib/reviews";
import { Check, Lightbulb } from "lucide-react";
import type { DecisionConflict, Recommendation } from "@/types/api";

export type WinnerChoice = {
  winning_decision_id: string;
  cascade: boolean;
};

interface ConflictWinnerProps {
  conflict: DecisionConflict;
  recommendation?: Recommendation | null;
  value: WinnerChoice | null;
  scopeBlocked: boolean;
  onChange: (choice: WinnerChoice | null) => void;
}

export function ConflictAgents({ conflict }: { conflict: DecisionConflict }) {
  const [first, second] = displaySides(conflict);
  return (
    <>
      <strong>{conflict[`agent_${first}`]}</strong>
      {conflict.agent_a !== conflict.agent_b && <> and <strong>{conflict[`agent_${second}`]}</strong></>}
    </>
  );
}

export function ReviewScopeToggle({ replace = false, checked, blocked, onChange }: {
  replace?: boolean;
  checked: boolean;
  blocked: boolean;
  onChange: (checked: boolean) => void;
}) {
  const input = useRef<HTMLInputElement>(null);
  const errorId = useId();
  useEffect(() => {
    // Return to the actionable option after a rejected save, without
    // interrupting a reviewer typing while a preview was loading.
    if (blocked && !(document.activeElement instanceof HTMLTextAreaElement)) {
      input.current?.focus();
    }
  }, [blocked]);

  return (
    <div className="space-y-2">
      <label className="flex items-start gap-2 rounded-md border p-3 text-sm">
        <input
          ref={input}
          type="checkbox"
          className="mt-1"
          checked={checked}
          onChange={event => onChange(event.target.checked)}
          aria-invalid={blocked || undefined}
          aria-describedby={blocked ? errorId : undefined}
        />
        <span>
          {replace ? "Replace both decisions with this synthesis" : "Also resolve similar conflicts in this group"}
          {!blocked && (
            <span className="mt-1 block text-xs text-muted-foreground">
              {replace
                ? "Both originals will be retired. Other open conflicts involving either decision will also close."
                : "Akashi will choose winners automatically by comparing outcomes in the same project."}
            </span>
          )}
        </span>
      </label>
      {blocked && (
        <div role="alert" id={errorId} className="space-y-1 rounded-md border border-amber-500/50 bg-amber-500/10 p-3 text-sm">
          <p>Related changes require active decisions in one project{replace ? "." : " with matching owners."}</p>
          <p className="font-medium">{replace
            ? "Clear this option to reconcile this pair and keep both originals."
            : "Clear this option to keep your winner and resolve only this pair."}</p>
        </div>
      )}
    </div>
  );
}

export function ConflictWinner({
  conflict,
  recommendation,
  scopeBlocked,
  value,
  onChange,
}: ConflictWinnerProps) {
  const sides = displaySides(conflict).map(side => ({
    label: side.toUpperCase(),
    id: conflict[`decision_${side}_id`],
    agent: conflict[`agent_${side}`],
    outcome: conflict[`outcome_${side}`],
  }));
  const suggested = sides.find((side) => side.id === recommendation?.suggested_winner);

  return (
    <fieldset className="min-w-0 space-y-2">
      <legend className="text-sm font-medium">Winning decision (optional)</legend>
      {suggested && recommendation && (
        <div className="rounded-md border bg-primary/5 p-3 text-xs space-y-1">
          <p className="flex items-center gap-1.5 font-medium">
            <Lightbulb className="h-4 w-4 shrink-0 text-primary" />
            Akashi suggests side {suggested.label}
          </p>
          {recommendation.reasons.length > 0 && (
            <ul className="ml-5 list-disc space-y-1 text-muted-foreground">
              {recommendation.reasons.map((reason) => <li key={reason}>{reason}</li>)}
            </ul>
          )}
        </div>
      )}
      <div className="grid gap-2 sm:grid-cols-2">
        {sides.map(({ label, id, agent, outcome }) => {
          const selected = value?.winning_decision_id === id;
          return (
            <button
              type="button"
              key={id}
              aria-pressed={selected}
              onClick={() => onChange(selected ? null : { winning_decision_id: id, cascade: false })}
              className="min-w-0 rounded-md border p-3 text-left text-xs hover:border-primary/50 aria-pressed:border-primary aria-pressed:bg-primary/5"
            >
              <span className="flex items-center gap-2 font-medium">
                Side {label}
                <span className="font-mono text-muted-foreground [overflow-wrap:anywhere]">{agent}</span>
                {selected && <Check className="ml-auto h-4 w-4 shrink-0 text-primary" />}
              </span>
              <span className="mt-1.5 block whitespace-pre-wrap [overflow-wrap:anywhere]">{outcome}</span>
            </button>
          );
        })}
      </div>
      {!value && (
        <p className="text-xs text-muted-foreground">Without a winner, only this conflict will close.</p>
      )}
      {value && (
        <ReviewScopeToggle
          checked={value.cascade}
          blocked={scopeBlocked}
          onChange={cascade => onChange({ ...value, cascade })}
        />
      )}
    </fieldset>
  );
}

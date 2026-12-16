import { useEffect } from "react";

export const TRIAGE_SHORTCUTS: ReadonlyArray<{ key: string; description: string }> = [
  { key: "j / k", description: "Select next / previous conflict group" },
  { key: "e", description: "Expand or collapse evidence on selected group" },
  { key: "a / b", description: "Adjudicate selected conflict choosing Side A or Side B" },
  { key: "f", description: "Mark selected conflict as a false positive" },
  { key: "r", description: "Reconcile selected conflict with a synthesis decision" },
  { key: "u", description: "Open Your reviews to inspect or undo recent changes" },
  { key: "?", description: "Toggle this keyboard shortcuts help dialog" },
];

function isEditableTarget(target: EventTarget | null): boolean {
  if (!(target instanceof HTMLElement)) return false;
  if (target.isContentEditable) return true;
  const tag = target.tagName;
  return tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT";
}

export interface ConflictTriageShortcutOptions {
  enabled: boolean;
  dialogOpen: boolean;
  helpOpen: boolean;
  count: number;
  selectedIndex: number;
  onSelect: (index: number) => void;
  onToggleExpand: () => void;
  onPickSide: (side: 0 | 1) => void;
  onFalsePositive: () => void;
  onReconcile: () => void;
  onUndoReview: () => void;
  onToggleHelp: () => void;
}

export function useConflictTriageShortcuts({
  enabled,
  dialogOpen,
  helpOpen,
  count,
  selectedIndex,
  onSelect,
  onToggleExpand,
  onPickSide,
  onFalsePositive,
  onReconcile,
  onUndoReview,
  onToggleHelp,
}: ConflictTriageShortcutOptions) {
  useEffect(() => {
    if (!enabled) return;
    function onKeyDown(event: KeyboardEvent) {
      if (event.metaKey || event.ctrlKey || event.altKey) return;
      if (isEditableTarget(event.target)) return;

      if (event.key === "?") {
        if (dialogOpen && !helpOpen) return;
        event.preventDefault();
        onToggleHelp();
        return;
      }

      if (dialogOpen) return;

      if (event.key === "u") {
        event.preventDefault();
        onUndoReview();
        return;
      }

      if (count <= 0) return;

      switch (event.key) {
        case "j": {
          event.preventDefault();
          const next = selectedIndex < 0 ? 0 : Math.min(count - 1, selectedIndex + 1);
          onSelect(next);
          break;
        }
        case "k": {
          event.preventDefault();
          const prev = selectedIndex < 0 ? 0 : Math.max(0, selectedIndex - 1);
          onSelect(prev);
          break;
        }
        case "e":
          event.preventDefault();
          onToggleExpand();
          break;
        case "a":
          event.preventDefault();
          onPickSide(0);
          break;
        case "b":
          event.preventDefault();
          onPickSide(1);
          break;
        case "f":
          event.preventDefault();
          onFalsePositive();
          break;
        case "r":
          event.preventDefault();
          onReconcile();
          break;
      }
    }

    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [
    enabled,
    dialogOpen,
    helpOpen,
    count,
    selectedIndex,
    onSelect,
    onToggleExpand,
    onPickSide,
    onFalsePositive,
    onReconcile,
    onUndoReview,
    onToggleHelp,
  ]);
}

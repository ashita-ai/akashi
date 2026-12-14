import { useRef } from "react";

interface ReviewDialogOptions {
  dirty: boolean;
  pending: boolean;
  onDismiss: () => void;
}

// Successful saves close directly. Every user dismissal (including a backdrop
// tap or Escape) must leave unsaved text intact unless explicitly discarded.
export function useReviewDialog({ dirty, pending, onDismiss }: ReviewDialogOptions) {
  const opener = useRef<HTMLElement | null>(null);

  function dismiss() {
    if (pending) return;
    if (dirty && !window.confirm("Discard your unsaved review? Choose Cancel to keep editing.")) return;
    onDismiss();
  }

  return {
    dismiss,
    onOpenChange(open: boolean) {
      if (!open) dismiss();
    },
    // These controlled dialogs can be opened by many different pair buttons,
    // so Radix has no single DialogTrigger to return keyboard focus to.
    focusProps: {
      onOpenAutoFocus() {
        opener.current = document.activeElement instanceof HTMLElement ? document.activeElement : null;
      },
      onCloseAutoFocus(event: Event) {
        if (opener.current?.isConnected) {
          event.preventDefault();
          opener.current.focus();
        }
      },
    },
  };
}

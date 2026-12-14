import { useEffect, useRef } from "react";

// The initiating control may be sticky, with the error outside the visible
// part of the dialog. Focus only after an explicit action fails.
export function ActionError({ message }: { message: string }) {
  const notice = useRef<HTMLParagraphElement>(null);
  useEffect(() => {
    notice.current?.focus();
  }, [message]);
  return (
    <p ref={notice} role="alert" tabIndex={-1}
      className="scroll-my-24 rounded-md border border-destructive/40 bg-destructive/5 p-3 text-sm text-destructive [overflow-wrap:anywhere]">
      {message}
    </p>
  );
}

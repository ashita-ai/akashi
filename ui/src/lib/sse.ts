import { useEffect, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";

export type SSEStatus = "connecting" | "connected" | "disconnected";

const INITIAL_RETRY_MS = 1000;
const MAX_RETRY_MS = 30000;

/**
 * Custom SSE client using fetch + ReadableStream.
 * EventSource doesn't support custom Authorization headers,
 * so we use the streaming fetch API instead.
 */
export function useSSE(token: string | null, onAuthError?: () => void) {
  const [status, setStatus] = useState<SSEStatus>("disconnected");
  const queryClient = useQueryClient();
  const abortRef = useRef<AbortController | null>(null);
  const reconnectTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const retryMs = useRef(INITIAL_RETRY_MS);
  const onAuthErrorRef = useRef(onAuthError);
  onAuthErrorRef.current = onAuthError;

  useEffect(() => {
    let cancelled = false;
    // Scope cursors to this authenticated subscription. A server restart
    // reconnects with the same identity, a new token starts at the live edge.
    let lastEventId = "";
    const seen = new Set<string>();

    const clearReconnectTimer = () => {
      if (reconnectTimerRef.current !== null) {
        clearTimeout(reconnectTimerRef.current);
        reconnectTimerRef.current = null;
      }
    };

    const disconnect = () => {
      cancelled = true;
      clearReconnectTimer();
      abortRef.current?.abort();
      abortRef.current = null;
    };

    if (!token) {
      disconnect();
      setStatus("disconnected");
      return;
    }

    const connect = async () => {
      if (cancelled) return;

      clearReconnectTimer();
      abortRef.current?.abort();
      const controller = new AbortController();
      abortRef.current = controller;

      setStatus("connecting");

      try {
        const res = await fetch("/v1/subscribe", {
          headers: {
            Authorization: `Bearer ${token}`,
            ...(lastEventId && { "Last-Event-ID": lastEventId }),
          },
          signal: controller.signal,
        });

        if (res.status === 401) {
          if (!cancelled) {
            setStatus("disconnected");
            onAuthErrorRef.current?.();
          }
          controller.abort();
          return;
        }

        if (!res.ok || !res.body) {
          throw new Error(`SSE connect failed: ${res.status}`);
        }

        if (cancelled || controller.signal.aborted) return;

        setStatus("connected");
        retryMs.current = INITIAL_RETRY_MS;

        const reader = res.body.getReader();
        const decoder = new TextDecoder();
        let buffer = "";
        let channel = "";
        let eventId = "";
        const dataLines: string[] = [];

        while (true) {
          const { done, value } = await reader.read();
          if (done || cancelled || controller.signal.aborted) break;

          buffer += decoder.decode(value, { stream: true });
          const lines = buffer.split(/\r?\n/);
          buffer = lines.pop() ?? "";

          for (const line of lines) {
            // The broker encodes the channel in event: and may split one
            // JSON payload over several data: lines and network chunks.
            if (line === "") {
              if (!eventId || !seen.has(eventId) || channel === "akashi_resync") {
                if (dataLines.length > 0) {
                  handleSSEEvent(dataLines.join("\n"), queryClient, channel);
                }
                if (eventId) {
                  lastEventId = eventId;
                  seen.add(eventId);
                  if (seen.size > 512) seen.delete(seen.values().next().value!);
                }
              }
              eventId = "";
              channel = "";
              dataLines.length = 0;
            } else if (line.startsWith("id:")) {
              eventId = line.slice(3).trim();
            } else if (line.startsWith("event:")) {
              channel = line.slice(6).trim();
            } else if (line.startsWith("data:")) {
              dataLines.push(line.slice(5).replace(/^ /, ""));
            }
          }
        }
      } catch (err) {
        if (cancelled || controller.signal.aborted) return;
        console.warn("SSE connection lost:", err);
      } finally {
        if (!cancelled && !controller.signal.aborted) {
          setStatus("disconnected");
          // Reconnect with exponential backoff + jitter to avoid thundering herd.
          const delay = retryMs.current * (0.5 + Math.random());
          retryMs.current = Math.min(retryMs.current * 2, MAX_RETRY_MS);
          reconnectTimerRef.current = setTimeout(() => {
            reconnectTimerRef.current = null;
            void connect();
          }, delay);
        }
      }
    };

    retryMs.current = INITIAL_RETRY_MS;
    void connect();

    return disconnect;
  }, [token, queryClient]);

  return status;
}

export function handleSSEEvent(
  data: string,
  queryClient: ReturnType<typeof useQueryClient>,
  channel = "",
) {
  try {
    const event = JSON.parse(data) as { event?: string; conflict_id?: string; id?: string };
    switch (channel || event.event) {
      case "akashi_resync":
        queryClient.invalidateQueries();
        break;
      case "akashi_decisions":
      case "decision_made":
      case "decision_revised":
        queryClient.invalidateQueries({ queryKey: ["decisions"] });
        queryClient.invalidateQueries({ queryKey: ["decision-facets"] });
        queryClient.invalidateQueries({ queryKey: ["changes"] });
        queryClient.invalidateQueries({ queryKey: ["supersedes-suggestions"] });
        queryClient.invalidateQueries({ queryKey: ["dashboard"] });
        queryClient.invalidateQueries({ queryKey: ["analytics"] });
        break;
      case "akashi_conflicts":
      case "conflict_reopened":
      case "conflict_detected": {
        const conflictId = event.conflict_id ?? event.id;
        if (conflictId) {
          queryClient.invalidateQueries({ queryKey: ["conflict-detail", conflictId] });
        }
        queryClient.invalidateQueries({ queryKey: ["dashboard"] });
        queryClient.invalidateQueries({ queryKey: ["analytics"] });
        queryClient.invalidateQueries({ queryKey: ["changes"] });
        queryClient.invalidateQueries({ queryKey: ["supersedes-suggestions"] });
        queryClient.invalidateQueries({ queryKey: ["resolution-batches"] });
        queryClient.invalidateQueries({ queryKey: ["conflict-groups"] });
        queryClient.invalidateQueries({ queryKey: ["conflicts"] });
        break;
      }
      default:
        queryClient.invalidateQueries({ queryKey: ["dashboard"] });
    }
  } catch {
    // Ignore malformed events.
  }
}

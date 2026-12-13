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
          headers: { Authorization: `Bearer ${token}` },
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

        while (true) {
          const { done, value } = await reader.read();
          if (done || cancelled || controller.signal.aborted) break;

          buffer += decoder.decode(value, { stream: true });
          const lines = buffer.split("\n");
          buffer = lines.pop() ?? "";

          for (const line of lines) {
            if (line.startsWith("data:")) {
              const data = line.slice(5).trim();
              if (data) {
                handleSSEEvent(data, queryClient);
              }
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
) {
  try {
    const event = JSON.parse(data) as { event: string };
    // Invalidate only the queries that are most likely to be affected.
    // Use exact:true where possible to avoid nuking paginated/filtered caches.
    switch (event.event) {
      case "decision_made":
      case "decision_revised":
        queryClient.invalidateQueries({ queryKey: ["dashboard"] });
        queryClient.invalidateQueries({ queryKey: ["analytics"] });
        break;
      case "conflict_detected":
        queryClient.invalidateQueries({ queryKey: ["dashboard"] });
        queryClient.invalidateQueries({ queryKey: ["analytics"] });
        queryClient.invalidateQueries({ queryKey: ["conflict-groups"] });
        queryClient.invalidateQueries({ queryKey: ["conflicts"] });
        break;
      default:
        queryClient.invalidateQueries({ queryKey: ["dashboard"] });
    }
  } catch {
    // Ignore malformed events.
  }
}

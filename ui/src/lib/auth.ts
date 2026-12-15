import {
  createContext,
  useContext,
  useState,
  useCallback,
  useEffect,
  type ReactNode,
} from "react";
import { createElement } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { login as apiLogin } from "@/lib/api";

const STORAGE_KEY_TOKEN = "akashi_token";
const STORAGE_KEY_AGENT = "akashi_agent_id";
const STORAGE_KEY_EXPIRES = "akashi_expires_at";

interface AuthState {
  token: string | null;
  agentId: string | null;
  expiresAt: Date | null;
}

interface AuthContextValue {
  isAuthenticated: boolean;
  agentId: string | null;
  token: string | null;
  login: (agentId: string, apiKey: string) => Promise<void>;
  logout: () => void;
}

const AuthContext = createContext<AuthContextValue | null>(null);

export function useAuth(): AuthContextValue {
  const ctx = useContext(AuthContext);
  if (!ctx) {
    throw new Error("useAuth must be used within AuthProvider");
  }
  return ctx;
}

// Normalize RFC3339Nano (9 fractional digits) to millisecond precision.
// Go's time.Time JSON marshals with nanosecond precision; JS Date only supports milliseconds.
function parseExpiresAt(raw: unknown): Date | null {
  if (typeof raw !== "string") return null;
  const normalized = raw.replace(/(\.\d{3})\d*/, "$1");
  const d = new Date(normalized);
  return Number.isFinite(d.getTime()) ? d : null;
}

function loadPersistedAuth(): AuthState {
  try {
    const token = localStorage.getItem(STORAGE_KEY_TOKEN);
    const agentId = localStorage.getItem(STORAGE_KEY_AGENT);
    const expiresRaw = localStorage.getItem(STORAGE_KEY_EXPIRES);
    if (!token || !agentId || !expiresRaw) {
      return { token: null, agentId: null, expiresAt: null };
    }
    const expiresAt = parseExpiresAt(expiresRaw);
    if (!expiresAt || expiresAt.getTime() <= Date.now()) {
      clearPersistedAuth();
      return { token: null, agentId: null, expiresAt: null };
    }
    return { token, agentId, expiresAt };
  } catch {
    return { token: null, agentId: null, expiresAt: null };
  }
}

function persistAuth(token: string, agentId: string, expiresAt: Date): void {
  try {
    localStorage.setItem(STORAGE_KEY_AGENT, agentId);
    localStorage.setItem(STORAGE_KEY_EXPIRES, expiresAt.toISOString());
    // Other tabs listen for this key, so write it last.
    localStorage.setItem(STORAGE_KEY_TOKEN, token);
  } catch {
    // The HTTP client reads storage directly. Never enter the dashboard with
    // an unavailable token or a partially written session.
    clearPersistedAuth();
    throw new Error("Could not save your session. Enable site storage and sign in again.");
  }
}

function clearPersistedAuth(): void {
  try {
    localStorage.removeItem(STORAGE_KEY_TOKEN);
    localStorage.removeItem(STORAGE_KEY_AGENT);
    localStorage.removeItem(STORAGE_KEY_EXPIRES);
  } catch {
    // Ignore.
  }
}

export function AuthProvider({ children }: { children: ReactNode }) {
  const [state, setState] = useState<AuthState>(loadPersistedAuth);

  // Query keys are scoped to the current session. Discard cached responses
  // at each identity change, even when a new token has the same agent ID.
  const queryClient = useQueryClient();
  // API requests read localStorage directly. Keep open tabs and their SSE
  // connections on the same identity. Remount any active query observers
  // and drafts when a different tab switches accounts.
  const [sessionVersion, setSessionVersion] = useState(0);
  useEffect(() => {
    function syncAuth(event: StorageEvent) {
      if (event.key !== STORAGE_KEY_TOKEN && event.key !== null) return;
      const next = loadPersistedAuth();
      if (next.token === state.token) return;
      queryClient.clear();
      setSessionVersion((version) => version + 1);
      setState(next);
    }
    window.addEventListener("storage", syncAuth);
    return () => window.removeEventListener("storage", syncAuth);
  }, [queryClient, state.token]);

  const logout = useCallback(() => {
    clearPersistedAuth();
    queryClient.clear();
    setState({ token: null, agentId: null, expiresAt: null });
  }, [queryClient]);

  useEffect(() => {
    const expiry = state.expiresAt?.getTime();
    if (expiry === undefined) return;
    // A browser timeout holds at most 2^31 - 1 ms. Recheck the wall clock
    // after each interval for long sessions and laptops waking from sleep.
    let timer: ReturnType<typeof setTimeout>;
    function checkExpiry(deadline: number) {
      const remaining = deadline - Date.now();
      if (remaining <= 0) {
        logout();
        return;
      }
      timer = setTimeout(() => checkExpiry(deadline), Math.min(remaining, 2_147_483_647));
    }
    checkExpiry(expiry);
    return () => clearTimeout(timer);
  }, [state.expiresAt, logout]);

  const login = useCallback(async (agentId: string, apiKey: string) => {
    const result = await apiLogin(agentId, apiKey);
    const expiresAt = parseExpiresAt(result.expires_at);
    if (!result.token?.trim() || !expiresAt || expiresAt.getTime() <= Date.now()) {
      throw new Error("The server returned an invalid or expired session. Sign in again.");
    }
    queryClient.clear();
    persistAuth(result.token, agentId, expiresAt);
    setState({ token: result.token, agentId, expiresAt });
  }, [queryClient]);

  const value: AuthContextValue = {
    isAuthenticated: state.token !== null,
    agentId: state.agentId,
    token: state.token,
    login,
    logout,
  };

  return createElement(AuthContext.Provider, { key: sessionVersion, value }, children);
}

import type {
  APIResponse,
  APIError,
  AuthTokenRequest,
  AuthTokenResponse,
  Agent,
  AgentEvent,
  AgentsList,
  AgentStats,
  ConflictAnalytics,
  ConflictDetail,
  CreateAgentRequest,
  CreateGrantRequest,
  Decision,
  DecisionConflict,
  DecisionFacets,
  DecisionLineage,
  ConflictGroup,
  FalsePositiveLabel,
  Grant,
  GrantsList,
  PaginatedDecisions,
  QueryRequest,
  ConflictsList,
  ConflictGroupsList,
  SearchResponse,
  SearchResult,
  SessionView,
  SupersedesSuggestion,
  TraceHealth,
  AgentRun,
  DecisionEnrichments,
} from "@/types/api";

class ApiError extends Error {
  code: string;
  status: number;

  constructor(status: number, code: string, message: string) {
    super(message);
    this.name = "ApiError";
    this.code = code;
    this.status = status;
  }
}

// Read the token directly from localStorage on every request. This avoids
// the React effect timing race where a module-level callback would be null
// during the first render cycle after login or page load.
function getStoredToken(): string | null {
  try {
    return localStorage.getItem("akashi_token");
  } catch {
    return null;
  }
}

function buildRequestHeaders(
  extra?: Record<string, string>,
): Record<string, string> {
  const headers: Record<string, string> = {
    "Content-Type": "application/json",
    ...(extra ?? {}),
  };
  const token = getStoredToken();
  if (token) {
    headers["Authorization"] = `Bearer ${token}`;
  }
  return headers;
}

async function throwOnError(res: Response): Promise<void> {
  if (res.ok) return;
  let apiError: APIError | null = null;
  try {
    apiError = (await res.json()) as APIError;
  } catch {
    // Response wasn't JSON
  }
  throw new ApiError(
    res.status,
    apiError?.error?.code ?? "UNKNOWN",
    apiError?.error?.message ?? `Request failed with status ${res.status}`,
  );
}

async function request<T>(
  path: string,
  options: RequestInit = {},
): Promise<T> {
  const res = await fetch(path, {
    ...options,
    headers: buildRequestHeaders(options.headers as Record<string, string>),
  });
  await throwOnError(res);
  if (res.status === 204) {
    return undefined as T;
  }
  const json = (await res.json()) as APIResponse<T>;
  return json.data;
}

// All list endpoints return { data: T[], total, has_more, limit, offset }.
// This helper fetches without unwrapping so callers can reshape to their
// named-collection types (decisions, conflicts, grants, results, etc.).
interface ListEnvelope<T> {
  scoring_warning?: string;
  data: T[];
  total: number;
  has_more: boolean;
  limit: number;
  offset: number;
}

async function requestListEnvelope<T>(
  path: string,
  options: RequestInit = {},
): Promise<ListEnvelope<T>> {
  const res = await fetch(path, {
    ...options,
    headers: buildRequestHeaders(options.headers as Record<string, string>),
  });
  await throwOnError(res);
  return res.json() as Promise<ListEnvelope<T>>;
}

// Auth
export async function login(
  agentId: string,
  apiKey: string,
): Promise<AuthTokenResponse> {
  const body: AuthTokenRequest = { agent_id: agentId, api_key: apiKey };
  return request<AuthTokenResponse>("/auth/token", {
    method: "POST",
    body: JSON.stringify(body),
  });
}

// Decisions
export async function queryDecisions(
  req: QueryRequest,
): Promise<PaginatedDecisions> {
  const env = await requestListEnvelope<Decision>("/v1/query", {
    method: "POST",
    body: JSON.stringify(req),
  });
  return {
    decisions: env.data,
    has_more: env.has_more,
    total: env.total,
    count: env.data.length,
    limit: env.limit,
    offset: env.offset,
  };
}

export interface ChangeSource {
  id: string;
  run_id: string;
  agent_id: string;
  outcome: string;
  decision_type: string;
  project?: string;
  active: boolean;
}

export interface Change {
  kind: "recorded" | "retracted" | "supersedes" | "reconciles" | "suggested" | "conflict" | "resolved" | "false_positive";
  at: string;
  decision: ChangeSource;
  peer?: ChangeSource;
  conflict_id?: string;
  winning_decision_id?: string;
}

export function listChanges(from: string, to: string, project: string, signal?: AbortSignal) {
  const params = new URLSearchParams({ from, to });
  if (project) params.set("project", project);
  return request<{ changes: Change[]; truncated: boolean }>(`/v1/changes?${params}`, { signal });
}

export async function listDecisionFacets(): Promise<DecisionFacets> {
  return request<DecisionFacets>("/v1/decisions/facets");
}

export async function getRecentDecisions(params?: {
  limit?: number;
  agent_id?: string;
  decision_type?: string;
}): Promise<PaginatedDecisions> {
  const searchParams = new URLSearchParams();
  if (params?.limit) searchParams.set("limit", String(params.limit));
  if (params?.agent_id) searchParams.set("agent_id", params.agent_id);
  if (params?.decision_type)
    searchParams.set("decision_type", params.decision_type);
  const qs = searchParams.toString();
  const env = await requestListEnvelope<Decision>(
    `/v1/decisions/recent${qs ? `?${qs}` : ""}`,
  );
  return {
    decisions: env.data,
    has_more: env.has_more,
    total: env.total,
    count: env.data.length,
    limit: env.limit,
    offset: env.offset,
  };
}

// Runs
export async function getRun(runId: string, opts?: { includeEnrichments?: boolean }): Promise<AgentRun> {
  const qs = opts?.includeEnrichments ? "?include=enrichments" : "";
  const result = await request<{
    run: AgentRun;
    decisions: Decision[] | null;
    events: AgentEvent[] | null;
    decision_enrichments?: Record<string, DecisionEnrichments>;
    truncated?: boolean;
    truncated_events?: boolean;
    truncated_decisions?: boolean;
    total_decisions?: number;
    truncated_enrichments?: boolean;
    enriched_count?: number;
  }>(`/v1/runs/${encodeURIComponent(runId)}${qs}`);
  return {
    ...result.run,
    decisions: result.decisions ?? undefined,
    events: result.events ?? undefined,
    decision_enrichments: result.decision_enrichments ?? undefined,
    truncated: result.truncated,
    truncated_events: result.truncated_events,
    truncated_decisions: result.truncated_decisions,
    total_decisions: result.total_decisions,
    truncated_enrichments: result.truncated_enrichments,
    enriched_count: result.enriched_count,
  };
}

// Agents
export interface AgentWithStats extends Agent {
  decision_count?: number;
  last_decision_at?: string | null;
}

export async function listAgents(): Promise<Agent[]> {
  const result = await request<AgentsList>("/v1/agents");
  // The API may return the agents array directly or wrapped
  return Array.isArray(result) ? result : (result.agents ?? []);
}

export async function listAgentsWithStats(): Promise<AgentWithStats[]> {
  const result = await request<{ agents: AgentWithStats[] }>(
    "/v1/agents?include=stats",
  );
  return Array.isArray(result) ? result : (result.agents ?? []);
}

export async function getAgent(agentId: string): Promise<Agent> {
  return request<Agent>(`/v1/agents/${encodeURIComponent(agentId)}`);
}

export async function updateAgent(
  agentId: string,
  updates: { name?: string; metadata?: Record<string, unknown> },
): Promise<Agent> {
  return request<Agent>(`/v1/agents/${encodeURIComponent(agentId)}`, {
    method: "PATCH",
    body: JSON.stringify(updates),
  });
}

export async function getAgentStats(agentId: string): Promise<AgentStats> {
  return request<AgentStats>(`/v1/agents/${encodeURIComponent(agentId)}/stats`);
}

export async function createAgent(
  req: CreateAgentRequest,
): Promise<Agent> {
  return request<Agent>("/v1/agents", {
    method: "POST",
    body: JSON.stringify(req),
  });
}

export async function deleteAgent(agentId: string): Promise<void> {
  await request<unknown>(`/v1/agents/${encodeURIComponent(agentId)}`, {
    method: "DELETE",
  });
}

// Conflicts
export async function listConflicts(params?: {
  decision_type?: string;
  agent_id?: string;
  conflict_kind?: "cross_agent" | "self_contradiction";
  status?: string;
  limit?: number;
  offset?: number;
}): Promise<ConflictsList> {
  const searchParams = new URLSearchParams();
  if (params?.limit) searchParams.set("limit", String(params.limit));
  if (params?.offset) searchParams.set("offset", String(params.offset));
  if (params?.decision_type)
    searchParams.set("decision_type", params.decision_type);
  if (params?.agent_id) searchParams.set("agent_id", params.agent_id);
  if (params?.conflict_kind) searchParams.set("conflict_kind", params.conflict_kind);
  if (params?.status) searchParams.set("status", params.status);
  const qs = searchParams.toString();
  const env = await requestListEnvelope<DecisionConflict>(`/v1/conflicts${qs ? `?${qs}` : ""}`);
  return { conflicts: env.data, total: env.total, limit: env.limit, offset: env.offset };
}

// Conflict groups
export async function listConflictGroups(params?: {
  project?: string;
  severity?: string;
  decision_type?: string;
  agent_id?: string;
  conflict_kind?: "cross_agent" | "self_contradiction";
  status?: string;
  limit?: number;
  offset?: number;
}): Promise<ConflictGroupsList> {
  const searchParams = new URLSearchParams();
  if (params?.limit) searchParams.set("limit", String(params.limit));
  if (params?.offset) searchParams.set("offset", String(params.offset));
  if (params?.project) searchParams.set("project", params.project);
  if (params?.severity) searchParams.set("severity", params.severity);
  if (params?.decision_type)
    searchParams.set("decision_type", params.decision_type);
  if (params?.agent_id) searchParams.set("agent_id", params.agent_id);
  if (params?.conflict_kind)
    searchParams.set("conflict_kind", params.conflict_kind);
  if (params?.status) searchParams.set("status", params.status);
  const qs = searchParams.toString();
  const env = await requestListEnvelope<ConflictGroup>(
    `/v1/conflict-groups${qs ? `?${qs}` : ""}`,
  );
  return {
    conflict_groups: env.data,
    scoring_warning: env.scoring_warning,
    has_more: env.has_more,
    total: env.total,
    limit: env.limit,
    offset: env.offset,
  };
}

// Search
export async function searchDecisions(
  query: string,
  semantic: boolean,
  limit = 20,
): Promise<SearchResponse> {
  const env = await requestListEnvelope<SearchResult>("/v1/search", {
    method: "POST",
    body: JSON.stringify({ query, semantic, limit }),
  });
  return { results: env.data, total: env.total };
}

// Agent history
export async function getAgentHistory(
  agentId: string,
  params?: { limit?: number; offset?: number; from?: string; to?: string },
): Promise<{
  agent_id: string;
  decisions: Decision[];
  total: number;
  limit: number;
  offset: number;
}> {
  const searchParams = new URLSearchParams();
  if (params?.limit) searchParams.set("limit", String(params.limit));
  if (params?.offset) searchParams.set("offset", String(params.offset));
  if (params?.from) searchParams.set("from", params.from);
  if (params?.to) searchParams.set("to", params.to);
  const qs = searchParams.toString();
  return request(`/v1/agents/${encodeURIComponent(agentId)}/history${qs ? `?${qs}` : ""}`);
}

// Single decision
export async function getDecision(id: string): Promise<Decision> {
  return request<Decision>(`/v1/decisions/${encodeURIComponent(id)}`);
}

// Revisions
export async function getDecisionRevisions(
  id: string,
): Promise<{ decision_id: string; revisions: Decision[]; count: number }> {
  return request(`/v1/decisions/${encodeURIComponent(id)}/revisions`);
}

// Decision integrity verification
export async function verifyDecisionIntegrity(
  id: string,
): Promise<{ decision_id: string; status: string; valid?: boolean; content_hash?: string; message?: string }> {
  return request(`/v1/verify/${encodeURIComponent(id)}`);
}

// Decision lineage
export async function getDecisionLineage(
  id: string,
): Promise<DecisionLineage> {
  return request<DecisionLineage>(`/v1/decisions/${encodeURIComponent(id)}/lineage`);
}

// Decision conflicts
export async function getDecisionConflicts(
  id: string,
): Promise<{ conflicts: DecisionConflict[]; total: number }> {
  const env = await requestListEnvelope<DecisionConflict>(`/v1/decisions/${encodeURIComponent(id)}/conflicts`);
  return { conflicts: env.data, total: env.total };
}

// Single conflict with recommendation
export async function getConflictDetail(id: string): Promise<ConflictDetail> {
  return request<ConflictDetail>(`/v1/conflicts/${encodeURIComponent(id)}`);
}

// Patch conflict status
export async function patchConflict(
  id: string,
  body: {
    review?: ReviewInput;
    status: string;
    resolution_note?: string;
    winning_decision_id?: string;
    cascade?: boolean;
    false_positive_label?: FalsePositiveLabel;
  },
): Promise<DecisionConflict> {
  return request<DecisionConflict>(`/v1/conflicts/${encodeURIComponent(id)}`, {
    method: "PATCH",
    body: JSON.stringify(body),
  });
}

// Batch-resolve all open conflicts in a conflict group
export async function resolveConflictGroup(
  groupId: string,
  body: {
    status: string;
    resolution_note?: string;
    winning_agent?: string;
    false_positive_label?: FalsePositiveLabel;
  },
): Promise<{ group_id: string; status: string; resolved: number }> {
  return request<{ group_id: string; status: string; resolved: number }>(
    `/v1/conflict-groups/${encodeURIComponent(groupId)}/resolve`,
    {
      method: "PATCH",
      body: JSON.stringify(body),
    },
  );
}

// Adjudicate conflict — creates a decision trace and links it to the conflict
export async function adjudicateConflict(
  id: string,
  body: {
    review?: ReviewInput;
    outcome: string;
    reasoning?: string;
    decision_type?: string;
    winning_decision_id?: string;
    cascade?: boolean;
    supersedes?: string[];
  },
): Promise<DecisionConflict> {
  return request<DecisionConflict>(`/v1/conflicts/${id}/adjudicate`, {
    method: "POST",
    body: JSON.stringify(body),
  });
}

// Supersedes suggestions
export async function listSupersedesSuggestions(focus?: string): Promise<SupersedesSuggestion[]> {
  const query = focus ? `?focus=${encodeURIComponent(focus)}` : "";
  const res = await fetch(`/v1/supersedes-suggestions${query}`, {
    headers: buildRequestHeaders(),
  });
  if (res.status === 404) {
    return [];
  }
  await throwOnError(res);
  const json = (await res.json()) as { data?: SupersedesSuggestion[] | null };
  return Array.isArray(json.data) ? json.data : [];
}

export async function confirmSupersedesSuggestion(
  decisionId: string,
  supersededId: string,
): Promise<void> {
  const res = await fetch(
    `/v1/supersedes-suggestions/${encodeURIComponent(decisionId)}/${encodeURIComponent(supersededId)}/confirm`,
    {
      method: "POST",
      headers: buildRequestHeaders(),
    },
  );
  await throwOnError(res);
}

export async function dismissSupersedesSuggestion(
  decisionId: string,
  supersededId: string,
): Promise<void> {
  const res = await fetch(
    `/v1/supersedes-suggestions/${encodeURIComponent(decisionId)}/${encodeURIComponent(supersededId)}/dismiss`,
    {
      method: "POST",
      headers: buildRequestHeaders(),
    },
  );
  await throwOnError(res);
}

// Trace health
export async function getTraceHealth(params?: {
  from?: string;
  to?: string;
}): Promise<TraceHealth> {
  const searchParams = new URLSearchParams();
  if (params?.from) searchParams.set("from", params.from);
  if (params?.to) searchParams.set("to", params.to);
  const qs = searchParams.toString();
  return request<TraceHealth>(`/v1/trace-health${qs ? `?${qs}` : ""}`);
}

// Conflict analytics
export async function getConflictAnalytics(params?: {
  period?: "7d" | "30d" | "90d";
  from?: string;
  to?: string;
  agent_id?: string;
  decision_type?: string;
}): Promise<ConflictAnalytics> {
  const searchParams = new URLSearchParams();
  if (params?.period) searchParams.set("period", params.period);
  if (params?.from) searchParams.set("from", params.from);
  if (params?.to) searchParams.set("to", params.to);
  if (params?.agent_id) searchParams.set("agent_id", params.agent_id);
  if (params?.decision_type)
    searchParams.set("decision_type", params.decision_type);
  const qs = searchParams.toString();
  return request<ConflictAnalytics>(
    `/v1/conflicts/analytics${qs ? `?${qs}` : ""}`,
  );
}

// Session view
export async function getSession(sessionId: string): Promise<SessionView> {
  return request<SessionView>(`/v1/sessions/${encodeURIComponent(sessionId)}`);
}

// Grants
export async function listGrants(params?: {
  limit?: number;
  offset?: number;
}): Promise<GrantsList> {
  const searchParams = new URLSearchParams();
  if (params?.limit) searchParams.set("limit", String(params.limit));
  if (params?.offset) searchParams.set("offset", String(params.offset));
  const qs = searchParams.toString();
  const env = await requestListEnvelope<Grant>(`/v1/grants${qs ? `?${qs}` : ""}`);
  return {
    grants: env.data,
    total: env.total,
    limit: env.limit,
    offset: env.offset,
    has_more: env.has_more,
  };
}

export async function createGrant(
  req: CreateGrantRequest,
): Promise<Grant> {
  return request<Grant>("/v1/grants", {
    method: "POST",
    body: JSON.stringify(req),
  });
}

export async function deleteGrant(grantId: string): Promise<void> {
  await request<void>(`/v1/grants/${encodeURIComponent(grantId)}`, {
    method: "DELETE",
  });
}

export { ApiError };

// setTokenProvider kept for compatibility but is no longer used — token is
// read directly from localStorage in request().
export function setTokenProvider(_provider: () => string | null): void {}

export interface ReviewInput {
  active_ms: number;
  preview_token?: string;
}

export interface ResolutionPreview {
  token: string;
  related: Array<{
    conflict_id: string;
    decision_a_id: string;
    decision_b_id: string;
    agent_a: string;
    agent_b: string;
    outcome_a: string;
    outcome_b: string;
    question?: string;
    winning_decision_id?: string;
    similarity_a?: number;
    similarity_b?: number;
  }>;
}

export interface ReviewRecord {
  question: string;
  resolution_ms: number;
  id: string;
  mode: "single" | "cascade" | "replace" | "synthesis" | "dismiss";
  conflict_id: string;
  active_ms: number;
  reviewed_at: string;
  undone_at?: string;
  count: number;
  changed: number;
  reopened: boolean;
  confirmed: boolean;
  synthesis: boolean;
}

export function previewResolution(id: string, winner?: string) {
  return request<ResolutionPreview>(`/v1/conflicts/${encodeURIComponent(id)}/preview`, {
    method: "POST",
    body: JSON.stringify(winner ? { winning_decision_id: winner } : { replace_both: true }),
  });
}

export function reviewHistory() {
  return request<ReviewRecord[]>("/v1/resolution-batches");
}

export function undoReview(batch: string) {
  return request<{ reopened: number; skipped: number }>(`/v1/resolution-batches/${encodeURIComponent(batch)}/undo`, {
    method: "POST",
  });
}

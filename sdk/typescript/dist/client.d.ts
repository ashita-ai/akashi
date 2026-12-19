import type { AdjudicateConflictRequest, Agent, AgentRun, AgentStatsResponse, APIKeyInfo, APIKeyWithRawKey, AssessRequest, AssessResponse, CheckResponse, ConciseCheckResponse, CompleteRunRequest, ConfigResponse, ConflictAnalyticsResponse, ConflictDetail, ConflictEvalResponse, ConflictGroup, ConflictLabelRecord, ConflictResolutionNoteUpdate, ConflictStatusUpdate, CreateAgentRequest, CreateGrantRequest, CreateHoldRequest, CreateKeyRequest, CreateProjectLinkRequest, CreateRunRequest, Decision, DecisionConflict, EraseDecisionResponse, EventInput, FacetsResponse, GetRunResponse, Grant, HealthResponse, IntegrityProofResponse, IntegrityViolationsResponse, AkashiConfig, LineageResponse, ListConflictLabelsResponse, OrgSettingsData, PendingAssessmentsResponse, ProjectLink, PurgeRequest, PurgeResponse, QueryFilters, QueryResponse, ResolutionPreview, ResolveConflictGroupRequest, ResolveConflictGroupResponse, RetentionHold, RetentionPolicy, ReviewRecord, RevisionsResponse, RotateKeyResponse, ScopedTokenRequest, ScopedTokenResponse, ScorerEvalResponse, SearchResponse, SessionViewResponse, SetRetentionRequest, SignupRequest, SignupResponse, SubscriptionEvent, SupersedesSuggestion, TimelineResponse, TraceHealthResponse, TraceRequest, TraceResponse, UndoReviewResponse, UpdateAgentRequest, UpsertConflictLabelRequest, UsageResponse, ValidatePairRequest, ValidatePairResponse, VerifyResponse } from "./types.js";
type CheckOptions = {
    agentId?: string;
    limit?: number;
    project?: string;
    format?: string;
};
/** @internal Supply a deterministic project for tests. */
export declare function _resetProjectCache(value?: string): void;
/**
 * HTTP client for the Akashi decision-tracing API.
 *
 * Uses native `fetch` with zero runtime dependencies.
 *
 * @example
 * ```ts
 * const client = new AkashiClient({
 *   baseUrl: "http://localhost:8080",
 *   agentId: "my-agent",
 *   apiKey: "secret",
 * });
 *
 * const precedents = await client.check("architecture");
 * if (!precedents.has_precedent) {
 *   await client.trace({
 *     decisionType: "architecture",
 *     outcome: "chose event sourcing",
 *     confidence: 0.8,
 *     reasoning: "Auditability requirement",
 *   });
 * }
 * ```
 */
export declare class AkashiClient {
    private readonly baseUrl;
    private readonly agentId;
    private readonly sessionId;
    private readonly timeoutMs;
    private readonly tokenManager;
    private readonly maxRetries;
    private readonly retryBaseDelayMs;
    constructor(config: AkashiConfig);
    /** Check for existing decisions before making a new one. */
    check(decisionType: string, query: string | undefined, options: CheckOptions & {
        format: "concise";
    }): Promise<ConciseCheckResponse>;
    check(decisionType: string, query?: string, options?: CheckOptions & {
        format?: "full";
    }): Promise<CheckResponse>;
    check(decisionType: string, query: string | undefined, options: CheckOptions): Promise<CheckResponse | ConciseCheckResponse>;
    /** Record a decision trace. */
    trace(request: TraceRequest): Promise<TraceResponse>;
    /** Query past decisions with structured filters. */
    query(filters?: QueryFilters, options?: {
        limit?: number;
        offset?: number;
        orderBy?: string;
        orderDir?: string;
    }): Promise<QueryResponse>;
    /** Search decision history by semantic similarity. */
    search(query: string, limit?: number, semantic?: boolean): Promise<SearchResponse>;
    /** Get the most recent decisions. */
    recent(options?: {
        limit?: number;
        agentId?: string;
        decisionType?: string;
    }): Promise<Decision[]>;
    /** Create a new agent run. */
    createRun(req?: CreateRunRequest): Promise<AgentRun>;
    /** Append events to an existing run. */
    appendEvents(runId: string, events: EventInput[], idempotencyKey?: string): Promise<void>;
    /** Mark a run as complete. */
    completeRun(runId: string, req: CompleteRunRequest, idempotencyKey?: string): Promise<AgentRun>;
    /** Get a run by ID, including its events and decisions. */
    getRun(runId: string): Promise<GetRunResponse>;
    /** Create a new agent. Requires admin or higher role. */
    createAgent(req: CreateAgentRequest): Promise<Agent>;
    /** List all agents in the org. Requires admin or higher role. */
    listAgents(): Promise<Agent[]>;
    /** Delete an agent by agent_id. Requires admin or higher role. */
    deleteAgent(agentId: string): Promise<void>;
    /** Replace an agent's tags. Requires admin or higher role. */
    updateAgentTags(agentId: string, tags: string[]): Promise<Agent>;
    /** Verify the integrity of a decision by recomputing its content hash. */
    verifyDecision(decisionId: string): Promise<VerifyResponse>;
    /** Get the full revision chain for a decision. */
    getDecisionRevisions(decisionId: string): Promise<RevisionsResponse>;
    /** Query decisions as of a specific point in time. */
    temporalQuery(asOf: string | Date, filters?: QueryFilters): Promise<Decision[]>;
    /** Get decision history for a specific agent. */
    agentHistory(agentId: string, limit?: number): Promise<Decision[]>;
    /** Create an access grant. */
    createGrant(req: CreateGrantRequest): Promise<Grant>;
    /** Delete an access grant by ID. */
    deleteGrant(grantId: string): Promise<void>;
    /** List detected decision conflicts. */
    listConflicts(options?: {
        decisionType?: string;
        agentId?: string;
        conflictKind?: "cross_agent" | "self_contradiction";
        limit?: number;
        offset?: number;
    }): Promise<DecisionConflict[]>;
    /**
     * Record an outcome assessment for a prior decision.
     *
     * Assessments are append-only — each call creates a new row. An assessor
     * changing their verdict over time is itself an auditable event; prior
     * assessments are never overwritten.
     */
    assess(decisionId: string, req: AssessRequest): Promise<AssessResponse>;
    /** Return the full assessment history for a decision, newest first. */
    listAssessments(decisionId: string): Promise<AssessResponse[]>;
    /** List decisions past their assessment window awaiting an assessment. */
    listPendingAssessments(options?: {
        agentId?: string;
        decisionType?: string;
        project?: string;
        limit?: number;
    }): Promise<PendingAssessmentsResponse>;
    /** Retrieve daily changes for a bounded [from, to) window (at most 26 hours). */
    getChanges(from: string | Date, to: string | Date, options?: {
        project?: string;
    }): Promise<Record<string, unknown>>;
    /** Preview cascade or replacement impact before resolving a conflict. */
    previewConflictResolution(conflictId: string, options?: {
        winningDecisionId?: string;
        replaceBoth?: boolean;
    }): Promise<ResolutionPreview>;
    /** List recent conflict review batches for the caller. */
    listResolutionBatches(): Promise<ReviewRecord[]>;
    /** Reopen conflicts resolved in a previous review batch. */
    undoResolutionBatch(batchId: string): Promise<UndoReviewResponse>;
    /** List pending detector-inferred supersession suggestions. */
    listSupersedesSuggestions(options?: {
        limit?: number;
    }): Promise<SupersedesSuggestion[]>;
    /** Retrieve the Merkle inclusion proof for a decision. */
    getIntegrityProof(decisionId: string): Promise<IntegrityProofResponse>;
    /** Get a single decision by ID. */
    getDecision(decisionId: string): Promise<Decision>;
    /** List conflicts for a specific decision. */
    getDecisionConflicts(decisionId: string, options?: {
        status?: string;
        limit?: number;
        offset?: number;
    }): Promise<DecisionConflict[]>;
    /** Get the precedent lineage for a decision. */
    getDecisionLineage(decisionId: string): Promise<LineageResponse>;
    /** Get an aggregated timeline of decisions. */
    getDecisionTimeline(options?: {
        granularity?: string;
        from?: string;
        to?: string;
        agentId?: string;
        project?: string;
    }): Promise<TimelineResponse>;
    /** Get available decision types and projects for filtering. */
    getDecisionFacets(): Promise<FacetsResponse>;
    /** Retract (soft-delete) a decision. */
    retractDecision(decisionId: string, reason?: string): Promise<Decision>;
    /** Update mutable metadata on a decision (e.g. project). Requires admin role. */
    patchDecision(decisionId: string, patch: {
        project?: string;
    }): Promise<Decision>;
    /** GDPR-erase a decision, replacing content with hashed placeholders. */
    eraseDecision(decisionId: string, reason?: string): Promise<EraseDecisionResponse>;
    /** Get a single conflict with optional recommendation. */
    getConflict(conflictId: string): Promise<ConflictDetail>;
    /** Adjudicate a conflict by recording a linked resolution decision. */
    adjudicateConflict(conflictId: string, req: AdjudicateConflictRequest): Promise<ConflictDetail>;
    /** Update a conflict's status (resolve, mark false positive, etc.). */
    patchConflict(conflictId: string, req: ConflictStatusUpdate): Promise<DecisionConflict>;
    /** Amend the resolution note for a terminal conflict. */
    amendConflictResolutionNote(conflictId: string, req: ConflictResolutionNoteUpdate): Promise<DecisionConflict>;
    /** List conflict groups (clusters of related conflicts). */
    listConflictGroups(options?: {
        decisionType?: string;
        agentId?: string;
        conflictKind?: string;
        status?: string;
        limit?: number;
        offset?: number;
    }): Promise<ConflictGroup[]>;
    /** Resolve all open conflicts in a group. */
    resolveConflictGroup(groupId: string, req: ResolveConflictGroupRequest): Promise<ResolveConflictGroupResponse>;
    /** Get conflict analytics (summary, trends, breakdowns). */
    getConflictAnalytics(options?: {
        period?: string;
        from?: string;
        to?: string;
        agentId?: string;
        decisionType?: string;
        conflictKind?: string;
    }): Promise<ConflictAnalyticsResponse>;
    /** Create a new API key. */
    createKey(req: CreateKeyRequest): Promise<APIKeyWithRawKey>;
    /** List API keys for the org. */
    listKeys(options?: {
        limit?: number;
        offset?: number;
    }): Promise<APIKeyInfo[]>;
    /** Revoke an API key. */
    revokeKey(keyId: string): Promise<void>;
    /** Rotate an API key (revoke old, create new). */
    rotateKey(keyId: string): Promise<RotateKeyResponse>;
    /** Get org-level settings. */
    getOrgSettings(): Promise<OrgSettingsData>;
    /** Update org-level settings. */
    setOrgSettings(req: OrgSettingsData): Promise<OrgSettingsData>;
    /** Get the retention policy for the org. */
    getRetention(): Promise<RetentionPolicy>;
    /** Set the retention policy for the org. */
    setRetention(req: SetRetentionRequest): Promise<RetentionPolicy>;
    /** Purge old decisions (optionally dry-run). */
    purgeDecisions(req: PurgeRequest): Promise<PurgeResponse>;
    /** Create a retention hold to prevent purging. */
    createHold(req: CreateHoldRequest): Promise<RetentionHold>;
    /** Release a retention hold. */
    releaseHold(holdId: string): Promise<void>;
    /** Create a link between two projects. */
    createProjectLink(req: CreateProjectLinkRequest): Promise<ProjectLink>;
    /** List project links. */
    listProjectLinks(options?: {
        limit?: number;
        offset?: number;
    }): Promise<ProjectLink[]>;
    /** Delete a project link. */
    deleteProjectLink(linkId: string): Promise<void>;
    /** Auto-create links between all known projects. */
    grantAllProjectLinks(linkType?: string): Promise<{
        links_created: number;
    }>;
    /** List integrity violations (tampered decision hashes). */
    listIntegrityViolations(limit?: number): Promise<IntegrityViolationsResponse>;
    /** Get trace health metrics (completeness, compliance). */
    getTraceHealth(options?: {
        from?: string;
        to?: string;
    }): Promise<TraceHealthResponse>;
    /** Get API usage statistics. */
    getUsage(period?: string): Promise<UsageResponse>;
    /** Create a scoped token to act as another agent. */
    scopedToken(req: ScopedTokenRequest): Promise<ScopedTokenResponse>;
    /** Sign up a new org (no auth required). */
    signup(req: SignupRequest): Promise<SignupResponse>;
    /** Get public server config (no auth required). */
    getConfig(): Promise<ConfigResponse>;
    /** Get a single agent by agent_id. */
    getAgent(agentId: string): Promise<Agent>;
    /** Update an agent's name or metadata. */
    updateAgent(agentId: string, req: UpdateAgentRequest): Promise<Agent>;
    /** Get aggregate statistics for an agent. */
    getAgentStats(agentId: string): Promise<AgentStatsResponse>;
    /** List access grants with pagination. */
    listGrants(options?: {
        limit?: number;
        offset?: number;
    }): Promise<Grant[]>;
    /** Get a session view with decisions and summary. */
    getSessionView(sessionId: string): Promise<SessionViewResponse>;
    /** Check server health. Does not require authentication. */
    health(): Promise<HealthResponse>;
    /** Validate the relationship between two decision outcomes (admin-only). */
    validatePair(req: ValidatePairRequest): Promise<ValidatePairResponse>;
    /** Run the conflict evaluation suite against labeled conflicts (admin-only). */
    conflictEval(): Promise<ConflictEvalResponse>;
    /** Create or update a human label on a scored conflict (admin-only). */
    upsertConflictLabel(conflictId: string, req: UpsertConflictLabelRequest): Promise<ConflictLabelRecord>;
    /** Get the human label for a scored conflict (admin-only). */
    getConflictLabel(conflictId: string): Promise<ConflictLabelRecord>;
    /** Delete the human label from a scored conflict (admin-only). */
    deleteConflictLabel(conflictId: string): Promise<void>;
    /** List all conflict labels with aggregate counts (admin-only). */
    listConflictLabels(): Promise<ListConflictLabelsResponse>;
    /** Evaluate the conflict scorer's precision using human labels (admin-only). */
    scorerEval(): Promise<ScorerEvalResponse>;
    /**
     * Stream decisions as NDJSON (admin-only). Returns an async iterator of Decision objects.
     * Call `break` or `return` on the iterator to cancel the stream.
     */
    exportDecisions(options?: {
        agentId?: string;
        decisionType?: string;
        from?: string;
        to?: string;
    }): AsyncGenerator<Decision>;
    /**
     * Open an SSE connection to `GET /v1/subscribe` and yield real-time events.
     *
     * Yields {@link SubscriptionEvent} instances for decision and conflict
     * notifications scoped to the caller's organization. Keepalive comments
     * from the server are silently consumed.
     *
     * Pass an `AbortSignal` to cancel the connection:
     * ```ts
     * const ac = new AbortController();
     * for await (const event of client.subscribe({ signal: ac.signal })) {
     *   console.log(event.eventType, event.data);
     * }
     * ```
     */
    subscribe(options?: {
        signal?: AbortSignal;
    }): AsyncGenerator<SubscriptionEvent>;
    private post;
    private postList;
    private patch;
    private get;
    private getList;
    private del;
    private getNoAuth;
    private put;
    private postNoAuth;
    private del_with_body;
}
export {};
//# sourceMappingURL=client.d.ts.map
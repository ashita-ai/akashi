/** Tracks how a decision fared in resolved conflict pairs. */
export interface ConflictFate {
    won: number;
    lost: number;
    resolved_no_winner: number;
}
/** Precomputed count of assessments by outcome. */
export interface AssessmentSummary {
    total: number;
    correct: number;
    incorrect: number;
    partially_correct: number;
}
/** A recorded decision with bi-temporal modeling. */
export interface Decision {
    id: string;
    run_id: string;
    agent_id: string;
    org_id: string;
    decision_type: string;
    outcome: string;
    confidence: number;
    reasoning?: string;
    metadata: Record<string, unknown>;
    completeness_score: number;
    outcome_score?: number | null;
    precedent_ref?: string;
    precedent_reason?: string;
    supersedes_id?: string;
    content_hash?: string;
    /** Composite agent identity (spec 31). */
    session_id?: string;
    agent_context?: Record<string, unknown>;
    /** First-class attribution columns. */
    tool?: string;
    model?: string;
    project?: string;
    api_key_id?: string;
    valid_from: string;
    valid_to?: string;
    transaction_time: string;
    created_at: string;
    alternatives?: Alternative[];
    bindings?: DecisionBinding[];
    evidence?: Evidence[];
    /** Consensus scoring: computed at query time. */
    agreement_count?: number;
    conflict_count?: number;
    /** Consensus weight [0.5, 1.0]: only on detail view. */
    consensus_weight?: number | null;
    /** Outcome signals: temporal, graph, and fate signals. */
    supersession_velocity_hours?: number | null;
    precedent_citation_count?: number;
    conflict_fate?: ConflictFate;
    /** Explicit feedback when the server includes assessment counts. */
    assessment_summary?: AssessmentSummary | null;
    /** Feedback could not be loaded. A missing summary then says nothing about past reviews. */
    assessment_unavailable?: boolean;
}
/** A returned setting may be declared by the author or extracted from text. */
export interface DecisionBinding extends TraceBinding {
    id?: string;
    decision_id?: string;
    org_id?: string;
    parameter_key?: string;
    value_key?: string;
    provenance?: "declared" | "extracted";
}
/** An option considered for a decision. */
export interface Alternative {
    id: string;
    decision_id: string;
    label: string;
    rejection_reason?: string;
    metadata: Record<string, unknown>;
    created_at: string;
}
/** Supporting information for a decision. */
export interface Evidence {
    id: string;
    decision_id: string;
    org_id: string;
    source_type: string;
    source_uri?: string;
    content: string;
    relevance_score?: number;
    metrics?: Record<string, number>;
    metadata: Record<string, unknown>;
    created_at: string;
}
export type ConflictKind = "cross_agent" | "self_contradiction";
/** A detected conflict between two decisions. */
export interface DecisionConflict {
    id: string;
    conflict_kind: ConflictKind;
    decision_a_id: string;
    decision_b_id: string;
    org_id: string;
    agent_a: string;
    agent_b: string;
    run_a: string;
    run_b: string;
    decision_type: string;
    decision_type_a?: string;
    decision_type_b?: string;
    outcome_a: string;
    outcome_b: string;
    confidence_a: number;
    confidence_b: number;
    reasoning_a?: string;
    reasoning_b?: string;
    decided_at_a: string;
    decided_at_b: string;
    detected_at: string;
    topic_similarity?: number;
    outcome_divergence?: number;
    significance?: number;
    scoring_method?: string;
    explanation?: string;
    /** Conflict lifecycle: category, severity, and resolution state. */
    category?: string;
    severity?: string;
    status: string;
    resolved_by?: string;
    resolved_at?: string;
    resolution_note?: string;
    /** Precision fields. */
    relationship?: string;
    confidence_weight?: number;
    temporal_decay?: number;
    resolution_decision_id?: string;
    /** Winner: which decision prevailed in resolution. */
    winning_decision_id?: string;
    /** Group: canonical conflict group this pair belongs to. */
    group_id?: string;
    /** Claim fragments from claim-level scoring. */
    claim_text_a?: string;
    claim_text_b?: string;
    /**
     * The single question both decisions answer differently, as named by the
     * validator. Present only for contradictions: the judge must name the
     * disputed question to return that verdict, so its presence means a dispute
     * was identified rather than a pair merely scoring highly.
     */
    disputed_question?: string;
    /** Links to prior resolved conflict this one contradicts. */
    reopens_resolution_id?: string;
    /** Denormalized project names. */
    project_a?: string;
    project_b?: string;
}
/** An agent run (a unit of work that can contain decisions and events). */
export interface AgentRun {
    id: string;
    agent_id: string;
    org_id: string;
    trace_id?: string;
    parent_run_id?: string;
    status: string;
    metadata: Record<string, unknown>;
    started_at: string;
    completed_at?: string;
    created_at: string;
}
/** An event within an agent run. */
export interface AgentEvent {
    id: string;
    run_id: string;
    org_id: string;
    event_type: string;
    sequence_num: number;
    occurred_at: string;
    agent_id: string;
    payload: Record<string, unknown>;
    created_at: string;
}
/** A registered agent. */
export interface Agent {
    id: string;
    agent_id: string;
    org_id: string;
    name: string;
    role: string;
    email?: string;
    tags: string[];
    metadata: Record<string, unknown>;
    created_at: string;
    updated_at: string;
    last_seen?: string;
}
/** An access grant between agents. */
export interface Grant {
    id: string;
    org_id: string;
    grantor_id: string;
    grantee_id: string;
    resource_type: string;
    resource_id?: string;
    permission: string;
    granted_at: string;
    expires_at?: string;
}
/** Health check payload returned in the standard API envelope. */
export interface HealthResponse {
    status: string;
    version: string;
    postgres: string;
    qdrant?: string;
    buffer_depth: number;
    buffer_status: "ok" | "high" | "critical";
    sse_broker?: string;
    uptime_seconds: number;
}
/** A single event from the SSE subscribe stream. */
export interface SubscriptionEvent {
    /** SSE event name (e.g. "akashi_decisions" or "akashi_conflicts"). */
    eventType: string;
    /** Parsed JSON payload. */
    data: Record<string, unknown>;
}
/** Request body for recording a decision. */
export interface TraceRequest {
    decisionType: string;
    outcome: string;
    confidence: number;
    reasoning?: string;
    alternatives?: TraceAlternative[];
    evidence?: TraceEvidence[];
    bindings?: TraceBinding[];
    precedentRef?: string;
    precedentReason?: string;
    supersedesId?: string;
    traceId?: string;
    metadata?: Record<string, unknown>;
    context?: Record<string, unknown>;
    /** Optional idempotency key for safe retries. Auto-generated if omitted. */
    idempotencyKey?: string;
}
/** A declared parameter value for exact conflict detection. */
export interface TraceBinding {
    parameter: string;
    value: string;
}
export interface TraceAlternative {
    label: string;
    rejection_reason?: string;
}
export interface TraceEvidence {
    source_type: string;
    source_uri?: string;
    content: string;
    relevance_score?: number;
    metrics?: Record<string, number>;
}
export interface TimeRange {
    from?: string;
    to?: string;
}
export interface QueryFilters {
    agent_id?: string[];
    run_id?: string;
    decision_type?: string;
    confidence_min?: number;
    outcome?: string;
    time_range?: TimeRange;
    /** Composite agent identity filters (spec 31). */
    session_id?: string;
    tool?: string;
    model?: string;
    project?: string;
}
/** Request body for creating a run. */
export interface CreateRunRequest {
    traceId?: string;
    parentRunId?: string;
    metadata?: Record<string, unknown>;
}
/** An event to append to a run. */
export interface EventInput {
    eventType: string;
    occurredAt?: string;
    payload?: Record<string, unknown>;
}
/** Request body for completing a run. */
export interface CompleteRunRequest {
    status: string;
    metadata?: Record<string, unknown>;
}
/** Request body for creating an agent (admin-only). */
export interface CreateAgentRequest {
    agentId: string;
    name: string;
    role: string;
    apiKey: string;
    tags?: string[];
    metadata?: Record<string, unknown>;
}
/** Request body for creating an access grant. */
export interface CreateGrantRequest {
    granteeAgentId: string;
    resourceType: string;
    resourceId?: string;
    permission: string;
    expiresAt?: string;
}
/** Response from GET /v1/runs/{run_id} — includes run, events, and decisions. */
export interface GetRunResponse {
    run: AgentRun;
    events: AgentEvent[];
    decisions: Decision[];
}
/** Response from GET /v1/verify/{decisionId} — integrity verification. */
export interface VerifyResponse {
    decision_id: string;
    status: string;
    verified?: boolean;
    valid?: boolean;
    content_hash?: string;
    message?: string;
    retracted_at?: string;
    original_hash?: string;
    erased_at?: string;
    erased_by?: string;
}
/** Response from GET /v1/decisions/{decisionId}/revisions — revision chain. */
export interface RevisionsResponse {
    decision_id: string;
    revisions: Decision[];
    count: number;
}
export interface TraceResponse {
    run_id: string;
    decision_id: string;
    event_count: number;
    embedding_skipped?: boolean;
    /** The trace was recorded. Review these messages in server order. */
    warnings?: string[];
    confidence_adjusted?: boolean;
    original_confidence?: number;
    stored_confidence?: number;
    confidence_reasons?: string[];
}
/** Summarises a resolved conflict: which approach prevailed and which was rejected. */
export interface ConflictResolution {
    id: string;
    decision_type: string;
    winning_decision_id: string;
    winning_agent: string;
    winning_outcome: string;
    /** Verify the recorded winner before relying on the historical ruling. */
    winner_warning?: string;
    losing_agent: string;
    losing_outcome: string;
    explanation?: string;
    resolution_note?: string;
    resolved_at: string;
}
/**
 * Detector-inferred latent supersedes_id link surfaced by `akashi_check`.
 * To confirm, re-trace the superseding decision with supersedes_id set to
 * the suggested superseded_id; the server records the confirmed link and
 * retires the suggestion atomically. To dismiss, take no action — the
 * retention loop prunes stale suggestions.
 */
export interface SupersedesSuggestion {
    superseding_id: string;
    superseded_id: string;
    superseding_outcome?: string;
    superseded_outcome?: string;
    suggested_by: string;
    confidence?: number;
    reason?: string;
    recorded_at: string;
}
export interface CheckResponse {
    has_precedent: boolean;
    decisions: Decision[];
    recent_activity?: Decision[];
    conflicts?: DecisionConflict[];
    partial_match?: boolean;
    conflicts_unavailable?: boolean;
    /** Conflict scoring is incomplete. Defer citation until the warning clears. */
    scoring_warning?: string;
    prior_resolutions?: ConflictResolution[];
    supersedes_suggestions?: SupersedesSuggestion[];
}
/** A concise check contains excerpts, with no run, tenant or validity fields. */
export type ConciseDecision = Pick<Decision, "id" | "agent_id" | "decision_type" | "outcome" | "confidence" | "reasoning" | "precedent_ref" | "precedent_reason" | "created_at" | "session_id" | "bindings" | "tool" | "model" | "project" | "agreement_count" | "conflict_count" | "assessment_summary" | "assessment_unavailable" | "consensus_weight"> & {
    task?: string;
    context_note?: string;
    occurrences?: number;
    outcome_truncated?: boolean;
};
export type ConciseConflict = Pick<DecisionConflict, "id" | "agent_a" | "agent_b" | "status" | "detected_at" | "category" | "severity" | "scoring_method" | "explanation" | "disputed_question" | "outcome_a" | "outcome_b" | "winning_decision_id" | "reopens_resolution_id"> & {
    decision_a_id?: string;
    decision_b_id?: string;
    consensus_note?: string;
};
export interface ConciseCheckResponse extends Omit<CheckResponse, "decisions" | "recent_activity" | "conflicts" | "prior_resolutions"> {
    decisions: ConciseDecision[];
    recent_activity?: ConciseDecision[];
    conflicts: ConciseConflict[];
    prior_resolutions: Array<Omit<ConflictResolution, "id"> & {
        conflict_id?: string;
    }>;
    summary: string;
    relevant_count: number;
    action_needed: boolean;
    /** Verify the decision applies before citing it. */
    precedent_ref_hint?: string;
}
export interface QueryResponse {
    decisions: Decision[];
    total: number;
    has_more: boolean;
    limit: number;
    offset: number;
}
export interface SearchResult {
    decision: Decision;
    similarity_score: number;
    qdrant_rank?: number;
}
export interface SearchResponse {
    results: SearchResult[];
    total: number;
    has_more: boolean;
    limit: number;
    offset: number;
}
/** Result type that can be converted to a trace request. */
export interface Traceable {
    toTrace(): TraceRequest;
}
/** Configuration for the Akashi client. */
export interface AkashiConfig {
    baseUrl: string;
    agentId: string;
    apiKey: string;
    /** Request timeout in milliseconds. Default: 30_000. */
    timeoutMs?: number;
    /** Override the auto-generated session UUID. If omitted, one is generated. */
    sessionId?: string;
    /** Maximum retries on transient errors (429, 5xx, network). Default: 3. */
    maxRetries?: number;
    /** Base delay for exponential backoff in ms. Default: 500. */
    retryBaseDelayMs?: number;
}
export type AssessOutcome = "correct" | "incorrect" | "partially_correct";
/** Request body for recording an outcome assessment. */
export interface AssessRequest {
    /** Must be "correct", "incorrect", or "partially_correct". */
    outcome: AssessOutcome;
    /** Optional free-text explanation. */
    notes?: string;
}
/** Response from POST /v1/decisions/{id}/assess and element of GET /v1/decisions/{id}/assessments. */
export interface AssessResponse {
    id: string;
    decision_id: string;
    org_id: string;
    assessor_agent_id: string;
    outcome: AssessOutcome;
    notes?: string;
    source: string;
    created_at: string;
}
export interface ConflictRecommendation {
    suggested_winner: string;
    reasons: string[];
    confidence: number;
}
/** Extends DecisionConflict with detail-only fields. Server uses anonymous embed so all fields are at top level. */
export interface ConflictDetail extends DecisionConflict {
    recommendation?: ConflictRecommendation;
    reopens_resolution?: ConflictResolution;
}
export interface LineageEntry {
    id: string;
    run_id?: string;
    decision_type: string;
    outcome: string;
    confidence: number;
    agent_id: string;
    project?: string;
    created_at?: string;
    valid_from: string;
    valid_to?: string | null;
}
export interface LineageResponse {
    decision_id: string;
    preceded_by: LineageEntry | null;
    cited_by: LineageEntry[];
    cited_by_has_more: boolean;
}
export interface TimelineDecisionSummary {
    id: string;
    agent_id: string;
    decision_type: string;
    outcome: string;
    confidence: number;
    project?: string;
    created_at: string;
}
export interface TimelineBucket {
    bucket: string;
    decision_count: number;
    avg_confidence: number;
    decision_types: Record<string, number>;
    agents: Record<string, number>;
    conflict_count: number;
    top_decisions?: TimelineDecisionSummary[];
}
export interface TimelineResponse {
    granularity: string;
    buckets: TimelineBucket[];
    projects: string[];
}
export interface FacetsResponse {
    types: string[];
    projects: string[];
}
export interface EraseDecisionResponse {
    decision_id: string;
    erased_at: string;
    original_hash: string;
    erased_hash: string;
    alternatives_erased: number;
    evidence_erased: number;
    claims_erased: number;
}
export interface AdjudicateConflictRequest {
    outcome: string;
    reasoning?: string;
    decision_type?: string;
    winning_decision_id?: string;
    supersedes?: string[];
    /** Set false to apply the winner only to this conflict. */
    cascade?: boolean;
}
export interface ConflictStatusUpdate {
    status: string;
    resolution_note?: string;
    winning_decision_id?: string;
    false_positive_label?: string;
    /** Set false to apply the winner only to this conflict. */
    cascade?: boolean;
}
export interface ConflictResolutionNoteUpdate {
    resolution_note: string;
}
export interface ResolveConflictGroupRequest {
    status: string;
    resolution_note?: string;
    winning_agent?: string;
    false_positive_label?: string;
}
export interface ResolveConflictGroupResponse {
    group_id: string;
    status: string;
    resolved: number;
}
export interface ConflictGroup {
    id: string;
    org_id: string;
    agent_a: string;
    agent_b: string;
    conflict_kind: ConflictKind;
    decision_type: string;
    group_topic?: string;
    first_detected_at: string;
    last_detected_at: string;
    conflict_count: number;
    open_count: number;
    times_reopened: number;
    representative?: DecisionConflict;
    open_conflicts?: DecisionConflict[];
}
export interface TimePeriod {
    start: string;
    end: string;
}
export interface ConflictAnalyticsSummary {
    total_detected: number;
    total_resolved: number;
    mean_time_to_resolution_hours?: number | null;
    false_positive_rate: number;
}
export interface ConflictAgentPairStats {
    agent_a: string;
    agent_b: string;
    count: number;
    open: number;
    resolved: number;
}
export interface ConflictTypeStats {
    decision_type: string;
    count: number;
    avg_significance: number;
}
export interface ConflictSeverityStats {
    severity: string;
    count: number;
}
export interface ConflictTrendPoint {
    date: string;
    detected: number;
    resolved: number;
}
export interface ConflictAnalyticsResponse {
    period: TimePeriod;
    summary: ConflictAnalyticsSummary;
    by_agent_pair: ConflictAgentPairStats[];
    by_decision_type: ConflictTypeStats[];
    by_severity: ConflictSeverityStats[];
    trend: ConflictTrendPoint[];
}
export interface APIKeyInfo {
    id: string;
    prefix: string;
    agent_id: string;
    org_id?: string;
    label: string;
    created_by?: string;
    created_at: string;
    last_used_at?: string;
    expires_at?: string;
    revoked_at?: string;
}
/** Flattened: server uses anonymous embed, so all APIKey fields are at top level alongside raw_key. */
export interface APIKeyWithRawKey {
    id: string;
    prefix: string;
    agent_id: string;
    org_id?: string;
    label: string;
    created_by?: string;
    created_at: string;
    last_used_at?: string;
    expires_at?: string;
    revoked_at?: string;
    raw_key: string;
}
export interface CreateKeyRequest {
    agent_id: string;
    label?: string;
    expires_at?: string;
}
export interface RotateKeyResponse {
    new_key: APIKeyWithRawKey;
    revoked_key_id: string;
}
export type AutoResolveWinner = "recency" | "confidence" | "consensus";
export type ReopenedPolicy = "escalate";
export interface ConflictResolutionPolicy {
    auto_resolve_after_days: number;
    auto_resolve_winner: AutoResolveWinner;
    auto_resolve_max_severity: string;
    never_auto_resolve_severities: string[];
    reopened_resolution_policy: ReopenedPolicy;
}
/** Response/request payload for org settings endpoints. */
export interface OrgSettingsData {
    conflict_resolution?: ConflictResolutionPolicy;
}
export interface RetentionHold {
    id: string;
    org_id: string;
    reason: string;
    from: string;
    to: string;
    decision_types?: string[];
    agent_ids?: string[];
    created_by: string;
    created_at: string;
    released_at?: string;
}
export interface RetentionPolicy {
    retention_days: number | null;
    retention_exclude_types: string[];
    last_run?: string | null;
    last_run_deleted: number | null;
    next_run?: string | null;
    holds: RetentionHold[];
}
export interface SetRetentionRequest {
    retention_days: number;
    retention_exclude_types?: string[];
}
export interface PurgeCounts {
    decisions: number;
    alternatives: number;
    evidence: number;
    claims: number;
    assessments: number;
    events: number;
}
export interface PurgeRequest {
    before: string;
    decision_type?: string;
    agent_id?: string;
    dry_run: boolean;
}
export type PurgeResponse = {
    dry_run: true;
    would_delete: PurgeCounts;
    deleted?: never;
} | {
    dry_run: false;
    deleted: PurgeCounts;
    would_delete?: never;
};
export interface CreateHoldRequest {
    reason: string;
    from: string;
    to: string;
    decision_types?: string[];
    agent_ids?: string[];
}
export interface ProjectLink {
    id: string;
    org_id: string;
    project_a: string;
    project_b: string;
    link_type: string;
    created_by: string;
    created_at: string;
}
export interface CreateProjectLinkRequest {
    project_a: string;
    project_b: string;
    link_type?: string;
}
export interface IntegrityViolation {
    id: string;
    decision_id: string;
    org_id: string;
    expected_hash: string;
    actual_hash: string;
    detected_at: string;
}
export interface IntegrityViolationsResponse {
    violations: IntegrityViolation[];
    count: number;
}
export interface TraceHealthCompleteness {
    total_decisions: number;
    avg_completeness: number;
    below_half: number;
    below_third: number;
    with_reasoning: number;
    reasoning_pct: number;
    with_alternatives: number;
    alternatives_pct: number;
}
export interface TraceHealthEvidence {
    total_decisions: number;
    total_records: number;
    avg_per_decision: number;
    with_evidence: number;
    without_evidence: number;
    coverage_pct: number;
}
export interface TraceHealthConflicts {
    total_groups: number;
    open_groups: number;
    total_individual: number;
    open_individual: number;
    resolved: number;
    false_positive: number;
    resolved_pct: number;
}
export interface TraceHealthResponse {
    status: string;
    completeness: TraceHealthCompleteness | null;
    evidence: TraceHealthEvidence | null;
    conflicts?: TraceHealthConflicts;
    outcome_signals?: Record<string, unknown>;
    confidence_distribution?: Record<string, unknown>;
    high_conf_outcome_signals?: Record<string, unknown>;
    confidence_calibration?: Record<string, unknown>;
    decision_type_distribution?: Array<Record<string, unknown>>;
    completeness_by_type?: Array<Record<string, unknown>>;
    gaps: string[];
}
export interface UsageByKey {
    key_id: string;
    prefix: string;
    label: string;
    agent_id: string;
    decisions: number;
}
export interface UsageByAgent {
    agent_id: string;
    decisions: number;
}
export interface UsageResponse {
    org_id: string;
    period: string;
    total_decisions: number;
    by_key: UsageByKey[];
    by_agent: UsageByAgent[];
}
export interface ScopedTokenRequest {
    as_agent_id: string;
    expires_in?: number;
}
export interface ScopedTokenResponse {
    token: string;
    expires_at: string;
    as_agent_id: string;
    scoped_by: string;
}
export interface SignupRequest {
    org_name: string;
    agent_id: string;
    email: string;
}
export interface MCPConfigInfo {
    url: string;
    header: string;
}
export interface SignupResponse {
    org_id: string;
    org_slug: string;
    agent_id: string;
    api_key: string;
    mcp_config?: MCPConfigInfo;
}
export interface ConfigResponse {
    search_enabled: boolean;
}
export interface UpdateAgentRequest {
    name?: string;
    metadata?: Record<string, unknown>;
}
export interface AgentStatValues {
    decision_count: number;
    last_decision_at?: string;
    avg_confidence: number;
    conflict_rate: number;
}
export interface AgentStatsResponse {
    agent_id: string;
    stats: AgentStatValues;
}
export interface SessionSummary {
    started_at?: string;
    ended_at?: string;
    duration_secs: number;
    decision_types: Record<string, number>;
    avg_confidence: number;
}
export interface SessionViewResponse {
    session_id: string;
    decisions: Decision[];
    decision_count: number;
    summary: SessionSummary;
}
export interface ValidatePairRequest {
    outcome_a: string;
    outcome_b: string;
    type_a?: string;
    type_b?: string;
    agent_a?: string;
    agent_b?: string;
    reasoning_a?: string;
    reasoning_b?: string;
    project_a?: string;
    project_b?: string;
    topic_similarity?: number;
}
export interface ValidatePairResponse {
    relationship: string;
    category: string;
    severity: string;
    explanation: string;
}
export interface ConflictEvalMetrics {
    total_pairs: number;
    errors: number;
    relationship_accuracy: number;
    conflict_precision: number;
    conflict_recall: number;
    conflict_f1: number;
    true_positives: number;
    false_positives: number;
    true_negatives: number;
    false_negatives: number;
    relationship_hits: number;
}
export interface ConflictEvalResult {
    label: string;
    expected_relationship: string;
    actual_relationship: string;
    correct: boolean;
    conflict_expected: boolean;
    conflict_actual: boolean;
    explanation: string;
    error?: string;
}
export interface ConflictEvalResponse {
    metrics: ConflictEvalMetrics;
    results: ConflictEvalResult[];
}
export interface UpsertConflictLabelRequest {
    label: string;
    notes?: string;
}
export interface ConflictLabelRecord {
    scored_conflict_id: string;
    org_id: string;
    label: string;
    labeled_by: string;
    labeled_at: string;
    notes?: string;
}
export interface ConflictLabelCounts {
    genuine: number;
    related_not_contradicting: number;
    unrelated_false_positive: number;
    total: number;
}
export interface ListConflictLabelsResponse {
    labels: ConflictLabelRecord[];
    counts: ConflictLabelCounts;
}
export interface ScorerMetrics {
    precision: number;
    true_positives: number;
    false_positives: number;
    total_labeled: number;
}
export interface ScorerEvalResponse extends ScorerMetrics {
    by_scoring_method?: Record<string, ScorerMetrics>;
    message?: string;
}
export interface PendingAssessment {
    decision_id: string;
    run_id: string;
    agent_id: string;
    decision_type: string;
    outcome: string;
    confidence: number;
    project?: string;
    created_at: string;
    valid_from: string;
    age_hours?: number;
}
export interface PendingAssessmentsResponse {
    decisions: PendingAssessment[];
    count: number;
}
export interface ResolutionPreviewRelated {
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
}
export interface ResolutionPreview {
    token: string;
    related: ResolutionPreviewRelated[];
}
export interface ReviewRecord {
    id: string;
    mode: string;
    conflict_id: string;
    question?: string;
    active_ms: number;
    resolution_ms?: number;
    reviewed_at: string;
    undone_at?: string;
    count: number;
    changed: number;
    reopened: boolean;
    confirmed: boolean;
    synthesis: boolean;
}
export interface UndoReviewResponse {
    reopened: number;
    skipped: number;
}
export interface MerkleProofStep {
    hash: string;
    position: string;
}
export interface IntegrityProofResponse {
    decision_id: string;
    content_hash: string;
    proof_id: string;
    root_hash: string;
    batch_start: string;
    batch_end: string;
    proof_path: MerkleProofStep[];
    verified: boolean;
}
//# sourceMappingURL=types.d.ts.map
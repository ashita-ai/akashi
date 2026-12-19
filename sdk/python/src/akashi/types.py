"""Pydantic models mirroring the Akashi Go domain types."""

from __future__ import annotations

from datetime import datetime
from enum import Enum
from typing import Any
from uuid import UUID

from pydantic import BaseModel, ConfigDict, Field, model_validator


class ConflictFate(BaseModel):
    """Tracks how a decision fared in resolved conflict pairs."""

    won: int = 0
    lost: int = 0
    resolved_no_winner: int = 0


class AssessmentSummary(BaseModel):
    """Precomputed count of assessments by outcome."""

    total: int = 0
    correct: int = 0
    incorrect: int = 0
    partially_correct: int = 0


class DecisionBinding(BaseModel):
    """A stored parameter value with its canonical keys and source."""

    parameter: str
    value: str
    id: UUID | None = None
    decision_id: UUID | None = None
    org_id: UUID | None = None
    parameter_key: str | None = None
    value_key: str | None = None
    provenance: str | None = None


class _DecisionFields(BaseModel):
    id: UUID
    agent_id: str
    decision_type: str
    outcome: str
    confidence: float = Field(ge=0.0, le=1.0)
    reasoning: str | None = None
    precedent_ref: UUID | None = None
    precedent_reason: str | None = None
    session_id: UUID | None = None
    tool: str | None = None
    model: str | None = None
    project: str | None = None
    created_at: datetime
    bindings: list[DecisionBinding] = Field(default_factory=list)
    agreement_count: int = 0
    conflict_count: int = 0
    consensus_weight: float | None = None
    assessment_summary: AssessmentSummary | None = None
    assessment_unavailable: bool = False


class ConciseDecision(_DecisionFields):
    """A check result can be an excerpt. Read the full outcome before relying on it."""

    task: str | None = None
    context_note: str | None = None
    occurrences: int | None = None
    outcome_truncated: bool = False


class Decision(_DecisionFields):
    """A recorded decision with bi-temporal modeling."""

    run_id: UUID
    org_id: UUID
    metadata: dict[str, Any] = Field(default_factory=dict)
    completeness_score: float = 0.0
    # Stored score includes historical automatic assessments.
    outcome_score: float | None = None
    supersedes_id: UUID | None = None
    content_hash: str = ""
    agent_context: dict[str, Any] = Field(default_factory=dict)
    api_key_id: UUID | None = None
    valid_from: datetime
    valid_to: datetime | None = None
    transaction_time: datetime
    alternatives: list[Alternative] = Field(default_factory=list)
    evidence: list[Evidence] = Field(default_factory=list)
    supersession_velocity_hours: float | None = None
    precedent_citation_count: int = 0
    conflict_fate: ConflictFate = Field(default_factory=lambda: ConflictFate())


class Alternative(BaseModel):
    """An option considered for a decision."""

    id: UUID
    decision_id: UUID
    label: str
    rejection_reason: str | None = None
    metadata: dict[str, Any] = Field(default_factory=dict)
    created_at: datetime


class Evidence(BaseModel):
    """Supporting information for a decision."""

    id: UUID
    decision_id: UUID
    org_id: UUID
    source_type: str
    source_uri: str | None = None
    content: str
    relevance_score: float | None = None
    metrics: dict[str, float] | None = None
    metadata: dict[str, Any] = Field(default_factory=dict)
    created_at: datetime


class ConflictKind(str, Enum):
    cross_agent = "cross_agent"
    self_contradiction = "self_contradiction"


class _ConflictFields(BaseModel):
    id: UUID
    agent_a: str
    agent_b: str
    outcome_a: str
    outcome_b: str
    detected_at: datetime
    scoring_method: str = ""
    explanation: str | None = None
    category: str | None = None
    severity: str | None = None
    status: str = "open"
    winning_decision_id: UUID | None = None
    disputed_question: str | None = None
    reopens_resolution_id: UUID | None = None


class ConciseConflict(_ConflictFields):
    decision_a_id: UUID | None = None
    decision_b_id: UUID | None = None
    consensus_note: str | None = None


class DecisionConflict(_ConflictFields):
    """A detected conflict between two decisions."""

    conflict_kind: ConflictKind
    decision_a_id: UUID
    decision_b_id: UUID
    org_id: UUID
    run_a: UUID
    run_b: UUID
    decision_type: str
    decision_type_a: str | None = None
    decision_type_b: str | None = None
    confidence_a: float
    confidence_b: float
    reasoning_a: str | None = None
    reasoning_b: str | None = None
    decided_at_a: datetime
    decided_at_b: datetime
    topic_similarity: float | None = None
    outcome_divergence: float | None = None
    significance: float | None = None
    resolved_by: str | None = None
    resolved_at: datetime | None = None
    resolution_note: str | None = None
    relationship: str | None = None
    confidence_weight: float | None = None
    temporal_decay: float | None = None
    resolution_decision_id: UUID | None = None
    group_id: UUID | None = None
    claim_text_a: str | None = None
    claim_text_b: str | None = None
    project_a: str | None = None
    project_b: str | None = None


class AgentRun(BaseModel):
    """An agent run — top-level execution context corresponding to an OTEL trace."""

    id: UUID
    agent_id: str
    org_id: UUID
    trace_id: str | None = None
    parent_run_id: UUID | None = None
    status: str
    metadata: dict[str, Any] = Field(default_factory=dict)
    started_at: datetime
    completed_at: datetime | None = None
    created_at: datetime


class AgentEvent(BaseModel):
    """An append-only event in the event log."""

    id: UUID
    run_id: UUID
    org_id: UUID
    event_type: str
    sequence_num: int
    occurred_at: datetime
    agent_id: str
    payload: dict[str, Any] = Field(default_factory=dict)
    created_at: datetime


class Agent(BaseModel):
    """An agent identity with role assignment."""

    id: UUID
    agent_id: str
    org_id: UUID
    name: str
    role: str
    email: str | None = None
    tags: list[str] = Field(default_factory=list)
    metadata: dict[str, Any] = Field(default_factory=dict)
    created_at: datetime
    updated_at: datetime
    last_seen: datetime | None = None


class Grant(BaseModel):
    """A fine-grained access grant between agents."""

    id: UUID
    org_id: UUID | None = None
    grantor_id: UUID
    grantee_id: UUID
    resource_type: str
    resource_id: str | None = None
    permission: str
    expires_at: datetime | None = None
    granted_at: datetime


class HealthResponse(BaseModel):
    """Response from GET /health."""

    status: str
    version: str
    postgres: str
    qdrant: str = ""
    buffer_depth: int = 0
    buffer_status: str = ""
    sse_broker: str = ""
    uptime_seconds: int


class SubscriptionEvent(BaseModel):
    """A single event from the SSE subscribe stream."""

    event_type: str
    data: dict[str, Any]


# --- Request types ---


class TraceBinding(BaseModel):
    """A declared parameter value for exact conflict detection."""

    parameter: str
    value: str


class TraceRequest(BaseModel):
    """Request body for recording a decision."""

    decision_type: str
    outcome: str
    confidence: float = Field(ge=0.0, le=1.0)
    reasoning: str | None = None
    alternatives: list[TraceAlternative] = Field(default_factory=list)
    evidence: list[TraceEvidence] = Field(default_factory=list)
    bindings: list[TraceBinding] = Field(default_factory=list)
    precedent_ref: UUID | None = None
    precedent_reason: str | None = None
    supersedes_id: UUID | None = None
    trace_id: str | None = None
    metadata: dict[str, Any] = Field(default_factory=dict)
    context: dict[str, Any] = Field(default_factory=dict)


class TraceAlternative(BaseModel):
    """An alternative in a trace request."""

    label: str
    rejection_reason: str | None = None


class TraceEvidence(BaseModel):
    """Evidence in a trace request."""

    source_type: str
    source_uri: str | None = None
    content: str = ""
    relevance_score: float | None = None
    metrics: dict[str, float] | None = None

    @model_validator(mode="after")
    def _validate_content_and_metrics(self) -> TraceEvidence:
        if self.source_type == "metrics":
            if not self.metrics:
                raise ValueError("metrics field is required when source_type is 'metrics'")
        else:
            if not self.content:
                raise ValueError(
                    f"content is required when source_type is '{self.source_type}' "
                    f"(only source_type='metrics' may omit content)"
                )
            if self.metrics:
                raise ValueError("metrics field is only allowed when source_type is 'metrics'")
        return self


class TimeRange(BaseModel):
    """Time range for query filters."""

    model_config = {"populate_by_name": True}

    from_: datetime | None = Field(default=None, alias="from")
    to: datetime | None = None


class QueryFilters(BaseModel):
    """Structured filters for decision queries."""

    agent_id: list[str] | None = None
    run_id: UUID | None = None
    decision_type: str | None = None
    confidence_min: float | None = Field(default=None, ge=0.0, le=1.0)
    outcome: str | None = None
    time_range: TimeRange | None = None
    session_id: str | None = None
    tool: str | None = None
    model: str | None = None
    project: str | None = None


class CheckRequest(BaseModel):
    """Request for checking precedents before making a decision."""

    decision_type: str
    query: str | None = None
    agent_id: str | None = None
    project: str | None = None
    limit: int = Field(default=5, ge=1, le=100)
    format: str | None = None  # "full" (default) or "concise"


class CreateRunRequest(BaseModel):
    """Request body for creating an agent run."""

    trace_id: str | None = None
    parent_run_id: UUID | None = None
    metadata: dict[str, Any] = Field(default_factory=dict)


class EventInput(BaseModel):
    """A single event to append to a run."""

    event_type: str
    occurred_at: datetime | None = None
    payload: dict[str, Any] = Field(default_factory=dict)


class CompleteRunRequest(BaseModel):
    """Request body for completing an agent run."""

    status: str
    metadata: dict[str, Any] = Field(default_factory=dict)


class CreateAgentRequest(BaseModel):
    """Request body for creating an agent (admin-only)."""

    agent_id: str
    name: str
    role: str
    api_key: str
    tags: list[str] = Field(default_factory=list)
    metadata: dict[str, Any] = Field(default_factory=dict)


class CreateGrantRequest(BaseModel):
    """Request body for creating an access grant."""

    grantee_agent_id: str
    resource_type: str
    resource_id: str | None = None
    permission: str
    expires_at: str | None = None


class TemporalQueryRequest(BaseModel):
    """Request body for a temporal (point-in-time) query."""

    as_of: datetime
    filters: QueryFilters = Field(default_factory=QueryFilters)


# --- Response types ---


class TraceResponse(BaseModel):
    """Response from recording a decision."""

    run_id: UUID
    decision_id: UUID
    event_count: int = 0
    embedding_skipped: bool = False
    warnings: list[str] = Field(default_factory=list)
    confidence_adjusted: bool = False
    original_confidence: float | None = None
    stored_confidence: float | None = None
    confidence_reasons: list[str] = Field(default_factory=list)


class _ResolutionFields(BaseModel):
    decision_type: str
    winning_decision_id: UUID
    winning_agent: str
    winning_outcome: str
    winner_warning: str | None = None
    losing_agent: str
    losing_outcome: str
    explanation: str | None = None
    resolution_note: str | None = None
    resolved_at: datetime


class ConciseResolution(_ResolutionFields):
    conflict_id: UUID | None = None


class ConflictResolution(_ResolutionFields):
    """Summarises a resolved conflict: which approach prevailed and which was rejected."""

    id: UUID


class SupersedesSuggestion(BaseModel):
    """Detector-inferred latent supersedes_id link surfaced by ``akashi_check``.

    To confirm, re-trace the superseding decision with ``supersedes_id`` set to
    ``superseded_id``; the server records the confirmed link and retires the
    suggestion atomically. To dismiss, take no action — the retention loop
    prunes stale suggestions.
    """

    superseding_id: UUID
    superseded_id: UUID
    suggested_by: str
    confidence: float | None = None
    reason: str = ""
    recorded_at: datetime
    superseding_outcome: str | None = None
    superseded_outcome: str | None = None


class _CheckFields(BaseModel):
    has_precedent: bool
    partial_match: bool = False
    conflicts_unavailable: bool = False
    scoring_warning: str | None = None
    supersedes_suggestions: list[SupersedesSuggestion] = Field(default_factory=list)


class ConciseCheckResponse(_CheckFields):
    """Compact check with citation guidance. A hint still requires verification."""

    decisions: list[ConciseDecision]
    recent_activity: list[ConciseDecision] = Field(default_factory=list)
    conflicts: list[ConciseConflict] = Field(default_factory=list)
    prior_resolutions: list[ConciseResolution] = Field(default_factory=list)
    summary: str
    action_needed: bool
    relevant_count: int
    precedent_ref_hint: UUID | None = None


class CheckResponse(_CheckFields):
    """Response from a precedent check."""

    decisions: list[Decision]
    recent_activity: list[Decision] = Field(default_factory=list)
    conflicts: list[DecisionConflict] = Field(default_factory=list)
    prior_resolutions: list[ConflictResolution] = Field(default_factory=list)

    @model_validator(mode="before")
    @classmethod
    def _empty_decisions(cls, data: Any) -> Any:
        # A search without matches can return a nil Go slice as JSON null.
        match data:
            case {"has_precedent": False, "decisions": None}:
                return {**data, "decisions": []}
        return data


class QueryResponse(BaseModel):
    """Response from a structured query."""

    decisions: list[Decision] = Field(default_factory=list)
    total: int = 0
    has_more: bool = False
    limit: int = 0
    offset: int = 0


class SearchResult(BaseModel):
    """A decision with its similarity score."""

    decision: Decision
    similarity_score: float
    qdrant_rank: int | None = None


class SearchResponse(BaseModel):
    """Response from a semantic search."""

    results: list[SearchResult]
    total: int


class GetRunResponse(BaseModel):
    """Response from GET /v1/runs/{run_id} — includes run, events, and decisions."""

    run: AgentRun
    events: list[AgentEvent] = Field(default_factory=list)
    decisions: list[Decision] = Field(default_factory=list)


class VerifyResponse(BaseModel):
    """Response from GET /v1/verify/{decision_id} — integrity verification."""

    decision_id: UUID
    status: str = ""
    verified: bool | None = None
    valid: bool | None = None
    content_hash: str | None = None
    message: str | None = None
    retracted_at: str | None = None
    original_hash: str | None = None
    erased_at: datetime | None = None
    erased_by: str | None = None


class RevisionsResponse(BaseModel):
    """Response from GET /v1/decisions/{decision_id}/revisions — revision chain."""

    decision_id: UUID
    revisions: list[Decision]
    count: int


# --- Assessment types (spec 29) ---


class AssessOutcome(str, Enum):
    """The verdict an assessor records for a prior decision."""

    correct = "correct"
    incorrect = "incorrect"
    partially_correct = "partially_correct"


class AssessRequest(BaseModel):
    """Request body for recording an outcome assessment."""

    outcome: AssessOutcome
    notes: str | None = None


class AssessResponse(BaseModel):
    """Response from POST /v1/decisions/{id}/assess and a list element from GET /v1/decisions/{id}/assessments."""

    id: UUID
    decision_id: UUID
    org_id: UUID
    assessor_agent_id: str
    outcome: AssessOutcome
    notes: str | None = None
    source: str = ""
    created_at: datetime


# --- Phase 2: Decision & conflict management types ---


class ConflictRecommendation(BaseModel):
    suggested_winner: UUID
    reasons: list[str] = Field(default_factory=list)
    confidence: float


class ConflictDetail(DecisionConflict):
    """Extends DecisionConflict with detail-only fields. Server uses anonymous embed so all fields are at top level."""

    recommendation: ConflictRecommendation | None = None
    reopens_resolution: ConflictResolution | None = None


class LineageEntry(BaseModel):
    id: UUID
    run_id: UUID | None = None
    decision_type: str
    outcome: str
    confidence: float
    agent_id: str
    project: str | None = None
    created_at: datetime | None = None
    valid_from: datetime
    valid_to: datetime | None = None


class LineageResponse(BaseModel):
    decision_id: UUID
    preceded_by: LineageEntry | None = None
    cited_by: list[LineageEntry] = Field(default_factory=list)
    cited_by_has_more: bool = False


class TimelineDecisionSummary(BaseModel):
    id: UUID
    agent_id: str
    decision_type: str
    outcome: str
    confidence: float
    project: str = ""
    created_at: datetime


class TimelineBucket(BaseModel):
    bucket: str
    decision_count: int = 0
    avg_confidence: float = 0.0
    decision_types: dict[str, int] = Field(default_factory=dict)
    agents: dict[str, int] = Field(default_factory=dict)
    conflict_count: int = 0
    top_decisions: list[TimelineDecisionSummary] = Field(default_factory=list)


class TimelineResponse(BaseModel):
    granularity: str
    buckets: list[TimelineBucket] = Field(default_factory=list)
    projects: list[str] = Field(default_factory=list)


class FacetsResponse(BaseModel):
    types: list[str] = Field(default_factory=list)
    projects: list[str] = Field(default_factory=list)


class EraseDecisionResponse(BaseModel):
    decision_id: UUID
    erased_at: datetime
    original_hash: str
    erased_hash: str
    alternatives_erased: int = 0
    evidence_erased: int = 0
    claims_erased: int = 0


class ConflictStatusUpdate(BaseModel):
    status: str  # "resolved" or "false_positive"
    resolution_note: str | None = None
    winning_decision_id: UUID | None = None
    false_positive_label: str | None = None
    cascade: bool | None = None  # False applies the winner only to this conflict.


class ConflictResolutionNoteUpdate(BaseModel):
    resolution_note: str


class AdjudicateConflictRequest(BaseModel):
    outcome: str
    reasoning: str | None = None
    decision_type: str | None = None
    winning_decision_id: UUID | None = None
    supersedes: list[UUID] = Field(default_factory=list)
    cascade: bool | None = None  # False applies the winner only to this conflict.


class ResolveConflictGroupRequest(BaseModel):
    status: str  # "resolved" or "false_positive"
    resolution_note: str | None = None
    winning_agent: str | None = None
    false_positive_label: str | None = None


class ResolveConflictGroupResponse(BaseModel):
    group_id: UUID
    status: str
    resolved: int


class ConflictGroup(BaseModel):
    id: UUID
    org_id: UUID
    agent_a: str
    agent_b: str
    conflict_kind: ConflictKind
    decision_type: str
    group_topic: str = ""
    first_detected_at: datetime
    last_detected_at: datetime
    conflict_count: int = 0
    open_count: int = 0
    times_reopened: int = 0
    representative: DecisionConflict | None = None
    open_conflicts: list[DecisionConflict] = Field(default_factory=list)


class TimePeriod(BaseModel):
    """Defines the start and end of an analytics window."""

    start: datetime
    end: datetime


class ConflictAnalyticsSummary(BaseModel):
    total_detected: int = 0
    total_resolved: int = 0
    mean_time_to_resolution_hours: float | None = None
    false_positive_rate: float = 0.0


class ConflictAgentPairStats(BaseModel):
    agent_a: str
    agent_b: str
    count: int = 0
    open: int = 0
    resolved: int = 0


class ConflictTypeStats(BaseModel):
    decision_type: str
    count: int = 0
    avg_significance: float = 0.0


class ConflictSeverityStats(BaseModel):
    severity: str
    count: int = 0


class ConflictTrendPoint(BaseModel):
    date: str
    detected: int = 0
    resolved: int = 0


class ConflictAnalyticsResponse(BaseModel):
    period: TimePeriod
    summary: ConflictAnalyticsSummary = Field(default_factory=ConflictAnalyticsSummary)
    by_agent_pair: list[ConflictAgentPairStats] = Field(default_factory=list)
    by_decision_type: list[ConflictTypeStats] = Field(default_factory=list)
    by_severity: list[ConflictSeverityStats] = Field(default_factory=list)
    trend: list[ConflictTrendPoint] = Field(default_factory=list)


# --- Phase 3: Admin & configuration types ---


class APIKey(BaseModel):
    id: UUID
    prefix: str
    agent_id: str
    org_id: UUID | None = None
    label: str = ""
    created_by: str = ""
    created_at: datetime
    last_used_at: datetime | None = None
    expires_at: datetime | None = None
    revoked_at: datetime | None = None


class APIKeyWithRawKey(BaseModel):
    """Flattened: server uses anonymous embed, so all APIKey fields are at top level."""

    id: UUID
    prefix: str
    agent_id: str
    org_id: UUID | None = None
    label: str = ""
    created_by: str = ""
    created_at: datetime
    last_used_at: datetime | None = None
    expires_at: datetime | None = None
    revoked_at: datetime | None = None
    raw_key: str


class CreateKeyRequest(BaseModel):
    agent_id: str
    label: str = ""
    expires_at: str | None = None


class RotateKeyResponse(BaseModel):
    new_key: APIKeyWithRawKey
    revoked_key_id: UUID


class ConflictResolutionPolicy(BaseModel):
    """Auto-resolution policy for an org's conflicts."""

    auto_resolve_after_days: int = 7
    auto_resolve_winner: str = "recency"  # recency, confidence, consensus
    auto_resolve_max_severity: str = "medium"  # low, medium, high, critical
    never_auto_resolve_severities: list[str] = Field(default_factory=list)
    reopened_resolution_policy: str = "escalate"


class OrgSettingsData(BaseModel):
    """Response/request payload for org settings endpoints."""

    conflict_resolution: ConflictResolutionPolicy | None = None


class RetentionHold(BaseModel):
    model_config = ConfigDict(populate_by_name=True)

    id: UUID
    org_id: UUID
    reason: str
    hold_from: datetime = Field(alias="from")
    hold_to: datetime = Field(alias="to")
    decision_types: list[str] = Field(default_factory=list)
    agent_ids: list[str] = Field(default_factory=list)
    created_by: str = ""
    created_at: datetime
    released_at: datetime | None = None


class RetentionPolicy(BaseModel):
    retention_days: int | None = None
    retention_exclude_types: list[str] = Field(default_factory=list)
    last_run: datetime | None = None
    last_run_deleted: int | None = None
    next_run: datetime | None = None
    holds: list[RetentionHold] = Field(default_factory=list)


class SetRetentionRequest(BaseModel):
    retention_days: int
    retention_exclude_types: list[str] = Field(default_factory=list)


class PurgeCounts(BaseModel):
    decisions: int = 0
    alternatives: int = 0
    evidence: int = 0
    claims: int = 0
    assessments: int = 0
    events: int = 0


class PurgeRequest(BaseModel):
    before: datetime
    decision_type: str | None = None
    agent_id: str | None = None
    dry_run: bool = True


class PurgeResponse(BaseModel):
    dry_run: bool
    would_delete: PurgeCounts | None = None
    deleted: PurgeCounts | None = None


class CreateHoldRequest(BaseModel):
    model_config = ConfigDict(populate_by_name=True)

    reason: str
    from_time: datetime = Field(alias="from")
    to_time: datetime = Field(alias="to")
    decision_types: list[str] = Field(default_factory=list)
    agent_ids: list[str] = Field(default_factory=list)


class ProjectLink(BaseModel):
    id: UUID
    org_id: UUID
    project_a: str
    project_b: str
    link_type: str = ""
    created_by: str = ""
    created_at: datetime


class CreateProjectLinkRequest(BaseModel):
    project_a: str
    project_b: str
    link_type: str = "conflict_scope"


class IntegrityViolation(BaseModel):
    id: UUID
    decision_id: UUID
    org_id: UUID
    expected_hash: str
    actual_hash: str
    detected_at: datetime


class IntegrityViolationsResponse(BaseModel):
    violations: list[IntegrityViolation] = Field(default_factory=list)
    count: int = 0


class TraceHealthCompleteness(BaseModel):
    total_decisions: int = 0
    avg_completeness: float = 0.0
    below_half: int = 0
    below_third: int = 0
    with_reasoning: int = 0
    reasoning_pct: float = 0.0
    with_alternatives: int = 0
    alternatives_pct: float = 0.0


class TraceHealthEvidence(BaseModel):
    total_decisions: int = 0
    total_records: int = 0
    avg_per_decision: float = 0.0
    with_evidence: int = 0
    without_evidence: int = 0
    coverage_pct: float = 0.0


class TraceHealthConflicts(BaseModel):
    total_groups: int = 0
    open_groups: int = 0
    total_individual: int = 0
    open_individual: int = 0
    resolved: int = 0
    false_positive: int = 0
    resolved_pct: float = 0.0


class TraceHealthResponse(BaseModel):
    status: str = ""
    completeness: TraceHealthCompleteness | None = None
    evidence: TraceHealthEvidence | None = None
    conflicts: TraceHealthConflicts | None = None
    outcome_signals: dict[str, Any] | None = None
    confidence_distribution: dict[str, Any] | None = None
    high_conf_outcome_signals: dict[str, Any] | None = None
    confidence_calibration: dict[str, Any] | None = None
    decision_type_distribution: list[dict[str, Any]] | None = None
    completeness_by_type: list[dict[str, Any]] | None = None
    gaps: list[str] = Field(default_factory=list)


class UsageByKey(BaseModel):
    key_id: UUID
    prefix: str = ""
    label: str = ""
    agent_id: str = ""
    decisions: int = 0


class UsageByAgent(BaseModel):
    agent_id: str
    decisions: int = 0


class UsageResponse(BaseModel):
    org_id: UUID
    period: str = ""
    total_decisions: int = 0
    by_key: list[UsageByKey] = Field(default_factory=list)
    by_agent: list[UsageByAgent] = Field(default_factory=list)


class ScopedTokenRequest(BaseModel):
    as_agent_id: str
    expires_in: int = 300


class ScopedTokenResponse(BaseModel):
    token: str
    expires_at: datetime
    as_agent_id: str
    scoped_by: str


class SignupRequest(BaseModel):
    org_name: str
    agent_id: str
    email: str


class MCPConfigInfo(BaseModel):
    url: str = ""
    header: str = ""


class SignupResponse(BaseModel):
    org_id: UUID
    org_slug: str = ""
    agent_id: str
    api_key: str
    mcp_config: MCPConfigInfo | None = None


class ConfigResponse(BaseModel):
    search_enabled: bool


# --- Phase 4: Agent, grant, session types ---


class UpdateAgentRequest(BaseModel):
    name: str | None = None
    metadata: dict[str, Any] | None = None


class AgentStats(BaseModel):
    decision_count: int = 0
    last_decision_at: datetime | None = None
    avg_confidence: float = 0.0
    conflict_rate: float = 0.0


class AgentStatsResponse(BaseModel):
    agent_id: str
    stats: AgentStats


class SessionSummary(BaseModel):
    started_at: datetime | None = None
    ended_at: datetime | None = None
    duration_secs: float = 0.0
    decision_types: dict[str, int] = Field(default_factory=dict)
    avg_confidence: float = 0.0


class SessionViewResponse(BaseModel):
    session_id: UUID
    decisions: list[Decision] = Field(default_factory=list)
    decision_count: int = 0
    summary: SessionSummary = Field(default_factory=SessionSummary)


# --- Admin: conflict validation, evaluation, and labels ---


class ValidatePairRequest(BaseModel):
    outcome_a: str
    outcome_b: str
    type_a: str = ""
    type_b: str = ""
    agent_a: str = ""
    agent_b: str = ""
    reasoning_a: str = ""
    reasoning_b: str = ""
    project_a: str = ""
    project_b: str = ""
    topic_similarity: float = 0.0


class ValidatePairResponse(BaseModel):
    relationship: str  # contradiction, supersession, complementary, refinement, unrelated
    category: str  # factual, assessment, strategic, temporal
    severity: str  # critical, high, medium, low
    explanation: str


class ConflictEvalMetrics(BaseModel):
    total_pairs: int = 0
    errors: int = 0
    relationship_accuracy: float = 0.0
    conflict_precision: float = 0.0
    conflict_recall: float = 0.0
    conflict_f1: float = 0.0
    true_positives: int = 0
    false_positives: int = 0
    true_negatives: int = 0
    false_negatives: int = 0
    relationship_hits: int = 0


class ConflictEvalResult(BaseModel):
    label: str = ""
    expected_relationship: str = ""
    actual_relationship: str = ""
    correct: bool = False
    conflict_expected: bool = False
    conflict_actual: bool = False
    explanation: str = ""
    error: str = ""


class ConflictEvalResponse(BaseModel):
    metrics: ConflictEvalMetrics = Field(default_factory=ConflictEvalMetrics)
    results: list[ConflictEvalResult] = Field(default_factory=list)


class UpsertConflictLabelRequest(BaseModel):
    label: str  # genuine, related_not_contradicting, unrelated_false_positive
    notes: str = ""


class ConflictLabelRecord(BaseModel):
    scored_conflict_id: UUID
    org_id: UUID
    label: str
    labeled_by: str
    labeled_at: datetime
    notes: str = ""


class ConflictLabelCounts(BaseModel):
    genuine: int = 0
    related_not_contradicting: int = 0
    unrelated_false_positive: int = 0
    total: int = 0


class ListConflictLabelsResponse(BaseModel):
    labels: list[ConflictLabelRecord] = Field(default_factory=list)
    counts: ConflictLabelCounts = Field(default_factory=ConflictLabelCounts)


class ScorerMetrics(BaseModel):
    precision: float = 0.0
    true_positives: int = 0
    false_positives: int = 0
    total_labeled: int = 0


class ScorerEvalResponse(ScorerMetrics):
    by_scoring_method: dict[str, ScorerMetrics] = Field(default_factory=dict)
    message: str = ""


class PendingAssessment(BaseModel):
    decision_id: UUID
    run_id: UUID
    agent_id: str
    decision_type: str
    outcome: str
    confidence: float
    project: str | None = None
    created_at: datetime
    valid_from: datetime
    age_hours: float | None = None


class PendingAssessmentsResponse(BaseModel):
    decisions: list[PendingAssessment] = Field(default_factory=list)
    count: int = 0


class ResolutionPreviewRelated(BaseModel):
    conflict_id: UUID
    decision_a_id: UUID
    decision_b_id: UUID
    agent_a: str
    agent_b: str
    outcome_a: str
    outcome_b: str
    question: str | None = None
    winning_decision_id: UUID | None = None
    similarity_a: float | None = None
    similarity_b: float | None = None


class ResolutionPreview(BaseModel):
    token: str
    related: list[ResolutionPreviewRelated] = Field(default_factory=list)


class ReviewRecord(BaseModel):
    id: UUID
    mode: str
    conflict_id: UUID
    question: str | None = None
    active_ms: int = 0
    resolution_ms: int | None = None
    reviewed_at: datetime
    undone_at: datetime | None = None
    count: int = 0
    changed: int = 0
    reopened: bool = False
    confirmed: bool = False
    synthesis: bool = False


class UndoReviewResponse(BaseModel):
    reopened: int = 0
    skipped: int = 0


class MerkleProofStep(BaseModel):
    hash: str
    position: str


class IntegrityProofResponse(BaseModel):
    decision_id: UUID
    content_hash: str
    proof_id: UUID
    root_hash: str
    batch_start: datetime
    batch_end: datetime
    proof_path: list[MerkleProofStep] = Field(default_factory=list)
    verified: bool = False

package model

import (
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
)

// ComputeConsensusWeight returns the consensus weight for a decision given
// its agreement and conflict counts. Returns nil when both are zero (no data).
// Formula: 0.5 + 0.5 × (agreements / max(1, agreements + conflicts)), range [0.5, 1.0].
func ComputeConsensusWeight(agreementCount, conflictCount int) *float64 {
	total := agreementCount + conflictCount
	if total == 0 {
		return nil
	}
	cw := 0.5 + 0.5*float64(agreementCount)/float64(total)
	cw = math.Round(cw*1000) / 1000 // 3 decimal places
	return &cw
}

// ErasedSentinel replaces scrubbed text. Erasure does not set valid_to.
const ErasedSentinel = "[erased]"

// Decision is a first-class decision entity with bi-temporal modeling.
// Created from DecisionMade events and revised via DecisionRevised events.
type Decision struct {
	ID               uuid.UUID        `json:"id"`
	RunID            uuid.UUID        `json:"run_id"`
	AgentID          string           `json:"agent_id"`
	OrgID            uuid.UUID        `json:"org_id"`
	DecisionType     string           `json:"decision_type"`
	Outcome          string           `json:"outcome"`
	Confidence       float32          `json:"confidence"`
	Reasoning        *string          `json:"reasoning,omitempty"`
	Embedding        *pgvector.Vector `json:"-"`
	OutcomeEmbedding *pgvector.Vector `json:"-"` // Outcome-only embedding for semantic conflict detection.
	Metadata         map[string]any   `json:"metadata"`

	// CompletenessScore (0.0-1.0) measures trace completeness at write time:
	// whether the agent provided reasoning, alternatives, evidence, etc.
	// It does NOT measure whether the decision was correct or adopted.
	CompletenessScore float32 `json:"completeness_score"`

	// OutcomeScore (0.0-1.0) includes historical automatic assessments.
	// Computed from decision_assessments: (correct + 0.5*partial) / total.
	// nil when no assessments exist. Updated on each new assessment.
	OutcomeScore *float32 `json:"outcome_score,omitempty"`

	// Precedent reference: decision that influenced this one.
	PrecedentRef    *uuid.UUID `json:"precedent_ref,omitempty"`
	PrecedentReason *string    `json:"precedent_reason,omitempty"`

	// Revision chain: ID of the decision this one supersedes.
	SupersedesID *uuid.UUID `json:"supersedes_id,omitempty"`

	// Tamper-evident SHA-256 content hash of canonical decision fields.
	ContentHash string `json:"content_hash,omitempty"`

	// Bi-temporal columns.
	ValidFrom       time.Time  `json:"valid_from"`
	ValidTo         *time.Time `json:"valid_to,omitempty"`
	TransactionTime time.Time  `json:"transaction_time"`

	CreatedAt time.Time `json:"created_at"`

	// Composite agent identity (Spec 31): multi-dimensional trace attribution.
	SessionID    *uuid.UUID     `json:"session_id,omitempty"`
	AgentContext map[string]any `json:"agent_context,omitempty"`

	// First-class attribution columns (migration 048/052): indexed fast-path for
	// the three most-filtered context fields. Auto-computed from agent_context
	// by generated columns; nil when the context fields were not provided.
	Tool    *string `json:"tool,omitempty"`
	Model   *string `json:"model,omitempty"`
	Project *string `json:"project,omitempty"`

	// API key attribution: which managed key authenticated this decision.
	APIKeyID *uuid.UUID `json:"api_key_id,omitempty"`

	// Joined data (populated by queries, not stored in decisions table).
	Alternatives []Alternative `json:"alternatives,omitempty"`

	// Bindings (migration 109): named parameters this decision sets, and the
	// values it sets them to. Optional. Two decisions binding the same
	// parameter to different values are in exact conflict, found by join rather
	// than by the LLM judge — see internal/model/binding.go.
	Bindings []Binding  `json:"bindings,omitempty"`
	Evidence []Evidence `json:"evidence,omitempty"`

	// AgreementCount counts distinct other agents with similar outcomes in the project.
	// This is a similarity signal. Only an explicit assessment expresses approval.
	// Returns 0 for decisions without embeddings.
	AgreementCount int `json:"agreement_count"`
	ConflictCount  int `json:"conflict_count"`

	// ConsensusWeight (Spec 34): [0.5, 1.0], computed from agreement/conflict ratio.
	// Only present on GET /v1/decisions/{id} (detail view), not list endpoints.
	// nil when no agreements or conflicts exist.
	ConsensusWeight *float64 `json:"consensus_weight,omitempty"`

	// Outcome signals (Spec 35): temporal, graph, and fate signals computed at query time.
	SupersessionVelocityHours *float64     `json:"supersession_velocity_hours"`
	PrecedentCitationCount    int          `json:"precedent_citation_count"`
	ConflictFate              ConflictFate `json:"conflict_fate"`
	// PendingReplacement blocks automatic citations even when the counterpart
	// is outside the visible page. Do not expose hidden relationships.
	PendingReplacement bool `json:"-"`
	// A hidden open conflict or loss blocks citation without exposing the pair.
	ConflictCitationBlocked bool `json:"-"`

	// Explicit outcome feedback (Spec 29): assessment counts from agents who
	// observed whether this decision turned out to be correct.
	AssessmentSummary *AssessmentSummary `json:"assessment_summary,omitempty"`
	// A failed lookup must be distinguishable from no direct feedback.
	AssessmentUnavailable bool `json:"assessment_unavailable,omitempty"`
}

// Alternative represents an option considered for a decision. Immutable.
type Alternative struct {
	ID              uuid.UUID      `json:"id"`
	DecisionID      uuid.UUID      `json:"decision_id"`
	Label           string         `json:"label"`
	RejectionReason *string        `json:"rejection_reason,omitempty"`
	Metadata        map[string]any `json:"metadata"`
	CreatedAt       time.Time      `json:"created_at"`
}

// SourceType enumerates valid evidence source types.
type SourceType string

const (
	SourceDocument     SourceType = "document"
	SourceAPIResponse  SourceType = "api_response"
	SourceUserInput    SourceType = "user_input"
	SourceSearchResult SourceType = "search_result"
	SourceToolOutput   SourceType = "tool_output"
	SourceMemory       SourceType = "memory"
	SourceMetrics      SourceType = "metrics"
)

// Evidence represents supporting information for a decision. Immutable.
type Evidence struct {
	ID             uuid.UUID          `json:"id"`
	DecisionID     uuid.UUID          `json:"decision_id"`
	OrgID          uuid.UUID          `json:"org_id"`
	SourceType     SourceType         `json:"source_type"`
	SourceURI      *string            `json:"source_uri,omitempty"`
	Content        string             `json:"content"`
	RelevanceScore *float32           `json:"relevance_score,omitempty"`
	Metrics        map[string]float64 `json:"metrics,omitempty"`
	Embedding      *pgvector.Vector   `json:"-"`
	Metadata       map[string]any     `json:"metadata"`
	CreatedAt      time.Time          `json:"created_at"`
}

// ConflictFate tracks how a decision fared in resolved conflict pairs.
type ConflictFate struct {
	// OverriddenBy is set only for a single recorded loss. Never serialize it:
	// the other decision may be outside the caller's grants or search scope.
	OverriddenBy     uuid.UUID `json:"-"`
	Won              int       `json:"won"`
	Lost             int       `json:"lost"`
	ResolvedNoWinner int       `json:"resolved_no_winner"`
}

// OutcomeSignals holds all computed outcome signal fields for a decision.
// None of these fields are stored — they are computed at query time.
type OutcomeSignals struct {
	SupersessionVelocityHours *float64
	PrecedentCitationCount    int
	ConflictFate              ConflictFate
	AgreementCount            int
	ConflictCount             int
}

// ConflictKind indicates whether a conflict is between agents or self-contradiction.
type ConflictKind string

const (
	ConflictKindCrossAgent        ConflictKind = "cross_agent"
	ConflictKindSelfContradiction ConflictKind = "self_contradiction"
)

// ValidConflictKinds is the set of recognized conflict_kind values.
var ValidConflictKinds = map[ConflictKind]bool{
	ConflictKindCrossAgent:        true,
	ConflictKindSelfContradiction: true,
}

// ValidConflictKind reports whether k is a recognized conflict kind.
func ValidConflictKind(k string) bool {
	return ValidConflictKinds[ConflictKind(k)]
}

// DecisionConflict represents a detected conflict between two decisions.
type DecisionConflict struct {
	ResolutionBatchID *uuid.UUID   `json:"resolution_batch_id,omitempty"`
	ID                uuid.UUID    `json:"id"`
	ConflictKind      ConflictKind `json:"conflict_kind"` // cross_agent or self_contradiction
	DecisionAID       uuid.UUID    `json:"decision_a_id"`
	DecisionBID       uuid.UUID    `json:"decision_b_id"`
	OrgID             uuid.UUID    `json:"org_id"`
	AgentA            string       `json:"agent_a"`
	AgentB            string       `json:"agent_b"`
	RunA              uuid.UUID    `json:"run_a"`
	RunB              uuid.UUID    `json:"run_b"`
	DecisionType      string       `json:"decision_type"` // Primary for filtering; equals DecisionTypeA
	DecisionTypeA     string       `json:"decision_type_a"`
	DecisionTypeB     string       `json:"decision_type_b"`
	OutcomeA          string       `json:"outcome_a"`
	OutcomeB          string       `json:"outcome_b"`
	ConfidenceA       float32      `json:"confidence_a"`
	ConfidenceB       float32      `json:"confidence_b"`
	ReasoningA        *string      `json:"reasoning_a,omitempty"`
	ReasoningB        *string      `json:"reasoning_b,omitempty"`
	DecidedAtA        time.Time    `json:"decided_at_a"`
	DecidedAtB        time.Time    `json:"decided_at_b"`
	DetectedAt        time.Time    `json:"detected_at"`
	TopicSimilarity   *float64     `json:"topic_similarity,omitempty"`
	OutcomeDivergence *float64     `json:"outcome_divergence,omitempty"`
	Significance      *float64     `json:"significance,omitempty"`
	ScoringMethod     string       `json:"scoring_method,omitempty"`
	Explanation       *string      `json:"explanation,omitempty"`

	// Conflict lifecycle fields: category, severity, and resolution state.
	Category       *string    `json:"category,omitempty"` // factual, assessment, strategic, temporal
	Severity       *string    `json:"severity,omitempty"` // critical, high, medium, low
	Status         string     `json:"status"`             // open, resolved, false_positive
	ResolvedBy     *string    `json:"resolved_by,omitempty"`
	ResolvedAt     *time.Time `json:"resolved_at,omitempty"`
	ResolutionNote *string    `json:"resolution_note,omitempty"`

	// Precision fields (migration 038).
	Relationship         *string    `json:"relationship,omitempty"`           // contradiction, supersession, complementary, refinement, unrelated
	ConfidenceWeight     *float64   `json:"confidence_weight,omitempty"`      // sqrt(confA * confB) scaling factor
	TemporalDecay        *float64   `json:"temporal_decay,omitempty"`         // exp(-lambda * daysBetween) scaling factor
	ResolutionDecisionID *uuid.UUID `json:"resolution_decision_id,omitempty"` // decision that resolved this conflict
	ResolutionAgent      string     `json:"-"`                                // current replacement owner for access checks

	// Winner (migration 046): which of the two decisions prevailed in resolution.
	WinningDecisionID *uuid.UUID `json:"winning_decision_id,omitempty"`

	// GroupID (migration 054): canonical conflict group this pair belongs to.
	// All pairwise conflicts between the same agents on the same decision_type share a group.
	GroupID *uuid.UUID `json:"group_id,omitempty"`

	// Claim fragments (migration 058): the specific claim texts that produced
	// the highest significance when claim-level scoring won. NULL when the
	// winning scoring method was not "claim".
	ClaimTextA *string `json:"claim_text_a,omitempty"`
	ClaimTextB *string `json:"claim_text_b,omitempty"`

	// DisputedQuestion (migration 108): the single question both decisions
	// answer differently, as named by the validator. The prompt requires it for
	// a contradiction verdict and the parser downgrades verdicts that cannot
	// supply one, so a non-nil value means a dispute was actually identified
	// rather than a pair merely scoring highly. Nil for every other relationship.
	DisputedQuestion *string `json:"disputed_question,omitempty"`

	// ReopensResolutionID (migration 067): links to the prior resolved conflict
	// whose winning side this new conflict contradicts. When set, the conflict
	// was auto-escalated to critical severity.
	ReopensResolutionID *uuid.UUID `json:"reopens_resolution_id,omitempty"`

	// ProjectA and ProjectB (migration 077): denormalized from decisions for
	// project-scoped conflict queries. A conflict where project_a="X" or
	// project_b="X" is relevant to project X.
	ProjectA *string `json:"project_a,omitempty"`
	ProjectB *string `json:"project_b,omitempty"`

	// EarliestPossibleAt is max(decision_a.transaction_time, decision_b.transaction_time).
	// A conflict cannot exist before both decisions exist. Used as first_detected_at
	// when creating a new conflict group, instead of now().
	// Not persisted — computed by the scorer and passed through to storage.
	EarliestPossibleAt *time.Time `json:"-"`
}

// ConflictGroup is a canonical conflict cluster scoped to a semantic topic
// within an (org, normalized-agent-pair, conflict-kind, decision-type) bucket.
// Multiple groups may exist for the same agent pair when they disagree about
// unrelated topics (e.g. "caching strategy" vs "API protocol").
type ConflictGroup struct {
	ID           uuid.UUID    `json:"id"`
	OrgID        uuid.UUID    `json:"org_id"`
	AgentA       string       `json:"agent_a"` // normalized: LEAST(agent_a, agent_b)
	AgentB       string       `json:"agent_b"` // normalized: GREATEST(agent_a, agent_b)
	ConflictKind ConflictKind `json:"conflict_kind"`
	DecisionType string       `json:"decision_type"`
	// GroupTopic is a human-readable label derived from the representative
	// conflict's outcome text (first 120 chars). Used for UI display.
	GroupTopic      *string   `json:"group_topic,omitempty"`
	FirstDetectedAt time.Time `json:"first_detected_at"`
	LastDetectedAt  time.Time `json:"last_detected_at"`
	// ConflictCount is the total number of pairwise conflicts in this group.
	ConflictCount int `json:"conflict_count"`
	// OpenCount is the number of pairwise conflicts with status open.
	OpenCount int `json:"open_count"`
	// Representative is the highest-significance conflict in the group.
	// Populated by ListConflictGroups; nil when the group has no scored pairs yet.
	Representative *DecisionConflict `json:"representative,omitempty"`
	// OpenConflicts contains all open pairwise conflicts in this group,
	// ordered by significance DESC. Populated by ListConflictGroups; nil when none exist.
	OpenConflicts []DecisionConflict `json:"open_conflicts,omitempty"`
	// TimesReopened (migration 067): how many times a conflict in this group
	// has contradicted the winning side of a prior resolved conflict.
	TimesReopened int `json:"times_reopened"`
}

// Recommendation is a lazily-computed suggestion for which decision should
// prevail in a conflict. Not stored; computed per-request from heuristic signals
// (confidence delta, recency, agent win rate, revision depth).
type Recommendation struct {
	SuggestedWinner uuid.UUID `json:"suggested_winner"`
	Reasons         []string  `json:"reasons"`
	Confidence      float64   `json:"confidence"`
}

// ConflictDetail extends DecisionConflict with computed fields that are too
// expensive for list views. Returned by GET /v1/conflicts/{id}.
type ConflictDetail struct {
	DecisionConflict
	Recommendation    *Recommendation     `json:"recommendation,omitempty"`
	ReopensResolution *ConflictResolution `json:"reopens_resolution,omitempty"`
}

// ConflictStatusUpdate is the request body for PATCH /v1/conflicts/{id}.
type ConflictStatusUpdate struct {
	Review         *ReviewInput `json:"review,omitempty"`
	Status         string       `json:"status"` // resolved, false_positive
	ResolutionNote *string      `json:"resolution_note,omitempty"`
	// WinningDecisionID identifies which side prevailed. Only valid when status is
	// "resolved"; must be decision_a_id or decision_b_id of the conflict.
	WinningDecisionID *uuid.UUID `json:"winning_decision_id,omitempty"`
	// Cascade allows similar conflicts in the group to inherit a winner.
	// Omission preserves the original API behavior.
	Cascade *bool `json:"cascade,omitempty"`
	// FalsePositiveLabel classifies why this conflict is a false positive.
	// "unrelated_false_positive" or "related_not_contradicting"; defaults to "unrelated_false_positive".
	FalsePositiveLabel *string `json:"false_positive_label,omitempty"`
}

// ConflictGroupResolveRequest is the request body for
// PATCH /v1/conflict-groups/{id}/resolve. It batch-resolves all open
// conflicts in a conflict group.
type ConflictGroupResolveRequest struct {
	Status         string  `json:"status"` // resolved or false_positive
	ResolutionNote *string `json:"resolution_note,omitempty"`
	// WinningAgent optionally declares the agent whose decisions prevail for
	// every conflict in the group. When set, each conflict's winning_decision_id
	// is set to the decision from this agent (decision_a or decision_b).
	WinningAgent *string `json:"winning_agent,omitempty"`
	// FalsePositiveLabel classifies why this group's conflicts are false positives.
	// "unrelated_false_positive" or "related_not_contradicting"; defaults to "unrelated_false_positive".
	FalsePositiveLabel *string `json:"false_positive_label,omitempty"`
}

// ConflictGroupResolveResult is the response body for
// PATCH /v1/conflict-groups/{id}/resolve.
type ConflictGroupResolveResult struct {
	GroupID  uuid.UUID `json:"group_id"`
	Status   string    `json:"status"`
	Resolved int       `json:"resolved"`
}

// AssessmentOutcome enumerates valid values for DecisionAssessment.Outcome.
type AssessmentOutcome string

const (
	AssessmentCorrect          AssessmentOutcome = "correct"
	AssessmentIncorrect        AssessmentOutcome = "incorrect"
	AssessmentPartiallyCorrect AssessmentOutcome = "partially_correct"
)

// Assessment source constants distinguish automatic from manual assessments.
const (
	AssessmentSourceManual       = "manual"
	AssessmentSourceSupersession = "supersession"
	AssessmentSourceConflict     = "conflict"
	AssessmentSourceCitation     = "citation"
)

// DecisionAssessment is explicit outcome feedback from an agent that observed
// whether a prior decision turned out to be correct. Immutable once written;
// an assessor can revise by upserting (same decision_id + assessor_agent_id).
type DecisionAssessment struct {
	ID              uuid.UUID         `json:"id"`
	DecisionID      uuid.UUID         `json:"decision_id"`
	OrgID           uuid.UUID         `json:"org_id"`
	AssessorAgentID string            `json:"assessor_agent_id"`
	Outcome         AssessmentOutcome `json:"outcome"`
	Notes           *string           `json:"notes,omitempty"`
	Source          string            `json:"source"`
	CreatedAt       time.Time         `json:"created_at"`
}

// AssessmentSummary is a precomputed count of assessments by outcome.
// Returned inline on GET /v1/decisions/{id} and in akashi_check responses.
type AssessmentSummary struct {
	Total            int `json:"total"`
	Correct          int `json:"correct"`
	Incorrect        int `json:"incorrect"`
	PartiallyCorrect int `json:"partially_correct"`
}

// NeedsReview keeps disputed and partial verdicts from endorsing the
// whole decision. Unassessed decisions carry no feedback either way.
func (summary *AssessmentSummary) NeedsReview() bool {
	return summary != nil && summary.Total > 0 && summary.Correct <= summary.Total/2
}

// OutcomeScore gives half credit for a partially correct decision. No
// assessment is distinct from an observed score of zero.
func (summary AssessmentSummary) OutcomeScore() *float32 {
	if summary.Total == 0 {
		return nil
	}
	score := float32(float64(summary.Correct)+0.5*float64(summary.PartiallyCorrect)) / float32(summary.Total)
	return &score
}

// AssessRequest is the request body for POST /v1/decisions/{id}/assess.
type AssessRequest struct {
	Outcome AssessmentOutcome `json:"outcome"`
	Notes   *string           `json:"notes,omitempty"`
}

// PendingAssessment is a decision past its outcome-assessment window with no
// recorded assessment from any source. Returned by GET /v1/decisions/pending-assessment
// and the akashi_pending_assessments MCP tool to surface decisions that should
// receive follow-up via akashi_assess. The 2.3% manual assessment rate observed
// in May 2026 is the gap this list closes.
type PendingAssessment struct {
	DecisionID   uuid.UUID `json:"decision_id"`
	AgentID      string    `json:"agent_id"`
	DecisionType string    `json:"decision_type"`
	Outcome      string    `json:"outcome"`
	Confidence   float32   `json:"confidence"`
	Project      *string   `json:"project,omitempty"`
	ValidFrom    time.Time `json:"valid_from"`
	AgeHours     float64   `json:"age_hours"`
}

// PendingAssessmentListResponse is the response body for
// GET /v1/decisions/pending-assessment.
type PendingAssessmentListResponse struct {
	Decisions []PendingAssessment `json:"decisions"`
	Count     int                 `json:"count"`
}

// DecisionErasure records that a decision's PII was scrubbed per GDPR Art. 17.
// The original content hash is preserved for forensic verification that the
// decision existed and was intentionally erased (vs. tampered with).
type DecisionErasure struct {
	ID           uuid.UUID `json:"id"`
	DecisionID   uuid.UUID `json:"decision_id"`
	OrgID        uuid.UUID `json:"org_id"`
	ErasedBy     string    `json:"erased_by"`
	OriginalHash string    `json:"original_hash"`
	ErasedHash   string    `json:"erased_hash"`
	Reason       string    `json:"reason"`
	ErasedAt     time.Time `json:"erased_at"`
}

// ReviewInput opts into a version-checked, reversible review.
type ReviewInput struct {
	ActiveMS     int    `json:"active_ms"`
	PreviewToken string `json:"preview_token,omitempty"`
}

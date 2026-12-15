package storage

// types.go holds type definitions, error sentinels, and constants that are
// referenced by the Store interface (store.go) and therefore must be available
// in both the full (PostgreSQL) build and the lite (SQLite) build. Crucially,
// this file does NOT import pgx, pgconn, or pgxpool — keeping cmd/akashi-local
// free from PostgreSQL compile-time dependencies (ADR-009).

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"

	"github.com/ashita-ai/akashi/internal/model"
)

// ---------------------------------------------------------------------------
// Conflict label types (shared between full and lite builds)
// ---------------------------------------------------------------------------

// ConflictLabel represents a ground truth label for a scored conflict.
type ConflictLabel struct {
	ScoredConflictID uuid.UUID
	OrgID            uuid.UUID
	Label            string // "genuine", "related_not_contradicting", "unrelated_false_positive"
	LabeledBy        string
	LabeledAt        time.Time
	Notes            *string
}

// ---------------------------------------------------------------------------
// Trace types (originally in trace.go)
// ---------------------------------------------------------------------------

// CreateTraceParams holds all data needed to create a complete decision trace
// within a single database transaction.
type CreateTraceParams struct {
	AgentID      string
	OrgID        uuid.UUID
	TraceID      *string
	Metadata     map[string]any
	Decision     model.Decision
	Alternatives []model.Alternative
	Bindings     []model.Binding
	Evidence     []model.Evidence
	SessionID    *uuid.UUID
	AgentContext map[string]any

	// AuditEntry, when non-nil, is inserted into mutation_audit_log inside the
	// same transaction. ResourceID is populated automatically from the generated
	// decision ID. This ensures the audit record is atomic with the trace —
	// if the tx rolls back, the audit entry never persists.
	AuditEntry *MutationAuditEntry
}

// AdjudicateConflictInTraceParams holds data needed for the conflict adjudication
// that should be committed atomically with the trace.
type AdjudicateConflictInTraceParams struct {
	// Granted is the caller's fresh grant set. Nil means unrestricted.
	Granted           map[string]bool
	Review            *ResolutionReview
	ConflictID        uuid.UUID
	ResolvedBy        string
	ResNote           *string
	Audit             MutationAuditEntry
	WinningDecisionID *uuid.UUID // optional; must be decision_a_id or decision_b_id if set
	SupersedesIDs     []uuid.UUID
	Relationship      string // "supersedes" or "reconciles"; defaults to "supersedes"
}

// ---------------------------------------------------------------------------
// Audit types (originally in audit.go)
// ---------------------------------------------------------------------------

// MutationAuditEntry is an append-only audit event for a state-changing API call.
type MutationAuditEntry struct {
	RequestID    string
	OrgID        uuid.UUID
	ActorAgentID string
	ActorRole    string
	HTTPMethod   string
	Endpoint     string
	Operation    string
	ResourceType string
	ResourceID   string
	BeforeData   any
	AfterData    any
	Metadata     map[string]any
}

// ---------------------------------------------------------------------------
// Conflict types (originally in conflicts.go)
// ---------------------------------------------------------------------------

// ConflictFilters holds optional filters for conflict queries.
type ConflictFilters struct {
	// Check scopes apply before pagination. Nil is unrestricted. An empty
	// allowlist or an empty non-nil set of matched decisions denies all.
	Granted      map[string]bool `json:"-"`
	DecisionIDs  []uuid.UUID     `json:"-"`
	DecisionType *string
	AgentID      *string
	ConflictKind *string    // "cross_agent" or "self_contradiction"
	Status       *string    // "open", "resolved", "false_positive"
	StatusIn     []string   // Multi-value status filter (OR). Takes precedence over Status when set.
	Severity     *string    // "critical", "high", "medium", "low"
	Category     *string    // "factual", "assessment", "strategic", "temporal"
	DecisionID   *uuid.UUID // conflicts involving this decision (A or B side)
	GroupID      *uuid.UUID // conflicts belonging to this conflict group
	Project      *string    // conflicts where project_a or project_b matches
}

// ConflictStatusCounts holds the number of conflicts in each resolution status.
// It tracks both individual scored_conflicts rows and deduplicated conflict_groups.
type ConflictStatusCounts struct {
	// Individual scored_conflicts counts.
	Total         int
	Open          int
	Resolved      int
	FalsePositive int

	// Group-level counts (deduplicated by conflict_groups).
	TotalGroups int
	OpenGroups  int
}

// FalsePositiveRate holds the false-positive rate over a rolling 30-day window.
// Rate = FalsePositive / (Resolved + FalsePositive). Zero when the denominator is zero.
type FalsePositiveRate struct {
	Resolved      int     `json:"resolved"`
	FalsePositive int     `json:"false_positive"`
	Rate          float64 `json:"rate"`
}

// ConflictGroupFilters holds optional filters for conflict group queries.
type ConflictGroupFilters struct {
	// ScoringDecisionIDs restricts the retry diagnostic to pairs involving
	// a proposed precedent. Nil keeps the entire visible group scope.
	ScoringDecisionIDs []uuid.UUID `json:"-"`
	// Granted is supplied by the caller after authorization. An empty set
	// denies all groups. Nil is unrestricted within the organization.
	Granted      map[string]bool `json:"-"`
	DecisionType *string
	AgentID      *string
	ConflictKind *string
	// Project restricts results to groups that have at least one member
	// conflict matching the given project (via project_a or project_b).
	Project *string
	// Severity restricts results to groups that have at least one member
	// conflict matching the given severity (e.g. "critical", "high", "medium", "low").
	Severity *string
	// Category restricts results to groups that have at least one member
	// conflict matching the given category (e.g. "factual", "assessment", "strategic", "temporal").
	Category *string
	// Status is evaluated over the members matching all the above filters.
	// Open requires an open pair. Resolved requires all closed. False
	// positive additionally requires at least one dismissed pair.
	Status *string
	// DetectedSince restricts results to groups whose last_detected_at is
	// at or after this timestamp. Used by the SessionStart hook to keep old,
	// long-unresolved disagreements from dominating the surfaced list — the
	// reasoning being that a group quiet for weeks is unlikely to be relevant
	// to the agent's current task. When nil, no time bound is applied.
	DetectedSince *time.Time
}

// ---------------------------------------------------------------------------
// Decision types (originally in decisions.go)
// ---------------------------------------------------------------------------

// DecisionQualityStats holds aggregate completeness metrics for an org's decisions.
type DecisionQualityStats struct {
	Total            int
	AvgCompleteness  float64
	BelowHalf        int // completeness_score < 0.5
	BelowThird       int // completeness_score < 0.33
	WithReasoning    int // reasoning IS NOT NULL AND reasoning != ''
	WithAlternatives int // decisions that have at least one alternative
}

// UnembeddedDecision holds the minimal fields needed to backfill an embedding.
type UnembeddedDecision struct {
	ID           uuid.UUID
	OrgID        uuid.UUID
	DecisionType string
	Outcome      string
	Reasoning    *string
}

// DecisionRef is a lightweight reference to a decision for batch operations.
type DecisionRef struct {
	ID    uuid.UUID
	OrgID uuid.UUID
}

// ---------------------------------------------------------------------------
// Evidence types (originally in evidence.go)
// ---------------------------------------------------------------------------

// EvidenceCoverageStats holds evidence coverage metrics for an org.
type EvidenceCoverageStats struct {
	TotalDecisions       int
	WithEvidence         int
	WithoutEvidenceCount int
	CoveragePercent      float64
	TotalRecords         int     // total evidence rows
	AvgPerDecision       float64 // average evidence records per decision
}

// ---------------------------------------------------------------------------
// Claims types (originally in claims.go)
// ---------------------------------------------------------------------------

// Claim is a sentence-level assertion extracted from a decision outcome,
// stored with its own embedding for fine-grained conflict detection.
type Claim struct {
	ID         uuid.UUID
	DecisionID uuid.UUID
	OrgID      uuid.UUID
	ClaimIdx   int
	ClaimText  string
	Category   *string // finding, recommendation, assessment, status (nil = uncategorized/regex-extracted)
	Embedding  *pgvector.Vector
}

// ClaimRetryRef is a reference to a decision eligible for claim embedding retry,
// including the current attempt count for backoff and metric attribution.
type ClaimRetryRef struct {
	ID       uuid.UUID
	OrgID    uuid.UUID
	Attempts int
}

// ---------------------------------------------------------------------------
// Idempotency types (originally in idempotency.go)
// ---------------------------------------------------------------------------

var (
	// ErrIdempotencyPayloadMismatch is returned when the same idempotency key is reused
	// with a different request payload hash for the same (org, agent, endpoint).
	ErrIdempotencyPayloadMismatch = errors.New("idempotency key reused with different payload")
	// ErrIdempotencyInProgress indicates a matching idempotency key is currently being processed.
	ErrIdempotencyInProgress = errors.New("idempotency key request already in progress")
)

// IdempotencyLookup describes the current state of an idempotency key lookup.
type IdempotencyLookup struct {
	Completed    bool
	StatusCode   int
	ResponseData json.RawMessage
}

// ---------------------------------------------------------------------------
// Confidence distribution types
// ---------------------------------------------------------------------------

// ConfidenceBucket is a single histogram bucket for confidence distribution.
type ConfidenceBucket struct {
	Bucket string `json:"bucket"` // e.g. "0.0-0.1", "0.9-1.0"
	Count  int    `json:"count"`
}

// AgentConfidenceStats holds per-agent confidence summary statistics.
type AgentConfidenceStats struct {
	AgentID       string  `json:"agent_id"`
	AvgConfidence float64 `json:"avg_confidence"`
	MinConfidence float64 `json:"min_confidence"`
	MaxConfidence float64 `json:"max_confidence"`
	DecisionCount int     `json:"decision_count"`
}

// ConfidenceDistribution holds histogram buckets and per-agent breakdowns.
type ConfidenceDistribution struct {
	TotalDecisions    int                    `json:"total_decisions"`
	AvgConfidence     float64                `json:"avg_confidence"`
	MedianConfidence  float64                `json:"median_confidence"`
	Buckets           []ConfidenceBucket     `json:"buckets"`
	HighConfidencePct float64                `json:"high_confidence_pct"` // % of decisions with confidence >= 0.90
	OverconfidentPct  float64                `json:"overconfident_pct"`   // % of decisions with confidence >= 0.85
	ByAgent           []AgentConfidenceStats `json:"by_agent"`
}

// ---------------------------------------------------------------------------
// Trace health types (originally in tracehealth.go)
// ---------------------------------------------------------------------------

// OutcomeSignalsSummary holds org-level aggregate outcome signal counts
// for the trace-health endpoint (Spec 35).
type OutcomeSignalsSummary struct {
	DecisionsTotal    int               `json:"decisions_total"`
	NeverSuperseded   int               `json:"never_superseded"`
	RevisedWithin48h  int               `json:"revised_within_48h"`
	NeverCited        int               `json:"never_cited"`
	CitedAtLeastOnce  int               `json:"cited_at_least_once"`
	ConflictsWon      int               `json:"conflicts_won"`
	ConflictsLost     int               `json:"conflicts_lost"`
	ConflictsNoWinner int               `json:"conflicts_no_winner"`
	ReviewedCitations ReviewedCitations `json:"reviewed_citations"`
}

// HighConfOutcomeSignals holds behavioral outcome signals scoped to decisions
// with confidence >= 0.85. Used by the confidence calibration gap detector to
// measure actual calibration quality rather than documentation completeness.
type HighConfOutcomeSignals struct {
	Total            int     `json:"total"`              // total high-confidence decisions in the window
	RevisedWithin48h int     `json:"revised_within_48h"` // count revised by a successor within 48 hours
	ConflictsLost    int     `json:"conflicts_lost"`     // count that lost a resolved/false_positive conflict
	AssessedCount    int     `json:"assessed_count"`     // decisions with direct feedback
	AvgOutcomeScore  float64 `json:"avg_outcome_score"`  // mean direct score, zero if absent
}

// ---------------------------------------------------------------------------
// Confidence calibration types
// ---------------------------------------------------------------------------

// ConfidenceTier holds outcome signals for a single confidence band.
// Used to measure whether declared confidence predicts actual outcomes.
type ConfidenceTier struct {
	Tier          string   `json:"tier"`           // "low" (<0.5), "mid" (0.5–0.85), "high" (>=0.85)
	Total         int      `json:"total"`          // decisions in this tier
	RevisionRate  float64  `json:"revision_rate"`  // % revised within 48h
	AvgOutcome    *float64 `json:"avg_outcome"`    // mean direct score (nil without direct feedback)
	AssessedCount int      `json:"assessed_count"` // decisions with direct feedback
}

// AgentCalibration holds per-agent calibration signals.
type AgentCalibration struct {
	AgentID       string   `json:"agent_id"`
	Total         int      `json:"total"`
	AvgConfidence float64  `json:"avg_confidence"`
	RevisionRate  float64  `json:"revision_rate"`
	AvgOutcome    *float64 `json:"avg_outcome"`
	AssessedCount int      `json:"assessed_count"`
}

// ConfidenceCalibration measures whether declared confidence actually predicts
// decision outcomes, using both assessment data and temporal proxy signals.
type ConfidenceCalibration struct {
	Tiers   []ConfidenceTier   `json:"tiers"`
	ByAgent []AgentCalibration `json:"by_agent"`
	// Calibrated is true only when confidence is DEMONSTRATED to predict
	// outcomes on a sample large enough to carry the claim. It is not the
	// negation of "miscalibrated": see CalibrationBasis to tell a measured
	// result from an absence of evidence.
	Calibrated bool `json:"calibrated"`
	// CalibrationBasis is why Calibrated holds the value it does: "outcome",
	// "revision_rate", "non_monotonic", or "insufficient_evidence".
	CalibrationBasis string `json:"calibration_basis"`
	HasOutcomeData   bool   `json:"has_outcome_data"` // true if any direct assessment exists
}

// ---------------------------------------------------------------------------
// Decision type distribution
// ---------------------------------------------------------------------------

// DecisionTypeCount holds the count of decisions for a single decision_type.
type DecisionTypeCount struct {
	DecisionType string `json:"decision_type"`
	Count        int    `json:"count"`
}

// DecisionTypeCompleteness holds per-type aggregate completeness metrics with
// health threshold enrichment. ExpectedMin and Status are populated server-side
// by the tracehealth service, not by the storage query.
type DecisionTypeCompleteness struct {
	DecisionType    string  `json:"decision_type"`
	Count           int     `json:"count"`
	AvgCompleteness float64 `json:"avg_completeness"`
	ExpectedMin     float64 `json:"expected_min,omitempty"` // per-type health threshold
	Status          string  `json:"status,omitempty"`       // "healthy" or "needs_attention"
}

// ---------------------------------------------------------------------------
// Lineage types (shared between full and lite builds)
// ---------------------------------------------------------------------------

// LineageEntry is a compact summary of a decision in a lineage chain.
// Note: precedent_reason is intentionally omitted here. Each entry's own
// precedent_reason describes why it cited *its* predecessor — not why the
// queried decision cited it. Surfacing it on LineageEntry would mislead
// readers into thinking it explains the link they're looking at. The full
// Decision object carries precedent_reason unambiguously.
type LineageEntry struct {
	ID           uuid.UUID  `json:"id"`
	RunID        uuid.UUID  `json:"run_id"`
	AgentID      string     `json:"agent_id"`
	DecisionType string     `json:"decision_type"`
	Outcome      string     `json:"outcome"`
	Confidence   float32    `json:"confidence"`
	Project      *string    `json:"project,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	ValidFrom    time.Time  `json:"valid_from"`
	ValidTo      *time.Time `json:"valid_to,omitempty"`
}

// DecisionLineage holds the upstream precedent and downstream citations for a decision.
type DecisionLineage struct {
	DecisionID  uuid.UUID      `json:"decision_id"`
	PrecededBy  *LineageEntry  `json:"preceded_by"`
	CitedBy     []LineageEntry `json:"cited_by"`
	CitedByMore bool           `json:"cited_by_has_more"`
}

// ---------------------------------------------------------------------------
// Utility functions (shared between full and lite builds)
// ---------------------------------------------------------------------------

// ErasedSentinel is the placeholder text that replaces PII fields during GDPR erasure.
const ErasedSentinel = model.ErasedSentinel

// TruncateOutcome returns the first maxLen characters of s, or s if shorter.
// Used to derive human-readable group_topic labels from outcome text.
func TruncateOutcome(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen])
}

// Evidence thresholds for calibration claims. They are deliberately asymmetric.
//
// Declaring a fleet calibrated is a positive claim that declared confidence
// predicts outcomes, and it is exactly the claim that is dangerous to get wrong:
// it tells an operator to trust a number. Flagging possible miscalibration is a
// warning, and a warning on thin evidence costs an operator a glance.
//
// So: MinAssessedToFlag is low enough to warn early, MinAssessedToClear is a
// real sample. Below the clear bar the answer is "not established", never "yes".
const (
	MinAssessedToFlag  = 3
	MinAssessedToClear = 30
)

// Calibration bases reported alongside the Calibrated flag, so a consumer can
// tell a demonstrated result from an absence of evidence.
const (
	CalibrationBasisOutcome      = "outcome"
	CalibrationBasisRevisionRate = "revision_rate"
	CalibrationBasisInsufficient = "insufficient_evidence"
	CalibrationBasisNonMonotonic = "non_monotonic"
)

// ComputeCalibrated reports whether declared confidence is DEMONSTRATED to
// predict outcomes, and the basis for that answer.
//
// It previously returned true in three distinct situations: calibration was
// shown, no tiers existed, and there was not enough data to call it
// miscalibrated. Collapsing "shown" together with "unknown" is what let the API
// answer calibrated=true on 19 assessed decisions out of 968 high-confidence
// ones — an assertion the data could not support, in the one field an operator
// would consult before trusting a confidence score. Absence of evidence is now
// reported as CalibrationBasisInsufficient with calibrated=false.
//
// The low tier participates too. Comparing only high against mid cannot see a
// low tier that outperforms mid, which is not calibration in any useful sense:
// it says the ordering carries no information.
func ComputeCalibrated(tiers map[string]*ConfidenceTier, hasOutcomeData bool) (bool, string) {
	high, mid, low := tiers["high"], tiers["mid"], tiers["low"]
	if high == nil || mid == nil {
		return false, CalibrationBasisInsufficient
	}

	if hasOutcomeData && high.AvgOutcome != nil && mid.AvgOutcome != nil &&
		high.AssessedCount >= MinAssessedToFlag && mid.AssessedCount >= MinAssessedToFlag {
		if *high.AvgOutcome < *mid.AvgOutcome {
			return false, CalibrationBasisOutcome
		}
		if low != nil && low.AvgOutcome != nil && low.AssessedCount >= MinAssessedToFlag &&
			*low.AvgOutcome > *mid.AvgOutcome {
			return false, CalibrationBasisNonMonotonic
		}
		if high.AssessedCount >= MinAssessedToClear && mid.AssessedCount >= MinAssessedToClear {
			return true, CalibrationBasisOutcome
		}
		// Ordering looks right but the sample cannot carry the claim.
		return false, CalibrationBasisInsufficient
	}

	// Temporal proxy: high-confidence decisions should not be revised more often.
	// Only meaningful where revisions actually occur — a corpus in which nothing
	// is ever superseded produces a uniform 0% revision rate, which would
	// otherwise read as proof of calibration rather than as absence of signal.
	if high.Total >= 5 && mid.Total >= 5 && (high.RevisionRate > 0 || mid.RevisionRate > 0) {
		if high.RevisionRate > mid.RevisionRate {
			return false, CalibrationBasisRevisionRate
		}
		return true, CalibrationBasisRevisionRate
	}

	return false, CalibrationBasisInsufficient
}

// ---------------------------------------------------------------------------
// Notification constants (originally in notify.go)
// ---------------------------------------------------------------------------

// NotifyChannel is a Postgres LISTEN/NOTIFY channel name.
const (
	ChannelDecisions = "akashi_decisions"
	ChannelConflicts = "akashi_conflicts"
)

// clampPagination normalizes limit and offset values to safe ranges.
func clampPagination(limit, offset, defaultLimit, maxLimit int) (int, int) {
	if limit <= 0 {
		limit = defaultLimit
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

// SupersedesSuggestionInsert is the input shape for InsertSupersedesSuggestion.
// Mirrors model.SupersedesSuggestion but carries OrgID (stored on the row but
// not surfaced in agent-facing responses).
type SupersedesSuggestionInsert struct {
	OrgID         uuid.UUID
	SupersedingID uuid.UUID
	SupersededID  uuid.UUID
	SuggestedBy   string
	Confidence    *float32
	Reason        string
}

// ResolutionReview is populated by the server for reviewed writes only.
// Grants and batch identity are never accepted from the request body.
type ResolutionReview struct {
	ID       uuid.UUID
	ActiveMS int
	Token    string
	Cascade  bool
	Replace  bool
	Granted  map[string]bool
}

// grantedAgentIDs preserves the difference between unrestricted (nil) and
// no access (empty array) when binding agent IDs as a query parameter.
func grantedAgentIDs(granted map[string]bool) []string {
	var agents []string
	if granted != nil {
		agents = []string{}
		for a, allowed := range granted {
			if allowed {
				agents = append(agents, a)
			}
		}
	}
	return agents
}

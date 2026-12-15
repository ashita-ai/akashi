// Package storage — Store interface for pluggable backends.
//
// The Store interface defines the subset of storage operations required by the
// MCP server, decisions service, authz, and tracehealth. The PostgreSQL *DB
// satisfies this interface with zero code changes. The SQLite lite-mode
// implementation provides a compatible alternative for zero-infra local use.
//
// See ADR-009 for the architectural rationale behind the two-backend design.
package storage

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"

	"github.com/ashita-ai/akashi/internal/model"
)

// ConsensusNeighbor is the current evidence for one candidate returned by
// vector search. An empty project represents an untagged decision.
type ConsensusNeighbor struct {
	AgentID          string
	Project          string
	OutcomeEmbedding pgvector.Vector
}

// PendingAssessmentWindow expresses "decisions of this type whose valid_from
// is strictly older than Cutoff are eligible for outcome-assessment prompting".
type PendingAssessmentWindow struct {
	DecisionType string
	Cutoff       time.Time
}

// ListPendingAssessmentsOpts narrows ListPendingAssessments.
//
// Windows is required: callers compute (decision_type, now-window) cutoffs from
// configured per-type windows and pass only the types that opt in (window > 0).
// An empty Windows slice yields zero rows by definition.
//
// AgentIDs scopes results: nil means no agent-level filter (admin caller);
// otherwise rows are restricted to AgentIDs. An explicit empty slice yields
// zero rows (the caller has access to no agents).
//
// Project, when non-nil, scopes by project (used for cross-project hygiene).
type ListPendingAssessmentsOpts struct {
	Windows  []PendingAssessmentWindow
	AgentIDs []string
	Project  *string
	Limit    int
}

// Store is the storage interface consumed by the MCP tool path.
//
// Every method on this interface is already implemented by *DB (PostgreSQL).
// The SQLite lite-mode backend (internal/storage/sqlite) implements the same
// interface with appropriate degradation (no LISTEN/NOTIFY, no vector indexes,
// FTS5 instead of tsvector).
type Store interface {
	// ---- Lifecycle ----

	Ping(ctx context.Context) error
	Close(ctx context.Context)

	// ---- Organizations ----

	EnsureDefaultOrg(ctx context.Context) error

	// ---- Agents ----

	GetAgentByAgentID(ctx context.Context, orgID uuid.UUID, agentID string) (model.Agent, error)
	CreateAgent(ctx context.Context, agent model.Agent) (model.Agent, error)
	CreateAgentWithAudit(ctx context.Context, agent model.Agent, audit MutationAuditEntry) (model.Agent, error)
	CountAgents(ctx context.Context, orgID uuid.UUID) (int, error)
	ListAgentIDsBySharedTags(ctx context.Context, orgID uuid.UUID, tags []string) ([]string, error)

	// ---- API Keys ----

	GetAPIKeyByID(ctx context.Context, orgID uuid.UUID, keyID uuid.UUID) (model.APIKey, error)

	// ---- Decisions (trace) ----

	CreateTraceTx(ctx context.Context, params CreateTraceParams) (model.AgentRun, model.Decision, error)
	CreateTraceAndAdjudicateConflictTx(ctx context.Context, traceParams CreateTraceParams, conflictParams AdjudicateConflictInTraceParams) (model.AgentRun, model.Decision, error)

	// ---- Decisions (query) ----

	QueryDecisions(ctx context.Context, orgID uuid.UUID, req model.QueryRequest) ([]model.Decision, int, error)
	QueryDecisionsTemporal(ctx context.Context, orgID uuid.UUID, req model.TemporalQueryRequest) ([]model.Decision, error)
	SearchDecisionsByText(ctx context.Context, orgID uuid.UUID, query string, filters model.QueryFilters, limit int) ([]model.SearchResult, error)
	// PrecedentExists includes historical decisions, excluding erased and inaccessible ones.
	PrecedentExists(ctx context.Context, orgID, id uuid.UUID, granted map[string]bool) (bool, error)
	GetDecisionsByIDs(ctx context.Context, orgID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]model.Decision, error)
	GetDecisionsByAgent(ctx context.Context, orgID uuid.UUID, agentID string, limit, offset int, from, to *time.Time) ([]model.Decision, int, error)
	GetDecisionForScoring(ctx context.Context, id, orgID uuid.UUID) (model.Decision, error)

	// ---- Conflicts ----

	ListConflicts(ctx context.Context, orgID uuid.UUID, filters ConflictFilters, limit, offset int) ([]model.DecisionConflict, error)
	ListConflictGroups(ctx context.Context, orgID uuid.UUID, filters ConflictGroupFilters, limit, offset int) ([]model.ConflictGroup, error)
	CountConflictGroups(ctx context.Context, orgID uuid.UUID, filters ConflictGroupFilters) (int, error)
	GetConflict(ctx context.Context, id, orgID uuid.UUID) (*model.DecisionConflict, error)
	GetConflictCount(ctx context.Context, decisionID, orgID uuid.UUID) (int, error)
	GetConflictCountsBatch(ctx context.Context, ids []uuid.UUID, orgID uuid.UUID) (map[uuid.UUID]int, error)
	GetConflictSignalsBatchScoped(ctx context.Context, ids []uuid.UUID, orgID uuid.UUID, granted map[string]bool) (map[uuid.UUID]ConflictSignals, error)
	ListCheckResolutions(ctx context.Context, orgID uuid.UUID, scope ResolutionScope, limit int) ([]model.ConflictResolution, error)
	GetResolvedConflictsByType(ctx context.Context, orgID uuid.UUID, decisionType, project string, limit int) ([]model.ConflictResolution, error)
	UpdateConflictStatusWithAudit(ctx context.Context, id, orgID uuid.UUID, status, resolvedBy string, resolutionNote *string, winningDecisionID *uuid.UUID, resolutionLabel *string, audit MutationAuditEntry) (oldStatus string, err error)
	UpdateConflictResolutionNoteWithAudit(ctx context.Context, id, orgID uuid.UUID, resolutionNote *string, amendedBy string, audit MutationAuditEntry) error
	ResolveConflictGroup(ctx context.Context, groupID, orgID uuid.UUID, status, resolvedBy string, resolutionNote *string, winningAgent *string, resolutionLabel *string, audit MutationAuditEntry) (int, error)
	CascadeResolveByOutcome(ctx context.Context, orgID, groupID, winningDecisionID, triggerID uuid.UUID, threshold float64, audit MutationAuditEntry) (int, error)
	UpsertConflictLabel(ctx context.Context, cl ConflictLabel) error

	// ---- Embeddings ----

	GetDecisionEmbeddings(ctx context.Context, ids []uuid.UUID, orgID uuid.UUID) (map[uuid.UUID][2]pgvector.Vector, error)
	GetConsensusNeighbors(ctx context.Context, ids []uuid.UUID, orgID uuid.UUID) (map[uuid.UUID]ConsensusNeighbor, error)
	FindUnembeddedDecisions(ctx context.Context, limit int) ([]UnembeddedDecision, error)
	BackfillEmbedding(ctx context.Context, id, orgID uuid.UUID, emb pgvector.Vector) error
	FindDecisionsMissingOutcomeEmbedding(ctx context.Context, limit int) ([]UnembeddedDecision, error)
	BackfillOutcomeEmbedding(ctx context.Context, id, orgID uuid.UUID, emb pgvector.Vector) error

	// ---- Signals & Assessments ----

	GetDecisionOutcomeSignalsBatch(ctx context.Context, ids []uuid.UUID, orgID uuid.UUID, granted map[string]bool) (map[uuid.UUID]model.OutcomeSignals, error)
	GetAssessmentSummaryBatch(ctx context.Context, orgID uuid.UUID, decisionIDs []uuid.UUID) (map[uuid.UUID]model.AssessmentSummary, error)
	GetManualAssessmentSummaryBatch(ctx context.Context, orgID uuid.UUID, decisionIDs []uuid.UUID) (map[uuid.UUID]model.AssessmentSummary, error)
	GetAssessmentSummary(ctx context.Context, orgID, decisionID uuid.UUID) (model.AssessmentSummary, error)
	CreateAssessment(ctx context.Context, orgID uuid.UUID, a model.DecisionAssessment) (model.DecisionAssessment, error)
	UpdateOutcomeScore(ctx context.Context, orgID, decisionID uuid.UUID, score *float32) error
	GetPrecedentCitationCount(ctx context.Context, orgID uuid.UUID, decisionID uuid.UUID) (int, error)
	HasAssessmentFromSource(ctx context.Context, orgID, decisionID uuid.UUID, source string) (bool, error)
	ListPendingAssessments(ctx context.Context, orgID uuid.UUID, opts ListPendingAssessmentsOpts) ([]model.PendingAssessment, error)

	// ---- Claims ----

	HasClaimsForDecision(ctx context.Context, decisionID, orgID uuid.UUID) (bool, error)
	InsertClaims(ctx context.Context, claims []Claim) error
	MarkClaimExtractionEmpty(ctx context.Context, decisionID, orgID uuid.UUID, version string) error
	FindDecisionIDsMissingClaims(ctx context.Context, limit int, version string) ([]DecisionRef, error)
	MarkClaimEmbeddingFailed(ctx context.Context, decisionID, orgID uuid.UUID) error
	ClearClaimEmbeddingFailure(ctx context.Context, decisionID, orgID uuid.UUID) error
	FindRetriableClaimFailures(ctx context.Context, maxAttempts, limit int) ([]ClaimRetryRef, error)

	// ---- Project Links ----

	// ResolveProjectAlias returns the canonical project name for the given
	// alias (via project_links with link_type='alias'). Returns "" if no
	// alias mapping exists.
	ResolveProjectAlias(ctx context.Context, orgID uuid.UUID, alias string) (string, error)

	// CreateProjectAlias upserts an alias→canonical mapping (link_type='alias').
	// Idempotent: if the alias already maps to the same canonical, it is a
	// no-op. If the canonical differs, the mapping is updated (last-write-wins).
	CreateProjectAlias(ctx context.Context, orgID uuid.UUID, alias, canonical, createdBy string) error

	// IsAliasTarget reports whether the given name is the canonical target
	// (project_b) of any existing alias. Used to prevent alias chains.
	IsAliasTarget(ctx context.Context, orgID uuid.UUID, name string) (bool, error)

	// ProjectKnownOrFirst accepts a known project or an org without any
	// active named projects. Evaluate both conditions in the same snapshot.
	ProjectKnownOrFirst(ctx context.Context, orgID uuid.UUID, project string) (bool, error)

	// HasAnyProjects checks whether any decisions with a non-null project exist
	// in the org. Used to distinguish first-ever project from unknown project.
	HasAnyProjects(ctx context.Context, orgID uuid.UUID) (bool, error)

	// DistinctProjects returns all distinct project names used in active
	// decisions within the org. Used to surface "did you mean" suggestions
	// when an unknown project name is rejected.
	DistinctProjects(ctx context.Context, orgID uuid.UUID, granted map[string]bool) ([]string, error)

	// ---- Supersedes Suggestions ----

	// InsertSupersedesSuggestion writes a detector-inferred latent
	// supersedes_id link as a 'suggested' row in decision_supersedes.
	// Idempotent: a row already present for (superseding_id, superseded_id) —
	// confirmed or earlier-suggested — is left intact.
	//
	// Returns true when the INVERSE link already exists, in which case nothing is
	// written: the key is the ordered pair, so the two directions would otherwise
	// both persist as contradictory agent-facing claims.
	InsertSupersedesSuggestion(ctx context.Context, s SupersedesSuggestionInsert) (inverseExists bool, err error)

	// ListSupersedesSuggestionsForDecisions returns all 'suggested' rows
	// where superseding_id is in supersedingIDs. Ordered by superseding_id,
	// recorded_at DESC. Returns nil for an empty input set.
	ListSupersedesSuggestionsForDecisions(ctx context.Context, orgID uuid.UUID, supersedingIDs []uuid.UUID) ([]model.SupersedesSuggestion, error)

	// ListSupersedesSuggestionsForCheck also includes incoming links, so a
	// check matching only the predecessor can withhold citation advice.
	ListSupersedesSuggestionsForCheck(ctx context.Context, orgID uuid.UUID, ids []uuid.UUID) ([]model.SupersedesSuggestion, error)

	// DeleteOldSupersedesSuggestions removes 'suggested' rows older than
	// before. Confirmed rows ('supersedes', 'reconciles') are not touched.
	// Returns the number of rows deleted.
	DeleteOldSupersedesSuggestions(ctx context.Context, before time.Time) (int64, error)

	// ---- Decision Type Aliases ----

	// ResolveDecisionTypeAlias returns the canonical decision type for the given
	// alias. Returns "" if no alias mapping exists.
	ResolveDecisionTypeAlias(ctx context.Context, orgID uuid.UUID, alias string) (string, error)

	// CreateDecisionTypeAlias upserts an alias→canonical mapping.
	// Idempotent: if the alias already exists, updates the canonical target.
	CreateDecisionTypeAlias(ctx context.Context, orgID uuid.UUID, alias, canonical, createdBy string) error

	// ---- Idempotency ----

	BeginIdempotency(ctx context.Context, orgID uuid.UUID, agentID, endpoint, key, requestHash string) (IdempotencyLookup, error)
	CompleteIdempotency(ctx context.Context, orgID uuid.UUID, agentID, endpoint, key string, statusCode int, responseData any) error
	ClearInProgressIdempotency(ctx context.Context, orgID uuid.UUID, agentID, endpoint, key string) error

	// ---- Notifications ----

	// Notify sends a notification on the given channel. Implementations that
	// lack pub/sub (e.g. SQLite) return nil without sending.
	Notify(ctx context.Context, channel, payload string) error
	HasNotifyConn() bool

	// ---- Grants (authz) ----

	HasAccess(ctx context.Context, orgID uuid.UUID, granteeID uuid.UUID, resourceType, resourceID, permission string) (bool, error)
	ListGrantedAgentIDs(ctx context.Context, orgID uuid.UUID, granteeID uuid.UUID, selfAgentID string) (map[string]bool, error)

	// ---- Trace health ----

	// GetDecisionQualityStats returns aggregate quality metrics. When from/to are non-nil
	// only decisions with valid_from in [from, to) are included; nil means no bound.
	GetDecisionQualityStats(ctx context.Context, orgID uuid.UUID, from, to *time.Time) (DecisionQualityStats, error)
	// GetEvidenceCoverageStats returns evidence coverage metrics. from/to scope decisions by valid_from.
	GetEvidenceCoverageStats(ctx context.Context, orgID uuid.UUID, from, to *time.Time) (EvidenceCoverageStats, error)
	// GetConflictStatusCounts returns conflict status breakdown. from/to scope conflicts by detected_at.
	GetConflictStatusCounts(ctx context.Context, orgID uuid.UUID, from, to *time.Time) (ConflictStatusCounts, error)
	GetFalsePositiveRate(ctx context.Context, orgID uuid.UUID) (FalsePositiveRate, error)
	// GetOutcomeSignalsSummary filters decisions by valid_from and pairs by resolved_at.
	GetOutcomeSignalsSummary(ctx context.Context, orgID uuid.UUID, from, to *time.Time) (OutcomeSignalsSummary, error)
	// GetConfidenceDistribution returns confidence histogram and per-agent stats. from/to scope decisions by valid_from.
	GetConfidenceDistribution(ctx context.Context, orgID uuid.UUID, from, to *time.Time) (ConfidenceDistribution, error)
	// GetHighConfOutcomeSignals returns behavioral signals for decisions with confidence >= 0.85. from/to scope by valid_from.
	GetHighConfOutcomeSignals(ctx context.Context, orgID uuid.UUID, from, to *time.Time) (HighConfOutcomeSignals, error)
	// GetConfidenceCalibration returns per-tier and per-agent calibration signals
	// correlating declared confidence with revision rates and assessment outcomes.
	// When from/to are non-nil, only decisions with valid_from in [from, to) are included.
	GetConfidenceCalibration(ctx context.Context, orgID uuid.UUID, from, to *time.Time) (ConfidenceCalibration, error)
	// GetDecisionTypeDistribution returns counts grouped by decision_type.
	// When from/to are non-nil, only decisions with valid_from in [from, to) are included.
	GetDecisionTypeDistribution(ctx context.Context, orgID uuid.UUID, from, to *time.Time) ([]DecisionTypeCount, error)
	// GetCompletenessByDecisionType returns per-type average completeness for current decisions.
	// Ordered by avg completeness ascending so the worst types surface first.
	GetCompletenessByDecisionType(ctx context.Context, orgID uuid.UUID, from, to *time.Time) ([]DecisionTypeCompleteness, error)

	// ---- Error classification ----

	// IsDuplicateKey returns true if the error represents a unique constraint
	// violation. The implementation is database-specific (pgconn error code
	// 23505 for Postgres, SQLITE_CONSTRAINT_UNIQUE for SQLite).
	IsDuplicateKey(err error) bool
}

// ConflictScoringWarning reports gaps only for backends with a retry ledger.
// Returning results even if this diagnostic fails keeps known conflicts usable.
// No provider messages, IDs or counts are sent to the caller.
func ConflictScoringWarning(ctx context.Context, db Store, orgID uuid.UUID, f ConflictGroupFilters) string {
	if f.Status != nil && *f.Status != "open" {
		return ""
	}
	ledger, ok := db.(interface {
		HasUnfinishedScoring(context.Context, uuid.UUID, ConflictGroupFilters) (bool, error)
	})
	if !ok {
		return ""
	}
	pending, err := ledger.HasUnfinishedScoring(ctx, orgID, f)
	if err != nil {
		return "Akashi could not check for unfinished comparisons. Verify the relevant decisions before relying on this list."
	}
	if pending {
		return "Some visible decisions still need comparison after a failed check. Verify the relevant decisions before relying on this list."
	}
	return ""
}

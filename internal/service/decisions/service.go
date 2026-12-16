// Package decisions provides the shared business logic for decision operations.
//
// Both the HTTP API and MCP server delegate to this service, eliminating
// duplicated logic and ensuring consistent behavior (embedding generation,
// quality scoring, transactional writes, notification) across all interfaces.
package decisions

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/metric"

	"github.com/ashita-ai/akashi/internal/conflicts"
	"github.com/ashita-ai/akashi/internal/ctxutil"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/search"
	"github.com/ashita-ai/akashi/internal/service/embedding"
	"github.com/ashita-ai/akashi/internal/service/quality"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/telemetry"
)

// ErrEmbeddingDimMismatch is returned when an embedding vector has the wrong number of dimensions.
var ErrEmbeddingDimMismatch = errors.New("embedding dimension mismatch")

// ErrCompletenessBelowThreshold is returned by Trace when the configured
// completeness gate is in reject mode and the trace's score falls strictly
// below the effective threshold for its decision_type. Callers use
// errors.Is to detect this and AsCompletenessRejection to unpack the
// score, threshold, and decision_type that triggered the rejection.
var ErrCompletenessBelowThreshold = errors.New("decision completeness below configured minimum threshold")

// CompletenessRejection carries the structured details of a gate rejection
// so HTTP and MCP layers can emit useful error messages without re-parsing
// the wrapped error string. The error wraps ErrCompletenessBelowThreshold so
// errors.Is keeps working.
type CompletenessRejection struct {
	DecisionType string
	Score        float32
	Threshold    float32
}

// Error implements error.
func (r *CompletenessRejection) Error() string {
	return fmt.Sprintf(
		"%s: score=%.2f threshold=%.2f decision_type=%q",
		ErrCompletenessBelowThreshold.Error(), r.Score, r.Threshold, r.DecisionType,
	)
}

// Unwrap lets errors.Is(err, ErrCompletenessBelowThreshold) work.
func (r *CompletenessRejection) Unwrap() error { return ErrCompletenessBelowThreshold }

// AsCompletenessRejection extracts the structured rejection from an error
// chain. Returns nil when err is not a completeness rejection. This is the
// preferred way for HTTP/MCP layers to read the score, threshold, and type.
func AsCompletenessRejection(err error) *CompletenessRejection {
	var rej *CompletenessRejection
	if errors.As(err, &rej) {
		return rej
	}
	return nil
}

const (
	defaultScoreTimeout          = 5 * time.Minute
	defaultBindingExtractTimeout = 10 * time.Second
	defaultMaxAsyncWorkers       = 8
	maxEmbedBatchSize            = 64
)

type mutationAuditWriter interface {
	InsertMutationAudit(context.Context, storage.MutationAuditEntry) error
}

type decisionTypeAliasCandidate struct {
	Alias     string
	Canonical string
}

// ConflictScorer scores semantic conflicts for new decisions.
type ConflictScorer interface {
	ScoreForDecision(ctx context.Context, decisionID, orgID uuid.UUID)
}

// BindingExtractor extracts explicit parameter-value bindings from decision prose.
// Implementations must abstain (return nil/empty) on ambiguous text.
type BindingExtractor interface {
	ExtractBindings(ctx context.Context, outcome, reasoning string) ([]model.Binding, error)
}

// Service encapsulates decision business logic shared by HTTP and MCP handlers.
type Service struct {
	db               storage.Store
	embedder         embedding.Provider
	searcher         search.Searcher
	conflictScorer   ConflictScorer
	claimExtractor   conflicts.ClaimExtractor // nil = fall back to regex SplitClaims
	bindingExtractor BindingExtractor         // nil = store declared bindings only
	logger           *slog.Logger

	embeddingDuration      metric.Float64Histogram
	searchDuration         metric.Float64Histogram
	claimEmbeddingFailures metric.Int64Counter
	embeddingSkips         metric.Int64Counter

	// completenessGateRejects counts traces refused by the ingest gate
	// (issue #715). Labeled with decision_type so operators can see which
	// types are most often blocked and tune the threshold accordingly.
	completenessGateRejects metric.Int64Counter

	// completenessGateWarns counts traces that fell below the gate floor
	// when running in warn mode. Labeled the same way as rejects so the
	// two counters together describe gate activity.
	completenessGateWarns metric.Int64Counter

	percentileCache  *search.PercentileCache  // nil = use log fallback in ReScore.
	rescoreMetrics   *search.ReScoreMetrics   // nil = skip signal contribution recording.
	standardTypes    map[string]bool          // nil = use quality.DefaultStandardDecisionTypes.
	autoAssessor     AutoAssessor             // nil = skip auto-assessment.
	completenessGate quality.CompletenessGate // zero value = gate disabled.
	scoreTimeout     time.Duration            // 0 = defaultScoreTimeout (5m).

	// asyncSem bounds concurrent postTraceAsync claim-extraction + conflict-scoring
	// goroutines so trace bursts don't saturate DB/LLM connection pools.
	asyncSem chan struct{}
	// asyncWg tracks in-flight post-trace goroutines (claim generation,
	// conflict scoring) so Shutdown can wait for them before closing the DB.
	asyncWg sync.WaitGroup
	// shutdownCtx is cancelled during DrainAsync to signal background
	// goroutines to abandon work. Replaces context.Background() in
	// postTraceAsync so goroutines respect shutdown.
	shutdownCtx  context.Context
	shutdownStop context.CancelFunc
}

// SetPercentileCache configures the percentile cache used by ReScore for
// distribution-aware citation normalization. Safe to call before Run().
func (s *Service) SetPercentileCache(c *search.PercentileCache) { s.percentileCache = c }

// SetReScoreMetrics configures per-signal contribution metrics for ReScore.
func (s *Service) SetReScoreMetrics(m *search.ReScoreMetrics) { s.rescoreMetrics = m }

// AutoAssessor generates outcome assessments from observable signals.
type AutoAssessor interface {
	OnSuperseded(ctx context.Context, orgID, supersededID, newID uuid.UUID)
	OnCitationThreshold(ctx context.Context, orgID, decisionID uuid.UUID, citationCount int)
	OnConflictResolved(ctx context.Context, orgID, winnerID, loserID uuid.UUID)
}

// SetAutoAssessor configures automatic assessment generation from
// supersession, citation, and conflict resolution signals.
func (s *Service) SetAutoAssessor(a AutoAssessor) { s.autoAssessor = a }

// SetCompletenessGate configures the ingest gate that refuses or warns on
// low-completeness traces (issue #715). Pass quality.CompletenessGate{} to
// disable. Safe to call before Run(); reading the gate is not synchronized
// because it's expected to be set once at startup, never reconfigured.
func (s *Service) SetCompletenessGate(g quality.CompletenessGate) { s.completenessGate = g }

// SetStandardTypes configures the canonical decision types used for
// Levenshtein typo auto-aliasing (AKASHI_STANDARD_DECISION_TYPES). Passing
// nil or an empty slice restores quality.DefaultStandardDecisionTypes.
func (s *Service) SetStandardTypes(types []string) {
	if len(types) == 0 {
		s.standardTypes = nil
		return
	}
	built := quality.BuildStandardTypes(types)
	if len(built) == 0 {
		s.standardTypes = nil
		return
	}
	s.standardTypes = built
}

// SetScoreTimeout configures the per-decision timeout for asynchronous
// conflict scoring in postTraceAsync. Non-positive values are ignored.
func (s *Service) SetScoreTimeout(d time.Duration) {
	if d > 0 {
		s.scoreTimeout = d
	}
}

func (s *Service) effectiveScoreTimeout() time.Duration {
	if s.scoreTimeout > 0 {
		return s.scoreTimeout
	}
	return defaultScoreTimeout
}

func (s *Service) isNoopEmbedder() bool {
	if s.embedder == nil {
		return true
	}
	_, isNoop := s.embedder.(*embedding.NoopProvider)
	return isNoop
}

// AssessConflictResolution delegates to the auto-assessor to record outcome
// assessments for conflict winners and losers. No-op when auto-assessor is nil.
func (s *Service) AssessConflictResolution(ctx context.Context, orgID, winnerID, loserID uuid.UUID) {
	if s.autoAssessor != nil {
		s.autoAssessor.OnConflictResolved(ctx, orgID, winnerID, loserID)
	}
}

// effectiveStandardTypes returns the configured standard types or the defaults.
func (s *Service) effectiveStandardTypes() map[string]bool {
	if s.standardTypes != nil {
		return s.standardTypes
	}
	return quality.DefaultStandardDecisionTypes
}

// bootstrapMetadata populates the trace metadata with fields derived from
// AgentContext when the agent didn't supply them. This makes tool, model,
// and session queryable without requiring agents to populate metadata.
// Agent-supplied metadata keys are never overwritten.
func bootstrapMetadata(input *TraceInput) {
	// Collect bootstrap fields from agent_context.
	fields := make(map[string]any)
	if input.SessionID != nil {
		fields["session_id"] = input.SessionID.String()
	}
	if ctx := input.AgentContext; ctx != nil {
		if server, ok := ctx["server"].(map[string]any); ok {
			if tool, ok := server["tool"].(string); ok && tool != "" {
				fields["tool"] = tool
			}
		}
		if client, ok := ctx["client"].(map[string]any); ok {
			if m, ok := client["model"].(string); ok && m != "" {
				fields["model"] = m
			}
		}
	}
	if len(fields) == 0 {
		return
	}

	if input.Metadata == nil {
		input.Metadata = make(map[string]any, len(fields))
	}
	for k, v := range fields {
		if _, exists := input.Metadata[k]; !exists {
			input.Metadata[k] = v
		}
	}
}

// SetClaimExtractor configures an LLM-based claim extractor. When set,
// generateClaims uses the extractor instead of regex-based SplitClaims,
// producing categorized claims (finding, recommendation, assessment, status).
func (s *Service) SetClaimExtractor(e conflicts.ClaimExtractor) { s.claimExtractor = e }

// SetBindingExtractor configures an optional extractor that derives explicit
// parameter-value bindings from decision prose at trace time (issue #772).
// When nil, only agent-declared bindings are stored.
func (s *Service) SetBindingExtractor(be BindingExtractor) { s.bindingExtractor = be }

// DrainAsync waits for in-flight post-trace goroutines (claim generation and
// conflict scoring) to complete. If ctx expires first, it cancels the
// goroutines' shared context and returns ctx.Err(). Call this during shutdown
// before closing the database pool.
func (s *Service) DrainAsync(ctx context.Context) error {
	// Check context before waiting — an already-cancelled context must
	// always return an error, even when the WaitGroup counter is zero.
	// Without this, the select below races between <-done and <-ctx.Done()
	// when both are ready simultaneously.
	if err := ctx.Err(); err != nil {
		s.shutdownStop()
		return err
	}
	done := make(chan struct{})
	go func() {
		s.asyncWg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		s.shutdownStop()
		return ctx.Err()
	}
}

// New creates a new decision Service.
// searcher may be nil if Qdrant is not configured (falls back to text search).
// conflictScorer may be nil to disable semantic conflict detection.
func New(db storage.Store, embedder embedding.Provider, searcher search.Searcher, logger *slog.Logger, conflictScorer ConflictScorer) *Service {
	meter := telemetry.Meter("akashi/decisions")
	embDur, _ := meter.Float64Histogram("akashi.embedding.duration",
		metric.WithDescription("Time to generate embeddings (ms)"),
		metric.WithUnit("ms"),
	)
	searchDur, _ := meter.Float64Histogram("akashi.search.duration",
		metric.WithDescription("Time to execute search queries (ms)"),
		metric.WithUnit("ms"),
	)
	claimFail, _ := meter.Int64Counter("akashi.claims.embedding_failures",
		metric.WithDescription("Claim embedding generation failures"),
	)
	embSkips, _ := meter.Int64Counter("akashi.embedding.skips",
		metric.WithDescription("Decisions traced without embedding (provider unavailable or errored)"),
	)
	gateRejects, _ := meter.Int64Counter("akashi.trace.completeness_gate_rejects",
		metric.WithDescription("Traces rejected by the completeness ingest gate (#715)"),
	)
	gateWarns, _ := meter.Int64Counter("akashi.trace.completeness_gate_warns",
		metric.WithDescription("Traces accepted with a completeness warning by the ingest gate (#715)"),
	)
	shutdownCtx, shutdownStop := context.WithCancel(context.Background())
	return &Service{
		db:                      db,
		embedder:                embedder,
		searcher:                searcher,
		conflictScorer:          conflictScorer,
		logger:                  logger,
		embeddingDuration:       embDur,
		searchDuration:          searchDur,
		claimEmbeddingFailures:  claimFail,
		embeddingSkips:          embSkips,
		completenessGateRejects: gateRejects,
		completenessGateWarns:   gateWarns,
		scoreTimeout:            defaultScoreTimeout,
		asyncSem:                make(chan struct{}, defaultMaxAsyncWorkers),
		shutdownCtx:             shutdownCtx,
		shutdownStop:            shutdownStop,
	}
}

// TraceInput contains the data needed to record a decision.
type TraceInput struct {
	AgentID         string
	TraceID         *string
	Metadata        map[string]any
	Decision        model.TraceDecision
	PrecedentRef    *uuid.UUID
	PrecedentReason *string
	SupersedesID    *uuid.UUID     // Decision this one explicitly replaces.
	SupersedesIDs   []uuid.UUID    // Decisions this one explicitly replaces.
	SessionID       *uuid.UUID     // MCP session or X-Akashi-Session header.
	AgentContext    map[string]any // Merged server-extracted + client-supplied context.
	APIKeyID        *uuid.UUID     // Managed API key that authenticated this request.

	// AuditMeta, when non-nil, causes the trace to include a mutation audit
	// record inside the same transaction. This closes the gap where mutations
	// could commit without an audit trail.
	AuditMeta *ctxutil.AuditMeta

	// BypassCompletenessGate skips the completeness ingest gate when true.
	// Used by internal/synthesis flows (such as akashi_reconcile) whose tool
	// surface intentionally omits fields like alternatives/evidence.
	BypassCompletenessGate bool
}

// TraceResult is the outcome of recording a decision.
type TraceResult struct {
	RunID      uuid.UUID
	DecisionID uuid.UUID
	EventCount int
	// Decision is the full model as stored, available for event hooks.
	// Populated by Trace() and AdjudicateConflictWithTrace().
	Decision model.Decision
	// EmbeddingSkipped is true when the embedding provider was unavailable or
	// returned an error. Conflict detection and semantic search may be degraded
	// for this decision.
	EmbeddingSkipped bool
	// Warnings are non-fatal advisories produced during prepareTrace —
	// including dropped citations and completeness gate warnings. Callers append
	// these to the user-visible response so agents see them alongside
	// existing warnings (high-confidence-no-evidence, etc).
	Warnings []string
}

// Query executes a structured query with filters, ordering, and pagination.
func (s *Service) Query(ctx context.Context, orgID uuid.UUID, req model.QueryRequest) ([]model.Decision, int, error) {
	return s.db.QueryDecisions(ctx, orgID, req)
}

// QueryTemporal executes a bi-temporal point-in-time query over decisions.
// Returns decisions visible as of the given timestamp (transaction_time <= as_of,
// and either valid_to IS NULL or valid_to > as_of).
func (s *Service) QueryTemporal(ctx context.Context, orgID uuid.UUID, req model.TemporalQueryRequest) ([]model.Decision, error) {
	return s.db.QueryDecisionsTemporal(ctx, orgID, req)
}

// Recent returns recent decisions with optional filters and pagination.
func (s *Service) Recent(ctx context.Context, orgID uuid.UUID, filters model.QueryFilters, limit, offset int) ([]model.Decision, int, error) {
	return s.db.QueryDecisions(ctx, orgID, model.QueryRequest{
		Filters:  filters,
		Include:  []string{"alternatives"},
		OrderBy:  "valid_from",
		OrderDir: "desc",
		Limit:    limit,
		Offset:   offset,
	})
}

// SemanticSearchAvailable returns true when both Qdrant and a real embedding
// provider are configured. Used by the config endpoint so the UI can accurately
// show whether semantic (vector) search is available.
func (s *Service) SemanticSearchAvailable() bool {
	if s.searcher == nil {
		return false
	}
	_, isNoop := s.embedder.(*embedding.NoopProvider)
	return !isNoop
}

// ErrAgentNotFound indicates the agent does not exist and the caller lacks
// permission to auto-create it. It wraps storage.ErrAgentNotFound so callers
// can match either the service-level or storage-level sentinel.
var ErrAgentNotFound = fmt.Errorf("agent_id not found in this organization: %w", storage.ErrAgentNotFound)

// ResolveOrCreateAgent looks up an agent by agent_id within an org. If the
// agent does not exist and the caller has admin+ privileges, it auto-registers
// a trace-only agent (role=agent, no API key). Non-admin callers receive
// ErrAgentNotFound.
//
// Returns the resolved or newly created agent so callers can avoid a second
// round-trip to fetch agent metadata (e.g. display name for context enrichment).
// Returns a zero-value model.Agent on non-fatal races (concurrent auto-creation).
//
// When autoRegAudit is non-nil, the auto-registration is recorded in the
// mutation audit log. Callers with HTTP request context should provide this;
// background callers may pass nil.
//
// This eliminates friction when an admin traces on behalf of a new agent for
// the first time — the agent is created implicitly rather than requiring a
// separate POST /v1/agents call.
func (s *Service) ResolveOrCreateAgent(ctx context.Context, orgID uuid.UUID, agentID string, callerRole model.AgentRole, autoRegAudit *storage.MutationAuditEntry) (model.Agent, error) {
	found, err := s.db.GetAgentByAgentID(ctx, orgID, agentID)
	if err == nil {
		return found, nil
	}

	// Only auto-register on not-found errors. Propagate anything else.
	if !errors.Is(err, storage.ErrNotFound) {
		return model.Agent{}, err
	}

	// Non-admin callers cannot auto-register agents.
	if !model.RoleAtLeast(callerRole, model.RoleAdmin) {
		return model.Agent{}, ErrAgentNotFound
	}

	agent := model.Agent{
		AgentID: agentID,
		OrgID:   orgID,
		Name:    agentID,
		Role:    model.RoleAgent,
	}

	// Admin+ caller: auto-register the agent with default role.
	var createErr error
	if autoRegAudit != nil {
		autoRegAudit.Operation = "agent_auto_registered"
		autoRegAudit.ResourceType = "agent"
		autoRegAudit.ResourceID = agentID
		autoRegAudit.AfterData = map[string]any{
			"agent_id": agentID,
			"org_id":   orgID,
			"role":     string(model.RoleAgent),
			"source":   "auto_registration",
		}
		_, createErr = s.db.CreateAgentWithAudit(ctx, agent, *autoRegAudit)
	} else {
		_, createErr = s.db.CreateAgent(ctx, agent)
	}
	if createErr != nil {
		// A concurrent request may have created the same agent between our
		// GetAgentByAgentID and CreateAgent calls. That's fine — treat the
		// duplicate key constraint as success. Return zero agent; the caller
		// will skip any Name-based enrichment, which is acceptable for this
		// rare race condition.
		if s.isDuplicateKey(createErr) {
			return model.Agent{}, nil
		}
		return model.Agent{}, fmt.Errorf("auto-register agent: %w", createErr)
	}

	s.logger.Info("auto-registered agent on first trace", "agent_id", agentID, "org_id", orgID)
	return agent, nil
}

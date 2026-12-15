// Package decisions provides the shared business logic for decision operations.
//
// Both the HTTP API and MCP server delegate to this service, eliminating
// duplicated logic and ensuring consistent behavior (embedding generation,
// quality scoring, transactional writes, notification) across all interfaces.
package decisions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/ashita-ai/akashi/internal/authz"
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

// Trace records a complete decision with its alternatives and evidence.
// Embeddings and quality scores are computed first, then all database writes
// happen atomically within a single transaction. Notification is sent after commit.
func (s *Service) Trace(ctx context.Context, orgID uuid.UUID, input TraceInput) (TraceResult, error) {
	params, warnings, aliasCandidate, err := s.prepareTrace(ctx, orgID, input)
	if err != nil {
		return TraceResult{}, err
	}

	var run model.AgentRun
	var decision model.Decision
	err = storage.WithRetry(ctx, 3, 10*time.Millisecond, func() error {
		var txErr error
		run, decision, txErr = s.db.CreateTraceTx(ctx, params)
		return txErr
	})
	if err != nil {
		return TraceResult{}, fmt.Errorf("trace: %w", err)
	}

	s.createDecisionTypeAliasAfterCommit(ctx, orgID, aliasCandidate)
	if decision.PrecedentRef != nil {
		s.suggestCitedReplacement(ctx, orgID, decision.ID, input)
	}
	s.postTraceAsync(ctx, orgID, input, decision)
	return TraceResult{
		RunID:            run.ID,
		DecisionID:       decision.ID,
		EventCount:       len(params.Alternatives) + len(params.Evidence) + 1,
		Decision:         decision,
		EmbeddingSkipped: decision.Embedding == nil,
		Warnings:         warnings,
	}, nil
}

// AdjudicateConflictWithTrace creates an adjudication decision trace AND resolves a
// conflict in a single atomic transaction. This prevents the failure mode where
// an adjudication decision is created but the conflict remains unresolved due to
// a crash between two separate transactions.
func (s *Service) AdjudicateConflictWithTrace(ctx context.Context, orgID uuid.UUID, input TraceInput, conflictParams storage.AdjudicateConflictInTraceParams) (TraceResult, error) {
	params, warnings, aliasCandidate, err := s.prepareTrace(ctx, orgID, input)
	if err != nil {
		return TraceResult{}, err
	}

	var run model.AgentRun
	var decision model.Decision
	err = storage.WithRetry(ctx, 3, 10*time.Millisecond, func() error {
		var txErr error
		run, decision, txErr = s.db.CreateTraceAndAdjudicateConflictTx(ctx, params, conflictParams)
		return txErr
	})
	if err != nil {
		return TraceResult{}, fmt.Errorf("trace+adjudicate: %w", err)
	}

	s.createDecisionTypeAliasAfterCommit(ctx, orgID, aliasCandidate)
	s.postTraceAsync(ctx, orgID, input, decision)
	return TraceResult{
		RunID:            run.ID,
		DecisionID:       decision.ID,
		EventCount:       len(params.Alternatives) + len(params.Evidence) + 1,
		Decision:         decision,
		EmbeddingSkipped: decision.Embedding == nil,
		Warnings:         warnings,
	}, nil
}

// canCitePrecedent uses the same grants as check. Internal service calls
// without request claims remain limited to the supplied organization.
func (s *Service) canCitePrecedent(ctx context.Context, orgID, id uuid.UUID) (bool, error) {
	if id == uuid.Nil {
		return false, nil
	}
	var granted map[string]bool
	if claims := ctxutil.ClaimsFromContext(ctx); claims != nil {
		if claims.OrgID != orgID {
			return false, nil
		}
		var err error
		granted, err = authz.LoadGrantedSet(ctx, s.db, claims, nil)
		if err != nil {
			return false, err
		}
	}
	return s.db.PrecedentExists(ctx, orgID, id, granted)
}

// prepareTrace handles all pre-transaction work: OTEL span, embeddings, quality
// scoring, alternatives, evidence, and audit entry construction. Returns the
// fully-prepared CreateTraceParams, any non-fatal warnings produced during
// preparation (unavailable citations or completeness gate warnings), and an
// error if the trace must be refused (currently CompletenessRejection when
// the gate is in reject mode and the score is below the threshold).
func (s *Service) prepareTrace(ctx context.Context, orgID uuid.UUID, input TraceInput) (storage.CreateTraceParams, []string, *decisionTypeAliasCandidate, error) {
	var warnings []string
	var aliasCandidate *decisionTypeAliasCandidate
	if input.SupersedesID == nil && len(input.SupersedesIDs) > 0 {
		primary := input.SupersedesIDs[0]
		input.SupersedesID = &primary
	}

	// 0. Normalize decision_type to lowercase. This is the canonical
	// normalization point — all paths (HTTP, MCP, SDK) converge here.
	input.Decision.DecisionType = strings.ToLower(strings.TrimSpace(input.Decision.DecisionType))

	// 0b. Resolve decision type aliases (e.g., "refactoring" → "refactor").
	// Check the alias table first, then fall back to Levenshtein matching
	// against standard types. Auto-create alias on Levenshtein match.
	if canonical, err := s.db.ResolveDecisionTypeAlias(ctx, orgID, input.Decision.DecisionType); err == nil && canonical != "" {
		if input.Metadata == nil {
			input.Metadata = make(map[string]any)
		}
		input.Metadata["original_decision_type"] = input.Decision.DecisionType
		input.Decision.DecisionType = canonical
	} else if suggested := quality.SuggestStandardType(input.Decision.DecisionType, s.effectiveStandardTypes(), 2); suggested != "" {
		// Close Levenshtein match found. Canonicalize this trace immediately,
		// but defer durable alias creation until after the trace commits so a
		// rejected/failed trace cannot leave alias side effects behind.
		aliasCandidate = &decisionTypeAliasCandidate{
			Alias:     input.Decision.DecisionType,
			Canonical: suggested,
		}
		if input.Metadata == nil {
			input.Metadata = make(map[string]any)
		}
		input.Metadata["original_decision_type"] = input.Decision.DecisionType
		input.Decision.DecisionType = suggested
	}

	// 0a. Set OTEL span attributes for trace correlation.
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(
		attribute.String("akashi.agent_id", input.AgentID),
		attribute.String("akashi.decision_type", input.Decision.DecisionType),
	)
	if input.TraceID != nil {
		span.SetAttributes(attribute.String("akashi.trace_id", *input.TraceID))
	}

	// Only a visible citation can earn credit or satisfy the completeness
	// gate. Use the same warning for absent, erased and inaccessible targets.
	if input.PrecedentRef != nil {
		ok, err := s.canCitePrecedent(ctx, orgID, *input.PrecedentRef)
		if err != nil {
			return storage.CreateTraceParams{}, nil, nil, fmt.Errorf("trace: check precedent: %w", err)
		}
		if !ok {
			input.PrecedentRef, input.PrecedentReason = nil, nil
			warnings = append(warnings, "Ignored precedent_ref and precedent_reason because the referenced decision is unavailable.")
		}
	}

	// 1. Compute quality score.
	qualityScore := quality.Score(input.Decision, input.PrecedentRef != nil)

	// 1a. Completeness ingest gate (#715). Runs against the freshly-computed
	// score before any embedding work or AdjustConfidence so reject mode can
	// refuse low-completeness traces without spending embedding latency/quota,
	// and so the gate sees what the agent submitted, not what we deflated it to.
	// Warn mode lets the trace through and surfaces a warning via TraceResult.
	if !input.BypassCompletenessGate {
		if gateResult := s.completenessGate.Evaluate(qualityScore, input.Decision.DecisionType); gateResult.Below {
			switch gateResult.Mode {
			case quality.GateModeReject:
				s.completenessGateRejects.Add(ctx, 1,
					metric.WithAttributes(attribute.String("decision_type", input.Decision.DecisionType)),
				)
				s.logger.Info("trace: rejected by completeness gate",
					"agent_id", input.AgentID,
					"decision_type", input.Decision.DecisionType,
					"score", qualityScore,
					"threshold", gateResult.Threshold,
				)
				rej := &CompletenessRejection{
					DecisionType: input.Decision.DecisionType,
					Score:        qualityScore,
					Threshold:    gateResult.Threshold,
				}
				if err := s.recordCompletenessRejectionAudit(ctx, orgID, input, rej); err != nil {
					return storage.CreateTraceParams{}, nil, nil, fmt.Errorf("trace: audit completeness rejection: %w", err)
				}
				return storage.CreateTraceParams{}, nil, nil, rej
			case quality.GateModeWarn:
				s.completenessGateWarns.Add(ctx, 1,
					metric.WithAttributes(attribute.String("decision_type", input.Decision.DecisionType)),
				)
				if msg := gateResult.WarningMessage(input.Decision.DecisionType); msg != "" {
					warnings = append(warnings, msg)
				}
			}
		}
	}

	// 2. Generate decision embedding (full) and outcome embedding concurrently.
	embText := input.Decision.DecisionType + ": " + input.Decision.Outcome
	if input.Decision.Reasoning != nil {
		embText += " " + *input.Decision.Reasoning
	}
	var decisionEmb, outcomeEmb *pgvector.Vector
	var decEmbErr error
	var embWg sync.WaitGroup
	embWg.Add(2)
	go func() {
		defer embWg.Done()
		embStart := time.Now()
		emb, err := s.embedder.Embed(ctx, embText)
		if err != nil {
			s.logger.Warn("trace: decision embedding failed, continuing without", "error", err)
			return
		}
		if err := s.validateEmbeddingDims(emb); err != nil {
			decEmbErr = fmt.Errorf("trace: %w (check AKASHI_EMBEDDING_DIMENSIONS config)", err)
			return
		}
		s.embeddingDuration.Record(ctx, float64(time.Since(embStart).Milliseconds()))
		decisionEmb = &emb
	}()
	go func() {
		defer embWg.Done()
		// Outcome-only embedding for precise conflict outcome comparison.
		if outcomeVec, err := s.embedder.Embed(ctx, input.Decision.Outcome); err == nil && s.validateEmbeddingDims(outcomeVec) == nil {
			outcomeEmb = &outcomeVec
		}
	}()
	embWg.Wait()
	if decEmbErr != nil {
		return storage.CreateTraceParams{}, nil, nil, decEmbErr
	}
	if decisionEmb == nil {
		s.embeddingSkips.Add(ctx, 1)
		s.logger.Warn("trace: decision stored without embedding — semantic search and conflict detection degraded",
			"agent_id", input.AgentID,
			"decision_type", input.Decision.DecisionType,
		)
	}

	// 3. Adjust confidence based on evidence, alternatives, and reasoning.
	// This deflates self-reported confidence that isn't supported by substance.
	reasoningLen := 0
	if input.Decision.Reasoning != nil {
		reasoningLen = len(strings.TrimSpace(*input.Decision.Reasoning))
	}
	confAdj := quality.AdjustConfidence(
		input.Decision.Confidence,
		len(input.Decision.Evidence),
		len(input.Decision.Alternatives),
		reasoningLen,
	)
	if confAdj.WasAdjusted {
		input.Decision.Confidence = confAdj.Adjusted
		if input.Metadata == nil {
			input.Metadata = make(map[string]any)
		}
		input.Metadata["original_confidence"] = confAdj.Original
		input.Metadata["confidence_adjustment_reasons"] = confAdj.Reasons
	}

	// 3a. Bootstrap metadata from agent_context when agent-supplied metadata
	// is empty. This makes tool/model/session queryable via the metadata JSONB
	// column without requiring agents to populate it explicitly.
	bootstrapMetadata(&input)

	// 4. Build alternatives.
	alts := make([]model.Alternative, len(input.Decision.Alternatives))
	for i, a := range input.Decision.Alternatives {
		alts[i] = model.Alternative{
			Label:           a.Label,
			RejectionReason: a.RejectionReason,
		}
	}

	// 4b. Canonicalize bindings. Rejecting a malformed binding here rather than
	// at insert keeps the failure attributable to the caller's trace, and a
	// binding with no canonical key would be stored blank and silently never
	// join with anything.
	declaredBinds := make([]model.Binding, len(input.Decision.Bindings))
	for i, b := range input.Decision.Bindings {
		declaredBinds[i] = model.Binding{
			Parameter:  b.Parameter,
			Value:      b.Value,
			Provenance: model.BindingProvenanceDeclared,
		}
	}
	var extractedBinds []model.Binding
	if s.bindingExtractor != nil && len(declaredBinds) < model.MaxBindingsPerDecision {
		var reasoning string
		if input.Decision.Reasoning != nil {
			reasoning = *input.Decision.Reasoning
		}
		extractCtx, cancel := context.WithTimeout(ctx, defaultBindingExtractTimeout)
		var extractErr error
		extractedBinds, extractErr = s.bindingExtractor.ExtractBindings(extractCtx, input.Decision.Outcome, reasoning)
		cancel()
		if extractErr != nil {
			s.logger.Warn("trace: binding extraction failed, continuing with declared bindings",
				"agent_id", input.AgentID,
				"decision_type", input.Decision.DecisionType,
				"error", extractErr,
			)
			extractedBinds = nil
		}
	}
	mergedBinds := model.MergeAndDeduplicateBindings(declaredBinds, extractedBinds)
	binds, err := model.CanonicalizeBindings(mergedBinds)
	if err != nil {
		return storage.CreateTraceParams{}, nil, nil, fmt.Errorf("trace: %w", err)
	}

	// 5. Build evidence with embeddings (outside tx — may call external API).
	// Batch all non-empty evidence items into EmbedBatch chunks instead of
	// fanning out one RPC goroutine per evidence item.
	evs := make([]model.Evidence, len(input.Decision.Evidence))
	if len(input.Decision.Evidence) > 0 {
		embs := make([]*pgvector.Vector, len(input.Decision.Evidence))
		var evIndices []int
		var evTexts []string
		for i, e := range input.Decision.Evidence {
			if e.Content != "" {
				evIndices = append(evIndices, i)
				evTexts = append(evTexts, e.Content)
			}
		}
		if len(evTexts) > 0 && !s.isNoopEmbedder() {
			for start := 0; start < len(evTexts); start += maxEmbedBatchSize {
				end := min(start+maxEmbedBatchSize, len(evTexts))
				chunk := evTexts[start:end]
				vecs, batchErr := s.embedder.EmbedBatch(ctx, chunk)
				if batchErr != nil {
					if !errors.Is(batchErr, embedding.ErrNoProvider) {
						s.logger.Warn("trace: evidence batch embedding failed", "error", batchErr, "count", len(chunk))
					}
					continue
				}
				if len(vecs) != len(chunk) {
					s.logger.Warn("trace: evidence batch embedding returned unexpected vector count",
						"got", len(vecs), "want", len(chunk))
				}
				limit := min(len(vecs), len(chunk))
				for j := range limit {
					if err := s.validateEmbeddingDims(vecs[j]); err != nil {
						return storage.CreateTraceParams{}, nil, nil, fmt.Errorf("trace: evidence %w (check AKASHI_EMBEDDING_DIMENSIONS config)", err)
					}
					vec := vecs[j]
					embs[evIndices[start+j]] = &vec
				}
			}
		}

		for i, e := range input.Decision.Evidence {
			evs[i] = model.Evidence{
				OrgID:          orgID,
				SourceType:     model.SourceType(e.SourceType),
				SourceURI:      e.SourceURI,
				Content:        e.Content,
				RelevanceScore: e.RelevanceScore,
				Metrics:        e.Metrics,
				Embedding:      embs[i],
			}
		}
	}

	// 6. Build optional audit entry for atomic insertion.
	var auditEntry *storage.MutationAuditEntry
	if input.AuditMeta != nil {
		auditEntry = &storage.MutationAuditEntry{
			RequestID:    input.AuditMeta.RequestID,
			OrgID:        input.AuditMeta.OrgID,
			ActorAgentID: input.AuditMeta.ActorAgentID,
			ActorRole:    input.AuditMeta.ActorRole,
			HTTPMethod:   input.AuditMeta.HTTPMethod,
			Endpoint:     input.AuditMeta.Endpoint,
			Operation:    "trace_decision",
			ResourceType: "decision",
			// ResourceID and AfterData are populated by createTraceInTx after
			// the decision ID is generated.
			Metadata: map[string]any{"agent_id": input.AgentID},
		}
	}

	return storage.CreateTraceParams{
		AgentID:  input.AgentID,
		OrgID:    orgID,
		TraceID:  input.TraceID,
		Metadata: input.Metadata,
		Decision: model.Decision{
			DecisionType:      input.Decision.DecisionType,
			Outcome:           input.Decision.Outcome,
			Confidence:        input.Decision.Confidence,
			Reasoning:         input.Decision.Reasoning,
			Embedding:         decisionEmb,
			OutcomeEmbedding:  outcomeEmb,
			CompletenessScore: qualityScore,
			PrecedentRef:      input.PrecedentRef,
			PrecedentReason:   input.PrecedentReason,
			SupersedesID:      input.SupersedesID,
			APIKeyID:          input.APIKeyID,
		},
		Alternatives: alts,
		Bindings:     binds,
		Evidence:     evs,
		SessionID:    input.SessionID,
		AgentContext: input.AgentContext,
		AuditEntry:   auditEntry,
	}, warnings, aliasCandidate, nil
}

func (s *Service) createDecisionTypeAliasAfterCommit(ctx context.Context, orgID uuid.UUID, alias *decisionTypeAliasCandidate) {
	if alias == nil {
		return
	}
	if err := s.db.CreateDecisionTypeAlias(ctx, orgID, alias.Alias, alias.Canonical, "system:levenshtein-auto"); err != nil {
		s.logger.Warn("trace: failed to auto-create decision type alias",
			"alias", alias.Alias, "canonical", alias.Canonical, "error", err)
	}
}

func (s *Service) recordCompletenessRejectionAudit(ctx context.Context, orgID uuid.UUID, input TraceInput, rej *CompletenessRejection) error {
	auditor, ok := s.db.(mutationAuditWriter)
	if !ok {
		s.logger.Warn("trace: completeness rejection audit unavailable for storage backend",
			"agent_id", input.AgentID,
			"decision_type", rej.DecisionType,
			"score", rej.Score,
			"threshold", rej.Threshold,
		)
		return nil
	}

	audit := storage.MutationAuditEntry{
		OrgID:        orgID,
		ActorAgentID: input.AgentID,
		ActorRole:    "agent",
		HTTPMethod:   "service",
		Endpoint:     "trace",
		Operation:    "trace_decision_rejected",
		ResourceType: "decision_trace",
		Metadata: map[string]any{
			"agent_id":           input.AgentID,
			"decision_type":      rej.DecisionType,
			"completeness_score": rej.Score,
			"required_min":       rej.Threshold,
			"reason":             ErrCompletenessBelowThreshold.Error(),
		},
		AfterData: map[string]any{
			"status":             "rejected",
			"decision_type":      input.Decision.DecisionType,
			"outcome":            input.Decision.Outcome,
			"confidence":         input.Decision.Confidence,
			"reasoning":          input.Decision.Reasoning,
			"alternatives":       input.Decision.Alternatives,
			"evidence":           input.Decision.Evidence,
			"precedent_ref":      input.PrecedentRef,
			"precedent_reason":   input.PrecedentReason,
			"supersedes_id":      input.SupersedesID,
			"session_id":         input.SessionID,
			"api_key_id":         input.APIKeyID,
			"agent_context":      input.AgentContext,
			"metadata":           input.Metadata,
			"completeness_score": rej.Score,
			"required_min":       rej.Threshold,
		},
	}
	if input.AuditMeta != nil {
		audit.RequestID = input.AuditMeta.RequestID
		audit.OrgID = input.AuditMeta.OrgID
		audit.ActorAgentID = input.AuditMeta.ActorAgentID
		audit.ActorRole = input.AuditMeta.ActorRole
		audit.HTTPMethod = input.AuditMeta.HTTPMethod
		audit.Endpoint = input.AuditMeta.Endpoint
	}
	return auditor.InsertMutationAudit(ctx, audit)
}

// postTraceAsync handles post-commit work: subscriber notification and
// asynchronous claim generation + conflict scoring. All operations are
// non-fatal — the trace is already committed.
func (s *Service) postTraceAsync(ctx context.Context, orgID uuid.UUID, input TraceInput, decision model.Decision) {
	// Notify subscribers (after commit, non-fatal).
	notifyPayload, err := json.Marshal(map[string]any{
		"decision_id": decision.ID,
		"agent_id":    input.AgentID,
		"org_id":      orgID,
		"outcome":     input.Decision.Outcome,
	})
	if err != nil {
		s.logger.Error("trace: marshal notify payload", "error", err)
	} else if err := s.db.Notify(ctx, storage.ChannelDecisions, string(notifyPayload)); err != nil {
		s.logger.Error("trace: notify subscribers", "error", err)
	}

	// Generate claim-level embeddings for fine-grained conflict detection.
	// Must complete BEFORE conflict scoring so the scorer can use claims.
	scoreTimeout := s.effectiveScoreTimeout()
	if decision.Embedding != nil {
		s.asyncWg.Add(1)
		go func() {
			defer s.asyncWg.Done()
			defer func() {
				if rec := recover(); rec != nil {
					s.logger.Error("trace: claim generation panicked", "panic", rec, "decision_id", decision.ID)
				}
			}()
			if s.asyncSem != nil {
				select {
				case s.asyncSem <- struct{}{}:
					defer func() { <-s.asyncSem }()
				case <-s.shutdownCtx.Done():
					return
				}
			}
			claimCtx, cancelClaims := context.WithTimeout(s.shutdownCtx, 60*time.Second)
			defer cancelClaims()
			if _, err := s.generateClaims(claimCtx, decision.ID, orgID, input.Decision.Outcome); err != nil {
				if errors.Is(err, storage.ErrNotFound) {
					return
				}
				markCtx, markCancel := context.WithTimeout(s.shutdownCtx, 5*time.Second)
				s.recordClaimFailure(markCtx, decision.ID, orgID, 1, err)
				markCancel()
			}
			if s.conflictScorer != nil {
				// Scoring can include local LLM validation (Ollama), which may take
				// longer than claim generation on CPU-only machines.
				scoreCtx, cancelScore := context.WithTimeout(s.shutdownCtx, scoreTimeout)
				defer cancelScore()
				s.conflictScorer.ScoreForDecision(scoreCtx, decision.ID, orgID)
			}
		}()
	} else if s.conflictScorer != nil {
		// No embeddings available — still try conflict scoring (it will use full-outcome only).
		s.asyncWg.Add(1)
		go func() {
			defer s.asyncWg.Done()
			defer func() {
				if rec := recover(); rec != nil {
					s.logger.Error("trace: conflict scorer panicked", "panic", rec, "decision_id", decision.ID, "org_id", orgID)
				}
			}()
			if s.asyncSem != nil {
				select {
				case s.asyncSem <- struct{}{}:
					defer func() { <-s.asyncSem }()
				case <-s.shutdownCtx.Done():
					return
				}
			}
			scoreCtx, cancel := context.WithTimeout(s.shutdownCtx, scoreTimeout)
			defer cancel()
			s.conflictScorer.ScoreForDecision(scoreCtx, decision.ID, orgID)
		}()
	}

	// Auto-assess based on observable signals. Runs in a goroutine so it
	// doesn't block the trace response (DB queries + assessment writes).
	if s.autoAssessor != nil && (input.SupersedesID != nil || len(input.SupersedesIDs) > 0 || decision.PrecedentRef != nil) {
		s.asyncWg.Add(1)
		go func() {
			defer s.asyncWg.Done()
			defer func() {
				if rec := recover(); rec != nil {
					s.logger.Error("trace: auto-assessor panicked", "panic", rec, "decision_id", decision.ID)
				}
			}()
			assessCtx, assessCancel := context.WithTimeout(s.shutdownCtx, 10*time.Second)
			defer assessCancel()

			if input.SupersedesID != nil {
				s.autoAssessor.OnSuperseded(assessCtx, orgID, *input.SupersedesID, decision.ID)
			}
			for _, supersededID := range input.SupersedesIDs {
				if input.SupersedesID != nil && supersededID == *input.SupersedesID {
					continue
				}
				s.autoAssessor.OnSuperseded(assessCtx, orgID, supersededID, decision.ID)
			}
			if decision.PrecedentRef != nil {
				citCount, err := s.db.GetPrecedentCitationCount(assessCtx, orgID, *decision.PrecedentRef)
				if err != nil {
					s.logger.Warn("trace: failed to get citation count for auto-assessment",
						"decision_id", *decision.PrecedentRef, "error", err)
				} else {
					s.autoAssessor.OnCitationThreshold(assessCtx, orgID, *decision.PrecedentRef, citCount)
				}
			}
		}()
	}
}

// CheckInput holds the parameters for a precedent check.
type CheckInput struct {
	// Granted limits the search before ranking. Nil is unrestricted.
	Granted      map[string]bool
	DecisionType string
	Query        string
	AgentID      string
	Project      string
	Limit        int
}

// A slash can separate setting components as well as directories. Try
// declarations first, then file or task references. Apply grants and
// the project filter before counting or limiting.
func (input CheckInput) exactLookups(filters model.QueryFilters) []model.QueryRequest {
	if input.Project == "" || input.Project == "*" {
		return nil
	}
	var requests []model.QueryRequest
	if key := model.BindingSearchKey(input.Query); key != "" {
		requests = append(requests, model.QueryRequest{Filters: filters, Limit: input.Limit, DeclaredBindingKey: key})
	}
	if name := repositoryPath(input.Query); name != "" {
		requests = append(requests, model.QueryRequest{Filters: filters, Limit: input.Limit, EvidencePath: name})
	}
	if ref := strings.TrimSpace(input.Query); taskReference.MatchString(ref) {
		requests = append(requests, model.QueryRequest{Filters: filters, Limit: input.Limit, TaskReference: ref})
	}
	return requests
}

// Check performs a precedent lookup by semantic search or structured query.
func (s *Service) Check(ctx context.Context, orgID uuid.UUID, input CheckInput) (model.CheckResponse, error) {
	if input.Limit <= 0 {
		input.Limit = 5
	}

	// Build the shared filter set (applied on both search and structured query paths).
	// DecisionType is optional — omitting it broadens the search across all types.
	filters := model.QueryFilters{}
	if input.DecisionType != "" {
		dt := input.DecisionType
		filters.DecisionType = &dt
	}
	if input.AgentID != "" {
		filters.AgentIDs = []string{input.AgentID}
	}
	if input.Project != "" {
		filters.Project = &input.Project
	}

	if !authz.ScopeAgents(&filters, input.Granted) {
		return model.CheckResponse{Decisions: []model.Decision{}}, nil
	}

	// Run the three independent lookups concurrently.
	var (
		decisions         []model.Decision
		searchErr         error
		partial           bool
		fileMatch         bool
		taskMatch         bool
		bindingKey        string
		bindingIncomplete bool
		conflicts         []model.DecisionConflict
		conflictErr       error
		resolutions       []model.ConflictResolution
	)
	var wg sync.WaitGroup

	// 1. Search or structured query.
	wg.Add(1)
	go func() {
		defer wg.Done()
		if input.Query != "" {
			for _, req := range input.exactLookups(filters) {
				rows, total, err := s.db.QueryDecisions(ctx, orgID, req)
				if err != nil {
					searchErr = fmt.Errorf("check: exact reference: %w", err)
					return
				}
				if len(rows) > 0 {
					decisions = rows
					bindingKey = req.DeclaredBindingKey
					bindingIncomplete = bindingKey != "" && total > len(rows)
					fileMatch = req.EvidencePath != ""
					taskMatch = req.TaskReference != ""
					partial = fileMatch || taskMatch
					return
				}
			}
			// A newer .bak mention can crowd the actual file out of a
			// short page. Filter a bounded candidate set before trimming.
			limit := input.Limit
			isReference := repositoryPath(input.Query) != "" || taskReference.MatchString(strings.TrimSpace(input.Query))
			if isReference {
				limit = max(limit, 20)
			}
			decisions, partial, searchErr = s.checkQueryMatches(ctx, orgID, input.Query, filters, limit, input.Granted)
			if isReference && len(decisions) > 0 {
				decisions = referenceFallback(input.Query, decisions)
				decisions = decisions[:min(input.Limit, len(decisions))]
				partial = len(decisions) > 0
			}
		} else {
			queried, _, err := s.db.QueryDecisions(ctx, orgID, model.QueryRequest{
				Filters:  filters,
				Include:  []string{"alternatives"},
				OrderBy:  "valid_from",
				OrderDir: "desc",
				Limit:    input.Limit,
			})
			if err != nil {
				searchErr = fmt.Errorf("check: query: %w", err)
				return
			}
			decisions = queried
		}
	}()

	// 2. List open conflicts. When input.Query == "", we fetch project/type-scoped
	// open conflicts concurrently. When input.Query != "", we scope conflicts to
	// the returned decisions after lookup #1 finishes so unrelated project conflicts
	// do not pollute query-scoped checks and trigger false action_needed flags.
	if input.Query == "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			listed, err := s.listCheckConflicts(ctx, orgID, nil, input)
			if err != nil {
				conflictErr = err
				s.logger.Warn("check: list conflicts", "error", err)
				return
			}
			conflicts = listed
		}()
	}

	// A typed browse can load history concurrently. For a text search,
	// scope both sides of each resolution to the caller and require a
	// matched decision before applying the limit.
	var resolutionsUnavailable bool
	loadResolutions := func(ids []uuid.UUID) {
		res, err := s.db.ListCheckResolutions(ctx, orgID, storage.ResolutionScope{
			DecisionType: input.DecisionType, Project: input.Project, AgentID: input.AgentID,
			Granted: input.Granted, DecisionIDs: ids,
		}, input.Limit)
		if err != nil {
			resolutionsUnavailable = true
			s.logger.Warn("check: get prior resolutions", "error", err)
			return
		}
		resolutions = res
	}
	if input.DecisionType != "" && input.Query == "" {
		wg.Go(func() { loadResolutions(nil) })
	}
	wg.Wait()

	if searchErr != nil {
		return model.CheckResponse{}, searchErr
	}

	// 2b. For query-scoped checks, fetch only open conflicts involving the
	// decisions matched by the query.
	if input.Query != "" && len(decisions) > 0 {
		listed, err := s.listCheckConflicts(ctx, orgID, decisions, input)
		if err != nil {
			conflictErr = err
			s.logger.Warn("check: list query-scoped conflicts", "error", err)
		} else {
			conflicts = listed
		}
	}

	if input.Query != "" && input.DecisionType != "" && len(decisions) > 0 && !partial {
		ids := make([]uuid.UUID, len(decisions))
		for i := range decisions {
			ids[i] = decisions[i].ID
		}
		loadResolutions(ids)
	}

	// 4. Fetch detector-inferred supersedes suggestions for the returned
	// decisions. Sequential after wg.Wait because the input set is the IDs
	// from lookup #1. A failure leaves search intact but disables citation hints.
	var suggestionsUnavailable bool
	var suggestions []model.SupersedesSuggestion
	if len(decisions) > 0 {
		got, err := s.currentSupersedesSuggestions(ctx, orgID, decisions)
		if err != nil {
			suggestionsUnavailable = true
			s.logger.Warn("check: list supersedes suggestions", "error", err)
		} else {
			suggestions = got
		}
	}

	// Full responses promise an array, including for a search with no hits.
	if decisions == nil {
		decisions = []model.Decision{}
	}
	resp := model.CheckResponse{
		HasPrecedent:                len(decisions) > 0,
		PartialMatch:                partial,
		EvidencePathMatch:           fileMatch,
		TaskReferenceMatch:          taskMatch,
		DeclaredBindingKey:          bindingKey,
		BindingMatchesIncomplete:    bindingIncomplete,
		BrowseOnly:                  strings.TrimSpace(input.Query) == "",
		Decisions:                   decisions,
		Conflicts:                   conflicts,
		ConflictsUnavailable:        conflictErr != nil || resolutionsUnavailable,
		PriorResolutions:            resolutions,
		SupersedesSuggestions:       suggestions,
		PrecedentSignalsUnavailable: suggestionsUnavailable,
	}

	return resp, nil
}

func (s *Service) checkQueryMatches(ctx context.Context, orgID uuid.UUID, query string, filters model.QueryFilters, limit int, granted map[string]bool) ([]model.Decision, bool, error) {
	terms := taskTerms(query)
	filters.FullTextOnly = len(terms) > 0
	results, err := s.SearchScoped(ctx, orgID, query, true, filters, limit, granted)
	if err != nil {
		return nil, false, fmt.Errorf("check: search: %w", err)
	}
	var matches []model.Decision
	var loose bool
	for _, sr := range results {
		// Full-text ranks can be near zero even for literal matches.
		if sr.FullTextMatch || (sr.SimilarityScore >= 0.3 && (sr.QdrantRank > 0 || !filters.FullTextOnly)) {
			// SQLite LIKE matches a complete literal, including dotted keys.
			// PostgreSQL's multi-word ILIKE fallback can match just one term.
			loose = loose || (!sr.FullTextMatch && sr.QdrantRank == 0 && len(strings.Fields(query)) > 1)
			matches = append(matches, sr.Decision)
		}
	}

	// Search returns either vector or text results. Even a perfect vector
	// match can fall below the cutoff after recency weighting. Retry once
	// only for rejected vector results, keeping loose substring hits out.
	if len(matches) == 0 && len(results) > 0 && results[0].QdrantRank > 0 {
		text, err := s.db.SearchDecisionsByText(ctx, orgID, query, filters, limit)
		if err != nil {
			return nil, false, fmt.Errorf("check: search: full-text retry: %w", err)
		}
		for _, sr := range text {
			if sr.FullTextMatch {
				matches = append(matches, sr.Decision)
			}
		}
	}
	if len(matches) > 0 || len(terms) == 0 {
		return matches, loose, nil
	}
	// One bounded lexical lookup, never another embedding or agent call.
	candidates, err := s.db.SearchDecisionsByText(ctx, orgID, strings.Join(terms, " OR "), filters, 20)
	if err != nil {
		return nil, false, fmt.Errorf("check: task search: %w", err)
	}
	matches = taskMatches(candidates, terms, limit)
	return matches, len(matches) > 0, nil
}

// A stored suggestion can outlive its predecessor when another agent
// supersedes it. Check both sides in one current-state read, even for callers
// with unrestricted grants. Confirmation rechecks them in its transaction.
func (s *Service) currentSupersedesSuggestions(ctx context.Context, orgID uuid.UUID, decisions []model.Decision) ([]model.SupersedesSuggestion, error) {
	ids := make([]uuid.UUID, len(decisions))
	for i := range decisions {
		ids[i] = decisions[i].ID
	}
	hints, err := s.db.ListSupersedesSuggestionsForCheck(ctx, orgID, ids)
	if err != nil || len(hints) == 0 {
		return nil, err
	}

	referenced := make(map[uuid.UUID]struct{}, len(hints))
	for _, hint := range hints {
		referenced[hint.SupersedingID] = struct{}{}
		referenced[hint.SupersededID] = struct{}{}
	}
	current, err := s.db.GetDecisionsByIDs(ctx, orgID, slices.Collect(maps.Keys(referenced)))
	if err != nil {
		return nil, fmt.Errorf("check current decisions for supersedes suggestions: %w", err)
	}
	matched := make(map[uuid.UUID]*model.Decision, len(decisions))
	for i := range decisions {
		matched[decisions[i].ID] = &decisions[i]
	}
	var out []model.SupersedesSuggestion
	for _, hint := range hints {
		replacement, hasReplacement := current[hint.SupersedingID]
		predecessor, hasPredecessor := current[hint.SupersededID]
		if !hasReplacement || !hasPredecessor {
			continue
		}
		// Erasure between the two queries scrubs content without setting valid_to.
		if replacement.Outcome == storage.ErasedSentinel || predecessor.Outcome == storage.ErasedSentinel {
			continue
		}
		// Project assignments can change after the suggestion query. Recheck
		// cited replacements on the same rows used for the displayed outcomes.
		if hint.SuggestedBy == storage.CitedReplacementSource && !sameCitedProject(replacement.Project, predecessor.Project) {
			continue
		}
		// Mark both matched sides before grant filtering. Only outgoing
		// suggestions may carry details into the response.
		if d := matched[hint.SupersededID]; d != nil {
			d.PendingReplacement = true
		}
		d := matched[hint.SupersedingID]
		if d == nil {
			continue
		}
		d.PendingReplacement = true
		hint.SupersedingOutcome = replacement.Outcome
		hint.SupersededOutcome = predecessor.Outcome
		out = append(out, hint)
	}
	return out, nil
}

// listCheckConflicts submits the full scope in one read. Limiting a broader
// result first could lose the only visible pair on either side of a match.
func (s *Service) listCheckConflicts(ctx context.Context, orgID uuid.UUID, matches []model.Decision, input CheckInput) ([]model.DecisionConflict, error) {
	f := storage.ConflictFilters{Granted: input.Granted, StatusIn: []string{"open"}}
	if input.AgentID != "" {
		f.AgentID = &input.AgentID
	}
	if input.DecisionType != "" {
		f.DecisionType = &input.DecisionType
	}
	if input.Project != "" {
		f.Project = &input.Project
	}
	if input.Query != "" {
		for _, d := range matches {
			if d.ID != uuid.Nil {
				f.DecisionIDs = append(f.DecisionIDs, d.ID)
			}
		}
		if len(f.DecisionIDs) == 0 {
			return nil, nil
		}
	}
	return s.db.ListConflicts(ctx, orgID, f, input.Limit, 0)
}

// Search performs semantic or text-based search over decisions.
// Fallback chain: Qdrant (semantic) → ILIKE text search (keyword).
// When semantic is true and Qdrant is healthy, it queries Qdrant and hydrates
// results from Postgres. On any Qdrant failure or empty result set, it falls
// through to text search.
func (s *Service) Search(ctx context.Context, orgID uuid.UUID, query string, semantic bool, filters model.QueryFilters, limit int) ([]model.SearchResult, error) {
	return s.SearchScoped(ctx, orgID, query, semantic, filters, limit, nil)
}

// SearchScoped restricts both the index lookup and the signals used to rank
// hydrated rows. A stale index must not grant access to a different owner.
func (s *Service) SearchScoped(ctx context.Context, orgID uuid.UUID, query string, semantic bool, filters model.QueryFilters, limit int, granted map[string]bool) ([]model.SearchResult, error) {
	if !authz.ScopeAgents(&filters, granted) {
		return []model.SearchResult{}, nil
	}
	if semantic && s.searcher != nil && !s.isNoopEmbedder() {
		if err := s.searcher.Healthy(ctx); err == nil {
			embStart := time.Now()
			queryEmb, err := s.embedder.Embed(ctx, query)
			if err != nil {
				s.logger.Warn("search: embedding failed, falling back to text", "error", err)
			} else if !isZeroVector(queryEmb) {
				s.embeddingDuration.Record(ctx, float64(time.Since(embStart).Milliseconds()))
				searchStart := time.Now()
				results, err := s.searcher.Search(ctx, orgID, queryEmb.Slice(), filters, limit)
				s.searchDuration.Record(ctx, float64(time.Since(searchStart).Milliseconds()))
				switch {
				case err != nil:
					s.logger.Warn("search: qdrant query failed, falling back to text", "error", err)
				case len(results) > 0:
					hydrated, err := s.hydrateAndReScore(ctx, orgID, results, filters, limit, granted)
					if err != nil || len(hydrated) > 0 {
						return hydrated, err
					}
					// An asynchronous index can return only superseded decisions.
					s.logger.Debug("search: no active vector matches, falling back to text")
				default:
					s.logger.Debug("search: qdrant returned no results, falling back to text")
				}
			}
		} else {
			s.logger.Debug("search: qdrant unhealthy, using text search", "error", err)
		}
	}

	return s.db.SearchDecisionsByText(ctx, orgID, query, filters, limit)
}

// matchesSearchFilters mirrors structured search on the authoritative row.
// SearchScoped already narrowed AgentIDs to the caller's grants.
func matchesSearchFilters(d model.Decision, f model.QueryFilters) bool {
	if tr := f.TimeRange; tr != nil {
		if tr.From != nil && d.ValidFrom.Before(*tr.From) || tr.To != nil && d.ValidFrom.After(*tr.To) {
			return false
		}
	}
	return (len(f.AgentIDs) == 0 || slices.Contains(f.AgentIDs, d.AgentID)) &&
		(f.RunID == nil || d.RunID == *f.RunID) &&
		(f.DecisionType == nil || d.DecisionType == *f.DecisionType) &&
		(f.ConfidenceMin == nil || d.Confidence >= *f.ConfidenceMin) &&
		(f.Outcome == nil || d.Outcome == *f.Outcome) &&
		(f.SessionID == nil || d.SessionID != nil && *d.SessionID == *f.SessionID) &&
		(f.Tool == nil || d.Tool != nil && *d.Tool == *f.Tool) &&
		(f.Model == nil || d.Model != nil && *d.Model == *f.Model) &&
		(f.Project == nil || d.Project != nil && *d.Project == *f.Project)
}

// hydrateAndReScore fetches full decisions from Postgres, enriches them with outcome signals,
// and applies completeness+outcome+recency re-scoring (spec 36).
func (s *Service) hydrateAndReScore(ctx context.Context, orgID uuid.UUID, results []search.Result, filters model.QueryFilters, limit int, granted map[string]bool) ([]model.SearchResult, error) {
	if len(results) == 0 {
		return []model.SearchResult{}, nil
	}

	ids := make([]uuid.UUID, len(results))
	for i, r := range results {
		ids[i] = r.DecisionID
	}

	decisions, err := s.db.GetDecisionsByIDs(ctx, orgID, ids)
	if err != nil {
		return nil, fmt.Errorf("search: hydrate decisions: %w", err)
	}

	// The index is asynchronous. A project move can leave a valid ID
	// pointing outside this search until the outbox updates its payload.
	ids = ids[:0]
	for id, d := range decisions {
		if !matchesSearchFilters(d, filters) {
			delete(decisions, id)
			continue
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return []model.SearchResult{}, nil
	}

	// Enrich only matching rows with outcome signals.
	signals, err := s.db.GetDecisionOutcomeSignalsBatch(ctx, ids, orgID, granted)
	if err != nil {
		return nil, fmt.Errorf("search: outcome signals: %w", err)
	}
	for id, sig := range signals {
		if d, ok := decisions[id]; ok {
			d.SupersessionVelocityHours = sig.SupersessionVelocityHours
			d.PrecedentCitationCount = sig.PrecedentCitationCount
			d.ConflictFate = sig.ConflictFate
			d.AgreementCount = sig.AgreementCount
			d.ConflictCount = sig.ConflictCount
			decisions[id] = d
		}
	}

	if granted != nil {
		visible, err := s.db.GetConflictSignalsBatchScoped(ctx, ids, orgID, granted)
		if err != nil {
			return nil, fmt.Errorf("search: visible conflict signals: %w", err)
		}
		for id, d := range decisions {
			d.ConflictFate = visible[id].Fate
			d.ConflictCount = visible[id].Open
			d.ConflictCitationBlocked = visible[id].BlockCitation
			d.AgreementCount = 0
			decisions[id] = d
		}
	}

	// Keep search available on failure, but distinguish unchecked hits
	// from decisions that have no direct feedback.
	assessments, aErr := s.db.GetManualAssessmentSummaryBatch(ctx, orgID, ids)
	if aErr != nil {
		s.logger.Warn("search: assessment summaries batch", "error", aErr)
	}
	for id, d := range decisions {
		d.AssessmentSummary = nil
		d.AssessmentUnavailable = aErr != nil
		if sum, ok := assessments[id]; ok && aErr == nil {
			d.AssessmentSummary = &sum
		}
		decisions[id] = d
	}

	// Build ReScore options: percentile normalization + signal contribution metrics.
	var opts *search.ReScoreOpts
	if s.percentileCache != nil || s.rescoreMetrics != nil {
		opts = &search.ReScoreOpts{Ctx: ctx}
		// An organization-wide distribution includes hidden authors.
		if granted == nil && s.percentileCache != nil {
			opts.Percentiles = s.percentileCache.Get(orgID)
		}
		if s.rescoreMetrics != nil {
			opts.Metrics = s.rescoreMetrics
		}
	}

	return search.ReScore(results, decisions, limit, opts), nil
}

// validateEmbeddingDims checks that the vector has the expected number of dimensions.
func (s *Service) validateEmbeddingDims(v pgvector.Vector) error {
	expected := s.embedder.Dimensions()
	got := len(v.Slice())
	if got != expected {
		return fmt.Errorf("%w: got %d, want %d", ErrEmbeddingDimMismatch, got, expected)
	}
	return nil
}

// isZeroVector returns true if all elements of the vector are zero (noop provider).
func isZeroVector(v pgvector.Vector) bool {
	for _, val := range v.Slice() {
		if val != 0 {
			return false
		}
	}
	return true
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

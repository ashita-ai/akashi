package decisions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/ashita-ai/akashi/internal/authz"
	"github.com/ashita-ai/akashi/internal/ctxutil"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/service/embedding"
	"github.com/ashita-ai/akashi/internal/service/quality"
	"github.com/ashita-ai/akashi/internal/storage"
)

// Trace records a complete decision with its alternatives and evidence.
// Embeddings and quality scores are computed first, then all database writes
// happen atomically within a single transaction. Notification is sent after commit.
func (s *Service) Trace(ctx context.Context, orgID uuid.UUID, input TraceInput) (TraceResult, error) {
	params, warnings, err := s.prepareTrace(ctx, orgID, input)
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

	if decision.PrecedentRef != nil {
		s.suggestCitedReplacement(ctx, orgID, decision.ID, input)
	}
	warnings = append(warnings, s.detectTraceSupersessionWarnings(ctx, orgID, input, decision, params.Bindings)...)
	return s.finishTrace(ctx, params, run.ID, decision, warnings), nil
}

// AdjudicateConflictWithTrace creates an adjudication decision trace AND resolves a
// conflict in a single atomic transaction. This prevents the failure mode where
// an adjudication decision is created but the conflict remains unresolved due to
// a crash between two separate transactions.
func (s *Service) AdjudicateConflictWithTrace(ctx context.Context, orgID uuid.UUID, input TraceInput, conflictParams storage.AdjudicateConflictInTraceParams) (TraceResult, error) {
	params, warnings, err := s.prepareTrace(ctx, orgID, input)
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

	return s.finishTrace(ctx, params, run.ID, decision, warnings), nil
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
func (s *Service) prepareTrace(ctx context.Context, orgID uuid.UUID, input TraceInput) (storage.CreateTraceParams, []string, error) {
	var warnings []string
	if input.SupersedesID == nil && len(input.SupersedesIDs) > 0 {
		primary := input.SupersedesIDs[0]
		input.SupersedesID = &primary
	}

	// 0. Normalize decision_type to lowercase. This is the canonical
	// normalization point — all paths (HTTP, MCP, SDK) converge here.
	input.Decision.DecisionType = strings.ToLower(strings.TrimSpace(input.Decision.DecisionType))

	// Only stored aliases can change the type used for gates and search.
	if canonical, err := s.db.ResolveDecisionTypeAlias(ctx, orgID, input.Decision.DecisionType); err == nil && canonical != "" {
		if input.Metadata == nil {
			input.Metadata = make(map[string]any)
		}
		input.Metadata["original_decision_type"] = input.Decision.DecisionType
		input.Decision.DecisionType = canonical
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
			return storage.CreateTraceParams{}, nil, fmt.Errorf("trace: check precedent: %w", err)
		}
		if !ok {
			input.PrecedentRef, input.PrecedentReason = nil, nil
			warnings = append(warnings, "Ignored precedent_ref and precedent_reason because the referenced decision is unavailable.")
		}
	}

	// 1. Compute quality score.
	qualityScore := quality.Score(input.Decision, input.PrecedentRef != nil)

	// Reject before spending embedding quota. Warn mode returns the warning in TraceResult.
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
					return storage.CreateTraceParams{}, nil, fmt.Errorf("trace: audit completeness rejection: %w", err)
				}
				return storage.CreateTraceParams{}, nil, rej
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

	// 2. Local text-only mode needs neither provider calls nor warnings.
	var decisionEmb, outcomeEmb *pgvector.Vector
	if !s.isNoopEmbedder() {
		d := input.Decision
		text := embeddingText(storage.UnembeddedDecision{DecisionType: d.DecisionType, Outcome: d.Outcome, Reasoning: d.Reasoning})
		var dimErr error
		var wg sync.WaitGroup
		wg.Go(func() {
			start := time.Now()
			v, err := s.embedder.Embed(ctx, text)
			if err != nil {
				s.embeddingSkips.Add(ctx, 1)
				s.logger.Warn("trace: decision embedding failed, continuing without", "agent_id", input.AgentID, "decision_type", d.DecisionType, "error", err)
				return
			}
			if err := s.validateEmbeddingDims(v); err != nil {
				dimErr = fmt.Errorf("trace: %w (check AKASHI_EMBEDDING_DIMENSIONS config)", err)
				return
			}
			s.embeddingDuration.Record(ctx, float64(time.Since(start).Milliseconds()))
			decisionEmb = &v
		})
		wg.Go(func() {
			if v, err := s.embedder.Embed(ctx, d.Outcome); err == nil && s.validateEmbeddingDims(v) == nil {
				outcomeEmb = &v
			}
		})
		wg.Wait()
		if dimErr != nil {
			return storage.CreateTraceParams{}, nil, dimErr
		}
	}

	// 3. Keep the caller’s reported confidence independent of trace length.
	// Bootstrap metadata from agent_context when agent-supplied metadata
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
		return storage.CreateTraceParams{}, nil, fmt.Errorf("trace: %w", err)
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
						return storage.CreateTraceParams{}, nil, fmt.Errorf("trace: evidence %w (check AKASHI_EMBEDDING_DIMENSIONS config)", err)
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
	}, warnings, nil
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

// Local comparisons have no remote calls and can report partial failures
// on the receipt. Service-backed scorers use the background worker.
type localScorer interface {
	ScoreLocal(ctx context.Context, decisionID, orgID uuid.UUID) error
}

// finishTrace runs after commit. A local client can inspect the conflict
// queue as soon as it receives the receipt. Remote model work stays async.
func (s *Service) finishTrace(ctx context.Context, params storage.CreateTraceParams, runID uuid.UUID,
	d model.Decision, warnings []string,
) (result TraceResult) {
	orgID := params.OrgID
	result = TraceResult{
		RunID: runID, DecisionID: d.ID, Decision: d,
		EventCount:       len(params.Alternatives) + len(params.Evidence) + 1,
		EmbeddingSkipped: d.Embedding == nil, Warnings: warnings,
	}
	if local, ok := s.conflictScorer.(localScorer); ok && d.Embedding == nil {
		const warning = "Decision recorded, but local conflict comparison was incomplete. Check the relevant decisions before relying on the conflict list."
		defer func() {
			if rec := recover(); rec != nil {
				s.logger.Error("local conflict scorer panicked", "panic", rec, "decision_id", d.ID)
				result.Warnings = append(result.Warnings, warning)
			}
		}()
		scoreCtx, cancel := context.WithTimeout(ctx, s.effectiveScoreTimeout())
		stopShutdown := context.AfterFunc(s.shutdownCtx, cancel)
		defer func() {
			stopShutdown()
			cancel()
		}()
		if err := local.ScoreLocal(scoreCtx, d.ID, orgID); err != nil {
			s.logger.Warn("local conflict comparison was incomplete", "decision_id", d.ID, "error", err)
			result.Warnings = append(result.Warnings, warning)
		}
		return result
	}
	payload, err := json.Marshal(map[string]any{
		"decision_id": d.ID, "agent_id": params.AgentID,
		"org_id": orgID, "outcome": params.Decision.Outcome,
	})
	if err != nil {
		s.logger.Error("trace: marshal notify payload", "error", err)
	} else if err := s.db.Notify(ctx, storage.ChannelDecisions, string(payload)); err != nil {
		s.logger.Error("trace: notify subscribers", "error", err)
	}
	if d.Embedding != nil || s.conflictScorer != nil {
		s.asyncWg.Go(func() { s.compareAsync(orgID, d) })
	}
	return result
}

// Generate claims before scoring so the scorer sees the completed set.
// Both operations share the same concurrency bound and shutdown signal.
func (s *Service) compareAsync(orgID uuid.UUID, d model.Decision) {
	defer func() {
		if rec := recover(); rec != nil {
			s.logger.Error("trace: post-commit comparison panicked", "panic", rec, "decision_id", d.ID, "org_id", orgID)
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
	if d.Embedding != nil {
		ctx, cancel := context.WithTimeout(s.shutdownCtx, 60*time.Second)
		_, err := s.generateClaims(ctx, d.ID, orgID, d.Outcome)
		cancel()
		if errors.Is(err, storage.ErrNotFound) {
			return
		}
		if err != nil {
			markCtx, stop := context.WithTimeout(s.shutdownCtx, 5*time.Second)
			s.recordClaimFailure(markCtx, d.ID, orgID, 1, err)
			stop()
		}
	}
	if s.conflictScorer != nil {
		ctx, cancel := context.WithTimeout(s.shutdownCtx, s.effectiveScoreTimeout())
		defer cancel()
		s.conflictScorer.ScoreForDecision(ctx, d.ID, orgID)
	}
}

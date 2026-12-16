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
	warnings = append(warnings, s.detectTraceSupersessionWarnings(ctx, orgID, input, decision, params.Bindings)...)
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

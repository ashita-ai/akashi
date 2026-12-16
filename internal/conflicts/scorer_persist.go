//go:build !lite

package conflicts

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/sync/errgroup"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// validateCandidatePair runs the confirmation gate: external pairwise scorer,
// built-in LLM validator (including supersession suggestion routing), or noop
// claim-level confirmation.
func (s *Scorer) validateCandidatePair(
	ctx context.Context,
	d model.Decision,
	sc candidateScore,
	ticketRefsA, ticketRefsB []string,
	isNoop bool,
) (validationVerdict, bool, error) {
	cand := sc.cand
	decisionID := d.ID
	// Keep even an external scorer within the lease, with time left for writes.
	ctx, cancel := context.WithTimeout(ctx, s.validationBudget())
	defer cancel()

	switch {
	case s.pairwiseScorer != nil:
		llmStart := time.Now()
		extScore, extExpl, err := s.pairwiseScorer.ScorePair(ctx, d, cand)
		s.metrics.llmCallDuration.Record(ctx, float64(time.Since(llmStart).Milliseconds()))
		if err != nil {
			result := "error"
			if errors.Is(err, context.DeadlineExceeded) {
				result = "timeout"
			}
			s.metrics.llmCalls.Add(ctx, 1, metric.WithAttributes(
				attribute.String("result", result),
				attribute.String("validator", "external"),
			))
			s.logger.Warn("conflict scorer: external pairwise scorer failed, skipping candidate",
				"error", err, "decision_a", decisionID, "decision_b", cand.ID)
			return validationVerdict{}, false, err
		}
		s.metrics.llmCalls.Add(ctx, 1, metric.WithAttributes(
			attribute.String("result", "success"),
			attribute.String("validator", "external"),
		))
		if extScore <= 0 {
			s.logger.Debug("conflict scorer: external scorer classified as non-conflict",
				"decision_a", decisionID, "decision_b", cand.ID)
			return validationVerdict{}, false, nil
		}
		v := validationVerdict{method: "external"}
		if extExpl != "" {
			v.explanation = &extExpl
		}
		return v, true, nil

	case !isNoop:
		llmStart := time.Now()
		// A is always d and B is always cand. validatorSideDecision maps the
		// judge's REPLACES token back through this correspondence — keep them in sync.
		result, err := s.validator.Validate(ctx, ValidateInput{
			OutcomeA:          sc.bestOutA,
			OutcomeB:          sc.bestOutB,
			TypeA:             d.DecisionType,
			TypeB:             cand.DecisionType,
			AgentA:            d.AgentID,
			AgentB:            cand.AgentID,
			CreatedA:          d.ValidFrom,
			CreatedB:          cand.ValidFrom,
			ReasoningA:        derefString(d.Reasoning),
			ReasoningB:        derefString(cand.Reasoning),
			ProjectA:          derefString(d.Project),
			ProjectB:          derefString(cand.Project),
			TaskA:             agentContextString(d.AgentContext, "task"),
			TaskB:             agentContextString(cand.AgentContext, "task"),
			SessionIDA:        uuidString(d.SessionID),
			SessionIDB:        uuidString(cand.SessionID),
			FullOutcomeA:      d.Outcome,
			FullOutcomeB:      cand.Outcome,
			BranchA:           extractGitBranch(d.AgentContext),
			BranchB:           extractGitBranch(cand.AgentContext),
			TicketRefsA:       ticketRefsA,
			TicketRefsB:       ticketRefsB,
			TopicSimilarity:   sc.topicSim,
			PrecedentLinked:   isPrecedentLinked(d, cand),
			OutcomeSimilarity: sc.outcomeSim,
		})
		s.metrics.llmCallDuration.Record(ctx, float64(time.Since(llmStart).Milliseconds()))
		if err != nil {
			llmResult := "error"
			if errors.Is(err, context.DeadlineExceeded) {
				llmResult = "timeout"
			}
			s.metrics.llmCalls.Add(ctx, 1, metric.WithAttributes(
				attribute.String("result", llmResult),
				attribute.String("validator", s.validatorLabel),
			))
			s.logger.Warn("conflict scorer: LLM validation failed, skipping candidate",
				"error", err, "decision_a", decisionID, "decision_b", cand.ID)
			return validationVerdict{}, false, err
		}
		s.metrics.llmCalls.Add(ctx, 1, metric.WithAttributes(
			attribute.String("result", "success"),
			attribute.String("validator", s.validatorLabel),
		))
		if result.Relationship == "supersession" {
			s.metrics.supersessionSuppressed.Add(ctx, 1)
			s.logger.Debug("conflict scorer: supersession recorded as supersedes suggestion, not opened as conflict",
				"decision_a", decisionID, "decision_b", cand.ID,
				"explanation", result.Explanation)
			r := result
			return validationVerdict{supersession: &r}, false, nil
		}
		if !result.IsConflict() {
			if result.DowngradedBy != "" {
				s.metrics.contractDowngraded.Add(ctx, 1,
					metric.WithAttributes(attribute.String("contract", result.DowngradedBy)))
				s.logger.Info("conflict scorer: verdict downgraded by parser contract",
					"decision_a", decisionID, "decision_b", cand.ID,
					"contract", result.DowngradedBy, "relationship", result.Relationship)
			}
			s.logger.Debug("conflict scorer: LLM classified as non-conflict",
				"decision_a", decisionID, "decision_b", cand.ID,
				"relationship", result.Relationship, "explanation", result.Explanation)
			return validationVerdict{}, false, nil
		}

		v := validationVerdict{
			method:       "llm_v2",
			relationship: &result.Relationship,
		}
		if result.SharedQuestion != "" {
			q := result.SharedQuestion
			v.disputedQuestion = &q
		}
		if result.Explanation != "" {
			v.explanation = &result.Explanation
		}
		if result.Category != "" {
			v.category = &result.Category
		}
		if result.Severity != "" {
			v.severity = &result.Severity
		}
		return v, true, nil

	default:
		if sc.bestMethod != "claim" {
			s.metrics.noopClaimGateFiltered.Add(ctx, 1)
			s.logger.Debug("conflict scorer: noop claim gate filtered pair",
				"decision_a", decisionID, "decision_b", cand.ID,
				"method", sc.bestMethod, "significance", sc.bestSig)
			return validationVerdict{}, false, nil
		}
		return validationVerdict{method: sc.bestMethod}, true, nil
	}
}

// persistConflictVerdict enriches, groups, deduplicates, checks precedent
// reopening, inserts, and notifies for a confirmed conflict verdict.
func (s *Scorer) persistConflictVerdict(
	ctx context.Context,
	d model.Decision,
	sc candidateScore,
	verdict validationVerdict,
	ticketRefsA, ticketRefsB []string,
	orgID uuid.UUID,
) (bool, error) {
	cand := sc.cand
	decisionID := d.ID

	severity := verdict.severity
	if severity == nil {
		computed := ComputeSeverity(SeverityInput{
			DecisionTypeA: d.DecisionType,
			DecisionTypeB: cand.DecisionType,
			ConfidenceA:   d.Confidence,
			ConfidenceB:   cand.Confidence,
			Category:      derefString(verdict.category),
		})
		if computed != "" {
			severity = &computed
		}
	}

	kind := model.ConflictKindCrossAgent
	if d.AgentID == cand.AgentID {
		kind = model.ConflictKindSelfContradiction
	}
	earliestAt := d.TransactionTime
	if cand.TransactionTime.After(earliestAt) {
		earliestAt = cand.TransactionTime
	}

	c := model.DecisionConflict{
		ConflictKind:       kind,
		DecisionAID:        decisionID,
		DecisionBID:        cand.ID,
		OrgID:              orgID,
		AgentA:             d.AgentID,
		AgentB:             cand.AgentID,
		DecisionTypeA:      d.DecisionType,
		DecisionTypeB:      cand.DecisionType,
		OutcomeA:           d.Outcome,
		OutcomeB:           cand.Outcome,
		TopicSimilarity:    ptr(sc.topicSim),
		OutcomeDivergence:  ptr(sc.bestDiv),
		Significance:       ptr(sc.bestSig),
		ScoringMethod:      verdict.method,
		Explanation:        verdict.explanation,
		Category:           verdict.category,
		Severity:           severity,
		Relationship:       verdict.relationship,
		ConfidenceWeight:   ptr(sc.confWeight),
		TemporalDecay:      ptr(sc.decay),
		Status:             "open",
		ClaimTextA:         sc.claimFragA,
		ClaimTextB:         sc.claimFragB,
		EarliestPossibleAt: &earliestAt,
		ProjectA:           d.Project,
		ProjectB:           cand.Project,
		DisputedQuestion:   verdict.disputedQuestion,
	}

	branchA := extractGitBranch(d.AgentContext)
	branchB := extractGitBranch(cand.AgentContext)
	if branchA != "" && branchB != "" && branchA != branchB {
		note := fmt.Sprintf(" [Branch context: Decision A on %q, Decision B on %q — consider whether this represents parallel work.]", branchA, branchB)
		appendConflictExplanation(&c, note)
	}
	if note := ticketContextNote(ticketRefsA, ticketRefsB); note != "" {
		appendConflictExplanation(&c, note)
	}

	if d.Embedding != nil {
		groupID, grpErr := s.db.FindOrCreateTopicGroup(ctx,
			orgID, d.AgentID, cand.AgentID, kind,
			d.DecisionType, *d.Embedding,
			c.EarliestPossibleAt,
		)
		if grpErr != nil {
			s.logger.Warn("conflict scorer: topic group lookup failed, falling back",
				"error", grpErr, "decision_a", decisionID, "decision_b", cand.ID)
		} else {
			c.GroupID = &groupID
		}
	}

	if c.GroupID != nil {
		alreadyGrouped, grpErr := s.db.HasGroupParticipation(ctx, orgID, *c.GroupID, decisionID, cand.ID)
		if grpErr != nil {
			s.logger.Warn("conflict scorer: group participation check failed",
				"error", grpErr, "group_id", c.GroupID)
		} else if alreadyGrouped {
			s.metrics.transitiveGroupFiltered.Add(ctx, 1)
			s.logger.Debug("conflict scorer: transitive group dedup suppressed pair",
				"decision_a", decisionID, "decision_b", cand.ID,
				"group_id", c.GroupID)
			return false, nil
		}
	}

	if d.OutcomeEmbedding != nil && cand.OutcomeEmbedding != nil {
		s.checkAndEscalateReopenedResolution(ctx, &c, d, cand, orgID)
	}

	_, inserted, err := s.db.UpsertScoredConflict(ctx, c)
	if err != nil {
		s.logger.Warn("conflict scorer: insert failed", "decision_a", decisionID, "decision_b", cand.ID, "error", err)
		return false, err
	}
	if !inserted {
		return false, nil
	}
	s.metrics.detected.Add(ctx, 1, metric.WithAttributes(
		attribute.String("scoring_method", verdict.method),
		attribute.String("relationship", derefOrUnknown(verdict.relationship)),
		attribute.String("conflict_kind", string(kind)),
		attribute.String("severity", derefOrUnknown(c.Severity)),
	))
	s.metrics.significanceDist.Record(ctx, sc.bestSig)

	// The conflict_notifications trigger journals and publishes the insert.
	if c.ReopensResolutionID != nil {
		s.logger.Warn("conflict scorer: precedent reopened", "decision_a", decisionID,
			"decision_b", cand.ID, "prior_resolution", *c.ReopensResolutionID)
	}
	return true, nil
}

func appendConflictExplanation(c *model.DecisionConflict, note string) {
	if c.Explanation != nil {
		annotated := *c.Explanation + note
		c.Explanation = &annotated
	} else {
		c.Explanation = &note
	}
}

func (s *Scorer) checkAndEscalateReopenedResolution(ctx context.Context, c *model.DecisionConflict, d, cand model.Decision, orgID uuid.UUID) {
	match, matchErr := s.db.FindReopenedResolution(ctx, orgID,
		d.ID, cand.ID,
		*d.OutcomeEmbedding, *cand.OutcomeEmbedding,
		0.80,
	)
	if matchErr != nil {
		s.logger.Warn("conflict scorer: reopened resolution check failed",
			"error", matchErr, "decision_a", d.ID, "decision_b", cand.ID)
		return
	}
	if match == nil {
		return
	}
	c.ReopensResolutionID = &match.ResolutionID
	critical := "critical"
	c.Severity = &critical

	priorNote := fmt.Sprintf("ESCALATED: contradicts prior resolution (conflict %s) where %s's approach prevailed.",
		match.ResolutionID, match.WinningAgent)
	if c.Explanation != nil {
		combined := priorNote + " " + *c.Explanation
		c.Explanation = &combined
	} else {
		c.Explanation = &priorNote
	}

}

// bestClaimConflict finds the most significant claim-level conflict between
// two decisions. Returns (significance, divergence, claimTextA, claimTextB).
// If no claim pairs qualify, returns (0, 0, "", "").
func (s *Scorer) bestClaimConflict(claimsA, claimsB []storage.Claim, topicSim float64) (float64, float64, string, string) {
	if len(claimsA) == 0 || len(claimsB) == 0 {
		return 0, 0, "", ""
	}
	var bestSig, bestDiv float64
	var bestClaimA, bestClaimB string

	for _, ca := range claimsA {
		if ca.Embedding == nil || !ConflictRelevantCategory(ca.Category) {
			continue
		}
		for _, cb := range claimsB {
			if cb.Embedding == nil || !ConflictRelevantCategory(cb.Category) {
				continue
			}
			claimSim := cosineSimilarity(ca.Embedding.Slice(), cb.Embedding.Slice())
			if claimSim < s.claimTopicSimFloor {
				continue // Claims are about different things.
			}
			claimDiv := 1.0 - claimSim
			if claimDiv < s.claimDivFloor {
				continue // Claims effectively agree.
			}
			// Use decision-level topic similarity scaled by claim divergence.
			// This rewards high overall topic overlap (same codebase/domain)
			// combined with specific claim disagreements.
			sig := topicSim * claimDiv
			if sig > bestSig {
				bestSig = sig
				bestDiv = claimDiv
				bestClaimA = ca.ClaimText
				bestClaimB = cb.ClaimText
			}
		}
	}
	return bestSig, bestDiv, bestClaimA, bestClaimB
}

// BackfillScoring processes at most batchSize work items. Due retries are
// independent of discovery, the current ANN ranking and the backfill window.
// A failed call durably queued for retry does not halt successful siblings.
// Failure to record work still stops the sweep after all workers finish.
func (s *Scorer) BackfillScoring(ctx context.Context, batchSize int) (int, error) {
	if batchSize <= 0 {
		batchSize = 1000
	}
	var since time.Time
	if s.backfillWindow > 0 {
		since = time.Now().Add(-s.backfillWindow)
	}
	var retries []storage.ScoringPair
	var refs []storage.DecisionRef
	var err error
	if s.HasLLMValidator() || s.pairwiseScorer != nil {
		retries, err = s.db.DueScoringPairs(ctx, s.ScoringVersion(), batchSize)
		if err != nil {
			return 0, err
		}
	}
	if remaining := batchSize - len(retries); remaining > 0 {
		refs, err = s.db.FindEmbeddedDecisionIDsSince(ctx, remaining, since)
		if err != nil {
			return 0, err
		}
	}

	cache := &pairCache{seen: make(map[[2]uuid.UUID]bool)}
	var processed atomic.Int32

	g, gCtx := errgroup.WithContext(ctx)
	g.SetLimit(s.backfillWorkers)

	for _, pair := range retries {
		g.Go(func() error {
			if err := s.retryPair(gCtx, pair); err != nil {
				s.logger.Warn("conflict scorer: retry not recorded", "decision_a", pair.SourceID, "decision_b", pair.CandidateID, "error", err)
			} else {
				processed.Add(1)
			}
			return nil
		})
	}

	for _, ref := range refs {
		g.Go(func() error {
			select {
			case <-gCtx.Done():
				return gCtx.Err()
			default:
			}
			if s.scoreForDecision(gCtx, ref.ID, ref.OrgID, cache) {
				processed.Add(1)
			}
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return int(processed.Load()), err
	}
	n := int(processed.Load())
	if err := ctx.Err(); err != nil {
		return n, err
	}
	if total := len(refs) + len(retries); n != total {
		return n, fmt.Errorf("conflict scoring incomplete for %d of %d work items", total-n, total)
	}
	return n, nil
}

// HasLLMValidator returns true if the scorer has a non-noop validator configured.
func (s *Scorer) HasLLMValidator() bool {
	_, isNoop := s.validator.(NoopValidator)
	return !isNoop
}

// Validator returns the underlying Validator for inspection (e.g., type assertions
// to access provider-specific methods like OllamaValidator.Warmup).
func (s *Scorer) Validator() Validator {
	return s.validator
}

// ClearUnvalidatedConflicts deletes all scored_conflicts that were not validated
// by the current LLM classifier (llm_v2). Old 'llm' (binary verdict) and
// non-LLM conflicts are stale and will be re-scored through the new classifier.
// Returns the number of rows deleted.
// SECURITY: Intentionally global — one-time startup migration that clears stale
// conflicts across all orgs when transitioning to LLM validation.
// Only open conflicts are removed; resolved and false_positive conflicts
// represent explicit human decisions and are preserved.
func (s *Scorer) ClearUnvalidatedConflicts(ctx context.Context) (int, error) {
	tx, err := s.db.Pool().Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("conflicts: begin clear unvalidated tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	n, err := storage.ClearScoringConflictsTx(ctx, tx, false)
	if err != nil {
		return 0, err
	}
	if n > 0 {
		if err := storage.InsertMutationAuditTx(ctx, tx, storage.MutationAuditEntry{
			ActorAgentID: "system",
			ActorRole:    "platform_admin",
			Operation:    "clear_unvalidated_conflicts",
			ResourceType: "scored_conflicts",
			BeforeData:   map[string]any{"count": n},
			AfterData:    map[string]any{"deleted": n},
			Metadata:     map[string]any{"reason": "scoring_method_migration_to_llm_v2"},
		}); err != nil {
			return 0, fmt.Errorf("conflicts: audit clear unvalidated: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("conflicts: commit clear unvalidated: %w", err)
	}
	s.logger.Warn("startup: cleared unvalidated conflicts", "deleted", n, "reason", "scoring_method_migration_to_llm_v2")
	return n, nil
}

// CosineSimilarity computes the cosine similarity between two float32 vectors.
// Returns 0 if the vectors have different lengths, are empty, or either has zero norm.
func CosineSimilarity(a, b []float32) float64 {
	return cosineSimilarity(a, b)
}

func cosineSimilarity(a, b []float32) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		da, db := float64(a[i]), float64(b[i])
		dot += da * db
		normA += da * da
		normB += db * db
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB))
}

// ClearAllConflicts resets semantic discovery and validation across all
// organizations. Binding evidence, labels and prior resolutions survive.
// Returns the number of rows deleted.
// SECURITY: Intentionally global — one-time startup operation across all orgs.
// Set AKASHI_FORCE_CONFLICT_RESCORE=true to trigger.
func (s *Scorer) ClearAllConflicts(ctx context.Context) (int, error) {
	tx, err := s.db.Pool().Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("conflicts: begin clear all tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// A forced rescore is an explicit request to pay for fresh validations.
	// Keep other scorer versions' history and pending work intact.
	version := s.ScoringVersion()
	decisions, pairs, err := storage.ResetConflictScoringTx(ctx, tx, version)
	if err != nil {
		return 0, err
	}

	n, err := storage.ClearScoringConflictsTx(ctx, tx, true)
	if err != nil {
		return 0, err
	}
	if n > 0 || decisions > 0 || pairs > 0 {
		if err := storage.InsertMutationAuditTx(ctx, tx, storage.MutationAuditEntry{
			ActorAgentID: "system",
			ActorRole:    "platform_admin",
			Operation:    "clear_all_conflicts",
			ResourceType: "scored_conflicts",
			BeforeData:   map[string]any{"count": n},
			AfterData:    map[string]any{"deleted": n, "decisions_reset": decisions, "pairs_reset": pairs},
			Metadata:     map[string]any{"reason": "AKASHI_FORCE_CONFLICT_RESCORE", "scorer_version": version},
		}); err != nil {
			return 0, fmt.Errorf("conflicts: audit clear all: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("conflicts: commit clear all: %w", err)
	}
	s.logger.Warn("startup: forced conflict rescore", "deleted", n, "decisions_reset", decisions, "pairs_reset", pairs, "scorer_version", version)
	return n, nil
}

// temporalReassessmentWindow is defined in shared.go — it is referenced by the
// lite-compiled validator.go and so must live in an untagged file.

// reviewTypes is defined in shared.go — it is referenced by the lite-compiled
// validator.go and so must live in an untagged file.

func ticketContextNote(a, b []string) string {
	if len(a) == 0 || len(b) == 0 {
		return ""
	}
	refsA := strings.Join(a, ", ")
	refsB := strings.Join(b, ", ")
	if ticketRefsOverlap(a, b) {
		return fmt.Sprintf(" [Ticket context: Decision A references %s; Decision B references %s. Shared ticket references were available during validation.]", refsA, refsB)
	}
	return fmt.Sprintf(" [Ticket context: Decision A references %s; Decision B references %s. Non-overlapping ticket references were available during validation; the conflict was retained because validation found the same design question or an explicit supersession/rejection.]", refsA, refsB)
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func ptr[T any](v T) *T { return &v }

// derefOrUnknown returns the dereferenced string, or "unknown" if nil.
func derefOrUnknown(s *string) string {
	if s == nil {
		return "unknown"
	}
	return *s
}

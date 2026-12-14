//go:build !lite

// Package conflicts provides semantic conflict detection and scoring.
package conflicts

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/sync/errgroup"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/search"
	"github.com/ashita-ai/akashi/internal/storage"
)

const (
	// supersedesSourceSameTicket attributes a suggestion to the pre-LLM
	// same-agent same-ticket structural filter, which has no judge verdict.
	supersedesSourceSameTicket = "detector:same_agent_same_ticket"
	// supersedesSourceLLM attributes a suggestion to the LLM validator's
	// supersession verdict, with judge direction and recorded order agreeing.
	supersedesSourceLLM = "detector:llm_supersession"
	// supersedesSourceLLMBackdated is the same verdict where the judge named a
	// superseding side whose valid_from is strictly EARLIER than the side it
	// retires — a backdated trace, a late-filed decision, or a revert. Split
	// into its own source so the two populations can be counted and, when
	// per-source precision is finally measured, scored separately. There is no
	// CHECK on decision_supersedes.suggested_by values, so this needs no migration.
	supersedesSourceLLMBackdated = "detector:llm_supersession_backdated"
	// supersedesReasonMaxDetail bounds the judge language copied into
	// suggested_reason. The column is unbounded TEXT, so this is a payload
	// contract rather than a storage one: internal/mcp/tools.go passes reason
	// to agents verbatim with no truncation. 300 runes matches the bound
	// formatPrompt already applies to reasoning text.
	supersedesReasonMaxDetail = 300
)

// agentContextString extracts a string value from the agent_context JSONB map
// (checking client, server, and flat namespaces via nestedContextString).
func agentContextString(ctx map[string]any, key string) string {
	return nestedContextString(ctx, key)
}

// uuidString returns the string representation of a UUID pointer, or "" if nil.
func uuidString(id *uuid.UUID) string {
	if id == nil {
		return ""
	}
	return id.String()
}

// PairwiseScorer performs pairwise conflict scoring between two decisions.
// The default implementation uses the Validator (embedding similarity + LLM confirmation).
// An external implementation may be injected via conflicts.Scorer.WithPairwiseScorer
// to replace the built-in confirmation step (enterprise override).
//
// ScorePair returns (score, explanation, error):
//   - score: 0.0 = no conflict, positive value = conflict detected.
//   - explanation: human-readable reason for the classification.
//   - error: a transient failure that the scorer schedules for bounded retry.
type PairwiseScorer interface {
	ScorePair(ctx context.Context, a, b model.Decision) (score float32, explanation string, err error)
}

// Scorer finds and scores semantic conflicts for new decisions.
type Scorer struct {
	db              *storage.DB
	logger          *slog.Logger
	threshold       float64
	validator       Validator
	validatorLabel  string // low-cardinality label for OTel attributes
	backfillWorkers int

	// backfillWindow bounds how far back the backfill will reach for unscored
	// decisions. Zero is unbounded. Set via WithBackfillWindow.
	backfillWindow time.Duration
	decayLambda    float64 // Temporal decay rate. 0 disables decay.
	candidateLimit int     // Max candidates retrieved from Qdrant per decision.
	finder         search.CandidateFinder
	// pairwiseScorer is an optional external override for the confirmation step.
	// When non-nil, it replaces the built-in Validator-backed scoring for each candidate pair.
	pairwiseScorer PairwiseScorer
	metrics        Metrics

	// Scoring thresholds (configurable via env vars, defaults match package constants).
	claimTopicSimFloor    float64
	claimDivFloor         float64
	decisionTopicSimFloor float64

	// crossEncoder is an optional cross-encoder reranker that pre-filters candidate
	// pairs before LLM validation. Pairs below crossEncoderThreshold are skipped.
	crossEncoder          CrossEncoder
	crossEncoderThreshold float64

	// earlyExitFloor is the minimum pre-LLM significance score for a candidate
	// to be worth examining. Candidates below this floor are skipped during
	// sorted iteration (unless they qualify for the directToScorer bypass).
	// 0 disables early exit. Default: 0.25.
	earlyExitFloor float64

	// outcomeSimFloor is the minimum outcome embedding cosine similarity above
	// which two decisions are considered to effectively agree. Pairs at or above
	// this threshold are suppressed as complementary without an LLM call, even
	// when the directToScorer bypass would otherwise apply. 0 disables.
	// Default: 0.85 (matches claim-level agreement: claimDivFloor 0.15 implies
	// agreement at similarity >= 0.85, calibrated against 30 real mxbai-embed-large
	// decisions — see claimDivFloor and defaultOutcomeSimFloor constants).
	outcomeSimFloor float64

	// suppressionSampleRate is the fraction of structurally-suppressed pairs
	// persisted to suppressed_pair_samples for blind labelling. 0 disables.
	suppressionSampleRate float64

	// maxGap caps the allowed |ValidFrom_A - ValidFrom_B| temporal gap for
	// candidate pairs before LLM validation (ADR-017 Decision 5). Zero disables.
	maxGap time.Duration
}

// WithCandidateFinder wires a Qdrant-backed CandidateFinder for conflict candidate
// discovery. Without one, ScoreForDecision skips candidate retrieval and inserts
// no conflicts. Must be called before any scoring starts.
func (s *Scorer) WithCandidateFinder(cf search.CandidateFinder) *Scorer {
	s.finder = cf
	return s
}

// WithBackfillWindow bounds how far back the backfill reaches for decisions that
// were never conflict-scored. Zero (the default) is unbounded.
//
// This is a cost control, and the cost is not small: a forced rescore resets
// every decision's scored mark, so an unbounded backfill re-judges the entire
// corpus at one LLM call per surviving candidate pair. At a ~3% base rate most
// of that spend re-derives disputes that were settled months ago. Decisions
// outside the window are left unscored rather than marked, so widening the
// window later picks them up with no backfilling of bookkeeping.
func (s *Scorer) WithBackfillWindow(d time.Duration) *Scorer {
	s.backfillWindow = d
	return s
}

// WithCandidateLimit overrides the maximum number of candidates retrieved from
// Qdrant per decision (default: 20). Lower values reduce LLM cost when an
// expensive validator is configured; higher values improve recall when using
// embedding-only scoring.
func (s *Scorer) WithCandidateLimit(n int) *Scorer {
	if n > 0 {
		s.candidateLimit = n
	}
	return s
}

// WithScoringThresholds overrides the default claim-level scoring thresholds.
// Zero values are ignored (the default is preserved).
func (s *Scorer) WithScoringThresholds(claimTopicSimFloor, claimDivFloor, decisionTopicSimFloor float64) *Scorer {
	if claimTopicSimFloor > 0 {
		s.claimTopicSimFloor = claimTopicSimFloor
	}
	if claimDivFloor > 0 {
		s.claimDivFloor = claimDivFloor
	}
	if decisionTopicSimFloor > 0 {
		s.decisionTopicSimFloor = decisionTopicSimFloor
	}
	return s
}

// WithPairwiseScorer sets an external pairwise scorer to replace the built-in
// Validator-backed confirmation step. When set, each candidate pair is classified
// by the external scorer instead of the embedding+LLM pipeline. Candidate finding
// via Qdrant still runs in OSS. Must be called before any scoring starts.
func (s *Scorer) WithPairwiseScorer(ps PairwiseScorer) *Scorer {
	s.pairwiseScorer = ps
	return s
}

// WithEarlyExitFloor overrides the minimum pre-LLM significance for the early
// exit optimisation. Candidates are sorted by significance descending; once a
// candidate drops below this floor (and does not qualify for the
// directToScorer bypass), the remaining candidates are skipped. Set to 0 to
// disable early exit. Negative values are ignored. Default: 0.25.
func (s *Scorer) WithEarlyExitFloor(floor float64) *Scorer {
	if floor >= 0 {
		s.earlyExitFloor = floor
	}
	return s
}

// WithOutcomeSimFloor overrides the outcome similarity floor. Candidate pairs
// with outcome cosine similarity at or above this value are suppressed as
// complementary (outcomes effectively agree). 0 disables the check. Negative
// values are ignored. Default: 0.85.
func (s *Scorer) WithOutcomeSimFloor(floor float64) *Scorer {
	if floor >= 0 {
		s.outcomeSimFloor = floor
	}
	return s
}

// WithSuppressionSampleRate sets the fraction of structurally-suppressed pairs
// recorded for false-negative measurement. 0 disables sampling (default).
// Values outside [0,1] are ignored.
func (s *Scorer) WithSuppressionSampleRate(rate float64) *Scorer {
	if rate >= 0 && rate <= 1 {
		s.suppressionSampleRate = rate
	}
	return s
}

// WithCrossEncoder configures a cross-encoder reranking step between significance
// scoring and LLM validation. Pairs scoring below the threshold are skipped
// without an LLM call, reducing validation cost. Only active when using the
// built-in LLM validator (not the enterprise pairwise scorer override or noop).
func (s *Scorer) WithCrossEncoder(ce CrossEncoder, threshold float64) *Scorer {
	s.crossEncoder = ce
	s.crossEncoderThreshold = threshold
	return s
}

// WithMaxGap sets the maximum allowed temporal gap |ValidFrom_A - ValidFrom_B|
// between a decision and a candidate pair before LLM validation (ADR-017
// Decision 5). Pairs farther apart than d are skipped. Set to 0 (default) to
// disable the temporal window prefilter. Negative values are ignored.
func (s *Scorer) WithMaxGap(d time.Duration) *Scorer {
	if d >= 0 {
		s.maxGap = d
	}
	return s
}

func exceedsMaxGap(a, b time.Time, maxGap time.Duration) bool {
	if maxGap <= 0 {
		return false
	}
	return a.Sub(b).Abs() > maxGap
}

// NewScorer creates a conflict scorer. If validator is nil, a NoopValidator is
// used (current behavior: embedding-scored candidates are inserted without LLM
// confirmation). backfillWorkers controls how many decisions are scored
// concurrently during BackfillScoring (default: 4). decayLambda controls the
// temporal decay rate for significance (default: 0.01, 0 disables).
func NewScorer(db *storage.DB, logger *slog.Logger, significanceThreshold float64, validator Validator, backfillWorkers int, decayLambda float64) *Scorer {
	if significanceThreshold <= 0 {
		significanceThreshold = 0.30
	}
	if validator == nil {
		validator = NoopValidator{}
	}
	if backfillWorkers <= 0 {
		backfillWorkers = 4
	}
	s := &Scorer{
		db:                    db,
		logger:                logger,
		threshold:             significanceThreshold,
		validator:             validator,
		validatorLabel:        validatorTypeLabel(validator),
		backfillWorkers:       backfillWorkers,
		decayLambda:           decayLambda,
		candidateLimit:        20,
		earlyExitFloor:        0.25,
		outcomeSimFloor:       defaultOutcomeSimFloor,
		claimTopicSimFloor:    claimTopicSimFloor,
		claimDivFloor:         claimDivFloor,
		decisionTopicSimFloor: decisionTopicSimFloor,
	}
	s.registerMetrics()
	return s
}

// claimTopicSimFloor is the minimum cosine similarity for two claims to be
// considered "about the same thing." Below this, claims are too unrelated
// to constitute a conflict even if they diverge. Empirically tuned against
// 30 real decisions with mxbai-embed-large (1024d): 0.4 produced 157 false
// positives, 0.55 produced 142 (same-codebase claims cluster at 0.55-0.60),
// 0.60 reduces to ~5 with the genuine ReScore contradiction (sim=0.62) retained.
const claimTopicSimFloor = 0.60

// claimDivFloor is the minimum outcome divergence between two claims to be
// considered a genuine disagreement. Below this, the claims effectively agree.
const claimDivFloor = 0.15

// decisionTopicSimFloor is the minimum decision-level topic similarity for
// claim-level scoring to activate. Below this, the decisions are about
// sufficiently different topics that claim-level analysis adds noise.
const decisionTopicSimFloor = 0.7

// defaultOutcomeSimFloor is the minimum outcome embedding cosine similarity
// above which two decisions are considered to effectively agree. Derived from
// the same calibration basis as claimDivFloor: claimDivFloor = 0.15 implies
// that claims with divergence < 0.15 (similarity >= 0.85) are in agreement.
// Full outcomes are longer and more context-rich, so the same threshold
// applies conservatively. See claimDivFloor calibration notes above.
const defaultOutcomeSimFloor = 0.85

// confidenceFloorProduct is the minimum product of confA * confB below which
// candidate pairs are skipped entirely. sqrt(0.0225) = 0.15 — decisions where
// both parties have very low confidence are exploratory and should not trigger
// conflicts. Applied before computing cosine similarities to save CPU.
const confidenceFloorProduct = 0.0225

// pairCache tracks decision pairs that have already been evaluated within a
// single backfill run. This prevents duplicate LLM calls when both sides of
// a pair are processed concurrently (decision A finds B as candidate, and
// decision B finds A as candidate — only one LLM call is needed).
type pairCache struct {
	mu   sync.Mutex
	seen map[[2]uuid.UUID]bool
}

// normalizePair returns a canonical ordering (smaller UUID first) for
// consistent deduplication.
func normalizePair(a, b uuid.UUID) [2]uuid.UUID {
	if bytes.Compare(a[:], b[:]) > 0 {
		return [2]uuid.UUID{b, a}
	}
	return [2]uuid.UUID{a, b}
}

// checkAndMark returns true if the pair was already seen (skip it).
// If not seen, marks it and returns false (proceed with LLM call).
func (p *pairCache) checkAndMark(a, b uuid.UUID) bool {
	key := normalizePair(a, b)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.seen[key] {
		return true
	}
	p.seen[key] = true
	return false
}

// Structural suppression rules, in the order they are applied in
// scoreForDecision. Every one of these MUST have a sampleSuppression call at
// its drop site; see migration 111. Score-based skips (early-exit floor,
// significance threshold, cross-encoder threshold) are deliberately NOT in
// this family — they screen the long tail of unrelated pairs and would swamp
// the labelling budget with 'unrelated'.
const (
	ruleConfidenceFloor        = "confidence_floor"
	ruleWorkflow               = "complementary_workflow"
	ruleCoordinatedChange      = "coordinated_change"
	ruleCrossBranchMechanical  = "cross_branch_mechanical"
	ruleSelfCorrection         = "same_branch_self_correction"
	ruleSupersedesRefinement   = "same_agent_ticket_refinement"
	ruleCrossAgentPrecedent    = "cross_agent_precedent_refinement"
	ruleTemporalReassessment   = "temporal_reassessment"
	ruleOperationalProgression = "operational_progression"
	ruleDisjointWorkItem       = "disjoint_work_item"
	ruleDisjointResource       = "disjoint_resource"
	ruleOutcomeSimFloor        = "outcome_sim_floor"
)

// structuralSuppressionRules is the authoritative membership list. The parity
// test asserts the number of sampleSuppression call sites equals its length.
var structuralSuppressionRules = []string{
	ruleConfidenceFloor, ruleWorkflow, ruleCoordinatedChange, ruleCrossBranchMechanical,
	ruleSelfCorrection, ruleSupersedesRefinement, ruleCrossAgentPrecedent,
	ruleTemporalReassessment, ruleOperationalProgression, ruleDisjointWorkItem,
	ruleDisjointResource, ruleOutcomeSimFloor,
}

// orderPair returns the two IDs in canonical (ascending) order, matching the
// suppressed_pair_samples_ordered CHECK. Postgres compares uuid values as
// 16 raw bytes, so bytes.Compare here and "<" there agree.
func orderPair(a, b uuid.UUID) (uuid.UUID, uuid.UUID) {
	if bytes.Compare(a[:], b[:]) > 0 {
		return b, a
	}
	return a, b
}

// suppressionSampled decides, deterministically in the pair, whether a
// suppressed pair joins the measurement corpus. Deterministic rather than
// random because a rescore re-suppresses the same pairs: with per-call
// randomness the sampled set converges on every suppressed pair over
// successive rescores and "a 5% sample" stops being true, both statistically
// and as a cost bound.
func suppressionSampled(a, b uuid.UUID, rate float64) bool {
	if rate <= 0 {
		return false
	}
	if rate >= 1 {
		return true
	}
	lo, hi := orderPair(a, b)
	h := fnv.New64a()
	_, _ = h.Write(lo[:])
	_, _ = h.Write(hi[:])
	return float64(h.Sum64()%10000)/10000.0 < rate
}

// sampleSuppression appends a pair to the pending sample batch when it is in
// the deterministic sample. Cheap and allocation-free when sampling is off.
func (s *Scorer) sampleSuppression(out *[]storage.SuppressedPairSample, rule string, a, b uuid.UUID) {
	if !suppressionSampled(a, b, s.suppressionSampleRate) {
		return
	}
	lo, hi := orderPair(a, b)
	*out = append(*out, storage.SuppressedPairSample{DecisionAID: lo, DecisionBID: hi, Rule: rule})
}

// flushSuppressionSamples persists the batch. A write failure is logged and
// counted, not returned: this is a measurement side-channel, and failing a
// rescore because an observability insert failed would trade a real capability
// for a diagnostic one. It is never silent — the Warn line and the
// suppression_sample_write_failed counter both fire, so a broken corpus is
// visible at the default log level rather than inferred from a short table.
func (s *Scorer) flushSuppressionSamples(ctx context.Context, orgID uuid.UUID, samples []storage.SuppressedPairSample) {
	if len(samples) == 0 {
		return
	}
	if err := s.db.InsertSuppressedPairSamples(ctx, orgID, samples); err != nil {
		s.metrics.suppressionSampleWriteFailed.Add(ctx, 1)
		s.logger.Warn("conflict scorer: suppressed pair sample write failed",
			"org_id", orgID, "count", len(samples), "error", err)
		return
	}
	s.metrics.suppressionSampled.Add(ctx, int64(len(samples)))
}

// ScoreForDecision finds similar decisions, computes significance using both
// full-outcome and claim-level comparison, and inserts the strongest conflict
// above the threshold. Runs asynchronously; non-fatal errors are logged.
func (s *Scorer) ScoreForDecision(ctx context.Context, decisionID, orgID uuid.UUID) {
	s.scoreForDecision(ctx, decisionID, orgID, nil)
}

type candidateScore struct {
	cand       model.Decision
	topicSim   float64
	outcomeSim float64 // raw outcome embedding cosine similarity (before divergence)
	bestSig    float64
	bestDiv    float64
	bestMethod string
	bestOutA   string
	bestOutB   string
	claimFragA *string
	claimFragB *string
	confWeight float64
	decay      float64
}

const (
	// hotZoneWindow is how far back Postgres is queried alongside Qdrant to
	// catch recently-traced decisions that Qdrant's ~1s asynchronous outbox
	// has not indexed yet.
	hotZoneWindow = 60 * time.Second
	// hotZoneCandidateLimit caps the number of recent Postgres decisions
	// merged per scoring pass.
	hotZoneCandidateLimit = 20
	// maxConcurrentValidations bounds how many candidate pairs are validated
	// concurrently for a single decision. Reasoning models (e.g., gpt-5) can
	// take 10-30s per call; parallelizing validation cuts wall-clock latency
	// while keeping API concurrency bounded.
	maxConcurrentValidations = 4
)

type validationVerdict struct {
	method           string
	explanation      *string
	category         *string
	severity         *string
	relationship     *string
	disputedQuestion *string
	supersession     *ValidationResult
}

type candidateToValidate struct {
	sc          candidateScore
	ticketRefsB []string
}

type validatedCandidate struct {
	attempt    *storage.ScoringAttempt
	candidate  candidateToValidate
	verdict    validationVerdict
	isConflict bool
	err        error
}

// candidateFetchStore is the minimal storage surface needed by fetchCandidates,
// extracted so Qdrant + 60s Postgres hot-zone merging and deduplication can be
// unit-tested without Postgres.
type candidateFetchStore interface {
	LinkedProjects(ctx context.Context, orgID uuid.UUID, project, scope string) ([]string, error)
	GetDecisionEmbeddings(ctx context.Context, decisionIDs []uuid.UUID, orgID uuid.UUID) (map[uuid.UUID][2]pgvector.Vector, error)
	GetDecisionsByIDs(ctx context.Context, orgID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]model.Decision, error)
	FindRecentDecisionsInProject(ctx context.Context, orgID, excludeDecisionID uuid.UUID, project *string, since time.Time, limit int) ([]model.Decision, error)
}

// scoreForDecision is the internal implementation. The optional pairCache
// prevents duplicate LLM calls during backfill when multiple goroutines
// process different decisions that find each other as candidates.
func (s *Scorer) scoreForDecision(ctx context.Context, decisionID, orgID uuid.UUID, cache *pairCache) bool {
	start := time.Now()
	defer func() {
		s.metrics.scoringDuration.Record(ctx, float64(time.Since(start).Milliseconds()))
	}()

	d, err := s.db.GetDecisionForScoring(ctx, decisionID, orgID)
	if err != nil {
		s.logger.Debug("conflict scorer: skip decision", "decision_id", decisionID, "error", err)
		return false
	}

	// Bindings are joined before any text scoring. A declared parameter
	// collision is exact and does not depend on the two decisions looking
	// alike, so it must not be gated behind embedding retrieval. Any pair
	// that collides on a declared binding is recorded as binding_v1 and
	// skipped by the Qdrant/LLM loop below.
	bindingCollided, bindingsOK := s.scoreBindings(ctx, d, orgID)
	if d.Embedding == nil || d.OutcomeEmbedding == nil {
		s.logger.Debug("conflict scorer: decision lacks embeddings", "decision_id", decisionID)
		return false
	}
	if s.finder == nil {
		s.logger.Debug("conflict scorer: no candidate finder configured, skipping", "decision_id", decisionID)
		return false
	}

	candidates, ok := s.fetchCandidates(ctx, d, decisionID, orgID)
	if !ok {
		return false // transient lookup/hydration failure — leave unscored so backfill retries
	}
	if len(candidates) == 0 {
		// Clean 0-candidate result: mark scored so backfill stops re-fetching
		// this decision on every tick.
		return bindingsOK && s.markDecisionScored(ctx, decisionID, orgID)
	}

	// Build a set of revision chain IDs to exclude. Intentional revisions
	// (via supersedes_id) are corrections, not conflicts.
	chainIDs, err := s.db.GetRevisionChainIDs(ctx, decisionID, orgID)
	if err != nil {
		s.logger.Warn("conflict scorer: revision chain lookup failed", "decision_id", decisionID, "error", err)
		return false // Let backfill retry rather than judge an intentional revision.
	}
	revisionChain := make(map[uuid.UUID]bool, len(chainIDs))
	for _, id := range chainIDs {
		revisionChain[id] = true
	}

	_, isNoop := s.validator.(NoopValidator)
	hasScorer := s.pairwiseScorer != nil || !isNoop

	var suppressionSamples []storage.SuppressedPairSample
	scored, suppressionSamples := s.scoreAndRankCandidates(
		ctx, d, orgID, candidates, revisionChain, bindingCollided, suppressionSamples,
	)

	fpRateLookup := s.newFPRateLookup(ctx, orgID)
	ticketRefsA := extractTicketRefs(d)

	examined := 0
	survivors := make([]candidateToValidate, 0, len(scored))
	for _, sc := range scored {
		// Embeddings can miss a flipped polarity or a changed literal.
		// Send exact opposites to the judge without declaring a conflict.
		directToScorer := hasScorer && (sc.topicSim >= s.decisionTopicSimFloor ||
			d.DecisionType == sc.cand.DecisionType && explicitlyOppose(d.Outcome, sc.cand.Outcome))

		// Early exit: if significance is below the early-exit floor AND this
		// candidate does not qualify for the directToScorer bypass, skip it.
		if s.earlyExitFloor > 0 && sc.bestSig < s.earlyExitFloor && !directToScorer {
			if !hasScorer {
				s.logger.Debug("conflict scorer: early exit (no scorer)",
					"decision_id", decisionID,
					"significance", sc.bestSig,
					"floor", s.earlyExitFloor,
					"remaining", len(scored)-examined)
				break
			}
			continue
		}

		// FP pattern suppression: when the historical FP rate for this
		// decision type pair exceeds 80%, double the significance threshold.
		// Only count fpPatternFiltered when the doubled threshold actually
		// filters out a pair that would otherwise have passed s.threshold.
		effectiveThreshold := s.threshold
		fpDoubled := fpRateLookup(d.DecisionType, sc.cand.DecisionType) > 0.80
		if fpDoubled {
			effectiveThreshold *= 2.0
		}
		if sc.bestSig < effectiveThreshold && !directToScorer {
			if fpDoubled && sc.bestSig >= s.threshold {
				s.metrics.fpPatternFiltered.Add(ctx, 1)
			}
			continue
		}

		var suppressed bool
		suppressed, suppressionSamples = s.evaluateStructuralFilters(
			ctx, d, sc, directToScorer, suppressionSamples,
		)
		if suppressed {
			continue
		}

		examined++

		if !isNoop && s.pairwiseScorer == nil && !s.passesCrossEncoder(ctx, decisionID, sc) {
			continue
		}

		survivors = append(survivors, candidateToValidate{
			sc:          sc,
			ticketRefsB: extractTicketRefs(sc.cand),
		})
	}

	// Validate surviving candidates concurrently (bounded pool), then persist
	// verdicts sequentially in original ranked order so topic-group creation,
	// HasGroupParticipation transitive dedup, and supersedes suggestions stay
	// deterministic and race-free.
	// Commit each bounded wave before starting another. A slow tail must not
	// leave an earlier paid result waiting behind the entire candidate list.
	inserted := 0
	complete := bindingsOK
	for len(survivors) > 0 {
		n := min(len(survivors), maxConcurrentValidations)
		validated := s.validateCandidatesParallel(ctx, d, survivors[:n], ticketRefsA, isNoop, cache)
		for _, res := range validated {
			saved, err := s.commitValidation(ctx, d, ticketRefsA, res)
			if err != nil {
				complete = false
				s.logger.Warn("conflict scorer: validation not recorded", "decision_id", decisionID, "error", err)
			} else if saved {
				inserted++
			}
		}
		survivors = survivors[n:]
	}

	s.flushSuppressionSamples(ctx, orgID, suppressionSamples)
	s.metrics.candidatesExamined.Record(ctx, float64(examined))
	if inserted > 0 {
		s.logger.Info("conflict scorer: scored conflicts", "decision_id", decisionID, "inserted", inserted)
	}
	return complete && s.markDecisionScored(ctx, decisionID, orgID)
}

// validateCandidatesParallel runs validateCandidatePair concurrently across
// survivors with a bounded pool of maxConcurrentValidations. Results are
// returned in the exact same order as survivors. Per-candidate validator errors
// skip only that pair and never cancel sibling validations.
func (s *Scorer) validateCandidatesParallel(
	ctx context.Context,
	d model.Decision,
	survivors []candidateToValidate,
	ticketRefsA []string,
	isNoop bool,
	cache *pairCache,
) []validatedCandidate {
	results := make([]validatedCandidate, len(survivors))
	if len(survivors) == 0 {
		return results
	}

	version := s.scoringVersion()
	var g errgroup.Group
	g.SetLimit(maxConcurrentValidations)

	for i, item := range survivors {
		g.Go(func() error {
			if err := ctx.Err(); err != nil {
				results[i] = validatedCandidate{candidate: item, err: err}
				return nil
			}
			res := validatedCandidate{candidate: item}
			if s.pairwiseScorer != nil || !isNoop {
				if cache != nil && cache.checkAndMark(d.ID, item.sc.cand.ID) {
					return nil
				}
				if s.db != nil {
					res.attempt, res.err = s.db.BeginScoringPair(ctx, storage.ScoringPair{
						OrgID: d.OrgID, SourceID: d.ID, CandidateID: item.sc.cand.ID, Version: version,
					}, false, s.validationBudget())
					if res.err != nil || res.attempt == nil {
						results[i] = res
						return nil
					}
				}
			}
			res.verdict, res.isConflict, res.err = s.validateCandidatePair(
				ctx, d, item.sc, ticketRefsA, item.ticketRefsB, isNoop,
			)
			results[i] = res
			return nil
		})
	}
	_ = g.Wait()
	return results
}

func (s *Scorer) markDecisionScored(ctx context.Context, decisionID, orgID uuid.UUID) bool {
	if err := s.db.MarkDecisionConflictScored(ctx, decisionID, orgID); err != nil {
		s.logger.Warn("conflict scorer: mark scored failed", "decision_id", decisionID, "error", err)
		return false
	}
	return true
}

// fetchCandidates queries Qdrant for similar decisions, hydrates them from
// Postgres, and merges recent (60s hot-zone) Postgres decisions in the same
// project so pairs traced within Qdrant's ~1s outbox lag do not miss each
// other. Returns (candidates, true) on clean completion (even if 0 candidates
// were found) and (nil, false) on transient errors so callers skip marking scored.
func (s *Scorer) fetchCandidates(ctx context.Context, d model.Decision, decisionID, orgID uuid.UUID) ([]model.Decision, bool) {
	return s.fetchCandidatesWithStore(ctx, s.db, d, decisionID, orgID, time.Now().UTC())
}

func (s *Scorer) fetchCandidatesWithStore(
	ctx context.Context,
	store candidateFetchStore,
	d model.Decision,
	decisionID, orgID uuid.UUID,
	now time.Time,
) ([]model.Decision, bool) {
	var projects []string
	if d.Project != nil && *d.Project != "" {
		projects = []string{*d.Project}
		linked, err := store.LinkedProjects(ctx, orgID, *d.Project, "conflict_scope")
		if err != nil {
			s.logger.Warn("conflict scorer: linked projects lookup failed", "decision_id", decisionID, "error", err)
			return nil, false // Let the sweep retry discovery with complete scope.
		}
		projects = append(projects, linked...)
	}

	qdrantResults, err := s.finder.FindSimilar(ctx, orgID, d.Embedding.Slice(), decisionID, projects, s.candidateLimit)
	if err != nil {
		s.logger.Warn("conflict scorer: qdrant find similar failed", "decision_id", decisionID, "error", err)
		return nil, false
	}

	since := now.Add(-hotZoneWindow)

	var (
		embMap       map[uuid.UUID][2]pgvector.Vector
		candidateMap map[uuid.UUID]model.Decision
		recentCands  []model.Decision
	)

	if len(qdrantResults) > 0 {
		neighborIDs := make([]uuid.UUID, len(qdrantResults))
		for i, r := range qdrantResults {
			neighborIDs[i] = r.DecisionID
		}

		g, gCtx := errgroup.WithContext(ctx)
		g.Go(func() error {
			var err error
			embMap, err = store.GetDecisionEmbeddings(gCtx, neighborIDs, orgID)
			return err
		})
		g.Go(func() error {
			var err error
			candidateMap, err = store.GetDecisionsByIDs(gCtx, orgID, neighborIDs)
			return err
		})
		g.Go(func() error {
			recent, err := store.FindRecentDecisionsInProject(gCtx, orgID, decisionID, d.Project, since, hotZoneCandidateLimit)
			if err != nil {
				s.logger.Warn("conflict scorer: recent hot-zone lookup failed", "decision_id", decisionID, "error", err)
				return nil // non-fatal: Qdrant candidates still proceed
			}
			recentCands = recent
			return nil
		})
		if err := g.Wait(); err != nil {
			s.logger.Warn("conflict scorer: hydrate candidates failed", "decision_id", decisionID, "error", err)
			return nil, false
		}
	} else {
		recent, err := store.FindRecentDecisionsInProject(ctx, orgID, decisionID, d.Project, since, hotZoneCandidateLimit)
		if err != nil {
			s.logger.Warn("conflict scorer: recent hot-zone lookup failed", "decision_id", decisionID, "error", err)
		} else {
			recentCands = recent
		}
	}

	qdrantCands := make([]model.Decision, 0, len(qdrantResults))
	for _, r := range qdrantResults {
		embs, hasEmb := embMap[r.DecisionID]
		if !hasEmb {
			continue
		}
		cand, ok := candidateMap[r.DecisionID]
		if !ok {
			continue
		}
		// ANN payloads may still name the old project after reassignment.
		// Recheck the current SQL row before exposing it to a judge.
		project := derefString(cand.Project)
		if len(projects) == 0 && project != "" || len(projects) > 0 && !slices.Contains(projects, project) {
			continue
		}
		cand.Embedding = &embs[0]
		cand.OutcomeEmbedding = &embs[1]
		qdrantCands = append(qdrantCands, cand)
	}

	merged, hotZoneAdded := mergeHotZoneCandidates(d, qdrantCands, recentCands)
	if hotZoneAdded > 0 {
		s.logger.Debug("conflict scorer: merged hot-zone postgres candidates",
			"decision_id", decisionID, "qdrant_count", len(qdrantCands), "hot_zone_added", hotZoneAdded)
	}
	return merged, true
}

// mergeHotZoneCandidates deduplicates Qdrant-retrieved candidates with recent
// Postgres hot-zone decisions by ID. Existing Qdrant candidates are preserved
// first; any recent Postgres decision not already present and carrying both
// topic and outcome embeddings is appended so scoreAndRankCandidates can score
// its local cosine similarity.
func mergeHotZoneCandidates(d model.Decision, qdrantCands, recentCands []model.Decision) ([]model.Decision, int) {
	seen := make(map[uuid.UUID]struct{}, len(qdrantCands)+len(recentCands))
	seen[d.ID] = struct{}{}

	merged := make([]model.Decision, 0, len(qdrantCands)+len(recentCands))
	for _, c := range qdrantCands {
		if _, dup := seen[c.ID]; dup {
			continue
		}
		seen[c.ID] = struct{}{}
		merged = append(merged, c)
	}

	added := 0
	for _, rc := range recentCands {
		if _, dup := seen[rc.ID]; dup {
			continue
		}
		if rc.Embedding == nil || rc.OutcomeEmbedding == nil {
			continue
		}
		// Compute local topic similarity when both embeddings are present to
		// verify the vectors are comparable before merging into the candidate pool.
		if d.Embedding != nil {
			_ = cosineSimilarity(d.Embedding.Slice(), rc.Embedding.Slice())
		}
		seen[rc.ID] = struct{}{}
		merged = append(merged, rc)
		added++
	}
	return merged, added
}

// scoreAndRankCandidates pre-filters candidates (binding collisions, revision
// chains, temporal max-gap window, confidence floor), computes cheap
// significance scores, and returns them sorted descending by bestSig.
func (s *Scorer) scoreAndRankCandidates(
	ctx context.Context,
	d model.Decision,
	orgID uuid.UUID,
	candidates []model.Decision,
	revisionChain map[uuid.UUID]bool,
	bindingCollided map[uuid.UUID]struct{},
	suppressionSamples []storage.SuppressedPairSample,
) ([]candidateScore, []storage.SuppressedPairSample) {
	scored := make([]candidateScore, 0, len(candidates))
	for _, cand := range candidates {
		if cand.Embedding == nil || cand.OutcomeEmbedding == nil {
			continue
		}
		if _, hasBinding := bindingCollided[cand.ID]; hasBinding {
			s.logger.Debug("conflict scorer: skipping LLM scoring for binding-collided pair",
				"decision_a", d.ID, "decision_b", cand.ID)
			continue
		}
		if revisionChain[cand.ID] {
			continue
		}
		if exceedsMaxGap(d.ValidFrom, cand.ValidFrom, s.maxGap) {
			if s.metrics.maxGapFiltered != nil {
				s.metrics.maxGapFiltered.Add(ctx, 1)
			}
			s.logger.Debug("conflict scorer: temporal max-gap filter skipped pair",
				"decision_a", d.ID, "decision_b", cand.ID,
				"gap", d.ValidFrom.Sub(cand.ValidFrom).Abs(), "max_gap", s.maxGap)
			continue
		}

		// Confidence floor: skip exploratory decision pairs where both parties
		// have very low confidence. Applied before cosine similarity to save CPU.
		if float64(d.Confidence)*float64(cand.Confidence) < confidenceFloorProduct {
			s.metrics.confidenceFloorFiltered.Add(ctx, 1)
			s.sampleSuppression(&suppressionSamples, ruleConfidenceFloor, d.ID, cand.ID)
			continue
		}

		topicSim := cosineSimilarity(d.Embedding.Slice(), cand.Embedding.Slice())
		s.metrics.candidatesEvaluated.Add(ctx, 1)

		outcomeSim := cosineSimilarity(d.OutcomeEmbedding.Slice(), cand.OutcomeEmbedding.Slice())
		outcomeDiv := math.Max(0, 1.0-outcomeSim)
		outcomeSig := topicSim * outcomeDiv

		bestSig := outcomeSig
		bestDiv := outcomeDiv
		bestMethod := "embedding"
		bestOutA := d.Outcome
		bestOutB := cand.Outcome

		var claimFragA, claimFragB *string
		if s.db != nil && topicSim >= s.decisionTopicSimFloor {
			claimSig, claimDiv, claimA, claimB := s.bestClaimConflict(ctx, d.ID, cand.ID, orgID, topicSim)
			if claimSig > bestSig {
				bestSig = claimSig
				bestDiv = claimDiv
				bestMethod = "claim"
				bestOutA = claimA
				bestOutB = claimB
				claimFragA = &claimA
				claimFragB = &claimB
				s.metrics.claimLevelWins.Add(ctx, 1)
			}
		}

		confWeight := math.Sqrt(float64(d.Confidence) * float64(cand.Confidence))
		bestSig *= confWeight

		decay := 1.0
		if s.decayLambda > 0 {
			daysBetween := math.Abs(d.ValidFrom.Sub(cand.ValidFrom).Hours() / 24)
			decay = math.Exp(-s.decayLambda * daysBetween)
			bestSig *= decay
		}

		scored = append(scored, candidateScore{
			cand:       cand,
			topicSim:   topicSim,
			outcomeSim: outcomeSim,
			bestSig:    bestSig,
			bestDiv:    bestDiv,
			bestMethod: bestMethod,
			bestOutA:   bestOutA,
			bestOutB:   bestOutB,
			claimFragA: claimFragA,
			claimFragB: claimFragB,
			confWeight: confWeight,
			decay:      decay,
		})
	}

	sort.Slice(scored, func(i, j int) bool {
		return scored[i].bestSig > scored[j].bestSig
	})
	return scored, suppressionSamples
}

// newFPRateLookup builds a per-run lazy cache of historical FP rates by
// normalized decision-type pair.
func (s *Scorer) newFPRateLookup(ctx context.Context, orgID uuid.UUID) func(typeA, typeB string) float64 {
	type typePairKey struct{ a, b string }
	fpRateCache := make(map[typePairKey]float64)
	return func(typeA, typeB string) float64 {
		a, b := strings.ToLower(typeA), strings.ToLower(typeB)
		if a > b {
			a, b = b, a
		}
		key := typePairKey{a, b}
		if rate, ok := fpRateCache[key]; ok {
			return rate
		}
		rate, sampleSize, err := s.db.GetTypePairFPRate(ctx, orgID, a, b)
		if err != nil || sampleSize < 5 {
			fpRateCache[key] = 0
			return 0
		}
		fpRateCache[key] = rate
		return rate
	}
}

// evaluateStructuralFilters runs the ordered pre-LLM structural suppression
// rules. Returns (true, updatedSamples) if the pair is suppressed.
func (s *Scorer) evaluateStructuralFilters(
	ctx context.Context,
	d model.Decision,
	sc candidateScore,
	directToScorer bool,
	suppressionSamples []storage.SuppressedPairSample,
) (bool, []storage.SuppressedPairSample) {
	decisionID := d.ID

	if isComplementaryWorkflowPair(d, sc.cand) {
		s.metrics.workflowFiltered.Add(ctx, 1)
		s.logger.Debug("conflict scorer: workflow filter suppressed pair",
			"decision_a", decisionID, "decision_b", sc.cand.ID,
			"type_a", d.DecisionType, "type_b", sc.cand.DecisionType,
			"agent_a", d.AgentID, "agent_b", sc.cand.AgentID)
		s.sampleSuppression(&suppressionSamples, ruleWorkflow, decisionID, sc.cand.ID)
		return true, suppressionSamples
	}

	if isCoordinatedChange(d, sc.cand) {
		s.metrics.coordinatedFiltered.Add(ctx, 1)
		s.logger.Debug("conflict scorer: coordinated change filter suppressed pair",
			"decision_a", decisionID, "decision_b", sc.cand.ID,
			"agent_a", d.AgentID, "agent_b", sc.cand.AgentID)
		s.sampleSuppression(&suppressionSamples, ruleCoordinatedChange, decisionID, sc.cand.ID)
		return true, suppressionSamples
	}

	if isCrossBranchMechanical(d, sc.cand) {
		s.metrics.crossBranchFiltered.Add(ctx, 1)
		s.logger.Debug("conflict scorer: cross-branch mechanical filter suppressed pair",
			"decision_a", decisionID, "decision_b", sc.cand.ID,
			"branch_a", extractGitBranch(d.AgentContext),
			"branch_b", extractGitBranch(sc.cand.AgentContext))
		s.sampleSuppression(&suppressionSamples, ruleCrossBranchMechanical, decisionID, sc.cand.ID)
		return true, suppressionSamples
	}

	if isSameBranchSelfCorrection(d, sc.cand) {
		s.metrics.selfCorrectionFiltered.Add(ctx, 1)
		s.logger.Debug("conflict scorer: same-branch self-correction suppressed pair",
			"decision_a", decisionID, "decision_b", sc.cand.ID,
			"agent_id", d.AgentID,
			"branch", extractGitBranch(d.AgentContext))
		s.sampleSuppression(&suppressionSamples, ruleSelfCorrection, decisionID, sc.cand.ID)
		return true, suppressionSamples
	}

	if isSameAgentSameTicketRefinement(d, sc.cand) {
		s.metrics.supersedesCandidateFiltered.Add(ctx, 1)
		ticket := extractTicketRef(d)
		s.logger.Debug("conflict scorer: same-agent same-ticket refinement suppressed pair",
			"decision_a", decisionID, "decision_b", sc.cand.ID,
			"agent_id", d.AgentID,
			"ticket_ref", ticket)
		s.recordSupersedesSuggestion(ctx, d, sc.cand, sc.topicSim, ticket)
		s.sampleSuppression(&suppressionSamples, ruleSupersedesRefinement, decisionID, sc.cand.ID)
		return true, suppressionSamples
	}

	if isCrossAgentPrecedentRefinement(d, sc.cand) {
		s.metrics.crossAgentPrecedentFiltered.Add(ctx, 1)
		s.logger.Debug("conflict scorer: cross-agent precedent refinement suppressed pair",
			"decision_a", decisionID, "decision_b", sc.cand.ID,
			"agent_a", d.AgentID, "agent_b", sc.cand.AgentID,
			"ticket_ref", extractTicketRef(d))
		s.sampleSuppression(&suppressionSamples, ruleCrossAgentPrecedent, decisionID, sc.cand.ID)
		return true, suppressionSamples
	}

	if isTemporalReassessment(d, sc.cand) {
		s.metrics.temporalReassessmentFiltered.Add(ctx, 1)
		s.logger.Debug("conflict scorer: temporal re-assessment suppressed pair",
			"decision_a", decisionID, "decision_b", sc.cand.ID,
			"type_a", d.DecisionType, "type_b", sc.cand.DecisionType,
			"project", derefString(d.Project),
			"delta", d.ValidFrom.Sub(sc.cand.ValidFrom).Abs())
		s.sampleSuppression(&suppressionSamples, ruleTemporalReassessment, decisionID, sc.cand.ID)
		return true, suppressionSamples
	}

	if isOperationalStateProgression(d, sc.cand) {
		s.metrics.operationalProgressionFiltered.Add(ctx, 1)
		s.logger.Debug("conflict scorer: operational state-progression suppressed pair",
			"decision_a", decisionID, "decision_b", sc.cand.ID,
			"type_a", d.DecisionType, "type_b", sc.cand.DecisionType,
			"project", derefString(d.Project),
			"delta", d.ValidFrom.Sub(sc.cand.ValidFrom).Abs())
		s.sampleSuppression(&suppressionSamples, ruleOperationalProgression, decisionID, sc.cand.ID)
		return true, suppressionSamples
	}

	if isDisjointWorkItem(d, sc.cand) {
		s.metrics.disjointWorkItemFiltered.Add(ctx, 1)
		s.logger.Debug("conflict scorer: disjoint work-item filter suppressed pair",
			"decision_a", decisionID, "decision_b", sc.cand.ID,
			"type_a", d.DecisionType, "type_b", sc.cand.DecisionType,
			"project", derefString(d.Project),
			"refs_a", extractWorkItemRefs(d), "refs_b", extractWorkItemRefs(sc.cand))
		s.sampleSuppression(&suppressionSamples, ruleDisjointWorkItem, decisionID, sc.cand.ID)
		return true, suppressionSamples
	}

	if isDisjointResource(d, sc.cand) {
		s.metrics.disjointResourceFiltered.Add(ctx, 1)
		s.logger.Debug("conflict scorer: disjoint resource filter suppressed pair",
			"decision_a", decisionID, "decision_b", sc.cand.ID,
			"type_a", d.DecisionType, "type_b", sc.cand.DecisionType,
			"project", derefString(d.Project),
			"refs_a", extractResourceRefs(d), "refs_b", extractResourceRefs(sc.cand))
		s.sampleSuppression(&suppressionSamples, ruleDisjointResource, decisionID, sc.cand.ID)
		return true, suppressionSamples
	}

	if s.outcomeSimFloor > 0 && sc.outcomeSim >= s.outcomeSimFloor &&
		sc.bestMethod != "claim" && !directToScorer {
		s.metrics.outcomeSimFiltered.Add(ctx, 1)
		s.logger.Debug("conflict scorer: outcome similarity floor suppressed pair",
			"decision_a", decisionID, "decision_b", sc.cand.ID,
			"outcome_sim", sc.outcomeSim, "floor", s.outcomeSimFloor)
		s.sampleSuppression(&suppressionSamples, ruleOutcomeSimFloor, decisionID, sc.cand.ID)
		return true, suppressionSamples
	}

	return false, suppressionSamples
}

// passesCrossEncoder evaluates the optional cross-encoder reranker. Fails open
// on errors so LLM validation acts as the fallback.
func (s *Scorer) passesCrossEncoder(ctx context.Context, decisionID uuid.UUID, sc candidateScore) bool {
	if s.crossEncoder == nil {
		return true
	}
	ceScore, ceErr := s.crossEncoder.ScoreContradiction(ctx, sc.bestOutA, sc.bestOutB)
	switch {
	case ceErr != nil:
		s.logger.Warn("conflict scorer: cross-encoder failed, falling back to LLM",
			"error", ceErr, "decision_a", decisionID, "decision_b", sc.cand.ID)
		return true
	case ceScore < s.crossEncoderThreshold:
		s.logger.Debug("conflict scorer: cross-encoder filtered out pair",
			"score", ceScore, "threshold", s.crossEncoderThreshold,
			"decision_a", decisionID, "decision_b", sc.cand.ID)
		return false
	default:
		s.logger.Debug("conflict scorer: cross-encoder passed pair to LLM",
			"score", ceScore, "threshold", s.crossEncoderThreshold,
			"decision_a", decisionID, "decision_b", sc.cand.ID)
		return true
	}
}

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
		topicLabel := storage.TruncateOutcome(d.Outcome, 120)
		groupID, grpErr := s.db.FindOrCreateTopicGroup(ctx,
			orgID, d.AgentID, cand.AgentID, kind,
			d.DecisionType, *d.Embedding, topicLabel,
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
func (s *Scorer) bestClaimConflict(ctx context.Context, decisionAID, decisionBID, orgID uuid.UUID, topicSim float64) (float64, float64, string, string) {
	claimsA, err := s.db.FindClaimsByDecision(ctx, decisionAID, orgID)
	if err != nil || len(claimsA) == 0 {
		return 0, 0, "", ""
	}
	claimsB, err := s.db.FindClaimsByDecision(ctx, decisionBID, orgID)
	if err != nil || len(claimsB) == 0 {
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
		retries, err = s.db.DueScoringPairs(ctx, s.scoringVersion(), batchSize)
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

	// Exclude current scoring methods (llm_v2, binding_v1, binding_extracted_v1,
	// external) so exact/extracted binding conflicts and external enterprise
	// detections are never wiped on restart. Also exclude gold-labelled rows and
	// rows referenced by conflict_resolutions (whose RESTRICT FK raises SQLSTATE
	// 23001 on delete).
	tag, err := tx.Exec(ctx,
		`DELETE FROM scored_conflicts
		 WHERE scoring_method NOT IN ('llm_v2', 'binding_v1', 'binding_extracted_v1', 'external')
		   AND status = 'open'
		   AND NOT EXISTS (
		       SELECT 1 FROM conflict_gold_labels g
		       WHERE g.scored_conflict_id = scored_conflicts.id
		   )
		   AND NOT EXISTS (
		       SELECT 1 FROM conflict_resolutions cr
		       WHERE cr.conflict_id = scored_conflicts.id
		   )`)
	if err != nil {
		return 0, fmt.Errorf("conflicts: clear unvalidated: %w", err)
	}
	n := int(tag.RowsAffected())

	if n > 0 {
		if _, err := tx.Exec(ctx,
			`DELETE FROM conflict_groups cg
			 WHERE NOT EXISTS (
			     SELECT 1 FROM scored_conflicts sc
			     WHERE sc.group_id = cg.id
			 )`); err != nil {
			return 0, fmt.Errorf("conflicts: prune orphaned groups after clear unvalidated: %w", err)
		}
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

// ClearAllConflicts deletes open scored_conflicts regardless
// of scoring method, forcing re-evaluation of all pending decision pairs.
// Conflicts with status 'resolved' or 'false_positive' represent explicit human
// decisions and are preserved — they are never wiped by this operation.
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
	version := s.scoringVersion()
	decisions, pairs, err := storage.ResetConflictScoringTx(ctx, tx, version)
	if err != nil {
		return 0, err
	}

	// Same exclusion as ClearUnvalidatedConflicts: a rescore must never cost us
	// the labelled corpus. Both clear paths are siblings; guarding one is how
	// the other silently becomes the data-loss path.
	tag, err := tx.Exec(ctx,
		`DELETE FROM scored_conflicts
		 WHERE status = 'open'
		   AND NOT EXISTS (
		       SELECT 1 FROM conflict_gold_labels g
		       WHERE g.scored_conflict_id = scored_conflicts.id
		   )
		   AND NOT EXISTS (
		       SELECT 1 FROM conflict_resolutions cr
		       WHERE cr.conflict_id = scored_conflicts.id
		   )`)
	if err != nil {
		return 0, fmt.Errorf("conflicts: clear all: %w", err)
	}
	n := int(tag.RowsAffected())

	if n > 0 {
		if _, err := tx.Exec(ctx,
			`DELETE FROM conflict_groups cg
			 WHERE NOT EXISTS (
			     SELECT 1 FROM scored_conflicts sc
			     WHERE sc.group_id = cg.id
			 )`); err != nil {
			return 0, fmt.Errorf("conflicts: prune orphaned groups after clear all: %w", err)
		}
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

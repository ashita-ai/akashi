//go:build !lite

// Package conflicts provides semantic conflict detection and scoring.
package conflicts

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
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
	// hotZoneCandidateLimit caps recent and pending PostgreSQL candidates
	// per pass. An overflowing outbox leaves the source eligible for retry.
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
	FindRecentScoringIDs(ctx context.Context, orgID, excludeID uuid.UUID, projects []string, since time.Time, limit int, window *search.CandidateWindow, includePending bool) ([]uuid.UUID, bool, error)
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

	candidates, discoveryOK := s.fetchCandidates(ctx, d, decisionID, orgID)
	// Score usable candidates even on partial discovery. Keep the source
	// eligible for backfill until both lookups have succeeded.
	complete := bindingsOK && discoveryOK
	if len(candidates) == 0 {
		return complete && s.markDecisionScored(ctx, decisionID, orgID)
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
	scored, suppressionSamples, err := s.scoreAndRankCandidates(
		ctx, d, orgID, candidates, revisionChain, bindingCollided, suppressionSamples,
	)

	if err != nil {
		s.logger.Warn("conflict scorer: claim lookup failed", "decision_id", decisionID, "error", err)
		return false // Leave discovery pending for backfill.
	}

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

		if !s.passesSignificance(ctx, d.DecisionType, sc, directToScorer, fpRateLookup) {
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

	version := s.ScoringVersion()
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

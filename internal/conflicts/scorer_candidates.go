//go:build !lite

package conflicts

import (
	"bytes"
	"context"
	"hash/fnv"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
	"golang.org/x/sync/errgroup"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/search"
	"github.com/ashita-ai/akashi/internal/storage"
)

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

// fetchCandidates merges recent and pending PostgreSQL writes with ANN
// neighbors. A false result means discovery needs another pass, even when
// some candidates were retrieved and can already be scored.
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

	// Snapshot pending IDs before ANN. An upsert that finishes during the
	// search could otherwise disappear from both reads. Qdrant upserts wait
	// for indexing before the worker removes the outbox entry.
	var window *search.CandidateWindow
	if s.maxGap > 0 {
		window = &search.CandidateWindow{From: d.ValidFrom.Add(-s.maxGap), To: d.ValidFrom.Add(s.maxGap)}
	}
	_, direct := s.finder.(*storage.PgCandidateFinder)
	recent, complete, err := store.FindRecentScoringIDs(ctx, orgID, decisionID, projects,
		now.Add(-hotZoneWindow), hotZoneCandidateLimit, window, !direct)
	if err != nil {
		s.logger.Warn("conflict scorer: recent candidate lookup failed", "decision_id", decisionID, "error", err)
		complete = false
	}

	var results []search.Result
	if finder, ok := s.finder.(search.WindowedCandidateFinder); ok && window != nil {
		results, err = finder.FindSimilarInWindow(ctx, orgID, d.Embedding.Slice(), decisionID, projects, s.candidateLimit, window)
	} else {
		results, err = s.finder.FindSimilar(ctx, orgID, d.Embedding.Slice(), decisionID, projects, s.candidateLimit)
	}
	if err != nil {
		s.logger.Warn("conflict scorer: candidate lookup failed", "decision_id", decisionID, "error", err)
		return nil, false
	}

	// Hydrate each decision once after both reads. Preserve ANN rank first,
	// then include unindexed writes whose vectors are only available locally.
	seen := map[uuid.UUID]bool{decisionID: true}
	ids := make([]uuid.UUID, 0, len(results)+len(recent))
	add := func(id uuid.UUID) {
		if !seen[id] {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	for _, r := range results {
		add(r.DecisionID)
	}
	for _, id := range recent {
		add(id)
	}
	if len(ids) == 0 {
		return nil, complete
	}

	var embMap map[uuid.UUID][2]pgvector.Vector
	var candidateMap map[uuid.UUID]model.Decision
	g, gCtx := errgroup.WithContext(ctx)
	g.Go(func() error {
		var err error
		embMap, err = store.GetDecisionEmbeddings(gCtx, ids, orgID)
		return err
	})
	g.Go(func() error {
		var err error
		candidateMap, err = store.GetDecisionsByIDs(gCtx, orgID, ids)
		return err
	})
	if err := g.Wait(); err != nil {
		s.logger.Warn("conflict scorer: hydrate candidates failed", "decision_id", decisionID, "error", err)
		return nil, false
	}

	candidates := make([]model.Decision, 0, len(ids))
	for _, id := range ids {
		embs, hasEmb := embMap[id]
		cand, ok := candidateMap[id]
		if !ok || !hasEmb || cand.Outcome == model.ErasedSentinel {
			continue
		}
		// The project may have changed after either lookup.
		project := derefString(cand.Project)
		if len(projects) == 0 && project != "" || len(projects) > 0 && !slices.Contains(projects, project) {
			continue
		}
		cand.Embedding = &embs[0]
		cand.OutcomeEmbedding = &embs[1]
		candidates = append(candidates, cand)
	}
	return candidates, complete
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
) ([]candidateScore, []storage.SuppressedPairSample, error) {
	var claimIDs []uuid.UUID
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
		// Binding comparisons have already run, even for identical prose.
		// A repeated trace can otherwise pay for several claim comparisons
		// and a model call without introducing any different instruction.
		if s.pairwiseScorer == nil && isRepeatedDecision(d, cand) {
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
		scored = append(scored, candidateScore{
			cand: cand, topicSim: topicSim, outcomeSim: outcomeSim,
			bestSig: topicSim * outcomeDiv, bestDiv: outcomeDiv,
			bestMethod: "embedding", bestOutA: d.Outcome, bestOutB: cand.Outcome,
		})
		if s.db != nil && topicSim >= s.decisionTopicSimFloor {
			claimIDs = append(claimIDs, cand.ID)
		}
	}

	var claims map[uuid.UUID][]storage.Claim
	if len(claimIDs) > 0 {
		var err error
		claims, err = s.db.FindScoringClaims(ctx, orgID, d.ID, claimIDs)
		if err != nil {
			return nil, suppressionSamples, err
		}
	}
	s.rankCandidates(ctx, d, scored, claims)
	return scored, suppressionSamples, nil
}

// Compare raw divergence first. Weight and decay only the winning method.
func (s *Scorer) rankCandidates(ctx context.Context, d model.Decision, scored []candidateScore, claims map[uuid.UUID][]storage.Claim) {
	for i := range scored {
		sc := &scored[i]
		sig, div, a, b := s.bestClaimConflict(claims[d.ID], claims[sc.cand.ID], sc.topicSim)
		if sig > 0 && sig > sc.bestSig {
			sc.bestSig, sc.bestDiv = sig, div
			sc.bestMethod = "claim"
			sc.bestOutA, sc.bestOutB = a, b
			sc.claimFragA, sc.claimFragB = &a, &b
			s.metrics.claimLevelWins.Add(ctx, 1)
		}
		sc.confWeight = math.Sqrt(float64(d.Confidence) * float64(sc.cand.Confidence))
		sc.bestSig *= sc.confWeight
		sc.decay = 1
		if s.decayLambda > 0 {
			daysBetween := math.Abs(d.ValidFrom.Sub(sc.cand.ValidFrom).Hours() / 24)
			sc.decay = math.Exp(-s.decayLambda * daysBetween)
			sc.bestSig *= sc.decay
		}
	}

	sort.Slice(scored, func(i, j int) bool {
		return scored[i].bestSig > scored[j].bestSig
	})
}

// passesSignificance consults review history only when doubling the threshold
// could change this pair's eligibility. Direct comparisons always bypass it.
func (s *Scorer) passesSignificance(ctx context.Context, sourceType string, sc candidateScore, direct bool, rate func(string, string) float64) bool {
	if direct {
		return true
	}
	if sc.bestSig < s.threshold {
		return false
	}
	if sc.bestSig < 2*s.threshold && rate(sourceType, sc.cand.DecisionType) > 0.80 {
		s.metrics.fpPatternFiltered.Add(ctx, 1)
		return false
	}
	return true
}

// newFPRateLookup builds a per-run lazy cache of historical FP rates by
// normalized decision-type pair.
func (s *Scorer) newFPRateLookup(ctx context.Context, orgID uuid.UUID) func(typeA, typeB string) float64 {
	type typePairKey struct{ a, b string }
	fpRateCache := make(map[typePairKey]float64)
	return func(typeA, typeB string) float64 {
		a, b := strings.ToLower(strings.TrimSpace(typeA)), strings.ToLower(strings.TrimSpace(typeB))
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

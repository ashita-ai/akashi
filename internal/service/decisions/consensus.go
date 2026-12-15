package decisions

import (
	"context"
	"math"
	"sync"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/search"
	"github.com/ashita-ai/akashi/internal/storage"
)

// ConsensusScores returns agreement and open conflict counts for one decision.
func (s *Service) ConsensusScores(ctx context.Context, decision model.Decision, orgID uuid.UUID) (agreementCount, conflictCount int, err error) {
	conflictCount, err = s.db.GetConflictCount(ctx, decision.ID, orgID)
	if err != nil {
		return 0, 0, err
	}
	scores := make(map[uuid.UUID][2]int, 1)
	s.addAgreements(ctx, orgID, []uuid.UUID{decision.ID}, map[uuid.UUID]*model.Decision{decision.ID: &decision}, scores, nil)
	return scores[decision.ID][0], conflictCount, nil
}

// ConsensusScoresBatch returns [agreement, open conflict] counts for each decision.
func (s *Service) ConsensusScoresBatch(ctx context.Context, decisions []model.Decision, orgID uuid.UUID) (map[uuid.UUID][2]int, error) {
	result := make(map[uuid.UUID][2]int, len(decisions))
	if len(decisions) == 0 {
		return result, nil
	}

	ids, sources := consensusInputs(decisions)
	conflictCounts, err := s.db.GetConflictCountsBatch(ctx, ids, orgID)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		result[id] = [2]int{0, conflictCounts[id]}
	}
	s.addAgreements(ctx, orgID, ids, sources, result, nil)
	return result, nil
}

// EnrichScopedConsensus replaces any unfiltered search signals before the
// response is rendered, even if the scoped lookup fails.
func (s *Service) EnrichScopedConsensus(ctx context.Context, orgID uuid.UUID, decisions []model.Decision, granted map[string]bool) error {
	_, err := s.enrichScopedConsensus(ctx, orgID, decisions, granted, nil)
	return err
}

// Include past winners in the same visibility check, without requesting
// embeddings or neighbor searches for decisions outside the page.
func (s *Service) enrichScopedConsensus(ctx context.Context, orgID uuid.UUID, decisions []model.Decision, granted map[string]bool, offPage []uuid.UUID) (map[uuid.UUID]storage.ConflictSignals, error) {
	ids, sources := consensusInputs(decisions)
	for i := range decisions {
		d := &decisions[i]
		d.ConflictCount, d.AgreementCount, d.ConsensusWeight = 0, 0, nil
		d.ConflictFate = model.ConflictFate{}
	}
	signals, err := s.db.GetConflictSignalsBatchScoped(ctx, append(ids, offPage...), orgID, granted)
	if err != nil || len(decisions) == 0 {
		return signals, err
	}
	scores := make(map[uuid.UUID][2]int, len(ids))
	s.addAgreements(ctx, orgID, ids, sources, scores, granted)
	for i := range decisions {
		d := &decisions[i]
		sig := signals[d.ID]
		d.ConflictCount, d.AgreementCount = sig.Open, scores[d.ID][0]
		d.ConflictFate = sig.Fate
		d.ConflictCitationBlocked = sig.BlockCitation
	}
	return signals, nil
}

func consensusInputs(decisions []model.Decision) ([]uuid.UUID, map[uuid.UUID]*model.Decision) {
	ids := make([]uuid.UUID, 0, len(decisions))
	sources := make(map[uuid.UUID]*model.Decision, len(decisions))
	for i := range decisions {
		d := &decisions[i]
		if _, seen := sources[d.ID]; !seen {
			ids = append(ids, d.ID)
			sources[d.ID] = d
		}
	}
	return ids, sources
}

func consensusProject(d *model.Decision) string {
	if d.Project == nil {
		return ""
	}
	return *d.Project
}

// addAgreements counts distinct other agents with a similar outcome among the
// 50 closest same-project matches. Search supplies candidates only. Recheck
// ownership, grants and project against current decisions before counting.
// Missing embeddings and search failures leave conflict counts intact.
func (s *Service) addAgreements(ctx context.Context, orgID uuid.UUID, ids []uuid.UUID, sources map[uuid.UUID]*model.Decision, result map[uuid.UUID][2]int, granted map[string]bool) {
	cf, ok := s.searcher.(search.CandidateFinder)
	if !ok || s.searcher.Healthy(ctx) != nil {
		return
	}

	// Fetch embeddings for all input decisions (only those with both populated).
	embMap, err := s.db.GetDecisionEmbeddings(ctx, ids, orgID)
	if err != nil || len(embMap) == 0 {
		return
	}

	// Per-decision neighbor queries, parallelized with bounded concurrency.
	// Collect all neighbor IDs for a single batch fetch, avoiding
	// N+1 embedding lookups.
	neighborResultsByID := make(map[uuid.UUID][]search.Result, len(embMap))
	allNeighborIDs := make(map[uuid.UUID]struct{})
	var mu sync.Mutex

	g, gCtx := errgroup.WithContext(ctx)
	g.SetLimit(10) // bound concurrent searches

	for _, id := range ids {
		d := sources[id]
		embs, ok := embMap[id]
		if !ok || d.AgentID == "" || d.ValidTo != nil || d.Outcome == model.ErasedSentinel || (granted != nil && !granted[d.AgentID]) {
			continue
		}
		var scope []string
		if project := consensusProject(d); project != "" {
			scope = []string{project}
		}
		g.Go(func() error {
			results, qErr := cf.FindSimilar(gCtx, orgID, embs[0].Slice(), id, scope, 50)
			if qErr != nil {
				s.logger.Warn("consensus: find similar failed", "decision_id", id, "error", qErr)
				return nil // non-fatal: skip this decision
			}
			mu.Lock()
			neighborResultsByID[id] = results
			for _, r := range results {
				allNeighborIDs[r.DecisionID] = struct{}{}
			}
			mu.Unlock()
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return
	}

	if len(allNeighborIDs) == 0 {
		return
	}

	// Batch-fetch outcome embeddings for all unique neighbors.
	neighborIDList := make([]uuid.UUID, 0, len(allNeighborIDs))
	for id := range allNeighborIDs {
		neighborIDList = append(neighborIDList, id)
	}
	evidence, err := s.db.GetConsensusNeighbors(ctx, neighborIDList, orgID)
	if err != nil {
		s.logger.Warn("consensus: fetch neighbors failed", "error", err)
		return
	}

	for id, neighbors := range neighborResultsByID {
		source := sources[id]
		project := consensusProject(source)
		outcome := embMap[id][1].Slice()
		agreed := make(map[string]bool)
		for _, r := range neighbors {
			n, ok := evidence[r.DecisionID]
			if !ok || r.DecisionID == id || n.AgentID == "" || n.AgentID == source.AgentID || n.Project != project {
				continue
			}
			if agreed[n.AgentID] || (granted != nil && !granted[n.AgentID]) {
				continue
			}
			if cosineSimFloat32(outcome, n.OutcomeEmbedding.Slice()) >= 0.75 {
				agreed[n.AgentID] = true
			}
		}
		v := result[id]
		v[0] = len(agreed)
		result[id] = v
	}
}

// cosineSimFloat32 computes cosine similarity between two float32 vectors.
// Returns 0 for zero-length or mismatched vectors.
func cosineSimFloat32(a, b []float32) float64 {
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

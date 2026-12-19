package decisions

import (
	"context"
	"math"
	"sync"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/search"
)

// EnrichScopedConsensus replaces any unfiltered search signals before the
// response is rendered, even if the scoped lookup fails.
func (s *Service) EnrichScopedConsensus(ctx context.Context, orgID uuid.UUID, decisions []model.Decision, granted map[string]bool) error {
	ids, sources := consensusInputs(decisions)
	for i := range decisions {
		d := &decisions[i]
		d.ConflictCount, d.AgreementCount, d.ConsensusWeight = 0, 0, nil
		d.ConflictFate = model.ConflictFate{}
	}
	signals, err := s.db.GetConflictSignalsBatchScoped(ctx, ids, orgID, granted)
	if err != nil || len(decisions) == 0 {
		return err
	}
	scores := s.agreementCounts(ctx, orgID, ids, sources, granted)
	for i := range decisions {
		d := &decisions[i]
		sig := signals[d.ID]
		d.ConflictCount, d.AgreementCount = sig.Open, scores[d.ID]
		d.ConflictFate = sig.Fate
		d.ConflictCitationBlocked = sig.BlockCitation
	}
	return nil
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

// agreementCounts counts distinct other agents with a similar outcome among the
// 50 closest same-project matches. Search supplies candidates only. Recheck
// ownership, grants and project against current decisions before counting.
// Missing embeddings and search failures leave conflict counts intact.
func (s *Service) agreementCounts(ctx context.Context, orgID uuid.UUID, ids []uuid.UUID, sources map[uuid.UUID]*model.Decision, granted map[string]bool) map[uuid.UUID]int {
	cf, ok := s.searcher.(search.CandidateFinder)
	if !ok || s.searcher.Healthy(ctx) != nil {
		return nil
	}

	// Fetch embeddings for all input decisions (only those with both populated).
	embMap, err := s.db.GetDecisionEmbeddings(ctx, ids, orgID)
	if err != nil || len(embMap) == 0 {
		return nil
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
		return nil
	}

	if len(allNeighborIDs) == 0 {
		return nil
	}

	// Batch-fetch outcome embeddings for all unique neighbors.
	neighborIDList := make([]uuid.UUID, 0, len(allNeighborIDs))
	for id := range allNeighborIDs {
		neighborIDList = append(neighborIDList, id)
	}
	evidence, err := s.db.GetConsensusNeighbors(ctx, neighborIDList, orgID)
	if err != nil {
		s.logger.Warn("consensus: fetch neighbors failed", "error", err)
		return nil
	}

	result := make(map[uuid.UUID]int, len(neighborResultsByID))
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
		result[id] = len(agreed)
	}
	return result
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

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

// ConsensusScores returns agreement and open conflict counts for one decision.
func (s *Service) ConsensusScores(ctx context.Context, decision model.Decision, orgID uuid.UUID) (agreementCount, conflictCount int, err error) {
	conflictCount, err = s.db.GetConflictCount(ctx, decision.ID, orgID)
	if err != nil {
		return 0, 0, err
	}
	scores := make(map[uuid.UUID][2]int, 1)
	s.addAgreements(ctx, orgID, []uuid.UUID{decision.ID}, map[uuid.UUID]*string{decision.ID: decision.Project}, scores, nil)
	return scores[decision.ID][0], conflictCount, nil
}

// ConsensusScoresBatch returns [agreement, open conflict] counts for each decision.
func (s *Service) ConsensusScoresBatch(ctx context.Context, decisions []model.Decision, orgID uuid.UUID) (map[uuid.UUID][2]int, error) {
	result := make(map[uuid.UUID][2]int, len(decisions))
	if len(decisions) == 0 {
		return result, nil
	}

	projects := make(map[uuid.UUID]*string, len(decisions))
	ids := make([]uuid.UUID, 0, len(decisions))
	for i := range decisions {
		id := decisions[i].ID
		if _, seen := projects[id]; !seen {
			ids = append(ids, id)
			projects[id] = decisions[i].Project
		}
	}
	conflictCounts, err := s.db.GetConflictCountsBatch(ctx, ids, orgID)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		result[id] = [2]int{0, conflictCounts[id]}
	}
	s.addAgreements(ctx, orgID, ids, projects, result, nil)
	return result, nil
}

// EnrichScopedConsensus replaces any unfiltered search signals before the
// response is rendered, even if the scoped lookup fails.
func (s *Service) EnrichScopedConsensus(ctx context.Context, orgID uuid.UUID, decisions []model.Decision, granted map[string]bool) error {
	projects := make(map[uuid.UUID]*string, len(decisions))
	ids := make([]uuid.UUID, 0, len(decisions))
	for i := range decisions {
		d := &decisions[i]
		d.ConflictCount, d.AgreementCount, d.ConsensusWeight = 0, 0, nil
		d.ConflictFate = model.ConflictFate{}
		projects[d.ID] = d.Project
		ids = append(ids, d.ID)
	}
	signals, err := s.db.GetConflictSignalsBatchScoped(ctx, ids, orgID, granted)
	if err != nil {
		return err
	}
	scores := make(map[uuid.UUID][2]int, len(ids))
	s.addAgreements(ctx, orgID, ids, projects, scores, granted)
	for i := range decisions {
		d := &decisions[i]
		sig := signals[d.ID]
		d.ConflictCount, d.AgreementCount = sig.Open, scores[d.ID][0]
		d.ConflictFate = sig.Fate
		d.ConflictCitationBlocked = sig.BlockCitation
	}
	return nil
}

// addAgreements counts neighbors with outcome cosine similarity >= 0.75 among
// each decision's 50 closest same-project matches. The project comes from the
// already loaded decision. A nil filter specifically selects untagged decisions.
// Missing embeddings and search failures leave conflict counts intact.
func (s *Service) addAgreements(ctx context.Context, orgID uuid.UUID, ids []uuid.UUID, projects map[uuid.UUID]*string, result map[uuid.UUID][2]int, granted map[string]bool) {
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
		embs, ok := embMap[id]
		if !ok {
			continue
		}
		var scope []string
		if project := projects[id]; project != nil && *project != "" {
			scope = []string{*project}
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
	// CandidateFinder scopes by project only. Check the current source
	// owners in a single batch before counting any neighbor's evidence.
	if granted != nil {
		neighbors, err := s.db.GetDecisionsByIDs(ctx, orgID, neighborIDList)
		if err != nil {
			s.logger.Warn("consensus: fetch neighbor owners failed", "error", err)
			return
		}
		neighborIDList = neighborIDList[:0]
		for id, d := range neighbors {
			if granted[d.AgentID] {
				neighborIDList = append(neighborIDList, id)
			}
		}
		if len(neighborIDList) == 0 {
			return
		}
	}
	neighborEmbs, err := s.db.GetDecisionEmbeddings(ctx, neighborIDList, orgID)
	if err != nil {
		s.logger.Warn("consensus: fetch neighbor embeddings failed", "error", err)
		return
	}

	// Compute agreement counts using outcome cosine similarity in Go.
	for id, neighbors := range neighborResultsByID {
		embs := embMap[id]
		agreement := 0
		for _, r := range neighbors {
			if n, ok := neighborEmbs[r.DecisionID]; ok {
				if cosineSimFloat32(embs[1].Slice(), n[1].Slice()) >= 0.75 {
					agreement++
				}
			}
		}
		v := result[id]
		v[0] = agreement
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

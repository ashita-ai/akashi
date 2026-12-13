//go:build !lite

package decisions

import (
	"context"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// decisionConflictsBatchLister is an optional storage capability (implemented by
// PostgreSQL *storage.DB) that fetches conflicts for a batch of decision IDs in
// a single query. Backends that do not implement it fall back to per-decision
// ListConflicts queries.
type decisionConflictsBatchLister interface {
	ListConflictsByDecisionIDs(ctx context.Context, orgID uuid.UUID, decisionIDs []uuid.UUID, perDecisionLimit int) (storage.BatchConflictsResult, error)
}

func (s *Service) listConflictsByDecisionIDsBatch(ctx context.Context, orgID uuid.UUID, ids []uuid.UUID, perDecisionLimit int) (map[uuid.UUID][]model.DecisionConflict, bool, error) {
	batchLister, ok := s.db.(decisionConflictsBatchLister)
	if !ok {
		return nil, false, nil
	}
	res, err := batchLister.ListConflictsByDecisionIDs(ctx, orgID, ids, perDecisionLimit)
	if err != nil {
		return nil, true, err
	}
	return res.ByDecision, true, nil
}

//go:build lite

package decisions

import (
	"context"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
)

func (s *Service) listConflictsByDecisionIDsBatch(_ context.Context, _ uuid.UUID, _ []uuid.UUID, _ int) (map[uuid.UUID][]model.DecisionConflict, bool, error) {
	return nil, false, nil
}

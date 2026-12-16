//go:build lite

package decisions

import (
	"context"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
)

func (s *Service) detectBindingSupersessionWarnings(
	_ context.Context,
	_ uuid.UUID,
	_ model.Decision,
	_ []model.Binding,
	_ map[uuid.UUID]bool,
) []string {
	return nil
}

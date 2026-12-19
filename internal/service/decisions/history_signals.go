package decisions

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// EnrichHistory adds the current review state to a page of visible history.
// Pass only authorized rows. Scoped conflict counts exclude hidden pairs.
func (s *Service) EnrichHistory(ctx context.Context, orgID uuid.UUID, rows []model.Decision, granted map[string]bool) error {
	page := make([]*model.Decision, len(rows))
	for i := range rows {
		page[i] = &rows[i]
	}
	return s.EnrichHistoryPage(ctx, orgID, page, granted, false)
}

// EnrichHistoryPage updates a mix of ordinary rows and search hits in place.
// A vector search already loaded feedback and, for restricted readers,
// scoped conflict signals before ranking.
func (s *Service) EnrichHistoryPage(ctx context.Context, orgID uuid.UUID, page []*model.Decision, granted map[string]bool, vector bool) error {
	if len(page) == 0 || (vector && granted != nil) {
		return nil
	}
	ids := make([]uuid.UUID, len(page))
	for i, d := range page {
		ids[i] = d.ID
	}
	var feedback map[uuid.UUID]storage.DecisionFeedback
	var err error
	if !vector {
		feedback, err = s.db.GetDecisionFeedbackBatch(ctx, orgID, ids)
		if err != nil {
			return fmt.Errorf("assessment summaries failed: %w", err)
		}
	}
	signals, err := s.db.GetConflictSignalsBatchScoped(ctx, ids, orgID, granted)
	if err != nil {
		return fmt.Errorf("conflict signals failed: %w", err)
	}
	for _, d := range page {
		if !vector {
			d.AssessmentSummary = nil
			if a, ok := feedback[d.ID]; ok {
				a.ApplyTo(d)
			}
		}
		sig := signals[d.ID]
		d.ConflictCount = sig.Open
		d.ConflictFate = sig.Fate
		d.ConflictCitationBlocked = sig.BlockCitation
	}
	return nil
}

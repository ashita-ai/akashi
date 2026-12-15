package decisions

import (
	"context"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// EnrichCheck adds signals after grant filtering. Missing resolution or open
// conflict data must not look like a clean record to the citation selector.
func (s *Service) EnrichCheck(ctx context.Context, orgID uuid.UUID, resp *model.CheckResponse, granted map[string]bool) {
	if len(resp.Decisions) == 0 {
		return
	}
	ids := make([]uuid.UUID, len(resp.Decisions))
	for i := range resp.Decisions {
		ids[i] = resp.Decisions[i].ID
	}
	var counts map[uuid.UUID][2]int
	var countErr error
	if granted == nil {
		counts, countErr = s.ConsensusScoresBatch(ctx, resp.Decisions, orgID)
	} else {
		countErr = s.EnrichScopedConsensus(ctx, orgID, resp.Decisions, granted)
	}
	signals, signalErr := s.db.GetDecisionOutcomeSignalsBatch(ctx, ids, orgID, granted)
	if countErr != nil || signalErr != nil {
		resp.ConflictsUnavailable = true
		s.logger.Warn("check: incomplete conflict history", "counts", countErr, "outcomes", signalErr)
	}
	assessments, err := s.db.GetManualAssessmentSummaryBatch(ctx, orgID, ids)
	if err != nil {
		resp.PrecedentSignalsUnavailable = true
		s.logger.Warn("check: assessment summaries", "error", err)
	}
	for i := range resp.Decisions {
		d := &resp.Decisions[i]
		if scores, ok := counts[d.ID]; ok {
			d.AgreementCount, d.ConflictCount = scores[0], scores[1]
		}
		if sig, ok := signals[d.ID]; ok {
			d.SupersessionVelocityHours = sig.SupersessionVelocityHours
			d.PrecedentCitationCount = sig.PrecedentCitationCount
			if granted == nil {
				d.ConflictFate = sig.ConflictFate
			}
		} else {
			resp.ConflictsUnavailable = true
		}
		d.AssessmentSummary = nil
		if assessment, ok := assessments[d.ID]; ok {
			d.AssessmentSummary = &assessment
		}
	}

	// Citation advice can follow one reviewed winner within the visible
	// results. Failures involving unrelated hits must not block that advice.
	top := resp.Decisions[0]
	affected := []uuid.UUID{top.ID}
	if winner := top.ConflictFate.OverriddenBy; winner != uuid.Nil {
		for _, id := range ids {
			if id == winner {
				affected = append(affected, id)
				break
			}
		}
	}
	resp.ScoringWarning = storage.ConflictScoringWarning(ctx, s.db, orgID, storage.ConflictGroupFilters{
		Granted: granted, ScoringDecisionIDs: affected,
	})
}

package decisions

import (
	"context"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/model"
)

// EnrichCheck adds signals after grant filtering. Missing resolution or open
// conflict data must not look like a clean record to the citation selector.
func (s *Service) EnrichCheck(ctx context.Context, orgID uuid.UUID, resp *model.CheckResponse) {
	if len(resp.Decisions) == 0 {
		return
	}
	ids := make([]uuid.UUID, len(resp.Decisions))
	for i := range resp.Decisions {
		ids[i] = resp.Decisions[i].ID
	}
	counts, countErr := s.ConsensusScoresBatch(ctx, resp.Decisions, orgID)
	signals, signalErr := s.db.GetDecisionOutcomeSignalsBatch(ctx, ids, orgID)
	if countErr != nil || signalErr != nil {
		resp.ConflictsUnavailable = true
		s.logger.Warn("check: incomplete conflict history", "counts", countErr, "outcomes", signalErr)
	}
	assessments, err := s.db.GetAssessmentSummaryBatch(ctx, orgID, ids)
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
			d.ConflictFate = sig.ConflictFate
		} else {
			resp.ConflictsUnavailable = true
		}
		if assessment, ok := assessments[d.ID]; ok {
			d.AssessmentSummary = &assessment
		}
	}
}

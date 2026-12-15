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
	ids := make([]uuid.UUID, len(resp.Decisions))
	for i := range resp.Decisions {
		ids[i] = resp.Decisions[i].ID
	}
	if len(ids) > 0 || len(resp.PriorResolutions) > 0 {
		s.enrichCheckFeedback(ctx, orgID, resp, ids)
	}
	if len(ids) == 0 {
		return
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

// A visible resolution may name a winner outside this decision page. Read
// its direct feedback in the same batch after both sides pass grant checks.
func (s *Service) enrichCheckFeedback(ctx context.Context, orgID uuid.UUID, resp *model.CheckResponse, ids []uuid.UUID) {
	if len(resp.PriorResolutions) > 0 {
		seen := make(map[uuid.UUID]bool, len(ids))
		for _, id := range ids {
			seen[id] = true
		}
		for _, r := range resp.PriorResolutions {
			if id := r.WinningDecisionID; id != uuid.Nil && !seen[id] {
				ids = append(ids, id)
				seen[id] = true
			}
		}
	}
	assessments, err := s.db.GetManualAssessmentSummaryBatch(ctx, orgID, ids)
	if err != nil {
		resp.PrecedentSignalsUnavailable = true
		s.logger.Warn("check: assessment summaries", "error", err)
	}
	for i := range resp.Decisions {
		d := &resp.Decisions[i]
		d.AssessmentSummary = nil
		d.AssessmentUnavailable = err != nil
		if assessment, ok := assessments[d.ID]; ok && err == nil {
			d.AssessmentSummary = &assessment
		}
	}
	for i := range resp.PriorResolutions {
		r := &resp.PriorResolutions[i]
		a := assessments[r.WinningDecisionID]
		switch {
		case err != nil:
			r.WinnerWarning = "Feedback unavailable. Verify the recorded winner before use."
		case a.Incorrect > a.Total/2:
			r.WinnerWarning = "The recorded winner was assessed incorrect. Verify the current rule before acting or citing it."
		case a.NeedsReview():
			r.WinnerWarning = "Feedback on the recorded winner is partial or mixed. Verify which parts still apply."
		default:
			r.WinnerWarning = ""
		}
	}
}

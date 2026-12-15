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
	if len(ids) == 0 && len(resp.PriorResolutions) == 0 {
		return
	}

	allIDs := checkFeedbackIDs(ids, resp.PriorResolutions)
	var counts map[uuid.UUID][2]int
	var conflicts map[uuid.UUID]storage.ConflictSignals
	var countErr error
	scoped := granted != nil || len(resp.PriorResolutions) > 0
	if scoped {
		conflicts, countErr = s.enrichScopedConsensus(ctx, orgID, resp.Decisions, granted, allIDs[len(ids):])
	} else {
		counts, countErr = s.ConsensusScoresBatch(ctx, resp.Decisions, orgID)
	}
	if countErr != nil {
		resp.ConflictsUnavailable = true
		s.logger.Warn("check: conflict counts", "error", countErr)
	}
	s.enrichCheckFeedback(ctx, orgID, resp, allIDs, conflicts, countErr)
	if len(ids) == 0 {
		return
	}
	signals, signalErr := s.db.GetDecisionOutcomeSignalsBatch(ctx, ids, orgID, granted)
	if signalErr != nil {
		resp.ConflictsUnavailable = true
		s.logger.Warn("check: decision outcomes", "error", signalErr)
	}
	for i := range resp.Decisions {
		d := &resp.Decisions[i]
		if scores, ok := counts[d.ID]; ok {
			d.AgreementCount, d.ConflictCount = scores[0], scores[1]
		}
		if sig, ok := signals[d.ID]; ok {
			d.SupersessionVelocityHours = sig.SupersessionVelocityHours
			d.PrecedentCitationCount = sig.PrecedentCitationCount
			if !scoped {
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

// A visible resolution may name a winner outside this decision page.
// Append each additional winner at most once, after both sides pass grants.
func checkFeedbackIDs(ids []uuid.UUID, resolutions []model.ConflictResolution) []uuid.UUID {
	if len(resolutions) > 0 {
		seen := make(map[uuid.UUID]bool, len(ids))
		for _, id := range ids {
			seen[id] = true
		}
		for _, r := range resolutions {
			if id := r.WinningDecisionID; id != uuid.Nil && !seen[id] {
				ids = append(ids, id)
				seen[id] = true
			}
		}
	}
	return ids
}

func (s *Service) enrichCheckFeedback(ctx context.Context, orgID uuid.UUID, resp *model.CheckResponse, ids []uuid.UUID, conflicts map[uuid.UUID]storage.ConflictSignals, countErr error) {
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
		id := r.WinningDecisionID
		r.WinnerWarning = winnerWarning(assessments[id], err, conflicts[id], countErr)
	}
}

// Keep direct feedback when a different review also challenges a winner.
// Only visible evidence can describe that review. A blocked citation alone
// does not establish what happened or identify another decision.
func winnerWarning(a model.AssessmentSummary, feedbackErr error, sig storage.ConflictSignals, historyErr error) string {
	var warning string
	switch {
	case historyErr != nil:
		warning = "Conflict history unavailable. "
	case sig.Fate.Lost > 0:
		warning = "The recorded winner was overridden in another review. "
	case sig.Open > 0:
		warning = "The recorded winner is in an open conflict. "
	case sig.Fate.ResolvedNoWinner > 0:
		warning = "Another review of this decision closed without a winner. "
	}
	switch {
	case feedbackErr != nil:
		return warning + "Feedback unavailable. Verify the recorded winner before use."
	case a.Incorrect > a.Total/2:
		return warning + "The recorded winner was assessed incorrect. Verify the current rule before acting or citing it."
	case a.NeedsReview():
		return warning + "Feedback on the recorded winner is partial or mixed. Verify which parts still apply."
	case warning != "":
		return warning + "Verify which rule applies before acting or citing it."
	}
	return ""
}

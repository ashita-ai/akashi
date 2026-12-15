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
	ids, sources := consensusInputs(resp.Decisions)
	if len(ids) == 0 && len(resp.PriorResolutions) == 0 {
		return
	}

	// Unrestricted outcome batches include both open counts and rulings.
	// Restricted batches omit both, so only the scoped query can provide
	// them. A history-only result needs no velocity or citation lookups.
	allIDs := checkFeedbackIDs(ids, resp.PriorResolutions)
	outcomeIDs := allIDs
	var conflicts map[uuid.UUID]storage.ConflictSignals
	var countErr error
	if granted != nil || len(ids) == 0 {
		outcomeIDs = ids
		conflicts, countErr = s.enrichScopedConsensus(ctx, orgID, resp.Decisions, granted, allIDs[len(ids):])
		if countErr != nil {
			conflicts = nil
			resp.ConflictsUnavailable = true
			s.logger.Warn("check: conflict counts", "error", countErr)
		}
	}
	if len(ids) == 0 {
		s.enrichCheckFeedback(ctx, orgID, resp, allIDs, conflicts)
		return
	}
	signals, signalErr := s.db.GetDecisionOutcomeSignalsBatch(ctx, outcomeIDs, orgID, granted)
	if signalErr != nil {
		signals = nil
		resp.ConflictsUnavailable = true
		s.logger.Warn("check: decision outcomes", "error", signalErr)
	}

	var agreements map[uuid.UUID][2]int
	if granted == nil && signalErr == nil {
		agreements = make(map[uuid.UUID][2]int, len(ids))
		s.addAgreements(ctx, orgID, ids, sources, agreements, nil)
		if len(resp.PriorResolutions) > 0 {
			conflicts = make(map[uuid.UUID]storage.ConflictSignals, len(resp.PriorResolutions))
			for _, r := range resp.PriorResolutions {
				sig := signals[r.WinningDecisionID]
				conflicts[r.WinningDecisionID] = storage.ConflictSignals{Open: sig.ConflictCount, Fate: sig.ConflictFate}
			}
		}
	}
	s.enrichCheckFeedback(ctx, orgID, resp, allIDs, conflicts)
	for i := range resp.Decisions {
		d := &resp.Decisions[i]
		sig, ok := signals[d.ID]
		// A partial or failed lookup must clear any earlier search signals.
		d.SupersessionVelocityHours = sig.SupersessionVelocityHours
		d.PrecedentCitationCount = sig.PrecedentCitationCount
		if granted == nil {
			d.ConsensusWeight = nil
			d.ConflictCount, d.ConflictFate = sig.ConflictCount, sig.ConflictFate
			d.AgreementCount = agreements[d.ID][0]
			d.ConflictCitationBlocked = false
		}
		if !ok || countErr != nil {
			resp.ConflictsUnavailable = true
			d.ConflictCitationBlocked = true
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

func (s *Service) enrichCheckFeedback(ctx context.Context, orgID uuid.UUID, resp *model.CheckResponse, ids []uuid.UUID, conflicts map[uuid.UUID]storage.ConflictSignals) {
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
		sig := conflicts[id]
		// A review can disappear between loading the history page and
		// checking the winner. An empty batch entry cannot confirm a win.
		if sig.Fate.Won == 0 {
			resp.ConflictsUnavailable = true
		}
		r.WinnerWarning = winnerWarning(assessments[id], err, sig)
	}
}

// Keep direct feedback when a different review also challenges a winner.
// Only visible evidence can describe that review. A blocked citation alone
// does not establish what happened or identify another decision.
func winnerWarning(a model.AssessmentSummary, feedbackErr error, sig storage.ConflictSignals) string {
	var warning string
	switch {
	case sig.Fate.Lost > 0:
		warning = "The recorded winner was overridden in another review. "
	case sig.Open > 0:
		warning = "The recorded winner is in an open conflict. "
	case sig.Fate.ResolvedNoWinner > 0:
		warning = "Another review of this decision closed without a winner. "
	case sig.Fate.Won == 0:
		warning = "Conflict history unavailable. "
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

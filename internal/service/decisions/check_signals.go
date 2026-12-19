package decisions

import (
	"context"
	"slices"
	"sync"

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

	// Read independent batches concurrently. Nothing mutates the page
	// until all reads finish, including the scoped neighbor comparison.
	allIDs := checkFeedbackIDs(ids, resp.PriorResolutions)
	var feedback map[uuid.UUID]storage.DecisionFeedback
	var conflicts map[uuid.UUID]storage.ConflictSignals
	var signals map[uuid.UUID]model.OutcomeSignals
	var feedbackErr, countErr, signalErr error
	var wg sync.WaitGroup
	wg.Go(func() { feedback, feedbackErr = s.db.GetDecisionFeedbackBatch(ctx, orgID, allIDs) })
	// Unrestricted outcome batches already include counts and rulings.
	// Restricted readers need the scoped history even for off-page winners.
	outcomeIDs := allIDs
	if granted != nil || len(ids) == 0 {
		outcomeIDs = ids
		wg.Go(func() { conflicts, countErr = s.db.GetConflictSignalsBatchScoped(ctx, allIDs, orgID, granted) })
	}
	var agreements map[uuid.UUID]int
	if len(ids) > 0 {
		wg.Go(func() { agreements = s.agreementCounts(ctx, orgID, ids, sources, granted) })
		signals, signalErr = s.db.GetDecisionOutcomeSignalsBatch(ctx, outcomeIDs, orgID, granted)
	}
	wg.Wait()
	if countErr != nil {
		conflicts, agreements = nil, nil
		resp.ConflictsUnavailable = true
		s.logger.Warn("check: conflict counts", "error", countErr)
	}
	if signalErr != nil {
		signals, agreements = nil, nil
		resp.ConflictsUnavailable = true
		s.logger.Warn("check: decision outcomes", "error", signalErr)
	}
	if granted == nil && len(ids) > 0 {
		conflicts = make(map[uuid.UUID]storage.ConflictSignals, len(signals))
		for id, sig := range signals {
			conflicts[id] = storage.ConflictSignals{Open: sig.ConflictCount, Fate: sig.ConflictFate}
		}
	}
	s.applyCheckFeedback(resp, feedback, feedbackErr, conflicts)
	if len(ids) == 0 {
		return
	}
	for i := range resp.Decisions {
		d := &resp.Decisions[i]
		sig, ok := signals[d.ID]
		d.SupersessionVelocityHours = sig.SupersessionVelocityHours
		d.PrecedentCitationCount = sig.PrecedentCitationCount
		d.ConsensusWeight = nil
		d.AgreementCount = agreements[d.ID]
		history := conflicts[d.ID]
		d.ConflictCount, d.ConflictFate = history.Open, history.Fate
		d.ConflictCitationBlocked = history.BlockCitation || !ok || countErr != nil
		if !ok {
			resp.ConflictsUnavailable = true
		}
	}

	// Citation advice can follow one reviewed winner within the visible
	// results. Failures involving unrelated hits must not block that advice.
	top := resp.Decisions[0]
	affected := []uuid.UUID{top.ID}
	if winner := top.ConflictFate.OverriddenBy; winner != uuid.Nil && slices.Contains(ids, winner) {
		affected = append(affected, winner)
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

func (s *Service) applyCheckFeedback(resp *model.CheckResponse, assessments map[uuid.UUID]storage.DecisionFeedback, err error, conflicts map[uuid.UUID]storage.ConflictSignals) {
	if err != nil {
		resp.PrecedentSignalsUnavailable = true
		s.logger.Warn("check: assessment summaries", "error", err)
	}
	for i := range resp.Decisions {
		d := &resp.Decisions[i]
		d.AssessmentSummary = nil
		d.AssessmentUnavailable = err != nil
		if assessment, ok := assessments[d.ID]; ok && err == nil {
			assessment.ApplyTo(d)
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
		r.WinnerWarning = winnerWarning(assessments[id].AssessmentSummary, err, sig)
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

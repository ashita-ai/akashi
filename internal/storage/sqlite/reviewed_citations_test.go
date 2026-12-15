package sqlite_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestCitationsAfterReview(t *testing.T) {
	db := newTestDB(t)
	ctx, org := t.Context(), uuid.Nil
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	a := createTestDecision(t, db, org, "agent-a", "Set refresh to 17")
	b := createTestDecision(t, db, org, "agent-b", "Set refresh to 43")
	pair := insertConflict(t, db, org, a.ID, b.ID, map[string]string{"status": "resolved", "winning_decision_id": a.ID.String()})
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	end := start.Add(time.Minute)
	_, err := db.RawDB().ExecContext(ctx, `UPDATE scored_conflicts SET resolved_at=? WHERE org_id=? AND id=?`,
		start.Format("2006-01-02 15:04:05"), org.String(), pair.String())
	require.NoError(t, err)
	// Try either side at the boundary and a nanosecond after review.
	cite := func(target uuid.UUID, recorded time.Time) uuid.UUID {
		t.Helper()
		_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: org, AgentID: "agent-b", Decision: model.Decision{Outcome: "Record a follow-up", DecisionType: "policy", Confidence: 0.8, PrecedentRef: &target},
		})
		require.NoError(t, err)
		_, err = db.RawDB().ExecContext(ctx, `UPDATE decisions SET valid_from=?,transaction_time=? WHERE org_id=? AND id=?`, start.Format(time.RFC3339Nano), recorded.Format(time.RFC3339Nano), org.String(), d.ID.String())
		require.NoError(t, err)
		return d.ID
	}
	cite(a.ID, start)
	ok := cite(a.ID, start.Add(time.Nanosecond))
	cite(b.ID, start.Add(time.Second))
	check := func(want storage.ReviewedCitations) {
		t.Helper()
		got, err := db.GetOutcomeSignalsSummary(ctx, org, &start, &end)
		require.NoError(t, err)
		require.Equal(t, want, got.ReviewedCitations)
	}
	want := storage.ReviewedCitations{Selected: 1, Overridden: 1, OtherAgent: 1, DistinctTargets: 2}
	assess := func(id uuid.UUID, assessor, source string, verdict model.AssessmentOutcome) {
		t.Helper()
		_, err := db.CreateAssessment(ctx, org, model.DecisionAssessment{
			DecisionID: id, AssessorAgentID: assessor, Source: source, Outcome: verdict,
		})
		require.NoError(t, err)
	}
	// Feedback about the original decision and automatic assessments
	// say nothing about the outcome of the decision that cited it.
	assess(a.ID, "editor", model.AssessmentSourceManual, model.AssessmentCorrect)
	assess(ok, "auto", model.AssessmentSourceCitation, model.AssessmentCorrect)
	check(want)
	assess(ok, "observer", model.AssessmentSourceManual, model.AssessmentCorrect)
	want.Assessed, want.MajorityCorrect = 1, 1
	check(want)
	assess(ok, "editor", model.AssessmentSourceManual, model.AssessmentPartiallyCorrect)
	want.MajorityCorrect = 0
	check(want)
	assess(ok, "editor", model.AssessmentSourceManual, model.AssessmentCorrect)
	want.MajorityCorrect = 1
	check(want)
	assess(ok, "observer", model.AssessmentSourceManual, model.AssessmentIncorrect)
	want.MajorityCorrect = 0
	check(want)
	// Imported UTC timestamps can have fractional seconds. A trailing
	// Z on a whole second must not put it after a later correction.
	_, err = db.RawDB().ExecContext(ctx, `UPDATE decision_assessments
	 SET created_at=CASE outcome WHEN 'correct' THEN '2026-01-02T03:04:05Z' ELSE '2026-01-02T03:04:05.1Z' END
	 WHERE org_id=? AND decision_id=? AND assessor_agent_id='observer'`, org.String(), ok.String())
	require.NoError(t, err)
	check(want)
	summary, err := db.GetAssessmentSummary(ctx, org, ok)
	require.NoError(t, err)
	require.Equal(t, 1, summary.Incorrect)
	direct, err := db.GetManualAssessmentSummaryBatch(ctx, org, []uuid.UUID{ok})
	require.NoError(t, err)
	require.Equal(t, 1, direct[ok].Incorrect)
	_, err = db.RawDB().ExecContext(ctx, `UPDATE decisions SET valid_to=datetime('now') WHERE org_id=? AND id=?`, org.String(), ok.String())
	require.NoError(t, err)
	check(storage.ReviewedCitations{Overridden: 1, DistinctTargets: 1})
	_, err = db.RawDB().ExecContext(ctx, `UPDATE decisions SET outcome=? WHERE org_id=? AND id=?`, model.ErasedSentinel, org.String(), a.ID.String())
	require.NoError(t, err)
	check(storage.ReviewedCitations{})
}

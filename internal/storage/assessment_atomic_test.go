package storage_test

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func TestSQLiteAssessmentScore(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "assessments.db")
	db, err := sqlite.New(ctx, path, slog.Default())
	require.NoError(t, err)
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	// Independent handles exercise SQLite's write lock across connections.
	other, err := sqlite.New(ctx, path, slog.Default())
	require.NoError(t, err)
	defer other.Close(ctx)
	checkAssessmentScore(t, db, other, uuid.Nil)
}

func checkAssessmentScore(t *testing.T, db, other storage.Store, org uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
		OrgID: org, AgentID: "planner",
		Decision: model.Decision{DecisionType: "design", Outcome: "Warm the cache", Confidence: 0.7},
	})
	require.NoError(t, err)
	ids := []uuid.UUID{d.ID}
	checkScore := func(want float32) {
		t.Helper()
		got, err := other.GetDecisionsByIDs(ctx, org, ids)
		require.NoError(t, err)
		require.NotNil(t, got[d.ID].OutcomeScore)
		assert.Equal(t, want, *got[d.ID].OutcomeScore)
	}

	a := model.DecisionAssessment{DecisionID: d.ID, AssessorAgentID: "reviewer", Outcome: model.AssessmentCorrect}
	_, err = db.CreateAssessment(ctx, uuid.New(), a)
	require.ErrorIs(t, err, storage.ErrNotFound)
	_, err = db.CreateAssessment(ctx, org, a)
	require.NoError(t, err)
	checkScore(1)
	a.Outcome = model.AssessmentIncorrect
	_, err = other.CreateAssessment(ctx, org, a)
	require.NoError(t, err)
	checkScore(0)

	// Latest across all sources wins for the cache. Direct feedback still
	// reflects the last manual verdict, even when assessor IDs overlap.
	a.Source, a.Outcome = model.AssessmentSourceCitation, model.AssessmentCorrect
	_, err = db.CreateAssessment(ctx, org, a)
	require.NoError(t, err)
	checkScore(1)
	direct, err := db.GetDecisionFeedbackBatch(ctx, org, ids)
	require.NoError(t, err)
	assert.Equal(t, model.AssessmentSummary{Total: 1, Incorrect: 1}, direct[d.ID].AssessmentSummary)
	_, err = db.CreateAssessment(ctx, org, model.DecisionAssessment{
		DecisionID: d.ID, AssessorAgentID: "observer", Outcome: model.AssessmentPartiallyCorrect,
	})
	require.NoError(t, err)
	checkScore(0.75)

	const writers = 12
	start := make(chan struct{})
	errs := make(chan error, writers)
	for i := range writers {
		go func() {
			store, verdict := db, model.AssessmentCorrect
			if i%2 == 1 {
				store, verdict = other, model.AssessmentIncorrect
			}
			<-start
			_, err := store.CreateAssessment(ctx, org, model.DecisionAssessment{
				DecisionID: d.ID, AssessorAgentID: fmt.Sprintf("reviewer-%d", i), Outcome: verdict,
			})
			errs <- err
		}()
	}
	close(start)
	for range writers {
		assert.NoError(t, <-errs)
	}
	summary, err := db.GetAssessmentSummary(ctx, org, d.ID)
	require.NoError(t, err)
	assert.Equal(t, model.AssessmentSummary{Total: 14, Correct: 7, Incorrect: 6, PartiallyCorrect: 1}, summary)
	checkScore(7.5 / 14)
}

func sqliteAssessmentFixture(t *testing.T) (*sqlite.LiteDB, model.Decision) {
	t.Helper()
	ctx := t.Context()
	db, err := sqlite.New(ctx, ":memory:", slog.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close(ctx) })
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
		OrgID: uuid.Nil, AgentID: "planner",
		Decision: model.Decision{DecisionType: "design", Outcome: "Batch writes", Confidence: 0.7},
	})
	require.NoError(t, err)
	return db, d
}

func TestSQLiteAssessmentRollsBackFailedRefresh(t *testing.T) {
	ctx := t.Context()
	db, d := sqliteAssessmentFixture(t)
	a := model.DecisionAssessment{DecisionID: d.ID, AssessorAgentID: "reviewer", Outcome: model.AssessmentCorrect}
	_, err := db.CreateAssessment(ctx, d.OrgID, a)
	require.NoError(t, err)
	_, err = db.RawDB().ExecContext(ctx, `CREATE TEMP TRIGGER fail_score BEFORE UPDATE OF outcome_score ON decisions
		BEGIN SELECT RAISE(ABORT, 'score update failed'); END`)
	require.NoError(t, err)
	a.Outcome = model.AssessmentIncorrect
	got, err := db.CreateAssessment(ctx, d.OrgID, a)
	require.ErrorContains(t, err, "score update failed")
	assert.Zero(t, got)
	var count int
	require.NoError(t, db.RawDB().QueryRowContext(ctx,
		"SELECT COUNT(*) FROM decision_assessments WHERE decision_id = ? AND org_id = ?",
		d.ID.String(), d.OrgID.String()).Scan(&count))
	assert.Equal(t, 1, count)
	decisions, err := db.GetDecisionsByIDs(ctx, d.OrgID, []uuid.UUID{d.ID})
	require.NoError(t, err)
	require.NotNil(t, decisions[d.ID].OutcomeScore)
	assert.Equal(t, float32(1), *decisions[d.ID].OutcomeScore)
}

func TestSQLiteAssessmentScoreTiedTimestamps(t *testing.T) {
	ctx := t.Context()
	db, d := sqliteAssessmentFixture(t)
	// SQLite's default timestamp has one-second resolution. Force the same
	// timestamp and descending UUIDs so only insertion order breaks the tie.
	_, err := db.RawDB().ExecContext(ctx, `CREATE TEMP TRIGGER tie_times AFTER INSERT ON decision_assessments
		BEGIN UPDATE decision_assessments SET created_at = '2025-01-01 00:00:00'
		WHERE id = NEW.id AND org_id = NEW.org_id; END`)
	require.NoError(t, err)
	a := model.DecisionAssessment{
		ID: uuid.UUID{2}, DecisionID: d.ID, AssessorAgentID: "reviewer", Outcome: model.AssessmentIncorrect,
	}
	_, err = db.CreateAssessment(ctx, d.OrgID, a)
	require.NoError(t, err)
	a.ID, a.Outcome = uuid.UUID{1}, model.AssessmentPartiallyCorrect
	_, err = db.CreateAssessment(ctx, d.OrgID, a)
	require.NoError(t, err)
	ids := []uuid.UUID{d.ID}
	decisions, err := db.GetDecisionsByIDs(ctx, d.OrgID, ids)
	require.NoError(t, err)
	require.NotNil(t, decisions[d.ID].OutcomeScore)
	assert.Equal(t, float32(0.5), *decisions[d.ID].OutcomeScore)
	direct, err := db.GetDecisionFeedbackBatch(ctx, d.OrgID, ids)
	require.NoError(t, err)
	assert.Equal(t, model.AssessmentSummary{Total: 1, PartiallyCorrect: 1}, direct[d.ID].AssessmentSummary)
}

func TestSQLitePendingAssessmentsSkipErased(t *testing.T) {
	db, _ := sqliteAssessmentFixture(t)
	checkPendingAssessmentsSkipErased(t, db, uuid.Nil, nil)
}

func checkPendingAssessmentsSkipErased(t *testing.T, db storage.Store, org uuid.UUID, tombstone func(model.Decision)) {
	t.Helper()
	ctx := t.Context()
	cutoff := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	add := func(outcome string, age time.Duration) model.Decision {
		t.Helper()
		_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: org, AgentID: "planner",
			Decision: model.Decision{DecisionType: "architecture", Outcome: outcome, Confidence: 0.7, ValidFrom: cutoff.Add(-age)},
		})
		require.NoError(t, err)
		return d
	}
	if tombstone != nil {
		tombstone(add("Legacy tombstone", 3*time.Hour))
	}
	add(model.ErasedSentinel, 2*time.Hour)
	current := add("Warm the cache", time.Hour)
	pending, err := db.ListPendingAssessments(ctx, org, storage.ListPendingAssessmentsOpts{
		Windows:  []storage.PendingAssessmentWindow{{DecisionType: "architecture", Cutoff: cutoff}},
		AgentIDs: []string{"planner"}, Limit: 1,
	})
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, current.ID, pending[0].DecisionID)
}

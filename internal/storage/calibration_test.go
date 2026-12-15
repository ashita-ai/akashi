package storage_test

import (
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func TestSQLiteDirectCalibration(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.New(ctx, ":memory:", slog.Default())
	require.NoError(t, err)
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	other := uuid.New()
	_, err = db.RawDB().ExecContext(ctx, "INSERT INTO organizations(id,name,slug) VALUES(?, 'other', 'other')", other.String())
	require.NoError(t, err)
	checkDirectCalibration(t, db, uuid.Nil, other, func(d model.Decision) {
		_, err := db.RawDB().ExecContext(ctx, "UPDATE decisions SET outcome = ? WHERE id = ? AND org_id = ?",
			model.ErasedSentinel, d.ID.String(), d.OrgID.String())
		require.NoError(t, err)
	})
}

func checkDirectCalibration(t *testing.T, db storage.Store, org, other uuid.UUID, erase func(model.Decision)) {
	t.Helper()
	ctx := t.Context()
	from := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(time.Hour)
	add := func(tenant uuid.UUID, at time.Time, outcome string) model.Decision {
		t.Helper()
		_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: tenant, AgentID: "planner",
			Decision: model.Decision{DecisionType: "architecture", Outcome: outcome, Confidence: 0.9, ValidFrom: at},
		})
		require.NoError(t, err)
		return d
	}
	assess := func(d model.Decision, assessor, source string, outcome model.AssessmentOutcome) {
		t.Helper()
		_, err := db.CreateAssessment(ctx, d.OrgID, model.DecisionAssessment{
			DecisionID: d.ID, AssessorAgentID: assessor, Source: source, Outcome: outcome,
		})
		require.NoError(t, err)
	}

	// Neither a cached score nor an automatic assessment is direct evidence.
	proxy := add(org, from, "Enable caching")
	for _, source := range []string{model.AssessmentSourceCitation, model.AssessmentSourceSupersession, model.AssessmentSourceConflict} {
		assess(proxy, "system:"+source, source, model.AssessmentCorrect)
	}
	score := float32(1)
	require.NoError(t, db.UpdateOutcomeScore(ctx, org, proxy.ID, &score))
	cal, err := db.GetConfidenceCalibration(ctx, org, nil, nil)
	require.NoError(t, err)
	assert.False(t, cal.HasOutcomeData)
	require.Len(t, cal.Tiers, 1)
	assert.Nil(t, cal.Tiers[0].AvgOutcome)
	require.Len(t, cal.ByAgent, 1)
	assert.Nil(t, cal.ByAgent[0].AvgOutcome)
	high, err := db.GetHighConfOutcomeSignals(ctx, org, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, storage.HighConfOutcomeSignals{Total: 1}, high)

	// Rank direct assessments before averaging. A later automatic verdict
	// from the same assessor cannot replace the direct one.
	first := add(org, from, "Cache for one hour")
	assess(first, "reviewer", model.AssessmentSourceManual, model.AssessmentCorrect)
	assess(first, "reviewer", model.AssessmentSourceManual, model.AssessmentIncorrect)
	assess(first, "reviewer", model.AssessmentSourceCitation, model.AssessmentCorrect)
	assess(first, "observer", model.AssessmentSourceManual, model.AssessmentPartiallyCorrect)
	second := add(org, from, "Invalidate on write")
	assess(second, "reviewer", model.AssessmentSourceManual, model.AssessmentCorrect)
	erased := add(org, from, "Retire this cache")
	assess(erased, "reviewer", model.AssessmentSourceManual, model.AssessmentCorrect)
	erase(erased)
	_, err = db.CreateAssessment(ctx, org, model.DecisionAssessment{
		DecisionID: erased.ID, AssessorAgentID: "reviewer", Outcome: model.AssessmentIncorrect,
	})
	require.ErrorIs(t, err, storage.ErrNotFound)
	assess(add(org, to, "Outside window"), "reviewer", model.AssessmentSourceManual, model.AssessmentCorrect)
	assess(add(other, from, "Other tenant"), "reviewer", model.AssessmentSourceManual, model.AssessmentCorrect)

	_, mid, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
		OrgID: org, AgentID: "worker",
		Decision: model.Decision{DecisionType: "architecture", Outcome: "Cache misses", Confidence: 0.7, ValidFrom: from},
	})
	require.NoError(t, err)
	assess(mid, "reviewer", model.AssessmentSourceManual, model.AssessmentIncorrect)

	// Each decision contributes once, regardless of its assessor count.
	const want = ((0.0+0.5)/2 + 1.0) / 2
	cal, err = db.GetConfidenceCalibration(ctx, org, &from, &to)
	require.NoError(t, err)
	assert.True(t, cal.HasOutcomeData)
	require.Len(t, cal.Tiers, 2)
	assert.Equal(t, "high", cal.Tiers[0].Tier)
	assert.Equal(t, 4, cal.Tiers[0].Total)
	assert.Equal(t, 2, cal.Tiers[0].AssessedCount)
	require.NotNil(t, cal.Tiers[0].AvgOutcome)
	assert.InDelta(t, want, *cal.Tiers[0].AvgOutcome, 1e-6)
	assert.Equal(t, "mid", cal.Tiers[1].Tier)
	assert.Equal(t, 1, cal.Tiers[1].AssessedCount)
	require.NotNil(t, cal.Tiers[1].AvgOutcome)
	assert.Zero(t, *cal.Tiers[1].AvgOutcome)

	require.Len(t, cal.ByAgent, 2)
	assert.Equal(t, "planner", cal.ByAgent[0].AgentID)
	assert.Equal(t, 4, cal.ByAgent[0].Total)
	assert.Equal(t, 2, cal.ByAgent[0].AssessedCount)
	require.NotNil(t, cal.ByAgent[0].AvgOutcome)
	assert.InDelta(t, want, *cal.ByAgent[0].AvgOutcome, 1e-6)
	assert.Equal(t, "worker", cal.ByAgent[1].AgentID)
	assert.Equal(t, 1, cal.ByAgent[1].AssessedCount)
	require.NotNil(t, cal.ByAgent[1].AvgOutcome)
	assert.Zero(t, *cal.ByAgent[1].AvgOutcome)

	high, err = db.GetHighConfOutcomeSignals(ctx, org, &from, &to)
	require.NoError(t, err)
	assert.Equal(t, storage.HighConfOutcomeSignals{Total: 4, AssessedCount: 2, AvgOutcomeScore: want}, high)
}

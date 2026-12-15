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

func TestSQLiteRevisionTimeBounds(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.New(ctx, ":memory:", slog.Default())
	require.NoError(t, err)
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	checkRevisionTimeBounds(t, db, uuid.Nil)
}

func checkRevisionTimeBounds(t *testing.T, db storage.Store, org uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	// A signed interval describes backdated decisions. Only [0,48) hours
	// counts toward the revision-rate proxy in trace health.
	base := time.Date(2026, 5, 2, 8, 0, 0, 0, time.UTC)
	for _, hours := range []int{-1, 0, 47, 48} {
		input := storage.CreateTraceParams{OrgID: org, AgentID: "author", Decision: model.Decision{
			DecisionType: "policy", Outcome: "original", Confidence: .95, ValidFrom: base,
		}}
		_, original, err := db.CreateTraceTx(ctx, input)
		require.NoError(t, err)
		input.Decision.SupersedesID = &original.ID
		input.Decision.ValidFrom = base.Add(time.Duration(hours) * time.Hour)
		input.Decision.Outcome = "replacement"
		_, _, err = db.CreateTraceTx(ctx, input)
		require.NoError(t, err)
		signals, err := db.GetDecisionOutcomeSignalsBatch(ctx, []uuid.UUID{original.ID}, org, nil)
		require.NoError(t, err)
		velocity := signals[original.ID].SupersessionVelocityHours
		require.NotNil(t, velocity)
		assert.InDelta(t, float64(hours), *velocity, 1e-6)
	}
	summary, err := db.GetOutcomeSignalsSummary(ctx, org, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, 4, summary.NeverSuperseded)
	assert.Equal(t, 2, summary.RevisedWithin48h)
	high, err := db.GetHighConfOutcomeSignals(ctx, org, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, high.RevisedWithin48h)
	cal, err := db.GetConfidenceCalibration(ctx, org, nil, nil)
	require.NoError(t, err)
	require.Len(t, cal.Tiers, 1)
	assert.Equal(t, 25.0, cal.Tiers[0].RevisionRate)
	require.Len(t, cal.ByAgent, 1)
	assert.Equal(t, 25.0, cal.ByAgent[0].RevisionRate)
}

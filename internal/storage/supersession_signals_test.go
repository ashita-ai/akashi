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

}

// Count the referenced decision once even when multiple decisions cite it.
// The reporting window applies to the target, not to later citations.
func checkCitationCoverage(t *testing.T, db storage.Store, org uuid.UUID) {
	t.Helper()
	start := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	add := func(at time.Time, ref, prior *uuid.UUID) uuid.UUID {
		_, d, err := db.CreateTraceTx(t.Context(), storage.CreateTraceParams{OrgID: org, AgentID: "author", Decision: model.Decision{DecisionType: "design", Outcome: "Use the cache", Confidence: .7, ValidFrom: at, PrecedentRef: ref, SupersedesID: prior}})
		require.NoError(t, err)
		return d.ID
	}
	target := add(start, nil, nil)
	uncited := add(start, nil, nil)
	later := end.Add(time.Hour)
	add(later, &target, nil)
	add(later, &target, nil)
	retired := add(later, &uncited, nil)
	add(later.Add(time.Hour), nil, &retired)
	summary, err := db.GetOutcomeSignalsSummary(t.Context(), org, &start, &end)
	require.NoError(t, err)
	assert.Equal(t, 2, summary.DecisionsTotal)
	assert.Equal(t, 1, summary.CitedAtLeastOnce)
	assert.Equal(t, 1, summary.NeverCited)
}
func TestSQLiteCitationCoverage(t *testing.T) {
	db, err := sqlite.New(t.Context(), ":memory:", slog.Default())
	require.NoError(t, err)
	defer db.Close(t.Context())
	require.NoError(t, db.EnsureDefaultOrg(t.Context()))
	checkCitationCoverage(t, db, uuid.Nil)
}

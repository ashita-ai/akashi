package decisions_test

import (
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/service/embedding"
	"github.com/ashita-ai/akashi/internal/service/quality"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func TestTracePrecedentEligibility(t *testing.T) {
	ctx := t.Context()
	logger := slog.New(slog.DiscardHandler)
	db, err := sqlite.New(ctx, ":memory:", logger)
	require.NoError(t, err)
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	org := uuid.Nil
	seed := func(outcome string, supersedes *uuid.UUID) uuid.UUID {
		t.Helper()
		_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: org, AgentID: "owner",
			Decision: model.Decision{DecisionType: "architecture", Outcome: outcome, Confidence: 0.8, SupersedesID: supersedes},
		})
		require.NoError(t, err)
		return d.ID
	}
	old := seed("Cache in memory", nil)
	current := seed("Cache on disk", &old)
	erased := seed(storage.ErasedSentinel, nil)
	foreign, err := db.PrecedentExists(ctx, uuid.New(), current, nil)
	require.NoError(t, err)
	require.False(t, foreign, "a different organization must not see this decision")
	for _, allowed := range []bool{true, false} {
		visible, err := db.PrecedentExists(ctx, org, old, map[string]bool{"owner": allowed})
		require.NoError(t, err)
		require.Equal(t, allowed, visible)
	}

	svc := decisions.New(db, embedding.NewNoopProvider(3), nil, logger, nil)
	d := model.TraceDecision{DecisionType: "architecture", Outcome: "Limit cache size", Confidence: 0.7}
	for _, tc := range []struct {
		name  string
		id    uuid.UUID
		valid bool
	}{
		{"active", current, true},
		{"historical", old, true},
		{"erased", erased, false},
		{"missing", uuid.New(), false},
		{"zero", uuid.Nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason := "Accounts for cache size"
			result, err := svc.Trace(ctx, org, decisions.TraceInput{
				AgentID: "reviewer", Decision: d, PrecedentRef: &tc.id, PrecedentReason: &reason,
			})
			require.NoError(t, err)
			require.NoError(t, svc.DrainAsync(ctx))
			rows, err := db.GetDecisionsByIDs(ctx, org, []uuid.UUID{result.DecisionID})
			require.NoError(t, err)
			saved := rows[result.DecisionID]
			require.Equal(t, quality.Score(d, tc.valid), saved.CompletenessScore)
			if tc.valid {
				require.Equal(t, &tc.id, saved.PrecedentRef)
				require.Equal(t, &reason, saved.PrecedentReason)
				require.Empty(t, result.Warnings)
			} else {
				require.Nil(t, saved.PrecedentRef)
				require.Nil(t, saved.PrecedentReason)
				require.Len(t, result.Warnings, 1)
				require.Contains(t, result.Warnings[0], "precedent_ref")
			}
		})
	}

	// A fabricated link cannot lift a trace across the ingest threshold.
	svc.SetCompletenessGate(quality.CompletenessGate{
		Mode: quality.GateModeReject, Threshold: quality.Score(d, true),
	})
	missing := uuid.New()
	_, err = svc.Trace(ctx, org, decisions.TraceInput{AgentID: "reviewer", Decision: d, PrecedentRef: &missing})
	require.ErrorIs(t, err, decisions.ErrCompletenessBelowThreshold)
}

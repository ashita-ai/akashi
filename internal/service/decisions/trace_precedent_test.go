package decisions_test

import (
	"context"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/ctxutil"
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

	claims := &auth.Claims{OrgID: uuid.New(), AgentID: "owner", Role: model.RoleAgent}
	claims.Subject = uuid.NewString()
	input := decisions.TraceInput{AgentID: "owner", Decision: d, PrecedentRef: &current}
	result, err := svc.Trace(ctxutil.WithClaims(ctx, claims), org, input)
	require.NoError(t, err)
	require.NoError(t, svc.DrainAsync(ctx))
	require.Nil(t, result.Decision.PrecedentRef, "caller organization must also match")
	require.Len(t, result.Warnings, 1)

	// A failed grant check is not evidence that the reference is invalid.
	// The caller must be able to retry instead of silently losing a citation.
	claims.OrgID = org
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = svc.Trace(ctxutil.WithClaims(cancelled, claims), org, input)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "check precedent")
	_, err = db.PrecedentExists(cancelled, org, current, nil)
	require.ErrorIs(t, err, context.Canceled)

	// A fabricated link cannot lift a trace across the ingest threshold.
	svc.SetCompletenessGate(quality.CompletenessGate{
		Mode: quality.GateModeReject, Threshold: quality.Score(d, true),
	})
	missing := uuid.New()
	_, err = svc.Trace(ctx, org, decisions.TraceInput{AgentID: "reviewer", Decision: d, PrecedentRef: &missing})
	require.ErrorIs(t, err, decisions.ErrCompletenessBelowThreshold)
}

func TestDecisionIDVisibility(t *testing.T) {
	ctx := t.Context()
	logger := slog.New(slog.DiscardHandler)
	db, err := sqlite.New(ctx, ":memory:", logger)
	require.NoError(t, err)
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	svc := decisions.New(db, embedding.NewNoopProvider(3), nil, logger, nil)
	org := uuid.Nil
	project := "shelf"
	add := func(outcome string, prev *uuid.UUID) uuid.UUID {
		t.Helper()
		_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{OrgID: org, AgentID: "owner",
			Decision: model.Decision{DecisionType: "policy", Project: &project, Outcome: outcome, Confidence: .7, SupersedesID: prev}})
		require.NoError(t, err)
		return d.ID
	}
	old := add("Keep paper records", nil)
	current := add("Use the online catalog", &old)
	erased := add(model.ErasedSentinel, nil)
	add("These IDs are only mentions: "+old.String()+" "+erased.String()+" "+current.String(), nil)
	for _, tc := range []struct {
		name    string
		org, id uuid.UUID
		grants  map[string]bool
		want    bool
	}{
		{"owner", org, current, map[string]bool{"owner": true}, true},
		{"foreign tenant", uuid.New(), current, nil, false},
		{"no grants", org, current, map[string]bool{}, false},
		{"other grants", org, current, map[string]bool{"other": true, "owner": false}, false},
		{"superseded", org, old, nil, false},
		{"erased", org, erased, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, scope := range []string{project, ""} {
				got, err := svc.Check(ctx, tc.org, decisions.CheckInput{Project: scope, Query: tc.id.String(), Granted: tc.grants})
				require.NoError(t, err)
				assert.Equal(t, tc.want, got.HasPrecedent)
				if tc.want {
					require.Len(t, got.Decisions, 1)
					assert.Equal(t, current, got.Decisions[0].ID)
				} else {
					assert.Empty(t, got.Decisions)
					assert.Empty(t, got.Conflicts)
				}
			}
		})
	}
}

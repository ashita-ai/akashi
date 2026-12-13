//go:build !lite

package autoresolve

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

type updateCall struct {
	id              uuid.UUID
	orgID           uuid.UUID
	status          string
	resolvedBy      string
	note            *string
	winningDecision *uuid.UUID
	groundTruth     *string
	audit           storage.MutationAuditEntry
}

type mockAutoResolveStore struct {
	orgs             []storage.OrgAutoResolveConfig
	orgsErr          error
	conflictsByOrg   map[uuid.UUID][]model.DecisionConflict
	conflictsErrByID map[uuid.UUID]error
	updateErrByID    map[uuid.UUID]error
	winRates         map[string]storage.AgentWinRate
	winRatesErr      error
	winRateArgIDs    [][]string
	revDepthByID     map[uuid.UUID]int
	revDepthErr      error

	updates []updateCall
}

func (m *mockAutoResolveStore) GetOrgsWithAutoResolution(_ context.Context) ([]storage.OrgAutoResolveConfig, error) {
	return m.orgs, m.orgsErr
}

func (m *mockAutoResolveStore) AutoResolvableConflicts(_ context.Context, orgID uuid.UUID, _ string, _ []string, _ int) ([]model.DecisionConflict, error) {
	if err := m.conflictsErrByID[orgID]; err != nil {
		return nil, err
	}
	return m.conflictsByOrg[orgID], nil
}

func (m *mockAutoResolveStore) UpdateConflictStatusWithAudit(_ context.Context, id, orgID uuid.UUID, status, resolvedBy string, note *string, winningDecisionID *uuid.UUID, groundTruth *string, audit storage.MutationAuditEntry) (string, error) {
	if err := m.updateErrByID[id]; err != nil {
		return "", err
	}
	m.updates = append(m.updates, updateCall{
		id:              id,
		orgID:           orgID,
		status:          status,
		resolvedBy:      resolvedBy,
		note:            note,
		winningDecision: winningDecisionID,
		groundTruth:     groundTruth,
		audit:           audit,
	})
	return "open", nil
}

func (m *mockAutoResolveStore) GetAgentWinRates(_ context.Context, _ uuid.UUID, agentIDs []string, _ string) (map[string]storage.AgentWinRate, error) {
	m.winRateArgIDs = append(m.winRateArgIDs, agentIDs)
	if m.winRatesErr != nil {
		return nil, m.winRatesErr
	}
	return m.winRates, nil
}

func (m *mockAutoResolveStore) GetRevisionDepth(_ context.Context, id, _ uuid.UUID) (int, error) {
	if m.revDepthErr != nil {
		return 0, m.revDepthErr
	}
	return m.revDepthByID[id], nil
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func strPtr(s string) *string   { return &s }
func f64Ptr(v float64) *float64 { return &v }

func TestService_RunOnce_NoOrgsAndErrors(t *testing.T) {
	t.Run("no orgs configured is a no-op", func(t *testing.T) {
		store := &mockAutoResolveStore{}
		svc := newWithStore(store, discardLogger())
		require.NoError(t, svc.RunOnce(context.Background()))
		assert.Empty(t, store.updates)
	})

	t.Run("list orgs error propagates", func(t *testing.T) {
		store := &mockAutoResolveStore{orgsErr: errors.New("db unavailable")}
		svc := newWithStore(store, discardLogger())
		err := svc.RunOnce(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "list orgs")
	})

	t.Run("one failing org does not block subsequent orgs", func(t *testing.T) {
		orgBad := uuid.New()
		orgGood := uuid.New()
		confID := uuid.New()
		decA := uuid.New()
		decB := uuid.New()
		now := time.Now()

		policy := model.ConflictResolutionPolicy{
			AutoResolveAfterDays:       14,
			AutoResolveWinner:          model.WinnerRecency,
			AutoResolveMaxSeverity:     "medium",
			NeverAutoResolveSeverities: []string{"critical"},
		}
		store := &mockAutoResolveStore{
			orgs: []storage.OrgAutoResolveConfig{
				{OrgID: orgBad, Policy: policy},
				{OrgID: orgGood, Policy: policy},
			},
			conflictsErrByID: map[uuid.UUID]error{
				orgBad: errors.New("query failed"),
			},
			conflictsByOrg: map[uuid.UUID][]model.DecisionConflict{
				orgGood: {
					{
						ID:           confID,
						DecisionAID:  decA,
						DecisionBID:  decB,
						AgentA:       "agent-a",
						AgentB:       "agent-b",
						ConfidenceA:  0.6,
						ConfidenceB:  0.7,
						DecidedAtA:   now.Add(-48 * time.Hour),
						DecidedAtB:   now.Add(-1 * time.Hour),
						Severity:     strPtr("low"),
						Significance: f64Ptr(0.5),
						Status:       "open",
					},
				},
			},
		}

		svc := newWithStore(store, discardLogger())
		require.NoError(t, svc.RunOnce(context.Background()))
		require.Len(t, store.updates, 1)
		assert.Equal(t, confID, store.updates[0].id)
		assert.Equal(t, orgGood, store.updates[0].orgID)
	})
}

func TestService_RunOnce_ResolvesEligibleAndSkipsProtected(t *testing.T) {
	orgID := uuid.New()
	now := time.Now()
	priorRes := uuid.New()

	eligibleID := uuid.New()
	eligibleA := uuid.New()
	eligibleB := uuid.New()

	reopenedID := uuid.New()
	nilSevID := uuid.New()
	p1HighID := uuid.New()
	updateFailID := uuid.New()

	policy := model.ConflictResolutionPolicy{
		AutoResolveAfterDays:       14,
		AutoResolveWinner:          model.WinnerRecency,
		AutoResolveMaxSeverity:     "medium",
		NeverAutoResolveSeverities: []string{"critical"},
	}

	store := &mockAutoResolveStore{
		orgs: []storage.OrgAutoResolveConfig{{OrgID: orgID, Policy: policy}},
		conflictsByOrg: map[uuid.UUID][]model.DecisionConflict{
			orgID: {
				{
					// Eligible P2 conflict — should be resolved with winner = Decision B.
					ID:           eligibleID,
					DecisionAID:  eligibleA,
					DecisionBID:  eligibleB,
					AgentA:       "agent-a",
					AgentB:       "agent-b",
					DecisionType: "architecture",
					ConfidenceA:  0.6,
					ConfidenceB:  0.7,
					DecidedAtA:   now.Add(-72 * time.Hour),
					DecidedAtB:   now.Add(-2 * time.Hour),
					Severity:     strPtr("medium"),
					Significance: f64Ptr(0.55),
					Status:       "open",
				},
				{
					// P0 reopened resolution — MUST be skipped.
					ID:                  reopenedID,
					DecisionAID:         uuid.New(),
					DecisionBID:         uuid.New(),
					AgentA:              "agent-a",
					AgentB:              "agent-b",
					Severity:            strPtr("low"),
					Significance:        f64Ptr(0.5),
					ReopensResolutionID: &priorRes,
					Status:              "open",
				},
				{
					// Unscored nil severity — MUST be skipped.
					ID:           nilSevID,
					DecisionAID:  uuid.New(),
					DecisionBID:  uuid.New(),
					AgentA:       "agent-a",
					AgentB:       "agent-b",
					Severity:     nil,
					Significance: f64Ptr(0.5),
					Status:       "open",
				},
				{
					// P1 (high confidence both sides + high severity) — MUST be skipped.
					ID:           p1HighID,
					DecisionAID:  uuid.New(),
					DecisionBID:  uuid.New(),
					AgentA:       "agent-a",
					AgentB:       "agent-b",
					ConfidenceA:  0.9,
					ConfidenceB:  0.9,
					Severity:     strPtr("high"),
					Significance: f64Ptr(0.6),
					Status:       "open",
				},
				{
					// Eligible conflict whose update returns an error — logged, not fatal.
					ID:           updateFailID,
					DecisionAID:  uuid.New(),
					DecisionBID:  uuid.New(),
					AgentA:       "agent-a",
					AgentB:       "agent-a",
					ConfidenceA:  0.5,
					ConfidenceB:  0.5,
					DecidedAtA:   now.Add(-4 * time.Hour),
					DecidedAtB:   now.Add(-1 * time.Hour),
					Severity:     strPtr("low"),
					Significance: f64Ptr(0.4),
					Status:       "open",
				},
			},
		},
		updateErrByID: map[uuid.UUID]error{
			updateFailID: errors.New("deadlock"),
		},
		winRates: map[string]storage.AgentWinRate{
			"agent-a": {WinRate: 0.4, Total: 10},
			"agent-b": {WinRate: 0.8, Total: 10},
		},
		revDepthByID: map[uuid.UUID]int{
			eligibleA: 1,
			eligibleB: 3,
		},
	}

	svc := newWithStore(store, discardLogger())
	require.NoError(t, svc.RunOnce(context.Background()))

	require.Len(t, store.updates, 1)
	u := store.updates[0]
	assert.Equal(t, eligibleID, u.id)
	assert.Equal(t, orgID, u.orgID)
	assert.Equal(t, "resolved", u.status)
	assert.Equal(t, "system:auto_resolve", u.resolvedBy)
	assert.Nil(t, u.groundTruth, "auto-resolution must NOT write a ground-truth label")
	require.NotNil(t, u.winningDecision)
	assert.Equal(t, eligibleB, *u.winningDecision)
	require.NotNil(t, u.note)
	assert.Contains(t, *u.note, "Auto-resolved (P2, review window 14d expired)")
	assert.Contains(t, *u.note, "recency strategy")
	assert.Contains(t, *u.note, "Decision B prevails")

	assert.Equal(t, "conflict_auto_resolved", u.audit.Operation)
	assert.Equal(t, "system:auto_resolve", u.audit.ActorAgentID)
	assert.Equal(t, eligibleID.String(), u.audit.ResourceID)
	assert.Equal(t, "P2", u.audit.Metadata["tier"])

	// Self-contradiction (same agent) deduplicates agentIDs passed to GetAgentWinRates.
	require.Len(t, store.winRateArgIDs, 2)
	assert.Equal(t, []string{"agent-a", "agent-b"}, store.winRateArgIDs[0])
	assert.Equal(t, []string{"agent-a"}, store.winRateArgIDs[1])
}

func TestService_ResolveConflict_StrategiesAndDegradation(t *testing.T) {
	orgID := uuid.New()
	now := time.Now()
	decA := uuid.New()
	decB := uuid.New()

	baseConflict := model.DecisionConflict{
		ID:           uuid.New(),
		DecisionAID:  decA,
		DecisionBID:  decB,
		AgentA:       "agent-a",
		AgentB:       "agent-b",
		ConfidenceA:  0.90,
		ConfidenceB:  0.50,
		DecidedAtA:   now.Add(-48 * time.Hour),
		DecidedAtB:   now.Add(-1 * time.Hour),
		Severity:     strPtr("low"),
		Significance: f64Ptr(0.20), // Tier P3
		Status:       "open",
	}

	t.Run("confidence strategy picks A and degrades gracefully on telemetry errors", func(t *testing.T) {
		store := &mockAutoResolveStore{
			winRatesErr: errors.New("win rates unavailable"),
			revDepthErr: errors.New("rev depth unavailable"),
		}
		svc := newWithStore(store, discardLogger())
		policy := model.ConflictResolutionPolicy{
			AutoResolveAfterDays:   7,
			AutoResolveWinner:      model.WinnerConfidence,
			AutoResolveMaxSeverity: "medium",
		}
		winner, note := svc.resolveConflict(context.Background(), baseConflict, policy, orgID)
		require.NotNil(t, winner)
		assert.Equal(t, decA, *winner)
		assert.Contains(t, note, "P3")
		assert.Contains(t, note, "Decision A prevails")
	})

	t.Run("consensus strategy uses recommendation", func(t *testing.T) {
		store := &mockAutoResolveStore{
			winRates: map[string]storage.AgentWinRate{
				"agent-a": {WinRate: 0.9, Total: 20},
				"agent-b": {WinRate: 0.2, Total: 20},
			},
			revDepthByID: map[uuid.UUID]int{decA: 4, decB: 0},
		}
		svc := newWithStore(store, discardLogger())
		policy := model.ConflictResolutionPolicy{
			AutoResolveAfterDays:   7,
			AutoResolveWinner:      model.WinnerConsensus,
			AutoResolveMaxSeverity: "medium",
		}
		winner, note := svc.resolveConflict(context.Background(), baseConflict, policy, orgID)
		require.NotNil(t, winner)
		assert.Equal(t, decA, *winner)
		assert.Contains(t, note, "consensus strategy")
	})

	t.Run("nil NeverAutoResolveSeverities handled cleanly", func(t *testing.T) {
		store := &mockAutoResolveStore{
			orgs: []storage.OrgAutoResolveConfig{
				{
					OrgID: orgID,
					Policy: model.ConflictResolutionPolicy{
						AutoResolveAfterDays:   7,
						AutoResolveWinner:      model.WinnerRecency,
						AutoResolveMaxSeverity: "medium",
					},
				},
			},
			conflictsByOrg: map[uuid.UUID][]model.DecisionConflict{orgID: {}},
		}
		svc := newWithStore(store, discardLogger())
		require.NoError(t, svc.RunOnce(context.Background()))
		assert.Empty(t, store.updates)
	})
}

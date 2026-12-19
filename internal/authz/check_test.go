package authz_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/authz"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

type checkStore struct {
	storage.Store
	decisions map[uuid.UUID]model.Decision
	fetched   []uuid.UUID
	lookupErr error
}

func (s *checkStore) GetDecisionsByIDs(_ context.Context, _ uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]model.Decision, error) {
	s.fetched = append(s.fetched, ids...)
	return s.decisions, s.lookupErr
}

func TestFilterCheckResponseByGrants(t *testing.T) {
	dAllowed := uuid.New()
	dDenied := uuid.New()
	dOldAllowed := uuid.New()
	dOldDenied := uuid.New()
	unknown := uuid.New()

	resp := model.CheckResponse{
		Decisions: []model.Decision{
			{ID: dAllowed, AgentID: "alice"},
			{ID: dDenied, AgentID: "bob"},
		},
		RecentActivity: []model.Decision{
			{ID: dOldAllowed, AgentID: "carol"},
			{ID: dOldDenied, AgentID: "bob"},
		},
		Conflicts: []model.DecisionConflict{
			{ID: uuid.New(), AgentA: "alice", AgentB: "alice"},
			{ID: uuid.New(), AgentA: "alice", AgentB: "bob"},
		},
		PriorResolutions: []model.ConflictResolution{
			{ID: uuid.New(), WinningAgent: "alice", LosingAgent: "carol"},
			{ID: uuid.New(), WinningAgent: "alice", LosingAgent: "bob"},
		},
		SupersedesSuggestions: []model.SupersedesSuggestion{
			{SupersedingID: dAllowed, SupersededID: dOldAllowed},
			{SupersedingID: dAllowed, SupersededID: dOldDenied},
			{SupersedingID: dDenied, SupersededID: dOldAllowed},
			{SupersedingID: dAllowed, SupersededID: unknown}, // unknown -> fail closed
		},
	}

	granted := map[string]bool{"alice": true, "carol": true}
	db := &checkStore{decisions: map[uuid.UUID]model.Decision{
		dOldAllowed: {AgentID: "carol"},
		dOldDenied:  {AgentID: "bob"},
	}}

	authz.FilterCheckResponse(context.Background(), db, uuid.New(), &resp, granted)
	assert.ElementsMatch(t, []uuid.UUID{dOldAllowed, dOldDenied, unknown}, db.fetched)
	assert.True(t, resp.HasPrecedent)
	require.Len(t, resp.Decisions, 1)
	assert.Equal(t, dAllowed, resp.Decisions[0].ID)

	require.Len(t, resp.RecentActivity, 1)
	assert.Equal(t, dOldAllowed, resp.RecentActivity[0].ID)

	require.Len(t, resp.Conflicts, 1)
	assert.Equal(t, "alice", resp.Conflicts[0].AgentA)

	require.Len(t, resp.PriorResolutions, 1)
	assert.Equal(t, "carol", resp.PriorResolutions[0].LosingAgent)

	require.Len(t, resp.SupersedesSuggestions, 1)
	assert.Equal(t, dOldAllowed, resp.SupersedesSuggestions[0].SupersededID)
}

func TestCheckOwnerLookupFailureSuppressesAdvice(t *testing.T) {
	id := uuid.New()
	r := model.CheckResponse{
		Decisions:             []model.Decision{{ID: id, AgentID: "alice"}},
		SupersedesSuggestions: []model.SupersedesSuggestion{{SupersedingID: id, SupersededID: uuid.New()}},
	}
	db := &checkStore{lookupErr: errors.New("unavailable")}
	authz.FilterCheckResponse(t.Context(), db, uuid.New(), &r, map[string]bool{"alice": true})
	assert.True(t, r.PrecedentSignalsUnavailable)
	assert.True(t, r.HasPrecedent)
	assert.Empty(t, r.SupersedesSuggestions)
}

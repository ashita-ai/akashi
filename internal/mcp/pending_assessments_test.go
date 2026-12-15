package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/ctxutil"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/service/pendingassess"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

type pendingReviewStore struct {
	storage.Store
	batches                      [][]uuid.UUID
	grantErr, reviewErr, listErr error
}

func (s *pendingReviewStore) GetConflictSignalsBatchScoped(ctx context.Context, ids []uuid.UUID, org uuid.UUID, grants map[string]bool) (map[uuid.UUID]storage.ConflictSignals, error) {
	s.batches = append(s.batches, ids)
	if s.reviewErr != nil {
		return map[uuid.UUID]storage.ConflictSignals{ids[0]: {Open: 99}}, s.reviewErr
	}
	return s.Store.GetConflictSignalsBatchScoped(ctx, ids, org, grants)
}

func (s *pendingReviewStore) HasAccess(ctx context.Context, org, agent uuid.UUID, kind, id, permission string) (bool, error) {
	if s.grantErr != nil {
		return false, s.grantErr
	}
	return s.Store.HasAccess(ctx, org, agent, kind, id, permission)
}

func (s *pendingReviewStore) ListPendingAssessments(ctx context.Context, org uuid.UUID, opts storage.ListPendingAssessmentsOpts) ([]model.PendingAssessment, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.Store.ListPendingAssessments(ctx, org, opts)
}

func TestPendingAssessmentMCP(t *testing.T) {
	ctx := unitClaimsCtx("owner", model.RoleAgent)
	log := slog.New(slog.DiscardHandler)
	db, err := sqlite.New(ctx, ":memory:", log)
	require.NoError(t, err)
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	org := uuid.Nil
	_, err = db.RawDB().ExecContext(ctx, `INSERT INTO access_grants
		(id, org_id, grantor_id, grantee_id, resource_type, resource_id, permission)
		VALUES(?,?,?,?,'agent_traces','peer','read')`, uuid.NewString(), org.String(), uuid.NewString(), ctxutil.ClaimsFromContext(ctx).Subject)
	require.NoError(t, err)
	trace := func(agent string, age time.Duration) uuid.UUID {
		t.Helper()
		_, d, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: org, AgentID: agent, Decision: model.Decision{DecisionType: "policy", Outcome: "A rule by " + agent, Confidence: 0.8, ValidFrom: time.Now().UTC().Add(-age)},
		})
		require.NoError(t, err)
		return d.ID
	}
	peer, hidden := trace("peer", 48*time.Hour), trace("hidden", 50*time.Hour)
	var ids []uuid.UUID
	pair := func(owner, other uuid.UUID, agent, status string, winner *uuid.UUID) {
		t.Helper()
		_, err := db.RawDB().ExecContext(ctx, `INSERT INTO scored_conflicts
			(id,org_id,agent_a,agent_b,decision_a_id,decision_b_id,status,winning_decision_id)
			VALUES(?,?,'owner',?,?,?,?,?)`,
			uuid.NewString(), org.String(), agent, owner.String(), other.String(), status, winner)
		require.NoError(t, err)
	}
	for i := range 5 {
		ids = append(ids, trace("owner", time.Duration(100-i)*time.Hour))
	}
	pair(ids[0], peer, "peer", "resolved", &peer)
	pair(ids[1], peer, "peer", "open", nil)
	pair(ids[2], peer, "peer", "resolved", nil)
	pair(ids[3], peer, "peer", "resolved", &ids[3])
	pair(ids[4], hidden, "hidden", "resolved", &hidden)

	store := &pendingReviewStore{Store: db}
	srv := New(store, nil, nil, log, "test", 0.85, nil)
	tool := srv.MCPServer().GetTool("akashi_pending_assessments")
	require.NotNil(t, tool)
	type response struct {
		Decisions []struct {
			model.PendingAssessment
			Note string `json:"context_note"`
			Open int    `json:"conflict_count"`
		} `json:"decisions"`
		Count       int    `json:"count"`
		Hint        string `json:"hint"`
		Unavailable bool   `json:"conflicts_unavailable"`
	}
	call := func(ctx context.Context, agent string, wantErr bool) response {
		t.Helper()
		result, err := tool.Handler(ctx, mcplib.CallToolRequest{Params: mcplib.CallToolParams{
			Name: "akashi_pending_assessments", Arguments: map[string]any{"agent_id": agent, "project": "*"},
		}})
		require.NoError(t, err)
		raw := firstTextContent(result)
		require.Equal(t, wantErr, result.IsError, raw)
		assert.NotContains(t, raw, "private lookup detail")
		if wantErr {
			return response{}
		}
		var got response
		require.NoError(t, json.Unmarshal([]byte(raw), &got))
		require.NotNil(t, got.Decisions)
		assert.Equal(t, len(got.Decisions), got.Count)
		assert.NotContains(t, raw, "\n")
		assert.NotContains(t, raw, "winning_decision_id")
		assert.NotContains(t, raw, "Never superseded")
		if agent == "" || agent == "owner" {
			assert.NotContains(t, raw, peer.String())
			assert.NotContains(t, raw, hidden.String())
		}
		return got
	}
	call(t.Context(), "", true)
	disabled := call(ctx, "", false)
	assert.Empty(t, disabled.Decisions)
	assert.Contains(t, disabled.Hint, "not configured")
	srv.SetPendingAssessor(pendingassess.New(store, map[string]time.Duration{"policy": 24 * time.Hour}, 10))
	assert.Empty(t, call(ctx, "hidden", false).Decisions)
	assert.Empty(t, store.batches)
	for _, agent := range []string{"", "owner"} {
		store.batches = nil
		got := call(ctx, agent, false)
		require.Len(t, got.Decisions, len(ids))
		for i, id := range ids {
			assert.Equal(t, id, got.Decisions[i].DecisionID)
		}
		assert.Equal(t, [][]uuid.UUID{ids}, store.batches)
		assert.False(t, got.Unavailable)
		assert.Contains(t, got.Hint, "observed")
		assert.Contains(t, got.Hint, "Leave unknown")
		assert.Contains(t, got.Hint, "review alone")
		assert.Contains(t, got.Decisions[0].Note, "Overridden")
		assert.Equal(t, 1, got.Decisions[1].Open)
		assert.Contains(t, got.Decisions[1].Note, "Open conflict")
		assert.Contains(t, got.Decisions[2].Note, "without a winner")
		assert.Empty(t, got.Decisions[3].Note, "a win does not confirm the outcome")
		assert.Empty(t, got.Decisions[4].Note, "hidden ruling")
	}
	// A requested peer can have several visible reviews in opposite directions.
	reviewer := call(ctx, "peer", false)
	require.Len(t, reviewer.Decisions, 1)
	assert.Equal(t, peer, reviewer.Decisions[0].DecisionID)
	assert.Contains(t, reviewer.Decisions[0].Note, "Overridden")
	assert.Contains(t, reviewer.Decisions[0].Note, "without a winner")
	assert.Equal(t, 1, reviewer.Decisions[0].Open)
	assert.Equal(t, 6, call(ctx, "*", false).Count)
	admin := call(unitClaimsCtx("owner", model.RoleAdmin), "", false)
	require.Len(t, admin.Decisions, 5)
	assert.Contains(t, admin.Decisions[4].Note, "Overridden")
	store.reviewErr = errors.New("private lookup detail")
	warn := func() {
		t.Helper()
		got := call(ctx, "", false)
		require.Len(t, got.Decisions, 5)
		assert.True(t, got.Unavailable)
		assert.Contains(t, got.Hint, "Conflict history unavailable")
		assert.Zero(t, got.Decisions[0].Open)
		assert.Empty(t, got.Decisions[0].Note)
	}
	warn()
	store.batches = nil
	store.grantErr = store.reviewErr
	warn()
	call(ctx, "*", true)
	store.listErr = store.reviewErr
	call(ctx, "", true)
	assert.Empty(t, store.batches)
}

//go:build !lite && integration

package storage_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func seedAgentForDeletion(t *testing.T, orgID uuid.UUID, agentID string) (model.Decision, model.Decision) {
	t.Helper()
	ctx := t.Context()
	_, err := testDB.CreateAgent(ctx, model.Agent{
		OrgID: orgID, AgentID: agentID, Name: agentID, Role: model.RoleAgent,
	})
	require.NoError(t, err)
	trace := func(outcome string) model.Decision {
		_, d, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{
			AgentID: agentID, OrgID: orgID,
			Decision: model.Decision{DecisionType: "policy", Outcome: outcome, Confidence: 0.9},
		})
		require.NoError(t, err)
		return d
	}
	return trace("first"), trace("second")
}

func TestDeleteAgentData_ReplacesLeasedSearchWork(t *testing.T) {
	ctx := t.Context()
	agent := "search-delete-" + uuid.NewString()[:8]
	leased, fresh := seedAgentForDeletion(t, uuid.Nil, agent)

	// Workers have already claimed an upsert and an obsolete delete. A late
	// acknowledgement of either work ID must not discard the final delete.
	var oldIDs []int64
	err := testDB.Pool().QueryRow(ctx, `
		WITH leased AS (
			INSERT INTO search_outbox (decision_id, org_id, operation, locked_until)
			VALUES ($1,$2,'upsert',now()+interval '45 seconds'), ($1,$2,'delete',now()+interval '10 seconds')
			ON CONFLICT (decision_id, operation) DO UPDATE SET locked_until = EXCLUDED.locked_until
			RETURNING id
		) SELECT array_agg(id) FROM leased`, leased.ID, leased.OrgID).Scan(&oldIDs)
	require.NoError(t, err)

	result, err := testDB.DeleteAgentData(ctx, leased.OrgID, agent, nil)
	require.NoError(t, err)
	require.EqualValues(t, 2, result.Decisions)
	_, err = testDB.Pool().Exec(ctx, `DELETE FROM search_outbox WHERE id=ANY($1) AND org_id=$2`, oldIDs, leased.OrgID)
	require.NoError(t, err)

	var pending, deferred, immediate int
	err = testDB.Pool().QueryRow(ctx, `
		SELECT count(*),
			count(*) FILTER (WHERE decision_id=$2 AND operation='delete' AND locked_until > now()),
			count(*) FILTER (WHERE decision_id=$3 AND operation='delete' AND locked_until IS NULL)
		FROM search_outbox WHERE org_id=$1 AND decision_id IN ($2,$3)`,
		leased.OrgID, leased.ID, fresh.ID).Scan(&pending, &deferred, &immediate)
	require.NoError(t, err)
	require.Equal(t, 2, pending, "each deleted decision needs exactly one final search delete")
	require.Equal(t, 1, deferred, "late upsert could otherwise restore a deleted search result")
	require.Equal(t, 1, immediate)
}

func TestDeleteAgentData_PreservesErasureEvidence(t *testing.T) {
	ctx := t.Context()
	agentID := "erased-agent-" + uuid.NewString()[:8]
	org := uuid.New()
	_, err := testDB.Pool().Exec(ctx, `INSERT INTO organizations(id,name,slug) VALUES ($1,$2,$2)`, org, agentID)
	require.NoError(t, err)
	erased, live := seedAgentForDeletion(t, org, agentID)
	proof, err := testDB.EraseDecision(ctx, org, erased.ID, "privacy request", "admin", nil)
	require.NoError(t, err)
	_, err = testDB.Pool().Exec(ctx, `
		INSERT INTO search_outbox (org_id,decision_id,operation,locked_until)
		VALUES ($1,$2,'upsert',now()+interval '60 seconds')
		ON CONFLICT (decision_id, operation) DO UPDATE SET locked_until = EXCLUDED.locked_until`, org, live.ID)
	require.NoError(t, err)
	work := func() string {
		var pending string
		require.NoError(t, testDB.Pool().QueryRow(ctx, `
			SELECT jsonb_agg(o ORDER BY o.id)::text FROM search_outbox o WHERE org_id=$1`, org).Scan(&pending))
		return pending
	}
	before := work()
	result, err := testDB.DeleteAgentData(ctx, org, agentID, nil)
	require.ErrorIs(t, err, storage.ErrAgentHasErasedDecisions)
	require.Zero(t, result)

	// An identical agent ID in another organization may still be deleted.
	seedAgentForDeletion(t, uuid.Nil, agentID)
	result, err = testDB.DeleteAgentData(ctx, uuid.Nil, agentID, nil)
	require.NoError(t, err)
	require.EqualValues(t, 2, result.Decisions)
	require.Equal(t, before, work(), "preserve both the pending erasure delete and the live upsert")

	got, err := testDB.GetDecisionErasure(ctx, org, erased.ID)
	require.NoError(t, err)
	require.Equal(t, proof.Erasure, got)
	current, err := testDB.GetDecision(ctx, org, live.ID, storage.GetDecisionOpts{})
	require.NoError(t, err)
	require.Equal(t, live.Outcome, current.Outcome)
	var archived bool
	err = testDB.Pool().QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM deletion_audit_log WHERE org_id=$1 AND agent_id=$2)`, org, agentID).Scan(&archived)
	require.NoError(t, err)
	require.False(t, archived)
}

// Hold the search row so the real erasure transaction pauses after it locks
// the decision but before its proof is visible. A deletion that checks only
// its initial snapshot would miss the proof and hit a foreign key error.
func TestDeleteAgentData_WaitsForConcurrentErasure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	agent := "erase-race-" + uuid.NewString()[:8]
	decision, _ := seedAgentForDeletion(t, uuid.Nil, agent)
	tx, err := testDB.Pool().Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	var blocker int
	err = tx.QueryRow(ctx, `SELECT pg_backend_pid() FROM search_outbox
		WHERE org_id=$1 AND decision_id=$2 AND operation='upsert' FOR UPDATE`,
		decision.OrgID, decision.ID).Scan(&blocker)
	require.NoError(t, err)

	// Wait on an observed lock dependency, never on a guessed scheduling delay.
	waitForWaiter := func(blockingPID int) int {
		t.Helper()
		var waiter int
		require.Eventually(t, func() bool {
			return testDB.Pool().QueryRow(ctx, `SELECT pid FROM pg_stat_activity
				WHERE $1=ANY(pg_blocking_pids(pid))`, blockingPID).Scan(&waiter) == nil
		}, 5*time.Second, 10*time.Millisecond)
		return waiter
	}
	erased := make(chan error, 1)
	go func() {
		_, err := testDB.EraseDecision(ctx, decision.OrgID, decision.ID, "privacy", "admin", nil)
		erased <- err
	}()
	erasingPID := waitForWaiter(blocker)
	deleted := make(chan error, 1)
	go func() {
		_, err := testDB.DeleteAgentData(ctx, decision.OrgID, agent, nil)
		deleted <- err
	}()
	waitForWaiter(erasingPID)
	require.NoError(t, tx.Commit(ctx))
	require.NoError(t, <-erased)
	require.ErrorIs(t, <-deleted, storage.ErrAgentHasErasedDecisions)
}

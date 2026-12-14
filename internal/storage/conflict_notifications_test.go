//go:build !lite && integration

package storage_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
)

func TestListConflictNotifications(t *testing.T) {
	ctx := t.Context()
	org := uuid.New()
	_, err := testDB.Pool().Exec(ctx, `INSERT INTO organizations (id,name,slug) VALUES ($1,$2,$2)`, org, org.String())
	require.NoError(t, err)
	decision := func(agent string) model.Decision {
		run, err := testDB.CreateRun(ctx, model.CreateRunRequest{AgentID: agent, OrgID: org})
		require.NoError(t, err)
		d, err := testDB.CreateDecision(ctx, model.Decision{RunID: run.ID, OrgID: org, AgentID: agent, DecisionType: "architecture", Outcome: "use " + agent, Confidence: 0.95})
		require.NoError(t, err)
		return d
	}
	a, b, c := decision("notify-a"), decision("notify-b"), decision("notify-c")
	insert := func(other model.Decision) uuid.UUID {
		id, err := testDB.InsertScoredConflict(ctx, model.DecisionConflict{
			OrgID: org, ConflictKind: model.ConflictKindCrossAgent, ScoringMethod: "binding_v1",
			DecisionAID: a.ID, DecisionBID: other.ID, AgentA: a.AgentID, AgentB: other.AgentID,
			DecisionTypeA: a.DecisionType, DecisionTypeB: other.DecisionType, OutcomeA: a.Outcome, OutcomeB: other.Outcome,
		})
		require.NoError(t, err)
		return id
	}
	first := insert(b)
	require.Equal(t, first, insert(b), "a rescore must not announce the pair twice")
	_, err = testDB.Pool().Exec(ctx, `UPDATE scored_conflicts SET status='resolved' WHERE org_id=$1 AND id=$2`, org, first)
	require.NoError(t, err)
	// The older transaction publishes last. All three events share the same
	// conflict detection time; neither timestamp nor transaction start order
	// is a safe watermark.
	older, err := testDB.Pool().Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = older.Rollback(ctx) }()
	_, err = older.Exec(ctx, "SELECT now()")
	require.NoError(t, err)
	second := insert(c)
	_, err = testDB.Pool().Exec(ctx, `UPDATE scored_conflicts SET detected_at =
		(SELECT detected_at FROM scored_conflicts WHERE org_id=$1 AND id=$2)
		WHERE org_id=$1 AND id=$3`, org, first, second)
	require.NoError(t, err)
	before, err := testDB.ConflictNotificationHead(ctx, org)
	require.NoError(t, err)
	require.EqualValues(t, 2, before.Position)
	_, err = older.Exec(ctx, `UPDATE scored_conflicts SET status='open' WHERE org_id=$1 AND id=$2`, org, first)
	require.NoError(t, err)
	require.NoError(t, older.Commit(ctx))

	// Resume from the opaque client cursor without any process-local state.
	pos, ok, err := testDB.ConflictNotificationPosition(ctx, org, before.EventID)
	require.NoError(t, err)
	require.True(t, ok)
	page, err := testDB.ListConflictNotifications(ctx, org, pos, 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	var event map[string]string
	require.NoError(t, json.Unmarshal([]byte(page[0].Payload), &event))
	assert.Equal(t, "conflict_reopened", event["event"])
	assert.Equal(t, "binding", event["source"])
	assert.Equal(t, first.String(), event["conflict_id"])
	assert.Equal(t, page[0].EventID.String(), event["event_id"])
	_, ok, err = testDB.ConflictNotificationPosition(ctx, uuid.Nil, before.EventID)
	require.NoError(t, err)
	assert.False(t, ok)
	all, err := testDB.ListConflictNotifications(ctx, org, 0, 10)
	require.NoError(t, err)
	require.Len(t, all, 3)
	assert.NotEqual(t, all[0].EventID, page[0].EventID)

	// Simulate an interrupted hook worker. Its lease prevents a concurrent
	// claim, then the same event ID is retried and acknowledged exactly once.
	id, claimed, err := testDB.ClaimConflictHook(ctx, org)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.Equal(t, second, claimed.ID)
	otherID, other, err := testDB.ClaimConflictHook(ctx, org)
	require.NoError(t, err)
	require.NotNil(t, other)
	require.Equal(t, first, other.ID)
	require.Equal(t, page[0].EventID, otherID)
	require.NoError(t, testDB.CompleteConflictHook(ctx, org, otherID))
	_, none, err := testDB.ClaimConflictHook(ctx, org)
	require.NoError(t, err)
	assert.Nil(t, none)
	_, err = testDB.Pool().Exec(ctx, `UPDATE conflict_notifications SET hook_retry_at=now() WHERE org_id=$1 AND event_id=$2`, org, id)
	require.NoError(t, err)
	retryID, _, err := testDB.ClaimConflictHook(ctx, org)
	require.NoError(t, err)
	assert.Equal(t, id, retryID)
	require.NoError(t, testDB.CompleteConflictHook(ctx, org, retryID))
	_, none, err = testDB.ClaimConflictHook(ctx, org)
	require.NoError(t, err)
	assert.Nil(t, none)

	// Pending callbacks for retired decisions are no longer actionable.
	retired := decision("notify-retired")
	insert(retired)
	_, err = testDB.Pool().Exec(ctx, `UPDATE decisions SET valid_to = now() WHERE id=$1 AND org_id=$2`, retired.ID, org)
	require.NoError(t, err)
	_, none, err = testDB.ClaimConflictHook(ctx, org)
	require.NoError(t, err)
	require.Nil(t, none)

	// Retention invalidates only expired checkpoints in the selected tenant.
	_, err = testDB.Pool().Exec(ctx, `UPDATE conflict_notifications SET created_at=now()-interval '31 days'
		WHERE org_id=$1 AND event_id=$2`, org, id)
	require.NoError(t, err)
	require.NoError(t, testDB.PruneConflictNotifications(ctx, uuid.New()))
	_, ok, err = testDB.ConflictNotificationPosition(ctx, org, id)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, testDB.PruneConflictNotifications(ctx, org))
	_, ok, err = testDB.ConflictNotificationPosition(ctx, org, id)
	require.NoError(t, err)
	require.False(t, ok)
	_, ok, err = testDB.ConflictNotificationPosition(ctx, org, otherID)
	require.NoError(t, err)
	require.True(t, ok)
}

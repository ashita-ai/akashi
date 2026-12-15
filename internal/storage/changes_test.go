//go:build !lite && integration

package storage_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestDailyChanges(t *testing.T) {
	ctx := t.Context()
	org := isolatedTestOrg(t)
	from := time.Now().UTC().Add(-time.Hour)
	to := from.Add(24 * time.Hour)
	trace := func(agent, project, outcome string) model.Decision {
		_, d, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: org, AgentID: agent, AgentContext: map[string]any{"project": project}, Decision: model.Decision{DecisionType: "policy", ValidFrom: from.AddDate(0, 0, -8), Outcome: outcome, Confidence: .9},
		})
		require.NoError(t, err)
		return d
	}
	get := func(project string, allowed []string) []storage.Change {
		got, err := testDB.ListChanges(ctx, org, from, to, project, allowed)
		require.NoError(t, err)
		assert.False(t, got.Truncated)
		return got.Changes
	}
	old := trace("owner", "billing", "Run every hour")
	next := trace("author", "billing", "Run on demand")
	id, err := testDB.InsertScoredConflict(ctx, model.DecisionConflict{OrgID: org, DecisionAID: old.ID, DecisionBID: next.ID, AgentA: old.AgentID, AgentB: next.AgentID,
		DecisionTypeA: "policy", DecisionTypeB: "policy", ConflictKind: model.ConflictKindCrossAgent, OutcomeA: old.Outcome, OutcomeB: next.Outcome})
	require.NoError(t, err)
	_, err = testDB.InsertSupersedesSuggestion(ctx, storage.SupersedesSuggestionInsert{
		OrgID: org, SupersedingID: next.ID, SupersededID: old.ID, SuggestedBy: "detector:llm_supersession_backdated"})
	require.NoError(t, err)

	both := []string{"owner", "author"}
	got := get("billing", both)
	require.Len(t, got, 4)
	assert.ElementsMatch(t, []string{"suggested", "conflict"}, []string{got[0].Kind, got[1].Kind})
	for _, item := range got[:2] {
		require.NotNil(t, item.Peer)
		assert.True(t, item.Decision.Active && item.Peer.Active)
		if item.Kind == "suggested" {
			assert.Equal(t, next.ID, item.Decision.ID)
			assert.Equal(t, old.ID, item.Peer.ID)
		} else {
			assert.Equal(t, &id, item.ConflictID)
		}
	}
	assert.Equal(t, "recorded", got[2].Kind)
	assert.Nil(t, got[2].Peer)
	assert.Empty(t, get("other", nil))
	assert.Empty(t, get("", []string{}))
	for _, d := range []model.Decision{old, next} {
		visible := get("", []string{d.AgentID})
		require.Len(t, visible, 1)
		assert.Equal(t, d.RunID, visible[0].Decision.RunID)
		assert.Nil(t, visible[0].Peer)
	}
	// The successor arrived today despite its earlier effective date.
	var stamp time.Time
	require.NoError(t, testDB.Pool().QueryRow(ctx, `SELECT transaction_time FROM decisions WHERE org_id=$1 AND id=$2`, org, next.ID).Scan(&stamp))
	before, err := testDB.ListChanges(ctx, org, from, stamp, "", []string{"author"})
	require.NoError(t, err)
	assert.Empty(t, before.Changes)
	after, err := testDB.ListChanges(ctx, org, stamp, to, "", []string{"author"})
	require.NoError(t, err)
	require.Len(t, after.Changes, 1)
	assert.Equal(t, next.ID, after.Changes[0].Decision.ID)

	// A suggestion from yesterday can be accepted today.
	_, err = testDB.Pool().Exec(ctx, `UPDATE decision_supersedes SET recorded_at=$2 WHERE org_id=$1`, org, from.AddDate(0, 0, -1))
	require.NoError(t, err)
	require.NoError(t, testDB.ConfirmSupersedesSuggestion(ctx, org, next.ID, old.ID))
	got = get("", nil)
	require.Len(t, got, 4)
	assert.ElementsMatch(t, []string{"supersedes", "resolved"}, []string{got[0].Kind, got[1].Kind})
	for _, item := range got[:2] {
		if item.Kind == "supersedes" {
			assert.Equal(t, next.ID, item.Decision.ID)
			require.NotNil(t, item.Peer)
			assert.Equal(t, old.ID, item.Peer.ID)
			assert.False(t, item.Peer.Active)
		} else {
			assert.Nil(t, item.WinningDecisionID)
		}
	}
	other := trace("author", "shipping", "Elsewhere")
	_, err = testDB.InsertSupersedesSuggestion(ctx, storage.SupersedesSuggestionInsert{
		OrgID: org, SupersedingID: other.ID, SupersededID: next.ID, SuggestedBy: "detector:llm_supersession"})
	require.NoError(t, err)
	assert.Len(t, get("billing", nil), 4)
	assert.Len(t, get("shipping", nil), 1)
	assert.Len(t, get("", nil), 6)
	_, err = testDB.EraseDecision(ctx, org, old.ID, "test", "admin", nil)
	require.NoError(t, err)
	remaining := get("billing", nil)
	require.Len(t, remaining, 1)
	assert.Equal(t, next.ID, remaining[0].Decision.ID)
	assert.Nil(t, remaining[0].Peer)
}

func TestDailyChangesLimitAfterVisibility(t *testing.T) {
	org, ctx := isolatedTestOrg(t), t.Context()
	from := time.Now().Add(-time.Minute)
	for i := 0; i < 101; i++ {
		agent := "peer"
		if i == 0 {
			agent = "visible"
		}
		_, _, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{OrgID: org, AgentID: agent, Decision: model.Decision{DecisionType: "test", Outcome: uuid.NewString(), Confidence: .7}})
		require.NoError(t, err)
	}
	for _, tc := range []struct {
		allowed   []string
		n         int
		truncated bool
	}{
		{nil, 100, true}, {[]string{"peer"}, 100, false}, {[]string{"visible"}, 1, false},
	} {
		got, err := testDB.ListChanges(ctx, org, from, from.Add(time.Hour), "", tc.allowed)
		require.NoError(t, err)
		assert.Len(t, got.Changes, tc.n)
		assert.Equal(t, tc.truncated, got.Truncated)
	}
}

func TestSuggestionVisibilityPrecedesLimit(t *testing.T) {
	ctx, org := t.Context(), isolatedTestOrg(t)
	trace := func(actor string) uuid.UUID {
		_, d, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{
			AgentID: actor, OrgID: org, Decision: model.Decision{DecisionType: "policy", Outcome: uuid.NewString(), Confidence: .8},
		})
		require.NoError(t, err)
		return d.ID
	}
	a, b, hidden := trace("one"), trace("two"), trace("private")
	for _, pair := range [][2]uuid.UUID{{a, b}, {a, hidden}, {hidden, b}} {
		_, err := testDB.InsertSupersedesSuggestion(ctx, storage.SupersedesSuggestionInsert{
			OrgID: org, SupersedingID: pair[0], SupersededID: pair[1], SuggestedBy: "detector:same_agent_same_ticket",
		})
		require.NoError(t, err)
	}
	// Even if the requested pair is invisible, neither its presence nor its
	// position in the queue should affect the page the caller can read.
	visible, err := testDB.ListPendingSupersedesSuggestionsScoped(ctx, org, 1, []string{"one", "two"}, a, hidden)
	require.NoError(t, err)
	require.Len(t, visible, 1)
	assert.Equal(t, a, visible[0].SupersedingID)
	assert.Equal(t, b, visible[0].SupersededID)
	denied, err := testDB.ListPendingSupersedesSuggestionsScoped(ctx, org, 1, []string{}, a, b)
	require.NoError(t, err)
	assert.Empty(t, denied)
}

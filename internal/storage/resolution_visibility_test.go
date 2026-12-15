//go:build !lite && integration

package storage_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/compact"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestGroupResolutionVisibility(t *testing.T) {
	ctx, org := t.Context(), isolatedTestOrg(t)
	trace := func(agent string) uuid.UUID {
		t.Helper()
		_, d, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: org, AgentID: agent,
			Decision: model.Decision{DecisionType: "policy", Outcome: "Rule by " + agent, Confidence: 0.9},
		})
		require.NoError(t, err)
		return d.ID
	}
	a, b, r := trace("author-a"), trace("author-b"), trace("reviewer")
	var group uuid.UUID
	err := testDB.Pool().QueryRow(ctx, `INSERT INTO conflict_groups
		(org_id, agent_a, agent_b, conflict_kind, decision_type)
		VALUES ($1, 'author-a', 'author-b', 'cross_agent', 'policy') RETURNING id`, org).Scan(&group)
	require.NoError(t, err)
	_, err = testDB.InsertScoredConflict(ctx, model.DecisionConflict{
		OrgID: org, ConflictKind: model.ConflictKindCrossAgent, GroupID: &group, ScoringMethod: "text",
		AgentA: "author-a", DecisionAID: a, DecisionTypeA: "policy", OutcomeA: "First rule",
		AgentB: "author-b", DecisionBID: b, DecisionTypeB: "policy", OutcomeB: "Second rule",
	})
	require.NoError(t, err)
	// Older automatic closures duplicated the replacement ID in free text.
	_, err = testDB.Pool().Exec(ctx, `UPDATE scored_conflicts SET status='resolved', resolution_decision_id=$3,
        resolved_by='system:revision', resolution_note='Auto-resolved: decision ' || decision_a_id::text || ' superseded by revision ' || $3::uuid::text
        WHERE org_id=$1 AND group_id=$2`, org, group, r)
	require.NoError(t, err)
	check := func(grants map[string]bool, want *uuid.UUID) {
		t.Helper()
		page, err := testDB.ListConflictGroups(ctx, org, storage.ConflictGroupFilters{Granted: grants}, 1, 0)
		require.NoError(t, err)
		require.Len(t, page, 1)
		require.NotNil(t, page[0].Representative)
		require.Nil(t, page[0].Representative.WinningDecisionID)
		require.Equal(t, want, page[0].Representative.ResolutionDecisionID)
		for _, view := range []any{page[0], compact.ConflictGroup(page[0])} {
			data, err := json.Marshal(view)
			require.NoError(t, err)
			if want == nil {
				require.NotContains(t, string(data), r.String())
			} else {
				require.Contains(t, string(data), r.String())
			}
			require.Contains(t, string(data), "superseded")
		}
	}
	check(nil, &r)
	grants := map[string]bool{"author-a": true, "author-b": true}
	check(grants, nil)
	grants["reviewer"] = true
	check(grants, &r)
	_, err = testDB.Pool().Exec(ctx, `INSERT INTO decision_erasures(decision_id,org_id,erased_by,original_hash,erased_hash)
		VALUES($1,$2,'admin','old','erased')`, r, org)
	require.NoError(t, err)
	check(nil, nil)
	check(grants, nil)
}

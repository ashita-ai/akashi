//go:build !lite && integration

package storage_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestAutoResolveConflictWithAudit(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"eligible", "reviewed", "escalated", "wrong org"} {
		t.Run(mode, func(t *testing.T) {
			org := uuid.Nil
			a := bindingDecision(t, ctx, uuid.NewString(), "A", nil, nil)
			b := bindingDecision(t, ctx, uuid.NewString(), "B", nil, nil)
			sev := "medium"
			id, err := testDB.InsertScoredConflict(ctx, model.DecisionConflict{
				OrgID: org, ConflictKind: model.ConflictKindCrossAgent,
				DecisionAID: a.ID, DecisionBID: b.ID, AgentA: a.AgentID, AgentB: b.AgentID,
				DecisionTypeA: a.DecisionType, DecisionTypeB: b.DecisionType,
				OutcomeA: a.Outcome, OutcomeB: b.Outcome, ScoringMethod: "llm_v2", Severity: &sev,
			})
			require.NoError(t, err)
			before, err := testDB.GetConflict(ctx, id, org)
			require.NoError(t, err)
			require.NotNil(t, before)
			audit := storage.MutationAuditEntry{OrgID: org, ActorAgentID: "system:auto_resolve",
				ActorRole: "system", Operation: "conflict_auto_resolved", ResourceType: "conflict", ResourceID: id.String()}
			targetOrg := org
			switch mode {
			case "reviewed":
				label := "related_not_contradicting"
				_, err = testDB.UpdateConflictStatusWithAudit(ctx, id, org, "false_positive", "reviewer", nil, nil, &label,
					storage.MutationAuditEntry{OrgID: org, ActorAgentID: "reviewer", ActorRole: "admin",
						Operation: "conflict_status_changed", ResourceType: "conflict", ResourceID: id.String()})
				require.NoError(t, err)
			case "escalated":
				_, err = testDB.Pool().Exec(ctx, `UPDATE scored_conflicts SET severity = 'critical' WHERE id = $1 AND org_id = $2`, id, org)
				require.NoError(t, err)
			case "wrong org":
				targetOrg = uuid.New()
			}
			changed, err := testDB.AutoResolveConflictWithAudit(ctx, targetOrg, *before, "expired", &a.ID, audit)
			require.NoError(t, err)
			assert.Equal(t, mode == "eligible", changed)
			after, err := testDB.GetConflict(ctx, id, org)
			require.NoError(t, err)
			require.NotNil(t, after)
			label, err := testDB.GetConflictLabel(ctx, id, org)
			switch mode {
			case "eligible":
				require.ErrorIs(t, err, storage.ErrNotFound)
				assert.Equal(t, "resolved", after.Status)
				assert.Equal(t, "system:auto_resolve", *after.ResolvedBy)
				assert.Equal(t, &a.ID, after.WinningDecisionID)
				rates, err := testDB.GetAgentWinRates(ctx, org, []string{a.AgentID, b.AgentID}, a.DecisionType)
				require.NoError(t, err)
				assert.Empty(t, rates)
			case "reviewed":
				require.NoError(t, err)
				assert.Equal(t, "related_not_contradicting", label.Label)
				assert.Equal(t, "false_positive", after.Status)
				assert.Equal(t, "reviewer", *after.ResolvedBy)
				assert.Nil(t, after.WinningDecisionID)
			default:
				require.ErrorIs(t, err, storage.ErrNotFound)
				assert.Equal(t, "open", after.Status)
			}
		})
	}
}

func TestScoringAfterRetirement(t *testing.T) {
	ctx := context.Background()
	org := uuid.Nil
	a := bindingDecision(t, ctx, uuid.NewString(), "A", nil, nil)
	b := bindingDecision(t, ctx, uuid.NewString(), "B", nil, nil)
	// A validator could have been in flight while A was retired.
	_, err := testDB.Pool().Exec(ctx, "UPDATE decisions SET valid_to = now() WHERE id = $1 AND org_id = $2", a.ID, org)
	require.NoError(t, err)
	_, inserted, err := testDB.UpsertScoredConflict(ctx, model.DecisionConflict{
		OrgID: org, ConflictKind: model.ConflictKindCrossAgent,
		DecisionAID: a.ID, DecisionBID: b.ID, AgentA: a.AgentID, AgentB: b.AgentID,
		DecisionTypeA: a.DecisionType, DecisionTypeB: b.DecisionType,
		OutcomeA: a.Outcome, OutcomeB: b.Outcome, ScoringMethod: "llm_v2",
	})
	require.NoError(t, err)
	assert.False(t, inserted)
	var groups int
	require.NoError(t, testDB.Pool().QueryRow(ctx,
		"SELECT count(*) FROM conflict_groups WHERE org_id = $1 AND $2 IN (agent_a,agent_b)",
		org, a.AgentID).Scan(&groups))
	assert.Zero(t, groups)
}

func TestSelfConflictRequiresIndividualWinner(t *testing.T) {
	ctx := context.Background()
	agent := uuid.NewString()
	a := bindingDecision(t, ctx, agent, "A", nil, nil)
	b := bindingDecision(t, ctx, agent, "B", nil, nil)
	id, err := testDB.InsertScoredConflict(ctx, model.DecisionConflict{
		OrgID: uuid.Nil, ConflictKind: model.ConflictKindSelfContradiction,
		DecisionAID: a.ID, DecisionBID: b.ID, AgentA: agent, AgentB: agent,
		DecisionTypeA: a.DecisionType, DecisionTypeB: b.DecisionType,
		OutcomeA: a.Outcome, OutcomeB: b.Outcome, ScoringMethod: "llm_v2",
	})
	require.NoError(t, err)
	c, err := testDB.GetConflict(ctx, id, uuid.Nil)
	require.NoError(t, err)
	require.NotNil(t, c)
	require.NotNil(t, c.GroupID)
	n, err := testDB.ResolveConflictGroup(ctx, *c.GroupID, uuid.Nil, "resolved", "admin", nil, &agent, nil, storage.MutationAuditEntry{})
	require.ErrorIs(t, err, storage.ErrAmbiguousWinningAgent)
	assert.Zero(t, n)
}

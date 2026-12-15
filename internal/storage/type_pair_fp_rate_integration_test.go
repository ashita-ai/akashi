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

// Force both type orderings even though storage sorts each pair by UUID.
func insertTypePair(t *testing.T, org uuid.UUID, typeA, typeB string) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	decision := func(id uuid.UUID, agent, kind string) model.Decision {
		t.Helper()
		run, err := testDB.CreateRun(ctx, model.CreateRunRequest{OrgID: org, AgentID: agent})
		require.NoError(t, err)
		d, err := testDB.CreateDecision(ctx, model.Decision{
			ID: id, OrgID: org, RunID: run.ID, AgentID: agent,
			DecisionType: kind, Outcome: agent + " proposal", Confidence: 0.8,
		})
		require.NoError(t, err)
		return d
	}
	aID, bID := uuid.New(), uuid.New()
	if aID.String() > bID.String() {
		aID, bID = bID, aID
	}
	a, b := decision(aID, "planner", typeA), decision(bID, "builder", typeB)
	id, err := testDB.InsertScoredConflict(ctx, model.DecisionConflict{
		OrgID: org, ConflictKind: model.ConflictKindCrossAgent,
		DecisionAID: a.ID, DecisionBID: b.ID, AgentA: a.AgentID, AgentB: b.AgentID,
		DecisionTypeA: typeA, DecisionTypeB: typeB, OutcomeA: a.Outcome, OutcomeB: b.Outcome,
	})
	require.NoError(t, err)
	return id
}

func assertTypePairRate(t *testing.T, org uuid.UUID, a, b string, wantSize int, wantRate float64) {
	t.Helper()
	rate, size, err := testDB.GetTypePairFPRate(t.Context(), org, a, b)
	require.NoError(t, err)
	assert.Equal(t, wantSize, size, "reviews of %s and %s", a, b)
	assert.Equal(t, wantRate, rate, "rate for %s and %s", a, b)
}

func TestGetTypePairFPRate_GroupDismissal(t *testing.T) {
	ctx := t.Context()
	org := isolatedTestOrg(t)
	first := insertTypePair(t, org, "architecture", "deployment")
	reversed := insertTypePair(t, org, "deployment", "architecture")
	for range 4 {
		insertTypePair(t, org, "architecture", "deployment")
	}
	// The fallback group shares a primary type but spans two type pairs.
	insertTypePair(t, org, "architecture", "security")
	c, err := testDB.GetConflict(ctx, first, org)
	require.NoError(t, err)
	require.NotNil(t, c)
	require.NotNil(t, c.GroupID)
	dismiss := func(want int) {
		t.Helper()
		label := "related_not_contradicting"
		n, err := testDB.ResolveConflictGroup(ctx, *c.GroupID, org, "false_positive", "reviewer", nil, nil, &label,
			storage.MutationAuditEntry{OrgID: org, ActorAgentID: "reviewer", ActorRole: "admin",
				Operation: "resolve_conflict_group", ResourceType: "conflict_group", ResourceID: c.GroupID.String()})
		require.NoError(t, err)
		require.Equal(t, want, n)
	}
	dismiss(7)
	// Six labels from one dismissal cannot reach the five-review threshold.
	assertTypePairRate(t, org, " Deployment ", "ARCHITECTURE", 1, 1)
	assertTypePairRate(t, org, "architecture", "security", 1, 1)
	assertTypePairRate(t, org, "security", "deployment", 0, 0)
	assertTypePairRate(t, uuid.New(), "architecture", "deployment", 0, 0)

	// Another review of the same group by the same person counts separately.
	insertTypePair(t, org, "architecture", "deployment")
	insertTypePair(t, org, "deployment", "architecture")
	dismiss(2)
	assertTypePairRate(t, org, "architecture", "deployment", 2, 1)

	// Separate annotations may have identical timestamps, e.g. an import.
	// They replace two labels but leave other members of both dismissals.
	at := time.Now().Add(-time.Hour)
	for _, id := range []uuid.UUID{first, reversed} {
		require.NoError(t, testDB.UpsertConflictLabel(ctx, storage.ConflictLabel{
			OrgID: org, ScoredConflictID: id, Label: "genuine", LabeledBy: "reviewer", LabeledAt: at,
		}))
	}
	assertTypePairRate(t, org, "architecture", "deployment", 4, 0.5)
}

func TestGetTypePairFPRate_LabelProvenance(t *testing.T) {
	ctx := t.Context()
	org := isolatedTestOrg(t)
	add := func(actor string) uuid.UUID {
		t.Helper()
		id := insertTypePair(t, org, "policy", "policy")
		require.NoError(t, testDB.UpsertConflictLabel(ctx, storage.ConflictLabel{
			OrgID: org, ScoredConflictID: id, Label: "unrelated_false_positive",
			LabeledBy: actor, LabeledAt: time.Now(),
		}))
		return id
	}
	add("system:auto_resolve")
	add("cascade")
	add("system:revision")
	stale := add("reviewer")
	_, err := testDB.Pool().Exec(ctx, `UPDATE scored_conflicts SET detected_at = now() - interval '91 days'
		WHERE org_id = $1 AND id = $2`, org, stale)
	require.NoError(t, err)
	erased := add("reviewer")
	_, err = testDB.Pool().Exec(ctx, `INSERT INTO decision_erasures(decision_id, org_id, erased_by, original_hash, erased_hash)
		SELECT decision_b_id, org_id, 'operator', 'old', 'erased' FROM scored_conflicts WHERE org_id = $1 AND id = $2`, org, erased)
	require.NoError(t, err)
	assertTypePairRate(t, org, "policy", "policy", 0, 0)

	// An automatic resolution does not invalidate a separate annotation.
	independent := add("reviewer")
	_, err = testDB.Pool().Exec(ctx, `UPDATE scored_conflicts SET status = 'resolved',
		resolved_by = 'system:auto_resolve', resolved_at = now() WHERE org_id = $1 AND id = $2`, org, independent)
	require.NoError(t, err)
	assertTypePairRate(t, org, "policy", "policy", 1, 1)
}

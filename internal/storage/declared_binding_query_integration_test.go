//go:build !lite && integration

package storage_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestPostgresQueryDeclaredBinding(t *testing.T) {
	checkDeclaredBindingQuery(t, testDB, isolatedTestOrg(t), isolatedTestOrg(t))
}

func TestPostgresQueryDeclaredBindingRejectsTombstoneAndForeignBinding(t *testing.T) {
	ctx := t.Context()
	org, other := isolatedTestOrg(t), isolatedTestOrg(t)
	bindings, err := model.CanonicalizeBindings([]model.Binding{bind("cacheTTL", "120")})
	require.NoError(t, err)
	p := storage.CreateTraceParams{OrgID: org, AgentID: "planner", Bindings: bindings, Decision: model.Decision{
		DecisionType: "architecture", Outcome: "Keep the agreed duration", Confidence: 0.9,
	}}
	_, first, err := testDB.CreateTraceTx(ctx, p)
	require.NoError(t, err)
	_, second, err := testDB.CreateTraceTx(ctx, p)
	require.NoError(t, err)

	// Simulate legacy data retaining the binding and the unsanitized outcome.
	_, err = testDB.Pool().Exec(ctx, `INSERT INTO decision_erasures(decision_id,org_id,erased_by,original_hash,erased_hash)
 VALUES($1,$2,'operator','old','erased')`, first.ID, org)
	require.NoError(t, err)
	// PostgreSQL has independent foreign keys for the organization and owner.
	_, err = testDB.Pool().Exec(ctx, `UPDATE decision_bindings SET org_id=$1 WHERE org_id=$2 AND decision_id=$3`, other, org, second.ID)
	require.NoError(t, err)
	req := model.QueryRequest{DeclaredBindingKey: "cache.ttl"}
	got, total, err := testDB.QueryDecisions(ctx, org, req)
	require.NoError(t, err)
	require.Zero(t, total)
	require.Empty(t, got)
	got, total, err = testDB.QueryDecisions(ctx, other, req)
	require.NoError(t, err)
	require.Zero(t, total)
	require.Empty(t, got)
}

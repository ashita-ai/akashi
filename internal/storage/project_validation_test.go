//go:build integration && !lite

package storage_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestProjectKnownOrFirst(t *testing.T) {
	ctx, org := t.Context(), isolatedTestOrg(t)
	check := func(name string, want bool) {
		t.Helper()
		ok, err := testDB.ProjectKnownOrFirst(ctx, org, name)
		require.NoError(t, err)
		require.Equal(t, want, ok, name)
	}
	trace := func(tenant uuid.UUID, values map[string]any) uuid.UUID {
		t.Helper()
		_, d, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: tenant, AgentID: "writer", AgentContext: values,
			Decision: model.Decision{DecisionType: "policy", Outcome: "Test project selection", Confidence: 0.8},
		})
		require.NoError(t, err)
		return d.ID
	}
	trace(isolatedTestOrg(t), map[string]any{"project": "other"})
	trace(org, nil)
	check("catalog", true)
	start := make(chan struct{})
	done := make(chan bool, 8)
	for range cap(done) {
		go func() {
			<-start
			for range 10 {
				ok, err := testDB.ProjectKnownOrFirst(ctx, org, "catalog")
				if err != nil || !ok {
					done <- false
					return
				}
			}
			done <- true
		}()
	}
	close(start)
	id := trace(org, map[string]any{"project": "catalog"})
	for range cap(done) {
		require.True(t, <-done)
	}
	check("catalog", true)
	check("other", false)
	_, err := testDB.Pool().Exec(ctx, `UPDATE decisions SET valid_to=now() WHERE org_id=$1 AND id=$2`, org, id)
	require.NoError(t, err)
	check("other", true)
}

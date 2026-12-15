//go:build !lite && integration

package storage_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestPostgresPrecedentExists(t *testing.T) {
	ctx := t.Context()
	org, other := isolatedTestOrg(t), isolatedTestOrg(t)
	trace := func(outcome string, supersedes *uuid.UUID) uuid.UUID {
		t.Helper()
		_, d, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: org, AgentID: "owner",
			Decision: model.Decision{DecisionType: "architecture", Outcome: outcome, Confidence: 0.8, SupersedesID: supersedes},
		})
		require.NoError(t, err)
		return d.ID
	}
	old := trace("Cache in memory", nil)
	current := trace("Cache on disk", &old)
	active, err := testDB.GetDecisionsByIDs(ctx, org, []uuid.UUID{old, current})
	require.NoError(t, err)
	require.Contains(t, active, current)
	require.NotContains(t, active, old, "the historical citation must point to a retired decision")

	erased := trace("Store a backup", nil)
	_, err = testDB.EraseDecision(ctx, org, erased, "test", "admin", nil)
	require.NoError(t, err)

	// Either erasure signal alone must also exclude a partially scrubbed row.
	scrubbed := trace(model.ErasedSentinel, nil)
	tombstone := trace("Archive old entries", nil)
	_, err = testDB.Pool().Exec(ctx, `INSERT INTO decision_erasures(decision_id,org_id,erased_by,original_hash,erased_hash)
		VALUES($1,$2,'admin','old','erased')`, tombstone, org)
	require.NoError(t, err)

	allowed := map[string]bool{"owner": true}
	for _, tc := range []struct {
		name       string
		tenant, id uuid.UUID
		granted    map[string]bool
		want       bool
	}{
		{"current unrestricted", org, current, nil, true},
		{"current granted", org, current, allowed, true},
		{"historical granted", org, old, allowed, true},
		{"historical inaccessible", org, old, map[string]bool{"another": true}, false},
		{"empty grants", org, current, map[string]bool{}, false},
		{"explicitly denied", org, current, map[string]bool{"owner": false}, false},
		{"different tenant", other, current, nil, false},
		{"different tenant same agent", other, old, allowed, false},
		{"missing", org, uuid.New(), nil, false},
		{"erased", org, erased, nil, false},
		{"sentinel only", org, scrubbed, allowed, false},
		{"tombstone only", org, tombstone, allowed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := testDB.PrecedentExists(t.Context(), tc.tenant, tc.id, tc.granted)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

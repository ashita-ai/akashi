//go:build integration && !lite

package decisions_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
)

func TestCheckConflictScopePostgres(t *testing.T) {
	scope := checkConflictScope(t, testDB, func(c model.DecisionConflict) uuid.UUID {
		t.Helper()
		id, err := testDB.InsertScoredConflict(t.Context(), c)
		require.NoError(t, err)
		_, err = testDB.Pool().Exec(t.Context(), "UPDATE scored_conflicts SET detected_at=$1 WHERE org_id=$2 AND id=$3", c.DetectedAt, c.OrgID, id)
		require.NoError(t, err)
		return id
	})
	count, err := testDB.CountConflicts(t.Context(), uuid.Nil, scope)
	require.NoError(t, err)
	require.Equal(t, 1, count)
}

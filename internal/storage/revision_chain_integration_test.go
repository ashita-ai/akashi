//go:build integration && !lite

package storage_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// Merging two branches doubles the number of paths at each level,
// while adding just two decisions. Only the reachable IDs matter.
func TestRevisionChainMergedBranches(t *testing.T) {
	org := isolatedTestOrg(t)
	ctx := t.Context()
	add := func() uuid.UUID {
		t.Helper()
		_, d, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: org, AgentID: "planner",
			Decision: model.Decision{DecisionType: "design", Outcome: "Merge catalog proposals", Confidence: .7},
		})
		require.NoError(t, err)
		return d.ID
	}
	root := add()
	previous := []uuid.UUID{root}
	var want []uuid.UUID
	for range 16 {
		next := []uuid.UUID{add(), add()}
		for _, child := range next {
			_, err := testDB.Pool().Exec(ctx, `
                INSERT INTO decision_supersedes (superseding_id, superseded_id, org_id, relationship)
                SELECT $1, parent, $2, 'reconciles' FROM unnest($3::uuid[]) AS parent`, child, org, previous)
			require.NoError(t, err)
		}
		want = append(want, next...)
		previous = next
	}
	limited, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ids, err := testDB.GetRevisionChainIDs(limited, root, org)
	require.NoError(t, err)
	require.ElementsMatch(t, want, ids)
	// Sharing an ancestor does not make siblings revisions of each other.
	prior, err := testDB.GetRevisionChainIDs(limited, previous[0], org)
	require.NoError(t, err)
	require.ElementsMatch(t, append([]uuid.UUID{root}, want[:len(want)-2]...), prior)
	revisions, err := testDB.GetDecisionRevisions(limited, org, root)
	require.NoError(t, err)
	require.Len(t, revisions, 1, "only primary lineage is presented as revision history")
}

// Replaying a revision must not make both versions valid at the boundary.
func TestTraceRevisionEffectiveTime(t *testing.T) {
	ctx, org := t.Context(), isolatedTestOrg(t)
	at := time.Date(2025, 10, 10, 12, 0, 0, 100000000, time.UTC)
	add := func(from time.Time, previous *uuid.UUID) uuid.UUID {
		t.Helper()
		_, d, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: org, AgentID: "planner", Decision: model.Decision{DecisionType: "design", Outcome: "Catalog changes", Confidence: .7, ValidFrom: from, TransactionTime: from, SupersedesID: previous},
		})
		require.NoError(t, err)
		return d.ID
	}
	old := add(at.Add(-time.Hour), nil)
	next := add(at, &old)
	for when, want := range map[time.Time]uuid.UUID{at.Add(-time.Microsecond): old, at: next} {
		rows, err := testDB.QueryDecisionsTemporal(ctx, org, model.TemporalQueryRequest{AsOf: when})
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, want, rows[0].ID)
	}
}

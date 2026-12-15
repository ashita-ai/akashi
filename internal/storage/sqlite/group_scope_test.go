package sqlite_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/compact"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

// Legacy groups were keyed by agent pair and decision type, without a project.
// Insert them directly so this also exercises old rows after a schema upgrade.
func newLegacyGroup(t *testing.T) (*sqlite.LiteDB, uuid.UUID) {
	t.Helper()
	db := newTestDB(t)
	require.NoError(t, db.EnsureDefaultOrg(context.Background()))
	groupID := uuid.New()
	_, err := db.RawDB().ExecContext(context.Background(),
		`INSERT INTO conflict_groups (id, org_id, agent_a, agent_b, decision_type)
		 VALUES (?, ?, 'agent-a', 'agent-b', 'code_review')`, groupID.String(), uuid.Nil.String())
	require.NoError(t, err)
	return db, groupID
}

func insertLegacyPair(t *testing.T, db *sqlite.LiteDB, groupID uuid.UUID, projectA, projectB *string) uuid.UUID {
	t.Helper()
	decision := func(agent string, project *string) uuid.UUID {
		t.Helper()
		_, d, err := db.CreateTraceTx(context.Background(), storage.CreateTraceParams{
			AgentID: agent, OrgID: uuid.Nil,
			Decision: model.Decision{
				DecisionType: "code_review", Outcome: "recommendation by " + agent, Confidence: 0.8, Project: project,
			},
		})
		require.NoError(t, err)
		return d.ID
	}
	// The conflict has no cached project hints. Only the decisions are authoritative.
	return insertConflict(t, db, uuid.Nil, decision("agent-a", projectA), decision("agent-b", projectB),
		map[string]string{"group_id": groupID.String()})
}

func TestResolveConflictGroup_RejectsMixedProjectsAtomically(t *testing.T) {
	ctx := context.Background()
	alpha, beta := strPtr("alpha"), strPtr("beta")
	for _, tc := range []struct {
		name   string
		a, b   *string
		status string
		winner *string
	}{
		{"two projects with winner", beta, beta, "resolved", strPtr("agent-a")},
		{"two projects without winner", beta, beta, "resolved", nil},
		{"one mismatched pair", alpha, beta, "false_positive", nil},
		{"one untagged side", alpha, nil, "resolved", strPtr("agent-b")},
		{"one untagged pair", nil, nil, "false_positive", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, group := newLegacyGroup(t)
			first := insertLegacyPair(t, db, group, alpha, alpha)
			second := insertLegacyPair(t, db, group, alpha, alpha)
			outlier := insertLegacyPair(t, db, group, tc.a, tc.b)
			audit := storage.MutationAuditEntry{OrgID: uuid.Nil, Operation: "resolve_group"}
			label := storage.ComputeGroupResolutionLabel(tc.status, tc.winner, nil)
			n, err := db.ResolveConflictGroup(ctx, group, uuid.Nil, tc.status, "admin", nil, tc.winner, label, audit)
			require.ErrorIs(t, err, storage.ErrReviewScopeConflict)
			require.ErrorContains(t, err, "individual conflict")
			require.Zero(t, n)
			for _, id := range []uuid.UUID{first, second, outlier} {
				c, err := db.GetConflict(ctx, id, uuid.Nil)
				require.NoError(t, err)
				require.NotNil(t, c)
				require.Equal(t, "open", c.Status)
				require.Nil(t, c.WinningDecisionID)
			}
			var labels, audits int
			err = db.RawDB().QueryRowContext(ctx,
				`SELECT (SELECT count(*) FROM conflict_labels),
				        (SELECT count(*) FROM mutation_audit_log WHERE operation = 'resolve_group')`).Scan(&labels, &audits)
			require.NoError(t, err)
			require.Zero(t, labels)
			require.Zero(t, audits)

			// Resolve the outlier directly. Closed pairs no longer constrain the batch.
			_, err = db.UpdateConflictStatusWithAudit(ctx, outlier, uuid.Nil, "false_positive", "admin", nil, nil, nil, storage.MutationAuditEntry{})
			require.NoError(t, err)
			n, err = db.ResolveConflictGroup(ctx, group, uuid.Nil, tc.status, "admin", nil, tc.winner, label, audit)
			require.NoError(t, err)
			require.Equal(t, 2, n)
		})
	}
}

func TestResolveConflictGroup_ChecksBothCurrentDecisions(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, change, value string
		winner              *string
	}{
		{"missing winner", "UPDATE scored_conflicts SET decision_a_id = ? WHERE id = ?", uuid.NewString(), strPtr("agent-a")},
		{"stale winner ownership", "UPDATE decisions SET agent_id = ? WHERE id = (SELECT decision_a_id FROM scored_conflicts WHERE id = ?)", "agent-c", strPtr("agent-a")},
		{"foreign losing decision", "UPDATE decisions SET org_id = ? WHERE id = (SELECT decision_b_id FROM scored_conflicts WHERE id = ?)", uuid.NewString(), strPtr("agent-a")},
		{"revised decision without winner", "UPDATE decisions SET valid_to = ? WHERE id = (SELECT decision_b_id FROM scored_conflicts WHERE id = ?)", "2025-01-02T03:04:05Z", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, group := newLegacyGroup(t)
			id := insertLegacyPair(t, db, group, nil, nil)
			_, err := db.RawDB().ExecContext(ctx, tc.change, tc.value, id.String())
			require.NoError(t, err)
			n, err := db.ResolveConflictGroup(ctx, group, uuid.Nil, "resolved", "admin", nil, tc.winner, nil, storage.MutationAuditEntry{})
			require.ErrorIs(t, err, storage.ErrRevisedDecisions)
			require.Zero(t, n)
		})
	}
}

func TestResolveConflictGroup_UntaggedAndOrgScope(t *testing.T) {
	ctx := context.Background()
	db, group := newLegacyGroup(t)
	first := insertLegacyPair(t, db, group, nil, nil)
	insertLegacyPair(t, db, group, strPtr(""), nil)
	foreignOrg := uuid.New()
	foreign := insertConflict(t, db, foreignOrg, uuid.New(), uuid.New(), map[string]string{"group_id": group.String()})
	resolve := func(org uuid.UUID, winner string) (int, error) {
		return db.ResolveConflictGroup(ctx, group, org, "resolved", "admin", nil, &winner, nil, storage.MutationAuditEntry{})
	}
	_, err := resolve(foreignOrg, "agent-a")
	require.ErrorIs(t, err, storage.ErrNotFound)
	_, err = resolve(uuid.Nil, "stranger")
	require.ErrorIs(t, err, storage.ErrWinningAgentNotInGroup)
	n, err := resolve(uuid.Nil, "agent-b")
	require.NoError(t, err)
	require.Equal(t, 2, n)
	c, err := db.GetConflict(ctx, first, uuid.Nil)
	require.NoError(t, err)
	require.NotNil(t, c)
	require.Equal(t, &c.DecisionBID, c.WinningDecisionID)
	other, err := db.GetConflict(ctx, foreign, foreignOrg)
	require.NoError(t, err)
	require.NotNil(t, other)
	require.Equal(t, "open", other.Status)
}

func TestGroupResolutionVisibility(t *testing.T) {
	ctx := t.Context()
	db, group := newLegacyGroup(t)
	id := insertLegacyPair(t, db, group, nil, nil)
	replacement := createTestDecision(t, db, uuid.Nil, "reviewer", "Use a third option")
	_, err := db.RawDB().ExecContext(ctx,
		`UPDATE scored_conflicts SET status='resolved', resolution_decision_id=?1,
            resolved_by='system:revision', resolution_note='Auto-resolved: decision ' || decision_b_id || ' superseded by revision ' || ?1
            WHERE org_id=?2 AND id=?3`,
		replacement.ID.String(), uuid.Nil.String(), id.String())
	require.NoError(t, err)
	check := func(grants map[string]bool, want *uuid.UUID) {
		t.Helper()
		page, err := db.ListConflictGroups(ctx, uuid.Nil, storage.ConflictGroupFilters{Granted: grants}, 1, 0)
		require.NoError(t, err)
		require.Len(t, page, 1)
		require.NotNil(t, page[0].Representative)
		require.Nil(t, page[0].Representative.WinningDecisionID)
		require.Equal(t, want, page[0].Representative.ResolutionDecisionID)
		for _, view := range []any{page[0], compact.ConflictGroup(page[0])} {
			data, err := json.Marshal(view)
			require.NoError(t, err)
			if want == nil {
				require.NotContains(t, string(data), replacement.ID.String())
			} else {
				require.Contains(t, string(data), replacement.ID.String())
			}
			require.Contains(t, string(data), "superseded")
		}
	}
	check(nil, &replacement.ID)
	grants := map[string]bool{"agent-a": true, "agent-b": true}
	check(grants, nil)
	grants["reviewer"] = true
	check(grants, &replacement.ID)

	_, err = db.RawDB().ExecContext(ctx, `UPDATE decisions SET valid_to=datetime('now') WHERE org_id=? AND id=?`,
		uuid.Nil.String(), replacement.ID.String())
	require.NoError(t, err)
	check(nil, nil)
	_, err = db.RawDB().ExecContext(ctx, `UPDATE decisions SET valid_to=NULL, outcome=? WHERE org_id=? AND id=?`,
		model.ErasedSentinel, uuid.Nil.String(), replacement.ID.String())
	require.NoError(t, err)
	check(grants, nil)
}

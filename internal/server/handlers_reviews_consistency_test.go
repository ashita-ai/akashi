//go:build integration

package server_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// Project corrections update the generated column on decisions. Historical
// conflict rows can still contain an earlier project, or no project at all.
func setReviewedProject(t *testing.T, project string, ids ...uuid.UUID) {
	t.Helper()
	for _, id := range ids {
		_, err := testDB.UpdateDecisionProject(t.Context(), uuid.Nil, id, project, nil)
		require.NoError(t, err)
	}
}

func requireReviewScopeConflict(t *testing.T, method, path string, body any) {
	t.Helper()
	resp, err := authedRequest(method, testSrv.URL+"/v1/"+path, adminToken, body)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	var result model.APIError
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
	require.Equal(t, model.ErrCodeReviewScopeConflict, result.Error.Code)
}

func TestReviewedCrossProjectRootCannotPropagate(t *testing.T) {
	_, ids, ds := seedConflictGroup(t)
	setReviewedProject(t, "first", ds[0], ds[2], ds[3])
	setReviewedProject(t, "second", ds[1])
	for i, id := range ds {
		v := make([]float32, 1024)
		v[i%2] = 1
		_, err := testDB.Pool().Exec(t.Context(), `UPDATE decisions SET outcome_embedding=$1 WHERE org_id=$2 AND id=$3`,
			pgvector.NewVector(v), uuid.Nil, id)
		require.NoError(t, err)
	}
	path := "conflicts/" + ids[0].String()
	requireReviewScopeConflict(t, "POST", path+"/preview", map[string]any{"winning_decision_id": ds[0]})
	requireReviewScopeConflict(t, "POST", path+"/preview", map[string]any{"replace_both": true})
	// Reviewers can still dismiss the bad match without propagating it.
	reviewCall(t, "PATCH", path, map[string]any{"review": map[string]any{}, "status": "false_positive"}, 200, nil)
	member, err := testDB.GetConflict(t.Context(), ids[1], uuid.Nil)
	require.NoError(t, err)
	require.Equal(t, "open", member.Status)
}

func TestReviewedReplacementRejectsUnavailableDependents(t *testing.T) {
	for _, change := range []string{"other project", "retired"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			_, ids, ds := seedConflictGroup(t)
			setReviewedProject(t, "first", ds[:]...)
			related, err := testDB.InsertScoredConflict(ctx, model.DecisionConflict{
				OrgID: uuid.Nil, ConflictKind: model.ConflictKindCrossAgent,
				DecisionAID: ds[0], DecisionBID: ds[3], AgentA: "alpha", AgentB: "beta",
				DecisionTypeA: "cache", DecisionTypeB: "cache", OutcomeA: "one", OutcomeB: "two",
			})
			require.NoError(t, err)
			path := "conflicts/" + ids[0].String()
			var preview storage.ReviewPreview
			reviewCall(t, "POST", path+"/preview", map[string]any{"replace_both": true}, 200, &preview)
			require.Len(t, preview.Related, 1)
			require.Equal(t, related, preview.Related[0].ID)
			if change == "retired" {
				_, err = testDB.Pool().Exec(ctx, "UPDATE decisions SET valid_to=now() WHERE org_id=$1 AND id=$2", uuid.Nil, ds[3])
				require.NoError(t, err)
			} else {
				setReviewedProject(t, "second", ds[3])
			}
			requireReviewScopeConflict(t, "POST", path+"/adjudicate", map[string]any{
				"outcome": "Combine both approaches", "supersedes": ds[:2],
				"review": map[string]any{"preview_token": preview.Token},
			})
			// A fresh token cannot legitimize an unsafe replacement.
			requireReviewScopeConflict(t, "POST", path+"/preview", map[string]any{"replace_both": true})
			for _, id := range []uuid.UUID{ids[0], related} {
				member, err := testDB.GetConflict(ctx, id, uuid.Nil)
				require.NoError(t, err)
				require.Equal(t, "open", member.Status)
			}
		})
	}
}

func TestReviewedHistoryReflectsRetiredPair(t *testing.T) {
	ctx := t.Context()
	_, ids, ds := seedConflictGroup(t)
	var c model.DecisionConflict
	reviewCall(t, "PATCH", "conflicts/"+ids[0].String(), map[string]any{
		"status": "resolved", "winning_decision_id": ds[0], "review": map[string]any{},
	}, 200, &c)
	require.NotNil(t, c.ResolutionBatchID)
	_, err := testDB.Pool().Exec(ctx, "UPDATE decisions SET valid_to=now() WHERE org_id=$1 AND id=$2", uuid.Nil, ds[1])
	require.NoError(t, err)
	history, err := testDB.ReviewHistory(ctx, uuid.Nil, "admin", nil)
	require.NoError(t, err)
	require.NotEmpty(t, history)
	require.Equal(t, *c.ResolutionBatchID, history[0].ID)
	require.Equal(t, 1, history[0].Changed)
	reviewCall(t, "POST", "resolution-batches/"+c.ResolutionBatchID.String()+"/undo", nil, 409, nil)
}

func TestReviewedErasedSynthesisIsUnavailable(t *testing.T) {
	ctx := t.Context()
	_, ids, _ := seedConflictGroup(t)
	var c model.DecisionConflict
	reviewCall(t, "POST", "conflicts/"+ids[0].String()+"/adjudicate", map[string]any{
		"outcome": "Combine both approaches", "review": map[string]any{},
	}, 200, &c)
	require.NotNil(t, c.ResolutionDecisionID)
	require.NotNil(t, c.ResolutionBatchID)
	_, err := testDB.EraseDecision(ctx, uuid.Nil, *c.ResolutionDecisionID, "test", "admin", nil)
	require.NoError(t, err)
	history, err := testDB.ReviewHistory(ctx, uuid.Nil, "admin", nil)
	require.NoError(t, err)
	for _, item := range history {
		require.NotEqual(t, *c.ResolutionBatchID, item.ID)
	}
	reviewCall(t, "POST", "resolution-batches/"+c.ResolutionBatchID.String()+"/undo", nil, 409, nil)
}

func TestReviewedSynthesisInheritsCurrentProject(t *testing.T) {
	ctx := t.Context()
	_, ids, ds := seedConflictGroup(t)
	setReviewedProject(t, "corrected-project", ds[0], ds[1])
	var c model.DecisionConflict
	reviewCall(t, "POST", "conflicts/"+ids[0].String()+"/adjudicate", map[string]any{
		"outcome": "Combine both approaches", "review": map[string]any{},
	}, 200, &c)
	require.NotNil(t, c.ResolutionDecisionID)
	got, err := testDB.GetDecision(ctx, uuid.Nil, *c.ResolutionDecisionID, storage.GetDecisionOpts{})
	require.NoError(t, err)
	require.NotNil(t, got.Project)
	require.Equal(t, "corrected-project", *got.Project)
}

func TestReviewedLinkedProjectsAllowDirectResolution(t *testing.T) {
	ctx := t.Context()
	_, ids, ds := seedConflictGroup(t)
	left, right := "left-"+uuid.NewString(), "right-"+uuid.NewString()
	setReviewedProject(t, left, ds[0])
	setReviewedProject(t, right, ds[1])
	_, err := testDB.Pool().Exec(ctx, `INSERT INTO project_links(org_id, project_a, project_b, link_type, created_by)
		VALUES ($1, $2, $3, 'conflict_scope', 'admin')`, uuid.Nil, left, right)
	require.NoError(t, err)
	path := "conflicts/" + ids[0].String()
	requireReviewScopeConflict(t, "POST", path+"/preview", map[string]any{"replace_both": true})
	requireReviewScopeConflict(t, "PATCH", path, map[string]any{
		"status": "resolved", "winning_decision_id": ds[0], "cascade": true, "review": map[string]any{},
	})
	var c model.DecisionConflict
	reviewCall(t, "PATCH", path, map[string]any{
		"status": "resolved", "winning_decision_id": ds[0], "review": map[string]any{},
	}, 200, &c)
	require.NotNil(t, c.ResolutionBatchID)
	require.Equal(t, &ds[0], c.WinningDecisionID)
	reviewCall(t, "POST", "resolution-batches/"+c.ResolutionBatchID.String()+"/undo", nil, 200, nil)
	reviewCall(t, "POST", path+"/adjudicate", map[string]any{
		"outcome": "Keep the different strategies", "review": map[string]any{},
	}, 200, &c)
	require.NotNil(t, c.ResolutionDecisionID)
	synthesis, err := testDB.GetDecision(ctx, uuid.Nil, *c.ResolutionDecisionID, storage.GetDecisionOpts{})
	require.NoError(t, err)
	require.Nil(t, synthesis.Project, "a cross-project synthesis should not be attributed to either project")
	for _, id := range ds[:2] {
		_, err := testDB.GetDecision(ctx, uuid.Nil, id, storage.GetDecisionOpts{CurrentOnly: true})
		require.NoError(t, err)
	}
}

func TestReviewedCascadeRejectsStaleRootOwners(t *testing.T) {
	_, ids, ds := seedConflictGroup(t)
	_, err := testDB.Pool().Exec(t.Context(), "UPDATE scored_conflicts SET agent_b='former-owner' WHERE org_id=$1 AND id=$2", uuid.Nil, ids[0])
	require.NoError(t, err)
	requireReviewScopeConflict(t, "POST", "conflicts/"+ids[0].String()+"/preview", map[string]any{"winning_decision_id": ds[0]})
}

func TestReviewedReplacementHistoryTracksOriginalVersions(t *testing.T) {
	ctx := t.Context()
	_, ids, ds := seedConflictGroup(t)
	path := "conflicts/" + ids[0].String()
	var preview storage.ReviewPreview
	reviewCall(t, "POST", path+"/preview", map[string]any{"replace_both": true}, 200, &preview)
	var c model.DecisionConflict
	reviewCall(t, "POST", path+"/adjudicate", map[string]any{
		"outcome": "Combine both approaches", "supersedes": ds[:2],
		"review": map[string]any{"preview_token": preview.Token},
	}, 200, &c)
	require.NotNil(t, c.ResolutionBatchID)
	checkHistory := func(changed int) {
		t.Helper()
		history, err := testDB.ReviewHistory(ctx, uuid.Nil, "admin", nil)
		require.NoError(t, err)
		require.NotEmpty(t, history)
		require.Equal(t, *c.ResolutionBatchID, history[0].ID)
		require.Equal(t, changed, history[0].Changed)
	}

	// The save itself retired both originals. An independent write to either
	// row makes the indivisible replacement unsafe to undo.
	checkHistory(0)
	_, err := testDB.Pool().Exec(ctx, "UPDATE decisions SET outcome_embedding=NULL WHERE org_id=$1 AND id=$2", uuid.Nil, ds[0])
	require.NoError(t, err)
	checkHistory(1)
	reviewCall(t, "POST", "resolution-batches/"+c.ResolutionBatchID.String()+"/undo", nil, 409, nil)
}

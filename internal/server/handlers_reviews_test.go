//go:build integration

package server_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func reviewCall(t *testing.T, method, path string, body any, status int, dst any) {
	t.Helper()
	resp, err := authedRequest(method, testSrv.URL+"/v1/"+path, adminToken, body)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, status, resp.StatusCode, string(b))
	if dst != nil {
		var out struct {
			Data json.RawMessage `json:"data"`
		}
		require.NoError(t, json.Unmarshal(b, &out))
		require.NoError(t, json.Unmarshal(out.Data, dst))
	}
}

func TestReviewedCascade(t *testing.T) {
	ctx := context.Background()
	for _, stale := range []bool{true, false} {
		_, ids, ds := seedConflictGroup(t)
		for i, d := range ds {
			v := make([]float32, 1024)
			v[i%2] = 1
			_, err := testDB.Pool().Exec(ctx, "UPDATE decisions SET outcome_embedding=$1 WHERE id=$2 AND org_id=$3", pgvector.NewVector(v), d, uuid.Nil)
			require.NoError(t, err)
		}
		path := "conflicts/" + ids[0].String()
		var preview storage.ReviewPreview
		reviewCall(t, "POST", path+"/preview", map[string]any{"winning_decision_id": ds[0]}, 200, &preview)
		require.Len(t, preview.Related, 1)
		require.Equal(t, &ds[2], preview.Related[0].Winner)
		require.NotEmpty(t, preview.Token)
		payload := map[string]any{"status": "resolved", "winning_decision_id": ds[0], "cascade": true, "review": map[string]any{"preview_token": preview.Token, "active_ms": 4200}}
		if stale {
			// Another reviewer may hold a different root from this same
			// set. Fail promptly without changing either conflict.
			tx, err := testDB.Pool().Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(ctx) }()
			_, err = tx.Exec(ctx, "SELECT id FROM scored_conflicts WHERE org_id=$1 AND id=$2 FOR UPDATE", uuid.Nil, ids[1])
			require.NoError(t, err)
			reviewCall(t, "PATCH", path, payload, 409, nil)
			require.NoError(t, tx.Rollback(ctx))
			reviewCall(t, "PATCH", "conflicts/"+ids[1].String(), map[string]any{"status": "false_positive"}, 200, nil)
			reviewCall(t, "PATCH", path, payload, 409, nil)
			c, err := testDB.GetConflict(ctx, ids[0], uuid.Nil)
			require.NoError(t, err)
			assert.Equal(t, "open", c.Status)
			continue
		}
		var c model.DecisionConflict
		reviewCall(t, "PATCH", path, payload, 200, &c)
		require.NotNil(t, c.ResolutionBatchID)
		var recent []storage.ReviewRecord
		reviewCall(t, "GET", "resolution-batches", nil, 200, &recent)
		require.NotEmpty(t, recent)
		require.Equal(t, 2, recent[0].Count)
		require.True(t, recent[0].Confirmed)
		require.Equal(t, 4200, recent[0].ActiveMS)
		target := "resolution-batches/" + c.ResolutionBatchID.String() + "/undo"
		_, err := testDB.UndoReview(ctx, uuid.Nil, *c.ResolutionBatchID, "other", nil, storage.MutationAuditEntry{})
		require.ErrorIs(t, err, storage.ErrNotFound)
		_, err = testDB.Pool().Exec(ctx, "UPDATE scored_conflicts SET resolution_note='amended' WHERE id=$1 AND org_id=$2", ids[1], uuid.Nil)
		require.NoError(t, err)
		var undo storage.UndoResult
		reviewCall(t, "POST", target, nil, 200, &undo)
		assert.Equal(t, storage.UndoResult{Reopened: 1, Skipped: 1}, undo)
		reviewCall(t, "POST", target, nil, 409, nil)
		_, err = testDB.GetConflictLabel(ctx, ids[0], uuid.Nil)
		require.ErrorIs(t, err, storage.ErrNotFound)
		changed, err := testDB.GetConflict(ctx, ids[1], uuid.Nil)
		require.NoError(t, err)
		require.Equal(t, "amended", *changed.ResolutionNote)
	}
}

func TestReviewedReplacement(t *testing.T) {
	ctx := context.Background()
	_, ids, ds := seedConflictGroup(t)
	other, err := testDB.InsertScoredConflict(ctx, model.DecisionConflict{OrgID: uuid.Nil, ConflictKind: model.ConflictKindCrossAgent,
		DecisionAID: ds[0], DecisionBID: ds[3], AgentA: "alpha", AgentB: "beta", DecisionTypeA: "test", DecisionTypeB: "test", OutcomeA: "one", OutcomeB: "two"})
	require.NoError(t, err)
	path := "conflicts/" + ids[0].String()
	var preview storage.ReviewPreview
	reviewCall(t, "POST", path+"/preview", map[string]any{"replace_both": true}, 200, &preview)
	require.Len(t, preview.Related, 1)
	assert.Equal(t, other, preview.Related[0].ID)
	var c model.DecisionConflict
	payload := map[string]any{"outcome": "Combine both approaches for caching", "supersedes": ds[:2], "review": map[string]any{"preview_token": preview.Token}}
	reviewCall(t, "POST", path+"/adjudicate", payload, 200, &c)
	require.NotNil(t, c.ResolutionBatchID)
	require.NotNil(t, c.ResolutionDecisionID)
	var undo storage.UndoResult
	reviewCall(t, "POST", "resolution-batches/"+c.ResolutionBatchID.String()+"/undo", nil, 200, &undo)
	assert.Equal(t, 2, undo.Reopened)
	for _, id := range []uuid.UUID{ds[0], ds[1], *c.ResolutionDecisionID} {
		var live bool
		require.NoError(t, testDB.Pool().QueryRow(ctx, "SELECT valid_to IS NULL FROM decisions WHERE org_id=$1 AND id=$2", uuid.Nil, id).Scan(&live))
		assert.Equal(t, id != *c.ResolutionDecisionID, live)
	}
}

func TestReviewedSingleConcurrent(t *testing.T) {
	_, ids, _ := seedConflictGroup(t)
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := range codes {
		wg.Go(func() {
			resp, err := authedRequest(http.MethodPatch, testSrv.URL+"/v1/conflicts/"+ids[0].String(), adminToken, map[string]any{"status": "resolved", "review": map[string]any{"active_ms": 1234}})
			if assert.NoError(t, err) {
				codes[i] = resp.StatusCode
				_ = resp.Body.Close()
			}
		})
	}
	wg.Wait()
	assert.ElementsMatch(t, []int{200, 409}, codes)
}

func TestReviewedAccessAndConcurrentLabel(t *testing.T) {
	ctx := context.Background()
	_, ids, ds := seedConflictGroup(t)
	_, err := testDB.PreviewResolution(ctx, uuid.Nil, ids[0], &ds[0], &storage.ResolutionReview{Cascade: true, Granted: map[string]bool{"alpha": true}})
	require.ErrorIs(t, err, storage.ErrReviewAccess)
	path := "conflicts/" + ids[0].String()
	reviewCall(t, "PATCH", path, map[string]any{"status": "resolved", "cascade": true, "winning_decision_id": ds[0], "review": map[string]any{}}, 409, nil)
	var c model.DecisionConflict
	reviewCall(t, "PATCH", path, map[string]any{"status": "false_positive", "review": map[string]any{}}, 200, &c)
	require.NotNil(t, c.ResolutionBatchID)
	_, err = testDB.Pool().Exec(ctx, "UPDATE conflict_labels SET notes='independent review' WHERE org_id=$1 AND scored_conflict_id=$2", uuid.Nil, ids[0])
	require.NoError(t, err)
	reviewCall(t, "POST", "resolution-batches/"+c.ResolutionBatchID.String()+"/undo", nil, 409, nil)
	label, err := testDB.GetConflictLabel(ctx, ids[0], uuid.Nil)
	require.NoError(t, err)
	require.Equal(t, "independent review", *label.Notes)
}

func TestReviewedReplacementStaleAndDependent(t *testing.T) {
	ctx := context.Background()
	_, ids, ds := seedConflictGroup(t)
	path := "conflicts/" + ids[0].String()
	var preview storage.ReviewPreview
	reviewCall(t, "POST", path+"/preview", map[string]any{"replace_both": true}, 200, &preview)
	payload := map[string]any{"outcome": "Use a combined cache strategy", "supersedes": ds[:2], "review": map[string]any{"preview_token": preview.Token}}
	_, err := testDB.Pool().Exec(ctx, "UPDATE decisions SET outcome_embedding=$1 WHERE id=$2 AND org_id=$3", pgvector.NewVector(make([]float32, 1024)), ds[0], uuid.Nil)
	require.NoError(t, err)
	reviewCall(t, "POST", path+"/adjudicate", payload, 409, nil)
	reviewCall(t, "POST", path+"/preview", map[string]any{"replace_both": true}, 200, &preview)
	payload["review"] = map[string]any{"preview_token": preview.Token}
	var c model.DecisionConflict
	reviewCall(t, "POST", path+"/adjudicate", payload, 200, &c)
	require.NotNil(t, c.ResolutionBatchID)
	require.NotNil(t, c.ResolutionDecisionID)
	_, err = testDB.InsertScoredConflict(ctx, model.DecisionConflict{
		OrgID: uuid.Nil, ConflictKind: model.ConflictKindCrossAgent,
		DecisionAID: *c.ResolutionDecisionID, DecisionBID: ds[2],
		AgentA: "admin", AgentB: "alpha", DecisionTypeA: "test", DecisionTypeB: "test",
		OutcomeA: "Use a combined cache strategy", OutcomeB: "Drop the cache",
	})
	require.NoError(t, err)
	reviewCall(t, "POST", "resolution-batches/"+c.ResolutionBatchID.String()+"/undo", nil, 409, nil)
	current, err := testDB.GetConflict(ctx, ids[0], uuid.Nil)
	require.NoError(t, err)
	require.Equal(t, "resolved", current.Status)
	require.Equal(t, c.ResolutionDecisionID, current.ResolutionDecisionID)
}

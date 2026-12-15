//go:build integration

package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScorerEvalByScoringMethod(t *testing.T) {
	ctx := context.Background()
	// Keep the two binding sources separate even though they describe the same kind of disagreement.
	for method, label := range map[string]string{"binding_v1": "genuine", "binding_extracted_v1": "related_not_contradicting"} {
		_, _, id := seedConflict(t)
		_, err := testDB.Pool().Exec(ctx, "UPDATE scored_conflicts SET scoring_method=$1 WHERE org_id=$2 AND id=$3", method, uuid.Nil, id)
		require.NoError(t, err)
		resp, err := authedRequest("PUT", testSrv.URL+"/v1/admin/conflicts/"+id.String()+"/label", adminToken, map[string]string{"label": label})
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode)
		t.Cleanup(func() { require.NoError(t, testDB.DeleteConflictLabel(context.Background(), id, uuid.Nil)) })
	}
	foreign, err := testDB.GetConflictLabelCountsByMethod(ctx, uuid.New())
	require.NoError(t, err)
	assert.Empty(t, foreign)
	resp, err := authedRequest("POST", testSrv.URL+"/v1/admin/scorer-eval", adminToken, nil)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var eval struct {
		Data struct {
			ByMethod map[string]map[string]float64 `json:"by_scoring_method"`
		} `json:"data"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&eval))
	assert.Equal(t, map[string]float64{"precision": 1, "total_labeled": 1, "true_positives": 1, "false_positives": 0}, eval.Data.ByMethod["binding_v1"])
	assert.Equal(t, map[string]float64{"precision": 0, "total_labeled": 1, "true_positives": 0, "false_positives": 1}, eval.Data.ByMethod["binding_extracted_v1"])

	labels, err := authedRequest("GET", testSrv.URL+"/v1/admin/conflict-labels", adminToken, nil)
	require.NoError(t, err)
	defer func() { _ = labels.Body.Close() }()
	require.Equal(t, http.StatusOK, labels.StatusCode)
	var listed struct {
		Data struct {
			Counts map[string]int `json:"counts"`
		} `json:"data"`
	}
	require.NoError(t, json.NewDecoder(labels.Body).Decode(&listed))
	assert.GreaterOrEqual(t, listed.Data.Counts["genuine"], 1)
	assert.GreaterOrEqual(t, listed.Data.Counts["related_not_contradicting"], 1)
	assert.Contains(t, listed.Data.Counts, "unrelated_false_positive")
	assert.GreaterOrEqual(t, listed.Data.Counts["total"], 2)
}

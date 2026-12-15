//go:build integration

package server_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
)

func TestQueueFiltersMatchOneMemberBeforePagination(t *testing.T) {
	groupID, ids, _ := seedConflictGroup(t)
	ctx := context.Background()
	project := "scope-" + uuid.NewString()
	// Deliberately give the unrelated member a higher significance. Neither
	// the summary nor its expanded evidence should pull it into this scope.
	_, err := testDB.Pool().Exec(ctx, `UPDATE scored_conflicts SET
		project_a = CASE WHEN id = $3 THEN $4 ELSE 'unrelated' END,
		project_b = NULL,
		decision_type_a = 'architecture',
		decision_type_b = CASE WHEN id = $3 THEN 'deployment' ELSE 'policy' END,
		severity = CASE WHEN id = $3 THEN 'low' ELSE 'critical' END,
		category = CASE WHEN id = $3 THEN 'factual' ELSE 'strategic' END,
		significance = CASE WHEN id = $3 THEN 0.25 ELSE 0.95 END
		WHERE org_id = $1 AND group_id = $2`, uuid.Nil, groupID, ids[0], project)
	require.NoError(t, err)

	fetch := func(filters string, expected int) []model.ConflictGroup {
		t.Helper()
		resp, err := authedRequest(http.MethodGet, testSrv.URL+"/v1/conflict-groups?limit=1&project="+project+filters, adminToken, nil)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var page struct {
			Data  []model.ConflictGroup `json:"data"`
			Total int                   `json:"total"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&page))
		require.Equal(t, expected, page.Total)
		require.Len(t, page.Data, expected)
		return page.Data
	}
	// Each decision type must match the same pair as the project filter.
	fetch("&decision_type=policy", 0)
	for _, kind := range []string{"architecture", "deployment"} {
		match := fetch("&decision_type="+kind, 1)[0]
		require.Equal(t, 1, match.ConflictCount)
		require.NotNil(t, match.Representative)
		require.Equal(t, ids[0], match.Representative.ID)
		require.Len(t, match.OpenConflicts, 1)
		require.Equal(t, ids[0], match.OpenConflicts[0].ID)
	}
	fetch("&severity=critical", 0)
	fetch("&category=strategic", 0)
	group := fetch("&severity=low&category=factual&status=open", 1)[0]
	require.Equal(t, 1, group.ConflictCount)
	require.Equal(t, 1, group.OpenCount)
	require.NotNil(t, group.Representative)
	require.Equal(t, ids[0], group.Representative.ID)
	require.Len(t, group.OpenConflicts, 1)
	require.Equal(t, ids[0], group.OpenConflicts[0].ID)
	reviewCall(t, "PATCH", "conflicts/"+ids[0].String(), map[string]any{"status": "false_positive", "review": map[string]any{}}, 200, nil)
	fetch("&status=open", 0)
	closed := fetch("&status=false_positive", 1)[0]
	require.Equal(t, 0, closed.OpenCount)
	require.Empty(t, closed.OpenConflicts)
	require.NotNil(t, closed.Representative)
	require.Equal(t, ids[0], closed.Representative.ID)
}

func TestQueuePaginatesAfterApplyingGrants(t *testing.T) {
	ctx := t.Context()
	visible, _, _ := seedConflictGroup(t)
	hidden, _, _ := seedConflictGroup(t)
	project := "queue-" + uuid.NewString()
	_, err := testDB.Pool().Exec(ctx, `UPDATE scored_conflicts SET project_a=$1 WHERE org_id=$2 AND group_id=ANY($3)`, project, uuid.Nil, []uuid.UUID{visible, hidden})
	require.NoError(t, err)
	// An inconsistent group should not be returned or consume a visible
	// slot even when its representative would otherwise be visible.
	_, err = testDB.Pool().Exec(ctx, `UPDATE conflict_groups SET agent_b='private', last_detected_at=now()+interval '1 hour' WHERE org_id=$1 AND id=$2`, uuid.Nil, hidden)
	require.NoError(t, err)
	reviewer := "queue-" + uuid.NewString()[:8]
	createAgent(testSrv.URL, adminToken, reviewer, "Reviewer", "agent", reviewer+"-key")
	token := getToken(testSrv.URL, reviewer, reviewer+"-key")
	page := func(expected int) {
		t.Helper()
		resp, err := authedRequest("GET", testSrv.URL+"/v1/conflict-groups?status=open&limit=1&project="+project, token, nil)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, 200, resp.StatusCode)
		var result struct {
			Data  []model.ConflictGroup `json:"data"`
			Total *int                  `json:"total"`
			More  bool                  `json:"has_more"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
		require.NotNil(t, result.Total)
		require.Equal(t, expected, *result.Total)
		require.Len(t, result.Data, expected)
		require.False(t, result.More)
		if expected > 0 {
			require.Equal(t, visible, result.Data[0].ID)
		}
	}
	for _, agent := range []string{"alpha", "beta"} {
		page(0)
		reviewCall(t, "POST", "grants", map[string]any{"grantee_agent_id": reviewer, "resource_type": "agent_traces", "resource_id": agent, "permission": "read"}, 201, nil)
	}
	page(1)
}

func TestDecisionFacetsFollowAgentGrants(t *testing.T) {
	key := uuid.NewString()[:8]
	actor := "facet-source-" + key
	reader := "facet-reader-" + key
	project := "facet-project-" + key
	kind := "facet-type-" + key
	createAgent(testSrv.URL, adminToken, reader, "Reader", "reader", reader+"-key")
	token := getToken(testSrv.URL, reader, reader+"-key")
	reviewCall(t, "POST", "trace", model.TraceRequest{
		AgentID: actor, Decision: model.TraceDecision{DecisionType: kind, Outcome: "Retain invoices for 30 days", Confidence: 0.9},
		Context: map[string]any{"project": project, "repo_url": "https://example.org/team/" + project + ".git"},
	}, 201, nil)
	check := func(visible bool) {
		t.Helper()
		for _, endpoint := range []string{"facets", "timeline"} {
			resp, err := authedRequest("GET", testSrv.URL+"/v1/decisions/"+endpoint, token, nil)
			require.NoError(t, err)
			require.Equal(t, 200, resp.StatusCode)
			var body struct {
				Data struct {
					Projects []string `json:"projects"`
					Types    []string `json:"types"`
				} `json:"data"`
			}
			err = json.NewDecoder(resp.Body).Decode(&body)
			require.NoError(t, resp.Body.Close())
			require.NoError(t, err)
			if visible {
				require.Equal(t, []string{project}, body.Data.Projects)
				if endpoint == "facets" {
					require.Equal(t, []string{kind}, body.Data.Types)
				}
			} else {
				require.Equal(t, []string{}, body.Data.Projects)
				if endpoint == "facets" {
					require.Equal(t, []string{}, body.Data.Types)
				}
			}
		}
	}
	check(false)
	reviewCall(t, "POST", "grants", map[string]any{"grantee_agent_id": reader, "resource_type": "agent_traces", "resource_id": actor, "permission": "read"}, 201, nil)
	check(true)
}

func TestConflictReplacementVisibility(t *testing.T) {
	ctx := t.Context()
	_, ids, sides := seedConflictGroup(t)
	replacement, _, _ := seedConflict(t)
	// Historical revision notes also include the replacement ID. The reader
	// may inspect both sides of the pair but not the third author's work.
	_, err := testDB.Pool().Exec(ctx, `UPDATE scored_conflicts SET status='resolved', resolved_by='system:revision',
        resolution_decision_id=$3, resolution_note='Auto-resolved: decision ' || decision_a_id::text || ' superseded by revision ' || $3::uuid::text
        WHERE org_id=$1 AND id=$2`, uuid.Nil, ids[0], replacement)
	require.NoError(t, err)
	pair, err := testDB.GetConflict(ctx, ids[0], uuid.Nil)
	require.NoError(t, err)
	require.NotNil(t, pair)
	actor := "pair-reader-" + uuid.NewString()[:8]
	createAgent(testSrv.URL, adminToken, actor, "Pair reader", "reader", actor+"-key")
	token := getToken(testSrv.URL, actor, actor+"-key")
	grant := func(agent string) {
		t.Helper()
		reviewCall(t, "POST", "grants", map[string]any{"grantee_agent_id": actor, "resource_type": "agent_traces", "resource_id": agent, "permission": "read"}, 201, nil)
	}
	grant("alpha")
	grant("beta")

	check := func(key string, visible bool) {
		t.Helper()
		for _, path := range []string{
			"conflicts/" + ids[0].String(),
			"conflicts?status=resolved&decision_type=" + pair.DecisionTypeA,
			"decisions/" + sides[0].String() + "/conflicts",
			"runs/" + pair.RunA.String() + "?include=enrichments",
		} {
			resp, err := authedRequest("GET", testSrv.URL+"/v1/"+path, key, nil)
			require.NoError(t, err)
			data, err := io.ReadAll(resp.Body)
			require.NoError(t, resp.Body.Close())
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, resp.StatusCode, path)
			require.Contains(t, string(data), ids[0].String(), path)
			if visible {
				require.Contains(t, string(data), `"resolution_decision_id":"`+replacement.String()+`"`, path)
			} else {
				require.NotContains(t, string(data), replacement.String(), path)
			}
		}
	}
	check(token, false)
	check(adminToken, true)
	grant("admin")
	check(token, true)
	_, err = testDB.Pool().Exec(ctx, `UPDATE decisions SET valid_to=now() WHERE org_id=$1 AND id=$2`, uuid.Nil, replacement)
	require.NoError(t, err)
	check(adminToken, false)
	check(token, false)
	_, err = testDB.Pool().Exec(ctx, `UPDATE decisions SET valid_to=NULL WHERE org_id=$1 AND id=$2`, uuid.Nil, replacement)
	require.NoError(t, err)
	_, err = testDB.Pool().Exec(ctx, `INSERT INTO decision_erasures(decision_id,org_id,erased_by,original_hash,erased_hash)
        VALUES($1,$2,'admin','old','erased')`, replacement, uuid.Nil)
	require.NoError(t, err)
	check(adminToken, false)
	check(token, false)
}

//go:build integration

package server_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/authz"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/ratelimit"
	"github.com/ashita-ai/akashi/internal/server"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestReviewedCrossOrgReturns404(t *testing.T) {
	ts := criticalTestServer(t, func(cfg *server.ServerConfig) {
		cfg.SignupEnabled = true
		cfg.SignupRateLimiter = ratelimit.NewMemoryLimiter(100, 100)
	})
	foreign := signupAndGetTokenCritical(t, ts.URL, "Reviews "+uuid.NewString()[:8], "other-reviewer", uuid.NewString()+"@test.com")
	_, ids, ds := seedConflictGroup(t)
	path := "conflicts/" + ids[0].String()
	foreignCall := func(path string, body any) {
		t.Helper()
		resp, err := authedRequest(http.MethodPost, ts.URL+"/v1/"+path, foreign, body)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusNotFound, resp.StatusCode)
	}
	foreignCall(path+"/preview", map[string]any{"winning_decision_id": ds[0]})
	var c model.DecisionConflict
	reviewCall(t, "PATCH", path, map[string]any{"status": "resolved", "review": map[string]any{}}, 200, &c)
	require.NotNil(t, c.ResolutionBatchID)
	foreignCall("resolution-batches/"+c.ResolutionBatchID.String()+"/undo", nil)
	stored, err := testDB.GetConflict(t.Context(), ids[0], uuid.Nil)
	require.NoError(t, err)
	require.Equal(t, "resolved", stored.Status)
}

func TestReviewedReplacementLabelAndSearchState(t *testing.T) {
	ctx := t.Context()
	_, ids, ds := seedConflictGroup(t)
	related, err := testDB.InsertScoredConflict(ctx, model.DecisionConflict{
		OrgID: uuid.Nil, ConflictKind: model.ConflictKindCrossAgent,
		DecisionAID: ds[0], DecisionBID: ds[3], AgentA: "alpha", AgentB: "beta",
		DecisionTypeA: "cache", DecisionTypeB: "cache", OutcomeA: "one", OutcomeB: "two",
	})
	require.NoError(t, err)
	vector := make([]float32, 1024)
	vector[0] = 1
	_, err = testDB.Pool().Exec(ctx, `UPDATE decisions SET embedding=$1 WHERE org_id=$2 AND id=$3`, pgvector.NewVector(vector), uuid.Nil, ds[0])
	require.NoError(t, err)
	path := "conflicts/" + ids[0].String()
	var preview storage.ReviewPreview
	reviewCall(t, "POST", path+"/preview", map[string]any{"replace_both": true}, 200, &preview)
	require.Len(t, preview.Related, 1)
	_, err = testDB.Pool().Exec(ctx, `INSERT INTO conflict_labels(scored_conflict_id,org_id,label,labeled_by)
		VALUES($1,$2,'genuine','independent')`, related, uuid.Nil)
	require.NoError(t, err)
	request := func(status int, c any) {
		t.Helper()
		reviewCall(t, "POST", path+"/adjudicate", map[string]any{
			"outcome": "Combine both approaches", "supersedes": ds[:2],
			"review": map[string]any{"preview_token": preview.Token},
		}, status, c)
	}
	request(409, nil)
	reviewCall(t, "POST", path+"/preview", map[string]any{"replace_both": true}, 200, &preview)
	var c model.DecisionConflict
	request(200, &c)
	require.NotNil(t, c.ResolutionBatchID)
	require.NotNil(t, c.ResolutionDecisionID)
	// Simulate an in-flight delete. Its acknowledgement must never consume
	// the fresh upsert, which should wait for the lease before reindexing.
	var leaseID int64
	require.NoError(t, testDB.Pool().QueryRow(ctx, `UPDATE search_outbox SET locked_until=now()+interval '40 seconds'
		WHERE org_id=$1 AND decision_id=$2 AND operation='delete' RETURNING id`, uuid.Nil, ds[0]).Scan(&leaseID))
	reviewCall(t, "POST", "resolution-batches/"+c.ResolutionBatchID.String()+"/undo", nil, 200, nil)
	var restored, stale, synthesis int
	require.NoError(t, testDB.Pool().QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE decision_id=$2 AND operation='upsert' AND id<>$4 AND locked_until>now()),
			count(*) FILTER (WHERE (decision_id=ANY($3) AND operation='delete') OR (decision_id=$5 AND operation='upsert')),
			count(*) FILTER (WHERE decision_id=$5 AND operation='delete')
		FROM search_outbox WHERE org_id=$1`, uuid.Nil, ds[0], ds[:2], leaseID, *c.ResolutionDecisionID).Scan(&restored, &stale, &synthesis))
	require.Equal(t, 1, restored)
	require.Zero(t, stale)
	require.Equal(t, 1, synthesis)
	label, err := testDB.GetConflictLabel(ctx, related, uuid.Nil)
	require.NoError(t, err)
	require.Equal(t, "independent", label.LabeledBy)
}

func TestReviewedUndoArchivesResolution(t *testing.T) {
	ctx := t.Context()
	_, ids, ds := seedConflictGroup(t)
	var c model.DecisionConflict
	reviewCall(t, "PATCH", "conflicts/"+ids[0].String(), map[string]any{
		"status": "resolved", "resolution_note": "Verified by owner", "winning_decision_id": ds[0], "review": map[string]any{},
	}, 200, &c)
	require.NotNil(t, c.ResolutionBatchID)
	reviewCall(t, "POST", "resolution-batches/"+c.ResolutionBatchID.String()+"/undo", nil, 200, nil)
	var count int
	require.NoError(t, testDB.Pool().QueryRow(ctx, `SELECT count(*) FROM conflict_resolutions
		WHERE org_id=$1 AND conflict_id=$2 AND winning_decision_id=$3 AND resolved_by='admin'
		  AND resolution_note='Verified by owner'`, uuid.Nil, ids[0], ds[0]).Scan(&count))
	require.Equal(t, 1, count)
}

func TestReviewedUndoRejectsUnrelatedSynthesisDependency(t *testing.T) {
	ctx := t.Context()
	_, ids, _ := seedConflictGroup(t)
	var c model.DecisionConflict
	reviewCall(t, "POST", "conflicts/"+ids[0].String()+"/adjudicate", map[string]any{
		"outcome": "Combine both approaches", "review": map[string]any{},
	}, 200, &c)
	require.NotNil(t, c.ResolutionDecisionID)
	require.NotNil(t, c.ResolutionBatchID)
	_, err := testDB.Pool().Exec(ctx, `UPDATE scored_conflicts SET status='resolved', resolution_decision_id=$3
		WHERE org_id=$1 AND id=$2`, uuid.Nil, ids[1], *c.ResolutionDecisionID)
	require.NoError(t, err)
	reviewCall(t, "POST", "resolution-batches/"+c.ResolutionBatchID.String()+"/undo", nil, 409, nil)
	var live bool
	require.NoError(t, testDB.Pool().QueryRow(ctx, `SELECT valid_to IS NULL FROM decisions WHERE org_id=$1 AND id=$2`, uuid.Nil, *c.ResolutionDecisionID).Scan(&live))
	require.True(t, live)
}

func TestReviewedPreviewRejectsStaleWildcardGrant(t *testing.T) {
	_, ids, ds := seedConflictGroup(t)
	name := "reviewer-" + uuid.NewString()[:8]
	createAgent(testSrv.URL, adminToken, name, "Reviewer", "agent", name+"-key")
	agent, err := testDB.GetAgentByAgentID(t.Context(), uuid.Nil, name)
	require.NoError(t, err)
	cache := authz.NewGrantCache(time.Hour)
	t.Cleanup(cache.Close)
	cache.Set(uuid.Nil.String()+":"+agent.ID.String(), nil)
	var token string
	ts := criticalTestServer(t, func(cfg *server.ServerConfig) {
		cfg.GrantCache = cache
		token, _, err = cfg.JWTMgr.IssueToken(agent)
		require.NoError(t, err)
	})
	resp, err := authedRequest(http.MethodPost, ts.URL+"/v1/conflicts/"+ids[0].String()+"/preview", token, map[string]any{"winning_decision_id": ds[0]})
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
}

func TestReviewedUndoRequiresGrantOnEditedMember(t *testing.T) {
	ctx := t.Context()
	_, ids, ds := seedConflictGroup(t)
	for i, id := range ds {
		v := make([]float32, 1024)
		v[i%2] = 1
		_, err := testDB.Pool().Exec(ctx, "UPDATE decisions SET outcome_embedding=$1 WHERE id=$2 AND org_id=$3", pgvector.NewVector(v), id, uuid.Nil)
		require.NoError(t, err)
	}
	path := "conflicts/" + ids[0].String()
	var preview storage.ReviewPreview
	reviewCall(t, "POST", path+"/preview", map[string]any{"winning_decision_id": ds[0]}, 200, &preview)
	require.Len(t, preview.Related, 1)
	var c model.DecisionConflict
	reviewCall(t, "PATCH", path, map[string]any{"status": "resolved", "winning_decision_id": ds[0], "cascade": true, "review": map[string]any{"preview_token": preview.Token}}, 200, &c)
	require.NotNil(t, c.ResolutionBatchID)

	// Simulate a corrected decision link with stale denormalized agent data.
	third := traceDecisionCritical(t, testSrv.URL, adminToken, "separate-owner", "cache_"+uuid.NewString()[:8], "Use a cache per node")
	_, err := testDB.Pool().Exec(ctx, "UPDATE scored_conflicts SET decision_b_id=$1,decision_a_id=$4 WHERE org_id=$2 AND id=$3", third, uuid.Nil, ids[1], ds[2])
	require.NoError(t, err)
	grants := map[string]bool{"alpha": true, "beta": true}
	history, err := testDB.ReviewHistory(ctx, uuid.Nil, "admin", grants)
	require.NoError(t, err)
	for _, item := range history {
		require.NotEqual(t, *c.ResolutionBatchID, item.ID)
	}
	_, err = testDB.UndoReview(ctx, uuid.Nil, *c.ResolutionBatchID, "admin", grants, storage.MutationAuditEntry{})
	require.ErrorIs(t, err, storage.ErrReviewAccess)
	stored, err := testDB.GetConflict(ctx, ids[0], uuid.Nil)
	require.NoError(t, err)
	require.Equal(t, "resolved", stored.Status)
}

func TestReviewedUndoBusyLabel(t *testing.T) {
	ctx := t.Context()
	_, ids, _ := seedConflictGroup(t)
	var c model.DecisionConflict
	reviewCall(t, "PATCH", "conflicts/"+ids[0].String(), map[string]any{"status": "false_positive", "review": map[string]any{}}, 200, &c)
	require.NotNil(t, c.ResolutionBatchID)
	tx, err := testDB.Pool().Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, "SELECT scored_conflict_id FROM conflict_labels WHERE org_id=$1 AND scored_conflict_id=$2 FOR UPDATE", uuid.Nil, ids[0])
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
	target := "resolution-batches/" + c.ResolutionBatchID.String() + "/undo"
	reviewCall(t, "POST", target, nil, 409, nil)
	require.NoError(t, tx.Rollback(ctx))
	reviewCall(t, "POST", target, nil, 200, nil)
}

func TestReviewedReplacementRetiresExactlyBothOriginals(t *testing.T) {
	_, ids, ds := seedConflictGroup(t)
	var preview storage.ReviewPreview
	reviewCall(t, "POST", "conflicts/"+ids[0].String()+"/preview", map[string]any{"replace_both": true}, 200, &preview)
	for _, supersedes := range [][]uuid.UUID{nil, {ds[0]}, {ds[1], ds[1]}} {
		_, _, err := testDB.CreateTraceAndAdjudicateConflictTx(t.Context(), storage.CreateTraceParams{
			AgentID: "admin", OrgID: uuid.Nil, Decision: model.Decision{DecisionType: "reconciliation", Outcome: "Reconcile both", Confidence: 1},
		}, storage.AdjudicateConflictInTraceParams{
			Review:     &storage.ResolutionReview{ID: uuid.New(), Replace: true, Token: preview.Token},
			ResolvedBy: "admin", ConflictID: ids[0], SupersedesIDs: supersedes,
		})
		require.ErrorIs(t, err, storage.ErrSupersededDecisionNotInConflict)
	}
}

func TestLegacyAdjudicateChecksRelatedGrants(t *testing.T) {
	ctx := t.Context()
	_, ids, ds := seedConflictGroup(t)
	reviewer := "resolver-" + uuid.NewString()[:8]
	createAgent(testSrv.URL, adminToken, reviewer, "Resolver", "agent", reviewer+"-key")
	token := getToken(testSrv.URL, reviewer, reviewer+"-key")
	grant := func(agent string) {
		t.Helper()
		reviewCall(t, "POST", "grants", map[string]any{
			"grantee_agent_id": reviewer, "resource_type": "agent_traces", "resource_id": agent, "permission": "read",
		}, 201, nil)
	}
	grant("alpha")
	grant("beta")
	owner := "extra-owner-" + uuid.NewString()[:8]
	third := traceDecisionCritical(t, testSrv.URL, adminToken, owner, "cache_"+uuid.NewString()[:8], "Use a cache per node")
	related, err := testDB.InsertScoredConflict(ctx, model.DecisionConflict{
		OrgID: uuid.Nil, ConflictKind: model.ConflictKindCrossAgent,
		DecisionAID: ds[0], DecisionBID: third, AgentA: "alpha", AgentB: owner,
		DecisionTypeA: "cache", DecisionTypeB: "cache", OutcomeA: "one", OutcomeB: "two",
	})
	require.NoError(t, err)
	resolve := func(status int) {
		t.Helper()
		resp, err := authedRequest("POST", testSrv.URL+"/v1/conflicts/"+ids[0].String()+"/adjudicate", token, map[string]any{
			"outcome": "Synthesize the original choices", "supersedes": ds[:2],
		})
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, status, resp.StatusCode)
	}
	resolve(403)
	for _, id := range []uuid.UUID{ids[0], related} {
		c, err := testDB.GetConflict(ctx, id, uuid.Nil)
		require.NoError(t, err)
		require.Equal(t, "open", c.Status)
	}
	grant(owner)
	resolve(200)
	c, err := testDB.GetConflict(ctx, related, uuid.Nil)
	require.NoError(t, err)
	require.Equal(t, "resolved", c.Status)
}

func TestLegacyCascadeIgnoresUnrelatedMember(t *testing.T) {
	ctx := t.Context()
	group, ids, ds := seedConflictGroup(t)
	third := traceDecisionCritical(t, testSrv.URL, adminToken, "another-owner", "cache_"+uuid.NewString()[:8], "Use a separate cache")
	for i, id := range []uuid.UUID{ds[0], ds[1], ds[2], ds[3], third} {
		v := make([]float32, 1024)
		if i == 1 || i == 3 || i == 4 {
			v[1] = 1
		} else {
			v[0] = 1
		}
		_, err := testDB.Pool().Exec(ctx, "UPDATE decisions SET outcome_embedding=$1 WHERE id=$2 AND org_id=$3", pgvector.NewVector(v), id, uuid.Nil)
		require.NoError(t, err)
	}
	// A malformed historical member can point outside the group pair.
	_, err := testDB.Pool().Exec(ctx, "UPDATE scored_conflicts SET decision_b_id=$1,decision_a_id=$4 WHERE org_id=$2 AND id=$3", third, uuid.Nil, ids[1], ds[2])
	require.NoError(t, err)
	reviewCall(t, "PATCH", "conflict-groups/"+group.String()+"/resolve", map[string]any{"status": "false_positive"}, 404, nil)
	reviewCall(t, "PATCH", "conflicts/"+ids[0].String(), map[string]any{"status": "resolved", "winning_decision_id": ds[0]}, 200, nil)
	c, err := testDB.GetConflict(ctx, ids[1], uuid.Nil)
	require.NoError(t, err)
	require.Equal(t, "open", c.Status)
}

func TestReviewedReopenedConflictUsesDecisionOwners(t *testing.T) {
	ctx := t.Context()
	_, ids, ds := seedConflictGroup(t)
	// Older imports could sort agent names independently of decision IDs.
	_, err := testDB.Pool().Exec(ctx, `UPDATE scored_conflicts SET agent_a=agent_b, agent_b=agent_a WHERE org_id=$1 AND id=$2`, uuid.Nil, ids[0])
	require.NoError(t, err)
	reviewCall(t, "PATCH", "conflicts/"+ids[0].String(), map[string]any{"status": "resolved", "winning_decision_id": ds[0], "review": map[string]any{}}, 200, nil)
	res, err := testDB.GetConflictResolution(ctx, ids[0], uuid.Nil)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, "alpha", res.WinningAgent)
	require.Equal(t, "beta", res.LosingAgent)
}

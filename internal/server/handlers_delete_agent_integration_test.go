//go:build !lite && integration

package server_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/server"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestHandleDeleteAgent_BlockedByErasureEvidence(t *testing.T) {
	ctx := t.Context()
	agentID := "blocked-delete-" + uuid.NewString()[:8]
	key := uuid.NewString()
	createAgent(testSrv.URL, adminToken, agentID, agentID, "agent", key)
	_, decision, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{
		OrgID: uuid.Nil, AgentID: agentID,
		Decision: model.Decision{DecisionType: "policy", Outcome: "sensitive", Confidence: 0.9},
	})
	require.NoError(t, err)
	_, err = testDB.EraseDecision(ctx, decision.OrgID, decision.ID, "private reason", "admin", nil)
	require.NoError(t, err)

	resp, err := authedRequest(http.MethodDelete, testSrv.URL+"/v1/agents/"+agentID, adminToken, nil)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var result model.APIError
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	require.Equal(t, model.ErrCodeConflict, result.Error.Code)
	require.Contains(t, result.Error.Message, "erasure")
	require.NotContains(t, result.Error.Message, "private reason")

	// Re-authenticate rather than relying on a token issued before the attempt.
	require.NotEmpty(t, getToken(testSrv.URL, agentID, key))
	var logged bool
	err = testDB.Pool().QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM deletion_log WHERE org_id=$1 AND trigger='gdpr' AND criteria->>'agent_id'=$2)
		    OR EXISTS (SELECT 1 FROM mutation_audit_log WHERE org_id=$1 AND operation='delete_agent' AND resource_id=$2)`,
		decision.OrgID, agentID).Scan(&logged)
	require.NoError(t, err)
	require.False(t, logged, "a rejected deletion must not be recorded as successful")

	// The conflict response itself would reveal the agent and its erasure
	// history to another organization. Preserve the ordinary not-found path.
	ts := criticalTestServer(t, func(cfg *server.ServerConfig) {
		cfg.SignupEnabled = true
		cfg.EnableDestructiveDelete = true
	})
	suffix := uuid.NewString()[:8]
	other := signupAndGetTokenCritical(t, ts.URL, "Other "+suffix, "owner-"+suffix, suffix+"@test.com")
	foreign, err := authedRequest(http.MethodDelete, ts.URL+"/v1/agents/"+agentID, other, nil)
	require.NoError(t, err)
	defer func() { _ = foreign.Body.Close() }()
	require.Equal(t, http.StatusNotFound, foreign.StatusCode)
}

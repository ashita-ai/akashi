//go:build integration

package server_test

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
)

func TestDecisionConflictSignalsRespectGrants(t *testing.T) {
	suffix := uuid.NewString()[:8]
	owner, peer, kind := "owner-"+suffix, "peer-"+suffix, "signals_"+suffix
	createAgent(testSrv.URL, adminToken, owner, "Owner", "agent", owner+"-key")
	createAgent(testSrv.URL, adminToken, peer, "Peer", "agent", peer+"-key")
	token := getToken(testSrv.URL, owner, owner+"-key")
	a := traceDecisionCritical(t, testSrv.URL, token, owner, kind, "Select local cache")
	b := traceDecisionCritical(t, testSrv.URL, getToken(testSrv.URL, peer, peer+"-key"), peer, kind, "Select remote cache")
	require.NoError(t, testBuf.FlushNow(t.Context()))
	pair, err := testDB.InsertScoredConflict(t.Context(), model.DecisionConflict{
		ConflictKind: model.ConflictKindCrossAgent, DecisionAID: a, DecisionBID: b,
		AgentA: owner, AgentB: peer, DecisionTypeA: kind, DecisionTypeB: kind,
		OutcomeA: "Select local cache", OutcomeB: "Select remote cache", Status: "open",
	})
	require.NoError(t, err)

	detail := func(auth string) model.Decision {
		t.Helper()
		resp, err := authedRequest("GET", testSrv.URL+"/v1/decisions/"+a.String(), auth, nil)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		assert.NotContains(t, string(body), b.String())
		var envelope struct {
			Data model.Decision `json:"data"`
		}
		require.NoError(t, json.Unmarshal(body, &envelope))
		require.Equal(t, a, envelope.Data.ID)
		return envelope.Data
	}
	check := func() {
		t.Helper()
		for _, format := range []string{"full", "concise"} {
			resp, err := authedRequest("POST", testSrv.URL+"/v1/check", token, model.CheckRequest{
				DecisionType: kind, Query: "cache", Format: format,
			})
			require.NoError(t, err)
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
			assert.NotContains(t, string(body), b.String())
			assert.NotContains(t, string(body), peer)
			assert.NotContains(t, string(body), "remote cache")
			assert.NotContains(t, string(body), "precedent_ref_hint")
			var envelope struct {
				Data model.CheckResponse `json:"data"`
			}
			require.NoError(t, json.Unmarshal(body, &envelope))
			require.Len(t, envelope.Data.Decisions, 1)
			assert.False(t, envelope.Data.ConflictsUnavailable)
			assert.Empty(t, envelope.Data.Conflicts)
			assert.Zero(t, envelope.Data.Decisions[0].ConflictCount)
			assert.Zero(t, envelope.Data.Decisions[0].ConflictFate)
		}
	}
	assert.Equal(t, 1, detail(adminToken).ConflictCount)
	assert.Zero(t, detail(token).ConflictCount)
	check()
	resp, err := authedRequest("PATCH", testSrv.URL+"/v1/conflicts/"+pair.String(), adminToken,
		model.ConflictStatusUpdate{Status: "resolved", WinningDecisionID: &b})
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, 1, detail(adminToken).ConflictFate.Lost)
	assert.Zero(t, detail(token).ConflictFate)
	check()

	// A grant to both sides restores the loss signal. The private winner
	// pointer must not become a new field on decision detail.
	grant, err := authedRequest("POST", testSrv.URL+"/v1/grants", adminToken, model.CreateGrantRequest{
		GranteeAgentID: owner, ResourceType: "agent_traces", ResourceID: &peer, Permission: "read",
	})
	require.NoError(t, err)
	_ = grant.Body.Close()
	require.Equal(t, http.StatusCreated, grant.StatusCode)
	assert.Equal(t, 1, detail(token).ConflictFate.Lost)
}

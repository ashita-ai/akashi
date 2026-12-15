//go:build integration

package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/ratelimit"
	"github.com/ashita-ai/akashi/internal/server"
	"github.com/ashita-ai/akashi/internal/storage"
)

func signupOrgForSupersedesTest(t *testing.T, baseURL, orgName, agentID, email string) (orgID uuid.UUID, token string) {
	t.Helper()
	body, err := json.Marshal(model.SignupRequest{
		OrgName: orgName,
		AgentID: agentID,
		Email:   email,
	})
	require.NoError(t, err)
	resp, err := http.Post(baseURL+"/auth/signup", "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var result struct {
		Data model.SignupResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(data, &result))
	return result.Data.OrgID, getToken(baseURL, agentID, result.Data.APIKey)
}

func TestSupersedesSuggestions_LifecycleAndGrants(t *testing.T) {
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	ownerAgent := "sup-owner-" + suffix
	otherAgent := "sup-other-" + suffix
	readerAgent := "sup-reader-" + suffix

	createAgent(testSrv.URL, adminToken, ownerAgent, "Supersedes Owner", "agent", ownerAgent+"-key")
	createAgent(testSrv.URL, adminToken, otherAgent, "Supersedes Other", "agent", otherAgent+"-key")
	createAgent(testSrv.URL, adminToken, readerAgent, "Supersedes Reader", "reader", readerAgent+"-key")

	ownerToken := getToken(testSrv.URL, ownerAgent, ownerAgent+"-key")
	otherToken := getToken(testSrv.URL, otherAgent, otherAgent+"-key")
	readerToken := getToken(testSrv.URL, readerAgent, readerAgent+"-key")

	// Trace two decision pairs owned by ownerAgent: one to confirm, one to dismiss.
	oldConfirm := traceDecisionCritical(t, testSrv.URL, ownerToken, ownerAgent, "architecture", "Use Redis v6")
	newConfirm := traceDecisionCritical(t, testSrv.URL, ownerToken, ownerAgent, "architecture", "Use Redis v7")

	oldDismiss := traceDecisionCritical(t, testSrv.URL, ownerToken, ownerAgent, "architecture", "Use JSON logs")
	newDismiss := traceDecisionCritical(t, testSrv.URL, ownerToken, ownerAgent, "architecture", "Use structured JSON logs")

	conf := float32(0.91)
	_, err := testDB.InsertSupersedesSuggestion(ctx, storage.SupersedesSuggestionInsert{
		OrgID:         uuid.Nil,
		SupersedingID: newConfirm,
		SupersededID:  oldConfirm,
		SuggestedBy:   "detector:same_agent_same_ticket",
		Confidence:    &conf,
		Reason:        "same topic refinement",
	})
	require.NoError(t, err)
	_, err = testDB.InsertSupersedesSuggestion(ctx, storage.SupersedesSuggestionInsert{
		OrgID:         uuid.Nil,
		SupersedingID: newDismiss,
		SupersededID:  oldDismiss,
		SuggestedBy:   "detector:same_agent_same_ticket",
		Confidence:    &conf,
		Reason:        "possible refinement",
	})
	require.NoError(t, err)

	listSuggestions := func(token string) []model.SupersedesSuggestion {
		resp, reqErr := authedRequest(http.MethodGet, testSrv.URL+"/v1/supersedes-suggestions?limit=100", token, nil)
		require.NoError(t, reqErr)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var out struct {
			Data []model.SupersedesSuggestion `json:"data"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		require.NotNil(t, out.Data)
		return out.Data
	}

	// A link to an older change must survive the first-page cutoff.
	focusURL := fmt.Sprintf("%s/v1/supersedes-suggestions?limit=1&focus=%s,%s", testSrv.URL, newConfirm, oldConfirm)
	focused, err := authedRequest(http.MethodGet, focusURL, ownerToken, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, focused.StatusCode)
	var result struct {
		Data []model.SupersedesSuggestion `json:"data"`
	}
	require.NoError(t, json.NewDecoder(focused.Body).Decode(&result))
	_ = focused.Body.Close()
	require.Len(t, result.Data, 1)
	assert.Equal(t, newConfirm, result.Data[0].SupersedingID)
	invisible, err := authedRequest(http.MethodGet, focusURL, otherToken, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, invisible.StatusCode)
	require.NoError(t, json.NewDecoder(invisible.Body).Decode(&result))
	_ = invisible.Body.Close()
	assert.Empty(t, result.Data)
	invalid, err := authedRequest(http.MethodGet, testSrv.URL+"/v1/supersedes-suggestions?focus=invalid", ownerToken, nil)
	require.NoError(t, err)
	_ = invalid.Body.Close()
	assert.Equal(t, http.StatusBadRequest, invalid.StatusCode)

	// Owner sees both suggestions with populated display metadata.
	ownerList := listSuggestions(ownerToken)
	var foundConfirm, foundDismiss bool
	for _, s := range ownerList {
		if s.SupersedingID == newConfirm && s.SupersededID == oldConfirm {
			foundConfirm = true
			assert.Equal(t, ownerAgent, s.SupersedingAgentID)
			assert.Equal(t, ownerAgent, s.SupersededAgentID)
			assert.Equal(t, "Use Redis v7", s.SupersedingOutcome)
			assert.Equal(t, "Use Redis v6", s.SupersededOutcome)
		}
		if s.SupersedingID == newDismiss && s.SupersededID == oldDismiss {
			foundDismiss = true
		}
	}
	assert.True(t, foundConfirm, "owner must see pending confirm suggestion")
	assert.True(t, foundDismiss, "owner must see pending dismiss suggestion")

	// Ungranted agent and ungranted reader do NOT see ownerAgent's suggestions.
	for _, s := range listSuggestions(otherToken) {
		assert.NotEqual(t, newConfirm, s.SupersedingID)
		assert.NotEqual(t, newDismiss, s.SupersedingID)
	}
	for _, s := range listSuggestions(readerToken) {
		assert.NotEqual(t, newConfirm, s.SupersedingID)
		assert.NotEqual(t, newDismiss, s.SupersedingID)
	}

	// Reader cannot call confirm or dismiss (RBAC writeRole -> 403).
	resp, err := authedRequest(http.MethodPost,
		fmt.Sprintf("%s/v1/supersedes-suggestions/%s/%s/confirm", testSrv.URL, newConfirm, oldConfirm),
		readerToken, nil)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)

	resp, err = authedRequest(http.MethodPost,
		fmt.Sprintf("%s/v1/supersedes-suggestions/%s/%s/dismiss", testSrv.URL, newDismiss, oldDismiss),
		readerToken, nil)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)

	// Ungranted agent gets 404 (not 403) on confirm and dismiss.
	resp, err = authedRequest(http.MethodPost,
		fmt.Sprintf("%s/v1/supersedes-suggestions/%s/%s/confirm", testSrv.URL, newConfirm, oldConfirm),
		otherToken, nil)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	resp, err = authedRequest(http.MethodPost,
		fmt.Sprintf("%s/v1/supersedes-suggestions/%s/%s/dismiss", testSrv.URL, newDismiss, oldDismiss),
		otherToken, nil)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	// Owner confirms suggestion -> 200 with status="confirmed".
	resp, err = authedRequest(http.MethodPost,
		fmt.Sprintf("%s/v1/supersedes-suggestions/%s/%s/confirm", testSrv.URL, newConfirm, oldConfirm),
		ownerToken, nil)
	require.NoError(t, err)
	var confirmOut struct {
		Data struct {
			Status        string    `json:"status"`
			SupersedingID uuid.UUID `json:"superseding_id"`
			SupersededID  uuid.UUID `json:"superseded_id"`
		} `json:"data"`
	}
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&confirmOut))
	_ = resp.Body.Close()
	assert.Equal(t, "confirmed", confirmOut.Data.Status)
	assert.Equal(t, newConfirm, confirmOut.Data.SupersedingID)
	assert.Equal(t, oldConfirm, confirmOut.Data.SupersededID)

	// Re-confirming returns 404.
	resp, err = authedRequest(http.MethodPost,
		fmt.Sprintf("%s/v1/supersedes-suggestions/%s/%s/confirm", testSrv.URL, newConfirm, oldConfirm),
		ownerToken, nil)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	// Owner dismisses suggestion -> 200 with status="dismissed".
	resp, err = authedRequest(http.MethodPost,
		fmt.Sprintf("%s/v1/supersedes-suggestions/%s/%s/dismiss", testSrv.URL, newDismiss, oldDismiss),
		ownerToken, nil)
	require.NoError(t, err)
	var dismissOut struct {
		Data struct {
			Status        string    `json:"status"`
			SupersedingID uuid.UUID `json:"superseding_id"`
			SupersededID  uuid.UUID `json:"superseded_id"`
		} `json:"data"`
	}
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&dismissOut))
	_ = resp.Body.Close()
	assert.Equal(t, "dismissed", dismissOut.Data.Status)
	assert.Equal(t, newDismiss, dismissOut.Data.SupersedingID)
	assert.Equal(t, oldDismiss, dismissOut.Data.SupersededID)

	// Re-dismissing returns 404.
	resp, err = authedRequest(http.MethodPost,
		fmt.Sprintf("%s/v1/supersedes-suggestions/%s/%s/dismiss", testSrv.URL, newDismiss, oldDismiss),
		ownerToken, nil)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestSupersedesSuggestions_CrossOrgReturns404(t *testing.T) {
	ctx := context.Background()
	ts := criticalTestServer(t, func(cfg *server.ServerConfig) {
		cfg.SignupEnabled = true
		cfg.SignupRateLimiter = ratelimit.NewMemoryLimiter(100, 100)
	})

	orgAID, orgAToken := signupOrgForSupersedesTest(t, ts.URL,
		"SupOrgA "+uuid.NewString()[:4],
		"sup-org-a-admin",
		"sup-org-a-"+uuid.NewString()[:6]+"@test.com")
	_, orgBToken := signupOrgForSupersedesTest(t, ts.URL,
		"SupOrgB "+uuid.NewString()[:4],
		"sup-org-b-admin",
		"sup-org-b-"+uuid.NewString()[:6]+"@test.com")

	dOld := traceDecisionCritical(t, ts.URL, orgAToken, "sup-org-a-admin", "architecture", "Org A v1")
	dNew := traceDecisionCritical(t, ts.URL, orgAToken, "sup-org-a-admin", "architecture", "Org A v2")

	_, err := testDB.InsertSupersedesSuggestion(ctx, storage.SupersedesSuggestionInsert{
		OrgID:         orgAID,
		SupersedingID: dNew,
		SupersededID:  dOld,
		SuggestedBy:   "detector:same_agent_same_ticket",
		Reason:        "org A suggestion",
	})
	require.NoError(t, err)

	// Org B's list must not include Org A's suggestion.
	listResp, err := authedRequest(http.MethodGet, ts.URL+"/v1/supersedes-suggestions", orgBToken, nil)
	require.NoError(t, err)
	defer func() { _ = listResp.Body.Close() }()
	require.Equal(t, http.StatusOK, listResp.StatusCode)
	var listOut struct {
		Data []model.SupersedesSuggestion `json:"data"`
	}
	require.NoError(t, json.NewDecoder(listResp.Body).Decode(&listOut))
	assert.Empty(t, listOut.Data, "org B must not see org A's supersedes suggestions")

	// Org B must get 404 (not 403) when attempting to confirm or dismiss Org A's suggestion.
	confirmResp, err := authedRequest(http.MethodPost,
		fmt.Sprintf("%s/v1/supersedes-suggestions/%s/%s/confirm", ts.URL, dNew, dOld),
		orgBToken, nil)
	require.NoError(t, err)
	_ = confirmResp.Body.Close()
	assert.Equal(t, http.StatusNotFound, confirmResp.StatusCode, "cross-org confirm must return 404")

	dismissResp, err := authedRequest(http.MethodPost,
		fmt.Sprintf("%s/v1/supersedes-suggestions/%s/%s/dismiss", ts.URL, dNew, dOld),
		orgBToken, nil)
	require.NoError(t, err)
	_ = dismissResp.Body.Close()
	assert.Equal(t, http.StatusNotFound, dismissResp.StatusCode, "cross-org dismiss must return 404")

	// Org A's suggestion must remain pending and visible to Org A.
	listRespA, err := authedRequest(http.MethodGet, ts.URL+"/v1/supersedes-suggestions", orgAToken, nil)
	require.NoError(t, err)
	defer func() { _ = listRespA.Body.Close() }()
	require.Equal(t, http.StatusOK, listRespA.StatusCode)
	var listOutA struct {
		Data []model.SupersedesSuggestion `json:"data"`
	}
	require.NoError(t, json.NewDecoder(listRespA.Body).Decode(&listOutA))
	require.Len(t, listOutA.Data, 1)
	assert.Equal(t, dNew, listOutA.Data[0].SupersedingID)
	assert.Equal(t, dOld, listOutA.Data[0].SupersededID)
}

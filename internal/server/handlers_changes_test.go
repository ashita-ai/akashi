//go:build integration

package server_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/ratelimit"
	"github.com/ashita-ai/akashi/internal/server"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestDailyChangesVisibility(t *testing.T) {
	ts := criticalTestServer(t, func(cfg *server.ServerConfig) {
		cfg.SignupEnabled = true
		cfg.SignupRateLimiter = ratelimit.NewMemoryLimiter(100, 100)
	})
	signup := func(agent string) string {
		name := "daily-" + uuid.NewString()[:8]
		return signupAndGetTokenCritical(t, ts.URL, name, agent, name+"@test.com")
	}
	owner, other := signup("owner-a"), signup("owner-b")
	id := traceDecisionCritical(t, ts.URL, owner, "owner-a", "daily-test", "Only our readers should see this")
	endpoint := ts.URL + "/v1/changes?"
	now := time.Now().UTC()
	bounds := "from=" + now.Add(-time.Hour).Format(time.RFC3339) + "&to=" + now.Add(24*time.Hour).Format(time.RFC3339)
	get := func(token, query string) storage.DailyChanges {
		resp, err := authedRequest("GET", endpoint+query, token, nil)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, resp.Header.Get("Cache-Control"), "no-store")
		var result struct {
			Data storage.DailyChanges `json:"data"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
		require.NotNil(t, result.Data.Changes)
		return result.Data
	}
	got := get(owner, bounds)
	require.Len(t, got.Changes, 1)
	assert.Equal(t, id, got.Changes[0].Decision.ID)
	assert.Empty(t, get(other, bounds).Changes)
	assert.Empty(t, get(owner, bounds+"&project=unknown").Changes)
	for _, query := range []string{"", "from=nope&to=2026-01-02T00:00:00Z", "from=2026-01-01T00:00:00Z", "from=2026-01-01T00:00:00Z&to=2026-01-03T00:00:00Z", "from=2026-01-02T00:00:00Z&to=2026-01-01T00:00:00Z", "from=2026-01-01T00:00:00Z&to=2026-01-01T00:00:00Z"} {
		resp, err := authedRequest("GET", endpoint+query, owner, nil)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, query)
	}
}

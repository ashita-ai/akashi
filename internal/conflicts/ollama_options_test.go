//go:build !lite

package conflicts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOllamaJudgeWireOptions(t *testing.T) {
	for _, disable := range []bool{false, true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			if disable {
				assert.Equal(t, false, body["think"])
			} else {
				assert.NotContains(t, body, "think")
			}
			_, _ = w.Write([]byte(`{"message":{"content":"RELATIONSHIP: unrelated\nEXPLANATION: Different subjects."}}`))
		}))
		judge := NewOllamaJudge(OllamaJudgeOptions{URL: srv.URL, Model: "judge", DisableThinking: disable})
		require.NoError(t, judge.Warmup(t.Context()))
		_, err := judge.Validate(t.Context(), ValidateInput{OutcomeA: "a", OutcomeB: "b"})
		srv.Close()
		require.NoError(t, err)
	}
}

func TestOllamaJudgeDeadline(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	judge := NewOllamaJudge(OllamaJudgeOptions{URL: srv.URL, Model: "judge", Timeout: 30 * time.Millisecond})
	_, err := judge.Validate(t.Context(), ValidateInput{OutcomeA: "a", OutcomeB: "b"})
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

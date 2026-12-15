//go:build integration

package server_test

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/server"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/service/embedding"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestSessionHookRechecksPastRulings(t *testing.T) {
	ctx := t.Context()
	project := "resume-" + uuid.NewString()[:10]
	log := slog.New(slog.DiscardHandler)
	svc := decisions.New(testDB, embedding.NewNoopProvider(3), nil, log, nil)
	h := server.NewHandlers(server.HandlersDeps{DB: testDB, DecisionSvc: svc, Logger: log})
	summary := func(ctx context.Context) string {
		t.Helper()
		raw := fmt.Sprintf(`{"repo_url":"https://example.invalid/team/%s.git"}`, project)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/hooks/session-start", strings.NewReader(raw))
		out := httptest.NewRecorder()
		h.HandleHookSessionStart(out, req)
		require.Equal(t, http.StatusOK, out.Code)
		return out.Body.String()
	}
	require.Contains(t, summary(ctx), "0 recent decisions")
	_, d, err := testDB.CreateTraceTx(ctx, storage.CreateTraceParams{
		OrgID: uuid.Nil, AgentID: "test-agent",
		Decision: model.Decision{AgentContext: map[string]any{"client": map[string]any{"project": project}}, DecisionType: "architecture", Outcome: "Cache reports for an hour.", Confidence: 0.99},
	})
	require.NoError(t, err)
	require.Contains(t, summary(ctx), "99% confidence")
	_, err = testDB.CreateAssessment(ctx, uuid.Nil, model.DecisionAssessment{
		DecisionID: d.ID, AssessorAgentID: "test-agent", Outcome: model.AssessmentIncorrect, Source: model.AssessmentSourceManual,
	})
	require.NoError(t, err)
	corrected := summary(ctx)
	require.Contains(t, corrected, "assessed incorrect")
	require.NotContains(t, corrected, "99% confidence")
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	require.Contains(t, summary(stopped), "Some history could not be loaded")
}

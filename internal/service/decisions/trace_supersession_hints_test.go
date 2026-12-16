package decisions

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

type stubSupersessionHintStore struct {
	storage.Store
	recent  []model.Decision
	visible map[uuid.UUID]bool
}

func (s *stubSupersessionHintStore) GetDecisionsByAgent(_ context.Context, _ uuid.UUID, _ string, _, _ int, _, _ *time.Time) ([]model.Decision, int, error) {
	return s.recent, len(s.recent), nil
}

func (s *stubSupersessionHintStore) PrecedentExists(_ context.Context, _, id uuid.UUID, _ map[string]bool) (bool, error) {
	return s.visible[id], nil
}

func TestDetectTraceSupersessionWarnings_SameAgentRapidRevision(t *testing.T) {
	orgID := uuid.Nil
	projStillLife := "still_life"
	projSite := "ashita-ai.github.io"
	priorPreviewID := uuid.New()
	priorPlanID := uuid.New()
	now := time.Now().UTC()

	svc := &Service{
		db: &stubSupersessionHintStore{
			recent: []model.Decision{
				{
					ID:              priorPreviewID,
					AgentID:         "codex-mcp-client",
					Project:         &projStillLife,
					DecisionType:    "design",
					Outcome:         "Replaced only the Desktop Gravity Preview. Vocal cuts abruptly in and out at 98.665-99.559 s through UADx Woodrow 55 with parallel dry vocal. Artist review pending.",
					TransactionTime: now.Add(-7 * time.Minute),
				},
				{
					ID:              priorPlanID,
					AgentID:         "codex-mcp-client",
					Project:         &projSite,
					DecisionType:    "content_review",
					Outcome:         "Keep four private winter drafts. Promote Who Came Second? with independent branches and legal ties, end Jan 12 with CPython.",
					TransactionTime: now.Add(-3 * time.Minute),
				},
			},
		},
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	// 1. Same-agent Gravity Preview update 7m later triggers revision warning.
	w1 := svc.detectTraceSupersessionWarnings(context.Background(), orgID, TraceInput{AgentID: "codex-mcp-client"}, model.Decision{
		ID:              uuid.New(),
		AgentID:         "codex-mcp-client",
		Project:         &projStillLife,
		DecisionType:    "design",
		Outcome:         "Updated only the Desktop Gravity Preview. Kept Pigments and Woodrow with parallel Little AlterBoy into Devil-Loc Deluxe. Artist review pending.",
		TransactionTime: now,
	}, nil)
	require.Len(t, w1, 1)
	assert.Contains(t, w1[0], "supersedes_id="+priorPreviewID.String())

	// 2. Same-agent shelving "Who Came Second?" 3m later triggers revision warning across types.
	w2 := svc.detectTraceSupersessionWarnings(context.Background(), orgID, TraceInput{AgentID: "codex-mcp-client"}, model.Decision{
		ID:              uuid.New(),
		AgentID:         "codex-mcp-client",
		Project:         &projSite,
		DecisionType:    "planning",
		Outcome:         "Shelved Who Came Second? in private notes, cleared January 5 and paused the Dec 29 rewrite for discussion.",
		TransactionTime: now,
	}, nil)
	require.Len(t, w2, 1)
	assert.Contains(t, w2[0], "supersedes_id="+priorPlanID.String())

	// 3. Unrelated decision in same project triggers NO warning.
	w3 := svc.detectTraceSupersessionWarnings(context.Background(), orgID, TraceInput{AgentID: "codex-mcp-client"}, model.Decision{
		ID:              uuid.New(),
		AgentID:         "codex-mcp-client",
		Project:         &projStillLife,
		DecisionType:    "architecture",
		Outcome:         "Configured automated FLAC loudness verification in CI pipeline.",
		TransactionTime: now,
	}, nil)
	assert.Empty(t, w3)

	// 4. Explicit supersedes_id or auto-hook source suppresses warnings.
	w4 := svc.detectTraceSupersessionWarnings(context.Background(), orgID, TraceInput{
		AgentID:      "codex-mcp-client",
		SupersedesID: &priorPreviewID,
	}, model.Decision{
		ID:              uuid.New(),
		AgentID:         "codex-mcp-client",
		Project:         &projStillLife,
		Outcome:         "Updated only the Desktop Gravity Preview.",
		TransactionTime: now,
	}, nil)
	assert.Empty(t, w4)

	w5 := svc.detectTraceSupersessionWarnings(context.Background(), orgID, TraceInput{
		AgentID:      "codex-mcp-client",
		AgentContext: map[string]any{"source": "auto-hook"},
	}, model.Decision{
		ID:              uuid.New(),
		AgentID:         "codex-mcp-client",
		Project:         &projStillLife,
		Outcome:         "Updated only the Desktop Gravity Preview. Kept Pigments and Woodrow. Artist review pending.",
		TransactionTime: now,
	}, nil)
	assert.Empty(t, w5)
}

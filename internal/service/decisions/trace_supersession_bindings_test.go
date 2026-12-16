//go:build !lite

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

type stubBindingSupersessionStore struct {
	stubSupersessionHintStore
	conflicting []storage.ConflictingBinding
}

func (s *stubBindingSupersessionStore) FindConflictingBindings(_ context.Context, _, _ uuid.UUID, _ []model.Binding) ([]storage.ConflictingBinding, error) {
	return s.conflicting, nil
}

func TestDetectTraceSupersessionWarnings_Bindings(t *testing.T) {
	orgID := uuid.Nil
	curID := uuid.New()
	sameAgentPriorID := uuid.New()
	visibleOtherID := uuid.New()
	hiddenOtherID := uuid.New()
	proseOtherID := uuid.New()
	proj := "mono"

	bindSSM := model.Binding{Parameter: "byoc.ssm.default-parameter-tier", Value: "unchanged (per-request Tier=Intelligent-Tiering)"}
	require.NoError(t, bindSSM.Canonicalize())
	bindWire := model.Binding{Parameter: "seedwire.WireVersion8", Value: "PLAN with matviews declaration (lane F)"}
	require.NoError(t, bindWire.Canonicalize())

	store := &stubBindingSupersessionStore{
		stubSupersessionHintStore: stubSupersessionHintStore{
			visible: map[uuid.UUID]bool{
				visibleOtherID: true,
				proseOtherID:   true,
				hiddenOtherID:  false,
			},
		},
		conflicting: []storage.ConflictingBinding{
			{
				Parameter:       "byoc.ssm.default-parameter-tier",
				OtherDecisionID: sameAgentPriorID,
				OtherValue:      "Intelligent-Tiering",
				OtherAgentID:    "coder",
				OtherOutcome:    "PR #2025 sets SSM default-parameter-tier to Intelligent-Tiering",
			},
			{
				Parameter:       "byoc.ssm.default-parameter-tier",
				OtherDecisionID: visibleOtherID,
				OtherValue:      "Standard",
				OtherAgentID:    "planner",
				OtherOutcome:    "Keep SSM default tier Standard",
			},
			{
				Parameter:       "byoc.ssm.default-parameter-tier",
				OtherDecisionID: hiddenOtherID,
				OtherValue:      "Advanced",
				OtherAgentID:    "secret-agent",
				OtherOutcome:    "Private decision",
			},
			{
				Parameter:       "seedwire.WireVersion8",
				OtherDecisionID: proseOtherID,
				OtherValue:      "lane F PLAN",
				OtherAgentID:    "planner",
				OtherOutcome:    "WireVersion8 goes to lane F",
			},
		},
	}

	svc := &Service{db: store, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	decision := model.Decision{
		ID:              curID,
		AgentID:         "coder",
		Project:         &proj,
		Outcome:         "PR #2025 reworked: account-wide SSM default-tier change reverted",
		TransactionTime: time.Now().UTC(),
	}

	warnings := svc.detectTraceSupersessionWarnings(
		context.Background(),
		orgID,
		TraceInput{AgentID: "coder"},
		decision,
		[]model.Binding{bindSSM, bindWire},
	)

	require.Len(t, warnings, 2)
	assert.Contains(t, warnings[0], sameAgentPriorID.String())
	assert.Contains(t, warnings[0], "supersedes_id="+sameAgentPriorID.String())
	assert.Contains(t, warnings[1], visibleOtherID.String())
	assert.Contains(t, warnings[1], "by planner")
	for _, w := range warnings {
		assert.NotContains(t, w, hiddenOtherID.String(), "must not expose ungranted agent decisions")
		assert.NotContains(t, w, proseOtherID.String(), "prose elaboration should not trigger binding warning")
	}
}

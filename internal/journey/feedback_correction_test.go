package journey

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
)

// A direct correction should change a one-call handoff. Automatic feedback
// stays in history, but must never vote on the correctness of that handoff.
func TestLiteFeedbackCorrection(t *testing.T) {
	ctx := t.Context()
	db, svc, call := openLiteJourney(t, filepath.Join(t.TempDir(), "feedback.db"))
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	raw := call(ctx, "akashi_trace", map[string]any{
		"repo_url":      "https://example.invalid/org/inventory.git",
		"decision_type": "architecture", "outcome": "Route inventory lookups through the stockroom.", "confidence": 0.9,
	})
	var trace struct {
		ID uuid.UUID `json:"decision_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &trace))
	require.NotEqual(t, uuid.Nil, trace.ID)
	require.NoError(t, svc.DrainAsync(ctx))
	assess := func(outcome string) {
		t.Helper()
		call(ctx, "akashi_assess", map[string]any{"decision_id": trace.ID.String(), "outcome": outcome})
		require.NoError(t, svc.DrainAsync(ctx))
	}
	check := func(warning string, votes model.AssessmentSummary) {
		t.Helper()
		raw := call(ctx, "akashi_check", map[string]any{"project": "inventory", "query": "stockroom", "limit": 1})
		type entry struct {
			ID       uuid.UUID               `json:"id"`
			Feedback model.AssessmentSummary `json:"assessment_summary"`
			Note     string                  `json:"context_note"`
		}
		var reply struct {
			Decisions []entry    `json:"decisions"`
			Action    bool       `json:"action_needed"`
			Hint      *uuid.UUID `json:"precedent_ref_hint"`
			Summary   string     `json:"summary"`
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &reply))
		require.Len(t, reply.Decisions, 1)
		d := reply.Decisions[0]
		for _, query := range []string{"", "stockroom"} {
			raw := call(ctx, "akashi_query", map[string]any{"project": "inventory", "query": query, "limit": 1})
			var history struct {
				Decisions []entry `json:"decisions"`
			}
			require.NoError(t, json.Unmarshal([]byte(raw), &history))
			require.Len(t, history.Decisions, 1)
			assert.Equal(t, d, history.Decisions[0], "query %q and check should surface the same feedback", query)
		}
		assert.Equal(t, trace.ID, d.ID)
		assert.Equal(t, votes, d.Feedback)
		assert.Equal(t, warning != "", reply.Action)
		if warning != "" {
			assert.Nil(t, reply.Hint)
			assert.Contains(t, reply.Summary, warning)
			assert.Contains(t, d.Note, warning)
		} else {
			assert.Equal(t, &trace.ID, reply.Hint)
		}
	}
	check("", model.AssessmentSummary{})
	assess("incorrect")
	check("incorrect", model.AssessmentSummary{Total: 1, Incorrect: 1})
	_, err := db.CreateAssessment(ctx, org, model.DecisionAssessment{DecisionID: trace.ID, AssessorAgentID: "automatic", Outcome: "correct", Source: model.AssessmentSourceCitation})
	require.NoError(t, err)
	check("incorrect", model.AssessmentSummary{Total: 1, Incorrect: 1})
	assess("correct")
	check("", model.AssessmentSummary{Total: 1, Correct: 1})
	_, err = db.CreateAssessment(ctx, org, model.DecisionAssessment{DecisionID: trace.ID, AssessorAgentID: "other", Outcome: "incorrect", Source: model.AssessmentSourceManual})
	require.NoError(t, err)
	check("mixed", model.AssessmentSummary{Total: 2, Correct: 1, Incorrect: 1})
}

package model_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/integrity"
	"github.com/ashita-ai/akashi/internal/model"
)

func TestLegacyConfidence(t *testing.T) {
	const (
		capReason    = "confidence >= 0.9 with no evidence: capped at 0.75"
		evidence     = "confidence >= 0.8 with no evidence: reduced by 0.15"
		alternatives = "confidence >= 0.85 with no alternatives: reduced by 0.10"
		reasoning    = "confidence >= 0.8 with reasoning < 50 chars: reduced by 0.10"
	)
	run := model.AgentRun{ID: uuid.New(), OrgID: uuid.New(), AgentID: "worker"}
	d := model.Decision{RunID: run.ID, OrgID: run.OrgID, AgentID: run.AgentID, Confidence: .75}
	for _, tc := range []struct {
		original any
		stored   float32
		reasons  []any
		valid    bool
	}{
		{.95, .75, []any{capReason}, true},
		{.90, .74999994, []any{evidence}, true},
		{.90, .70, []any{alternatives, reasoning}, true},
		{1.0, .75, []any{evidence, alternatives}, true},
		{.99, .75, []any{evidence}, false},
		{.95, .75, []any{reasoning, alternatives}, false},
		{.95, .75, []any{alternatives, alternatives}, false},
		{.90, .75, []any{map[string]any{}}, false},
		{"0.90", .75, []any{evidence}, false},
		{1.1, .75, []any{capReason}, false},
		{.90, .75, nil, false},
	} {
		run.Metadata = map[string]any{"original_confidence": tc.original, "confidence_adjustment_reasons": tc.reasons}
		d.Confidence = tc.stored
		got := run.LegacyReportedConfidence(d)
		if !tc.valid {
			assert.Nil(t, got)
			continue
		}
		require.NotNil(t, got)
		assert.Equal(t, float32(tc.original.(float64)), *got)
		for _, change := range []func(*model.Decision){
			func(d *model.Decision) { d.OrgID = uuid.New() },
			func(d *model.Decision) { d.RunID = uuid.New() },
			func(d *model.Decision) { d.AgentID = "other" },
			func(d *model.Decision) { d.Outcome = model.ErasedSentinel },
		} {
			other := d
			change(&other)
			assert.Nil(t, run.LegacyReportedConfidence(other))
		}
	}
}

func TestIntegrityAfterDecisionTypeBackfill(t *testing.T) {
	d := model.Decision{ID: uuid.New(), DecisionType: "test", Outcome: "Keep the check", Confidence: .9, ValidFrom: time.Now()}
	assert.Equal(t, "no_hash", integrity.CheckDecision(d).Status)
	d.ContentHash = integrity.ComputeContentHash(d.ID, d.DecisionType, d.Outcome, d.Confidence, d.Reasoning, d.ValidFrom)
	assert.Equal(t, "verified", integrity.CheckDecision(d).Status)
	d.Metadata = map[string]any{"original_decision_type": d.DecisionType}
	d.DecisionType = "testing"
	check := integrity.CheckDecision(d)
	assert.Equal(t, "tampered", check.Status)
	assert.Contains(t, check.Message, "original decision type")
	d.Confidence = .85
	check = integrity.CheckDecision(d)
	assert.Equal(t, "tampered", check.Status)
	assert.Empty(t, check.Message)
}

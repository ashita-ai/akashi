//go:build !lite

package storage

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConflictGroupWhere_SeverityAndCategory(t *testing.T) {
	sev := "critical"
	cat := "factual"
	proj := "akashi"
	dt := "architecture"
	agent := "planner"
	kind := "cross_agent"
	since := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	t.Run("severity only", func(t *testing.T) {
		clause, args := conflictGroupWhere(ConflictGroupFilters{Severity: &sev}, 2)
		assert.Contains(t, clause, "sc_s.group_id = cg.id")
		assert.Contains(t, clause, "sc_s.org_id = cg.org_id")
		assert.Contains(t, clause, "sc_s.severity = $2")
		require.Len(t, args, 1)
		assert.Equal(t, "critical", args[0])
	})

	t.Run("category only", func(t *testing.T) {
		clause, args := conflictGroupWhere(ConflictGroupFilters{Category: &cat}, 3)
		assert.Contains(t, clause, "sc_c.group_id = cg.id")
		assert.Contains(t, clause, "sc_c.org_id = cg.org_id")
		assert.Contains(t, clause, "sc_c.category = $3")
		require.Len(t, args, 1)
		assert.Equal(t, "factual", args[0])
	})

	t.Run("all filters combined with sequential placeholders", func(t *testing.T) {
		clause, args := conflictGroupWhere(ConflictGroupFilters{
			DecisionType:  &dt,
			AgentID:       &agent,
			ConflictKind:  &kind,
			Project:       &proj,
			Severity:      &sev,
			Category:      &cat,
			DetectedSince: &since,
		}, 2)

		assert.Contains(t, clause, "cg.decision_type = $2")
		assert.Contains(t, clause, "(cg.agent_a = $3 OR cg.agent_b = $3)")
		assert.Contains(t, clause, "cg.conflict_kind = $4")
		assert.Contains(t, clause, "sc_p.org_id = cg.org_id AND (sc_p.project_a = $5 OR sc_p.project_b = $5)")
		assert.Contains(t, clause, "sc_s.org_id = cg.org_id AND sc_s.severity = $6")
		assert.Contains(t, clause, "sc_c.org_id = cg.org_id AND sc_c.category = $7")
		assert.Contains(t, clause, "cg.last_detected_at >= $8")
		require.Len(t, args, 7)
		assert.Equal(t, []any{dt, agent, kind, proj, sev, cat, since}, args)
	})
}

func TestErrAlreadyRevoked_Sentinel(t *testing.T) {
	wrapped := fmt.Errorf("storage: api key %s: %w", uuid.New(), ErrAlreadyRevoked)
	assert.True(t, errors.Is(wrapped, ErrAlreadyRevoked))
	assert.Contains(t, wrapped.Error(), "already revoked")
}

func TestConflictingBinding_HasDecisionTypeAndOutcome(t *testing.T) {
	cb := ConflictingBinding{
		Parameter:         "cache.ttl",
		Value:             "5m",
		OtherDecisionID:   uuid.New(),
		OtherValue:        "10m",
		OtherProvenance:   "extracted",
		OtherAgentID:      "agent-b",
		OtherDecisionType: "architecture",
		OtherOutcome:      "set cache ttl to 10m",
	}
	assert.Equal(t, "architecture", cb.OtherDecisionType)
	assert.Equal(t, "set cache ttl to 10m", cb.OtherOutcome)
	assert.Equal(t, "extracted", cb.OtherProvenance)
}

func TestTruncateOutcome_RuneSafe(t *testing.T) {
	// Multi-byte UTF-8 runes (3 bytes each) must never be split mid-character.
	s := "日本語テスト文字列"
	got := TruncateOutcome(s, 4)
	assert.Equal(t, "日本語テ", got)
	assert.Equal(t, s, TruncateOutcome(s, 20))
}

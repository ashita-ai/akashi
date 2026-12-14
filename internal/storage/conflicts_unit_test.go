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
		clause, args := (ConflictGroupQuery{Filters: ConflictGroupFilters{Severity: &sev}}).Count()
		assert.Contains(t, clause, "sc.group_id = cg.id")
		assert.Contains(t, clause, "sc.org_id = cg.org_id")
		assert.Contains(t, clause, "sc.severity = $2")
		require.Len(t, args, 2)
		assert.Equal(t, "critical", args[1])
	})

	t.Run("category only", func(t *testing.T) {
		clause, args := (ConflictGroupQuery{Filters: ConflictGroupFilters{Category: &cat}}).Count()
		assert.Contains(t, clause, "sc.group_id = cg.id")
		assert.Contains(t, clause, "sc.org_id = cg.org_id")
		assert.Contains(t, clause, "sc.category = $2")
		require.Len(t, args, 2)
		assert.Equal(t, "factual", args[1])
	})

	t.Run("all filters combined with sequential placeholders", func(t *testing.T) {
		clause, args := (ConflictGroupQuery{Filters: ConflictGroupFilters{
			DecisionType:  &dt,
			AgentID:       &agent,
			ConflictKind:  &kind,
			Project:       &proj,
			Severity:      &sev,
			Category:      &cat,
			DetectedSince: &since,
		}}).Count()

		assert.Contains(t, clause, "(cg.agent_a = $2 OR cg.agent_b = $2)")
		assert.Contains(t, clause, "cg.conflict_kind = $3")
		assert.Contains(t, clause, "LOWER(TRIM(sc.decision_type_a)) = LOWER(TRIM($4))")
		assert.Contains(t, clause, "OR LOWER(TRIM(sc.decision_type_b)) = LOWER(TRIM($4))")
		assert.Contains(t, clause, "(sc.project_a = $5 OR sc.project_b = $5)")
		assert.Contains(t, clause, "sc.severity = $6")
		assert.Contains(t, clause, "sc.category = $7")
		assert.Contains(t, clause, "cg.last_detected_at >= $8")
		require.Len(t, args, 8)
		assert.Equal(t, []any{uuid.Nil, agent, kind, dt, proj, sev, cat, since}, args)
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

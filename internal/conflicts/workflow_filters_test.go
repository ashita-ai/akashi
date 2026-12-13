//go:build !lite

package conflicts

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/ashita-ai/akashi/internal/model"
)

func TestIsDirectionalWorkflowPair_ExcludesArchitectureADR019(t *testing.T) {
	// ADR-019: architecture × code_review is the #1 contradiction cell (4.62x lift).
	// Removing "architecture" from implementationTypes ensures review → architecture
	// pairs are NEVER structurally suppressed before LLM validation.
	for rt := range reviewTypes {
		assert.False(t, isDirectionalWorkflowPair(rt, "architecture"),
			"ADR-019: %s → architecture must NOT be suppressed as a workflow pair", rt)
		assert.False(t, isDirectionalWorkflowPair("architecture", rt))
	}

	// Standard review → implementation/fix pairs still match directionally.
	assert.True(t, isDirectionalWorkflowPair("code_review", "bug_fix"))
	assert.True(t, isDirectionalWorkflowPair("assessment", "implementation"))
	assert.True(t, isDirectionalWorkflowPair("audit", "refactor"))
	assert.False(t, isDirectionalWorkflowPair("bug_fix", "code_review"))
}

func TestIsComplementaryWorkflowPair_PrecedentNarrowedToSameAgent(t *testing.T) {
	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	idA := uuid.New()
	idB := uuid.New()
	proj := "akashi"

	t.Run("same-agent precedent link without supersession keyword is suppressed", func(t *testing.T) {
		d := model.Decision{ID: idA, AgentID: "agent-a", DecisionType: "architecture", Project: &proj, Outcome: "Use Redis", ValidFrom: now}
		cand := model.Decision{ID: idB, AgentID: "agent-a", DecisionType: "architecture", Project: &proj, Outcome: "Add Redis TTL", ValidFrom: now.Add(time.Hour), PrecedentRef: &idA}
		assert.True(t, isComplementaryWorkflowPair(d, cand))
	})

	t.Run("cross-agent precedent link is NOT suppressed by workflow filter (left to isCrossAgentPrecedentRefinement)", func(t *testing.T) {
		d := model.Decision{ID: idA, AgentID: "agent-a", DecisionType: "architecture", Project: &proj, Outcome: "Use REST", ValidFrom: now}
		cand := model.Decision{ID: idB, AgentID: "agent-b", DecisionType: "architecture", Project: &proj, Outcome: "Use gRPC", ValidFrom: now.Add(time.Hour), PrecedentRef: &idA}
		assert.False(t, isComplementaryWorkflowPair(d, cand))
	})

	t.Run("same-agent precedent link with equal timestamps and supersession keyword on either side is symmetric", func(t *testing.T) {
		d := model.Decision{ID: idA, AgentID: "agent-a", DecisionType: "architecture", Project: &proj, Outcome: "Switched to gRPC", ValidFrom: now}
		cand := model.Decision{ID: idB, AgentID: "agent-a", DecisionType: "architecture", Project: &proj, Outcome: "Use REST", ValidFrom: now, PrecedentRef: &idA}
		assert.False(t, isComplementaryWorkflowPair(d, cand))
		assert.False(t, isComplementaryWorkflowPair(cand, d))
	})
}

func TestIsCoordinatedChange_GitBranchAndDefaultBranchExclusion(t *testing.T) {
	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	proj := "akashi"

	tests := []struct {
		name string
		d    model.Decision
		cand model.Decision
		want bool
	}{
		{
			name: "git_branch match within 24h same project is coordinated",
			d: model.Decision{
				Project:      &proj,
				ValidFrom:    now,
				AgentContext: map[string]any{"client": map[string]any{"git_branch": "feature/ard-123"}},
			},
			cand: model.Decision{
				Project:      &proj,
				ValidFrom:    now.Add(2 * time.Hour),
				AgentContext: map[string]any{"client": map[string]any{"git_branch": "feature/ard-123"}},
			},
			want: true,
		},
		{
			name: "legacy branch key fallback still works",
			d: model.Decision{
				Project:      &proj,
				ValidFrom:    now,
				AgentContext: map[string]any{"client": map[string]any{"branch": "feature/ard-123"}},
			},
			cand: model.Decision{
				Project:      &proj,
				ValidFrom:    now.Add(2 * time.Hour),
				AgentContext: map[string]any{"client": map[string]any{"git_branch": "feature/ard-123"}},
			},
			want: true,
		},
		{
			name: "default branch main is excluded",
			d: model.Decision{
				Project:      &proj,
				ValidFrom:    now,
				AgentContext: map[string]any{"client": map[string]any{"git_branch": "main"}},
			},
			cand: model.Decision{
				Project:      &proj,
				ValidFrom:    now.Add(time.Hour),
				AgentContext: map[string]any{"client": map[string]any{"git_branch": "main"}},
			},
			want: false,
		},
		{
			name: "default branch master is excluded",
			d: model.Decision{
				Project:      &proj,
				ValidFrom:    now,
				AgentContext: map[string]any{"client": map[string]any{"git_branch": "master"}},
			},
			cand: model.Decision{
				Project:      &proj,
				ValidFrom:    now.Add(time.Hour),
				AgentContext: map[string]any{"client": map[string]any{"git_branch": "master"}},
			},
			want: false,
		},
		{
			name: "default branch develop is excluded",
			d: model.Decision{
				Project:      &proj,
				ValidFrom:    now,
				AgentContext: map[string]any{"client": map[string]any{"git_branch": "develop"}},
			},
			cand: model.Decision{
				Project:      &proj,
				ValidFrom:    now.Add(time.Hour),
				AgentContext: map[string]any{"client": map[string]any{"git_branch": "develop"}},
			},
			want: false,
		},
		{
			name: "default branch HEAD is excluded",
			d: model.Decision{
				Project:      &proj,
				ValidFrom:    now,
				AgentContext: map[string]any{"client": map[string]any{"git_branch": "HEAD"}},
			},
			cand: model.Decision{
				Project:      &proj,
				ValidFrom:    now.Add(time.Hour),
				AgentContext: map[string]any{"client": map[string]any{"git_branch": "HEAD"}},
			},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isCoordinatedChange(tc.d, tc.cand))
		})
	}
}

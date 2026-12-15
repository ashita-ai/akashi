package compact_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/ashita-ai/akashi/internal/compact"
	"github.com/ashita-ai/akashi/internal/model"
)

func TestDecisionAttribution(t *testing.T) {
	client := map[string]any{"task": "Catalog rollout", "model": "client-model", "project": "client-project", "operator": "hidden"}
	d := model.Decision{Project: strPtr("store"), Tool: strPtr("editor"), Model: strPtr("current-model"), AgentContext: map[string]any{
		"server": map[string]any{"tool": "server-tool", "roots": []string{"hidden"}, "api_key_prefix": "hidden"},
		"client": client, "task": "old", "tool": "legacy", "model": "old-model",
	}}
	row := compact.Decision(d)
	assert.Equal(t, "store", row["project"])
	assert.Equal(t, "editor", row["tool"])
	assert.Equal(t, "current-model", row["model"])
	assert.Equal(t, "Catalog rollout", row["task"])
	for _, key := range []string{"agent_context", "client", "server", "operator", "api_key_prefix", "roots"} {
		assert.NotContains(t, row, key)
	}
	d.Project, d.Tool, d.Model = nil, nil, nil
	client["task"] = strings.Repeat("春", compact.MaxCompactReasoning+10)
	row = compact.Decision(d)
	assert.Equal(t, "client-project", row["project"])
	assert.Equal(t, "server-tool", row["tool"])
	assert.Equal(t, "client-model", row["model"])
	assert.Equal(t, strings.Repeat("春", compact.MaxCompactReasoning)+"...", row["task"])
	d.AgentContext = map[string]any{"task": client, "tool": 17, "model": []any{"hidden"}}
	row = compact.Decision(d)
	for _, key := range []string{"task", "tool", "model", "project"} {
		assert.NotContains(t, row, key)
	}
}

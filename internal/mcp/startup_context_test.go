package mcp

import (
	"encoding/json"
	"log/slog"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Clients may include the entire catalog and initialization message before
// every model call. Measure serialized bytes to catch large regressions
// without depending on a particular tokenizer.
func TestAgentStartupContext(t *testing.T) {
	server := New(nil, nil, nil, slog.Default(), "test", 0.85, nil)
	tools := server.MCPServer().ListTools()
	expected := []string{"akashi_check", "akashi_trace", "akashi_query", "akashi_conflicts", "akashi_resolve", "akashi_reconcile", "akashi_assess", "akashi_pending_assessments", "akashi_stats"}
	require.Len(t, tools, len(expected))
	catalog := make([]json.RawMessage, 0, len(tools))
	for _, name := range expected {
		entry, ok := tools[name]
		require.True(t, ok, "missing %s", name)
		assert.NotEmpty(t, entry.Tool.Description, name)
		data, err := json.Marshal(entry.Tool)
		require.NoError(t, err)
		catalog = append(catalog, data)
	}
	data, err := json.Marshal(catalog)
	require.NoError(t, err)
	t.Logf("%d catalog bytes + %d instruction bytes", len(data), len(serverInstructions))
	// Allow room for small clarifications above the current ~12 KiB.
	assert.LessOrEqual(t, len(data)+len(serverInstructions), 15*1024, "review the cost of sending these definitions on every turn")
}

func TestDecisionPromptsGroundActions(t *testing.T) {
	server := &Server{}
	args := map[string]string{"decision_type": "design", "outcome": "Preserve quotes \"and\" newlines.\nUse stable IDs."}
	req := mcplib.GetPromptRequest{Params: mcplib.GetPromptParams{Arguments: args}}
	before, err := server.handleBeforeDecisionPrompt(t.Context(), req)
	require.NoError(t, err)
	after, err := server.handleAfterDecisionPrompt(t.Context(), req)
	require.NoError(t, err)
	setup, err := server.handleAgentSetupPrompt(t.Context(), mcplib.GetPromptRequest{})
	require.NoError(t, err)
	for _, msg := range []*mcplib.GetPromptResult{before, after, setup} {
		require.Len(t, msg.Messages, 1)
		data, ok := msg.Messages[0].Content.(mcplib.TextContent)
		require.True(t, ok)
		assert.Contains(t, data.Text, "precedent_ref")
		assert.NotContains(t, data.Text, "chain of thought")
	}
	b := before.Messages[0].Content.(mcplib.TextContent).Text
	assert.Contains(t, b, "partial_match")
	assert.Contains(t, b, "query")
	assert.NotContains(t, b, "breaking new ground")
	a := after.Messages[0].Content.(mcplib.TextContent).Text
	assert.Contains(t, a, `outcome="Preserve quotes \"and\" newlines.\nUse stable IDs."`)
	assert.Contains(t, a, "evidence_files")
	assert.Contains(t, a, "bindings")
	assert.Contains(t, setup.Messages[0].Content.(mcplib.TextContent).Text, "read-only")
}

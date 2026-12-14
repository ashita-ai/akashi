package mcp

import (
	"context"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/service/embedding"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func TestStdioSessionIsolation(t *testing.T) {
	logger := slog.Default()
	db, err := sqlite.New(t.Context(), filepath.Join(t.TempDir(), "handoff.db"), logger)
	require.NoError(t, err)
	defer db.Close(t.Context())
	require.NoError(t, db.EnsureDefaultOrg(t.Context()))
	svc := decisions.New(db, embedding.NewNoopProvider(3), nil, logger, nil)
	srv := New(db, svc, nil, logger, "test", 0.85, nil)

	trace := func(ctx context.Context, outcome string) {
		t.Helper()
		res, err := srv.handleTrace(ctx, mcplib.CallToolRequest{Params: mcplib.CallToolParams{Arguments: map[string]any{
			"decision_type": "architecture", "outcome": outcome, "confidence": 0.7, "repo_url": "https://example.invalid/org/catalog.git",
		}}})
		require.NoError(t, err)
		require.False(t, res.IsError, firstTextContent(res))
		require.NoError(t, svc.DrainAsync(ctx))
	}
	current := func(ctx context.Context) []model.Decision {
		t.Helper()
		contents, err := srv.handleSessionCurrent(ctx, mcplib.ReadResourceRequest{})
		require.NoError(t, err)
		require.Len(t, contents, 1)
		var rows []model.Decision
		require.NoError(t, json.Unmarshal([]byte(contents[0].(mcplib.TextResourceContents).Text), &rows))
		require.NotNil(t, rows)
		return rows
	}

	// mcp-go supplies the same transport name for every stdio process.
	transport := withSession(unitClaimsCtx("local", model.RolePlatformAdmin), "stdio")
	first := WithStdioSession(transport)
	trace(first, "Use a short cache lifetime.")
	trace(first, "Keep catalog thumbnails small.")
	rows := current(first)
	require.Len(t, rows, 2)
	id := rows[0].SessionID
	require.NotNil(t, id)
	assert.Equal(t, uuid.Version(4), id.Version())
	assert.Equal(t, id, rows[1].SessionID)

	second := WithStdioSession(transport)
	assert.Empty(t, current(second))
	trace(second, "Log catalog refresh duration.")
	next := current(second)
	require.Len(t, next, 1)
	require.NotNil(t, next[0].SessionID)
	assert.NotEqual(t, id, next[0].SessionID)
	assert.Len(t, current(first), 2)

	// A later connection can explicitly resume work by querying the earlier UUID.
	res, err := srv.handleQuery(second, mcplib.CallToolRequest{Params: mcplib.CallToolParams{Arguments: map[string]any{
		"session_id": id.String(),
	}}})
	require.NoError(t, err)
	require.False(t, res.IsError, firstTextContent(res))
	var result struct {
		Decisions []model.Decision `json:"decisions"`
	}
	require.NoError(t, json.Unmarshal([]byte(firstTextContent(res)), &result))
	require.Len(t, result.Decisions, 2)
	for _, d := range result.Decisions {
		assert.Equal(t, id, d.SessionID)
	}
}

func TestDecisionSessionPreservesTransportUUIDs(t *testing.T) {
	original := uuid.New()
	id, stdio := decisionSession(withSession(t.Context(), original.String()))
	assert.False(t, stdio)
	assert.Equal(t, &original, id)
	for _, ctx := range []context.Context{t.Context(), withSession(t.Context(), "opaque transport value")} {
		id, stdio = decisionSession(ctx)
		assert.Nil(t, id)
		assert.False(t, stdio)
	}
}

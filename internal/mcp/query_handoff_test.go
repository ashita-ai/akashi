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

	"github.com/ashita-ai/akashi/internal/conflicts"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/service/embedding"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func TestQueryRejectsInvalidSession(t *testing.T) {
	srv, _ := newUnitMCPServer(newMCPMockStore())
	for _, value := range []any{"mistyped", "", nil, 17} {
		res, err := srv.handleQuery(unitClaimsCtx("owner", model.RoleAdmin), mcplib.CallToolRequest{Params: mcplib.CallToolParams{
			Arguments: map[string]any{"session_id": value},
		}})
		require.NoError(t, err)
		assert.True(t, res.IsError)
		assert.Contains(t, firstTextContent(res), "session_id")
	}
}

func TestResumeRequiresQueryAndProject(t *testing.T) {
	srv, _ := newUnitMCPServer(newMCPMockStore())
	called := 0
	srv.SetCheckNotify(func(string) { called++ })
	for _, args := range []map[string]any{
		{"resume": true, "query": "work", "project": "*"},
		{"resume": true, "query": "work"},
		{"resume": true, "project": "store"},
		{"resume": true, "project": "store", "query": "work", "limit": 101},
	} {
		result, err := srv.handleCheck(unitClaimsCtx("owner", model.RoleAdmin), mcplib.CallToolRequest{Params: mcplib.CallToolParams{Arguments: args}})
		require.NoError(t, err)
		require.True(t, result.IsError)
		assert.Contains(t, firstTextContent(result), "resume")
	}
	assert.Zero(t, called)
}

func TestQueryHandoffAcrossSessions(t *testing.T) {
	ctx := t.Context()
	logger := slog.Default()
	db, err := sqlite.New(ctx, filepath.Join(t.TempDir(), "handoff.db"), logger)
	require.NoError(t, err)
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	svc := decisions.New(db, embedding.NewNoopProvider(3), nil, logger, conflicts.NewLiteScorer(db.RawDB(), logger))
	srv := New(db, svc, nil, logger, "test", 0.85, nil)
	admin := unitClaimsCtx("admin", model.RoleAdmin)
	session := uuid.NewString()
	trace := func(agent, ttl string) {
		t.Helper()
		req := mcplib.CallToolRequest{Params: mcplib.CallToolParams{Arguments: map[string]any{
			"repo_url": "https://example.invalid/org/store.git", "task": "Catalog rollout", "model": "offline",
			"agent_id": agent, "decision_type": "architecture", "outcome": "Expire inventory entries after " + ttl + ".",
			"confidence": 0.7, "bindings": `[{"parameter":"cache.ttl","value":"` + ttl + `"}]`,
		}}}
		res, err := srv.handleTrace(withSession(admin, session), req)
		require.NoError(t, err)
		require.False(t, res.IsError, firstTextContent(res))
		require.NoError(t, svc.DrainAsync(ctx))
	}
	trace("owner", "15m")
	trace("owner", "30m")
	// The newest row belongs to another agent. It conflicts with both owner rows.
	trace("peer", "60m")
	reader := withSession(unitClaimsCtx("owner", model.RoleAgent), uuid.NewString())
	type page struct {
		Decisions []map[string]any `json:"decisions"`
		Total     int              `json:"total"`
	}
	query := func(c context.Context, args map[string]any) page {
		t.Helper()
		res, err := srv.handleQuery(c, mcplib.CallToolRequest{Params: mcplib.CallToolParams{Arguments: args}})
		require.NoError(t, err)
		require.False(t, res.IsError, firstTextContent(res))
		var result page
		require.NoError(t, json.Unmarshal([]byte(firstTextContent(res)), &result))
		return result
	}
	recent := query(reader, map[string]any{"limit": 1, "session_id": session})
	require.Len(t, recent.Decisions, 1)
	assert.Equal(t, 2, recent.Total)
	row := recent.Decisions[0]
	assert.Equal(t, "Expire inventory entries after 30m.", row["outcome"])
	assert.Equal(t, "store", row["project"])
	assert.Equal(t, "Catalog rollout", row["task"])
	assert.Equal(t, "offline", row["model"])
	assert.Equal(t, session, row["session_id"])
	assert.NotContains(t, row, "agent_context")
	assert.Equal(t, 1.0, row["conflict_count"], "only the conflict with the older owner row is visible")
	next := query(reader, map[string]any{"limit": 1, "offset": 1})
	require.Len(t, next.Decisions, 1)
	assert.Equal(t, 2, next.Total)
	assert.Equal(t, "Expire inventory entries after 15m.", next.Decisions[0]["outcome"])
	beyond := query(reader, map[string]any{"limit": 1, "offset": 3})
	assert.Empty(t, beyond.Decisions)
	assert.Equal(t, 2, beyond.Total)
	denied := query(reader, map[string]any{"agent_id": "peer"})
	assert.Empty(t, denied.Decisions)
	assert.Zero(t, denied.Total)

	found := query(reader, map[string]any{"query": "inventory"})
	require.Len(t, found.Decisions, 2)
	for _, item := range found.Decisions {
		assert.Equal(t, 1.0, item["conflict_count"])
		assert.Equal(t, "Catalog rollout", item["task"])
	}
	full := query(admin, map[string]any{"query": "inventory", "format": "full"})
	require.Len(t, full.Decisions, 3)
	for _, item := range full.Decisions {
		decision, ok := item["decision"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, 2.0, decision["conflict_count"])
	}

	check := func(c context.Context, format string) string {
		t.Helper()
		res, err := srv.handleCheck(c, mcplib.CallToolRequest{Params: mcplib.CallToolParams{Arguments: map[string]any{
			"query": "inventory", "decision_type": "architecture", "format": format,
		}}})
		require.NoError(t, err)
		require.False(t, res.IsError, firstTextContent(res))
		return firstTextContent(res)
	}
	checkCounts := func(c context.Context, n, conflicts int) model.CheckResponse {
		t.Helper()
		var result model.CheckResponse
		require.NoError(t, json.Unmarshal([]byte(check(c, "full")), &result))
		require.Len(t, result.Decisions, n)
		require.False(t, result.ConflictsUnavailable)
		for _, d := range result.Decisions {
			assert.Equal(t, conflicts, d.ConflictCount)
		}
		return result
	}
	checkCounts(reader, 2, 1)
	all := checkCounts(admin, 3, 2)

	// The peer sees no pair, but neither a hidden open pair nor a hidden
	// override should turn its only match into a citation recommendation.
	peer := unitClaimsCtx("peer", model.RoleAgent)
	solo := checkCounts(peer, 1, 0)
	require.Empty(t, solo.Conflicts)
	assert.NotContains(t, check(peer, "concise"), "precedent_ref_hint")
	var winner uuid.UUID
	for _, pair := range all.Conflicts {
		if pair.DecisionAID != solo.Decisions[0].ID && pair.DecisionBID != solo.Decisions[0].ID {
			continue
		}
		status := "false_positive"
		var selected *uuid.UUID
		if winner == uuid.Nil {
			winner = pair.DecisionAID
			if winner == solo.Decisions[0].ID {
				winner = pair.DecisionBID
			}
			status, selected = "resolved", &winner
		}
		_, err := db.UpdateConflictStatusWithAudit(ctx, pair.ID, uuid.Nil, status, "admin", nil, selected, nil, storage.MutationAuditEntry{})
		require.NoError(t, err)
	}
	require.NotEqual(t, uuid.Nil, winner)
	require.Zero(t, checkCounts(peer, 1, 0).Decisions[0].ConflictFate)
	// An otherwise positive context note could endorse the losing rule.
	// Keep visible feedback, without describing an inaccessible pair.
	for _, agent := range []string{"peer", "owner"} {
		_, err := db.CreateAssessment(ctx, uuid.Nil, model.DecisionAssessment{
			DecisionID: solo.Decisions[0].ID, AssessorAgentID: agent, Outcome: model.AssessmentCorrect,
		})
		require.NoError(t, err)
	}
	for _, args := range []map[string]any{{"session_id": session}, {"query": "inventory"}} {
		rows := query(peer, args).Decisions
		require.Len(t, rows, 1)
		assert.Contains(t, rows[0], "assessment_summary")
		assert.NotContains(t, rows[0], "context_note")
		assert.NotContains(t, rows[0], "conflict_citation_blocked")
	}
	for _, format := range []string{"full", "concise"} {
		res, err := srv.handleCheck(peer, mcplib.CallToolRequest{Params: mcplib.CallToolParams{Arguments: map[string]any{
			"resume": true, "project": "store", "query": "unrelatedquasar", "format": format,
		}}})
		require.NoError(t, err)
		require.False(t, res.IsError)
		var resumed model.CheckResponse
		text := firstTextContent(res)
		require.NoError(t, json.Unmarshal([]byte(text), &resumed))
		require.Len(t, resumed.RecentActivity, 1)
		assert.Equal(t, solo.Decisions[0].ID, resumed.RecentActivity[0].ID)
		assert.Zero(t, resumed.RecentActivity[0].ConflictCount)
		assert.NotContains(t, text, winner.String())
		assert.NotContains(t, text, "context_note")
		assert.NotContains(t, text, "precedent_ref_hint")
		body := check(peer, format)
		assert.NotContains(t, body, winner.String())
		assert.NotContains(t, body, "precedent_ref_hint")
		assert.NotContains(t, body, "Overridden")
		assert.NotContains(t, body, "under review")
	}
}

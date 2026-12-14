// Package journey exercises the same trace, review and recurrence workflow
// through the application services shared by HTTP and MCP.
package journey

import (
	"context"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/conflicts"
	"github.com/ashita-ai/akashi/internal/ctxutil"
	"github.com/ashita-ai/akashi/internal/mcp"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/search"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/service/embedding"
	"github.com/ashita-ai/akashi/internal/storage"
	"github.com/ashita-ai/akashi/internal/storage/sqlite"
)

func TestLiteConflictJourney(t *testing.T) {
	ctx := t.Context()
	logger := slog.Default()
	db, err := sqlite.New(ctx, filepath.Join(t.TempDir(), "journey.db"), logger)
	require.NoError(t, err)
	defer db.Close(ctx)
	svc := decisions.New(db, embedding.NewNoopProvider(1024), search.NewLocalSearcher(db.RawDB()), logger, conflicts.NewLiteScorer(db.RawDB(), logger))
	tools := mcp.New(db, svc, nil, logger, "journey", 0.85, nil).MCPServer()
	call := func(ctx context.Context, name string, args map[string]any) string {
		t.Helper()
		tool := tools.GetTool(name)
		require.NotNil(t, tool)
		claims := &auth.Claims{AgentID: "local", Role: model.RolePlatformAdmin, OrgID: org}
		result, err := tool.Handler(ctxutil.WithClaims(ctx, claims), mcplib.CallToolRequest{
			Params: mcplib.CallToolParams{Name: name, Arguments: args},
		})
		require.NoError(t, err)
		require.NotEmpty(t, result.Content)
		text, ok := result.Content[0].(mcplib.TextContent)
		require.True(t, ok)
		require.False(t, result.IsError, text.Text)
		return text.Text
	}
	client := journeyClient{
		trace: func(ctx context.Context, agent, scope string, decision model.TraceDecision) uuid.UUID {
			raw := call(ctx, "akashi_trace", map[string]any{
				"agent_id": agent, "decision_type": decision.DecisionType, "outcome": decision.Outcome,
				"confidence": float64(decision.Confidence), "repo_url": "https://example.com/team/" + scope + ".git",
			})
			var resp struct {
				DecisionID uuid.UUID `json:"decision_id"`
			}
			require.NoError(t, json.Unmarshal([]byte(raw), &resp))
			return resp.DecisionID
		},
		resolve: func(ctx context.Context, id, winner uuid.UUID, note string) {
			call(ctx, "akashi_resolve", map[string]any{
				"conflict_id": id.String(), "winning_decision_id": winner.String(),
				"status": "resolved", "resolution_note": note,
			})
		},
		checkAudit: func(operation string, id uuid.UUID) {
			var n int
			require.NoError(t, db.RawDB().QueryRowContext(ctx, `SELECT count(*) FROM mutation_audit_log
				WHERE org_id=? AND operation=? AND resource_id=?`, org.String(), operation, id.String()).Scan(&n))
			require.Equal(t, 1, n)
		},
	}
	runJourney(t, db, svc, client)
}

var org = uuid.Nil

type journeyClient struct {
	trace      func(context.Context, string, string, model.TraceDecision) uuid.UUID
	resolve    func(context.Context, uuid.UUID, uuid.UUID, string)
	checkAudit func(string, uuid.UUID)
	checkIndex func(context.Context, uuid.UUID, string)
}

func runJourney(t *testing.T, db storage.Store, svc *decisions.Service, client journeyClient) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	project, other := "alpha", "beta"
	open := "open"
	trace := func(agent, scope, kind, outcome string) uuid.UUID {
		t.Helper()
		_, err := db.CreateAgent(ctx, model.Agent{
			AgentID: agent, OrgID: org, Name: agent, Role: model.RoleAgent,
			Tags: []string{}, Metadata: map[string]any{}, CreatedAt: time.Now(), UpdatedAt: time.Now(),
		})
		require.NoError(t, err)
		id := client.trace(ctx, agent, scope, model.TraceDecision{DecisionType: kind, Outcome: outcome, Confidence: 0.95})
		require.NoError(t, svc.DrainAsync(ctx))
		client.checkAudit("trace_decision", id)
		if client.checkIndex != nil {
			client.checkIndex(ctx, id, scope)
		}
		return id
	}
	check := func(wantOpen, wantHistory int) []model.DecisionConflict {
		t.Helper()
		c, err := db.ListConflicts(ctx, org, storage.ConflictFilters{Status: &open, Project: &project}, 10, 0)
		require.NoError(t, err)
		require.Len(t, c, wantOpen)
		hist, err := db.GetResolvedConflictsByType(ctx, org, "policy", project, 10)
		require.NoError(t, err)
		require.Len(t, hist, wantHistory)
		hidden, err := db.ListConflicts(ctx, org, storage.ConflictFilters{Project: &other}, 10, 0)
		require.NoError(t, err)
		require.Empty(t, hidden)
		hiddenHistory, err := db.GetResolvedConflictsByType(ctx, org, "policy", other, 10)
		require.NoError(t, err)
		require.Empty(t, hiddenHistory)
		return c
	}
	const positive = "Workers must log request bodies."
	const negative = "Workers must not log request bodies."
	trace("outsider", other, "policy", negative)
	check(0, 0)
	winner := trace("privacy", project, "policy", negative)
	check(0, 0)
	loser := trace("debug", project, "policy", positive)
	pair := check(1, 0)[0]
	require.ElementsMatch(t, []uuid.UUID{winner, loser}, []uuid.UUID{pair.DecisionAID, pair.DecisionBID})
	note := "Do not log request bodies."
	client.resolve(ctx, pair.ID, winner, note)
	client.checkAudit("conflict_status_changed", pair.ID)
	check(0, 1)
	// A distinct pair, in a new decision type, repeats the disagreement.
	// Neither participant is a revision of the original decision.
	a := trace("security", project, "architecture", negative)
	check(0, 1)
	b := trace("telemetry", project, "architecture", positive)
	recurrence := check(1, 1)[0]
	require.ElementsMatch(t, []uuid.UUID{a, b}, []uuid.UUID{recurrence.DecisionAID, recurrence.DecisionBID})
	require.NotEqual(t, pair.ID, recurrence.ID)
	resolved, err := db.GetConflict(ctx, pair.ID, org)
	require.NoError(t, err)
	require.NotNil(t, resolved)
	require.Equal(t, "resolved", resolved.Status)
	require.Equal(t, &winner, resolved.WinningDecisionID)
	require.Equal(t, &note, resolved.ResolutionNote)
	if client.checkIndex != nil {
		require.Equal(t, &pair.ID, recurrence.ReopensResolutionID)
		require.NotNil(t, recurrence.Severity)
		require.Equal(t, "critical", *recurrence.Severity)
	}
}

// Package journey exercises the same trace, review and recurrence workflow
// through the application services shared by HTTP and MCP.
package journey

import (
	"context"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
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

type liteToolCall func(context.Context, string, map[string]any) string

func openLiteJourney(t *testing.T, path string) (*sqlite.LiteDB, *decisions.Service, liteToolCall) {
	t.Helper()
	logger := slog.Default()
	db, err := sqlite.New(t.Context(), path, logger)
	require.NoError(t, err)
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
	return db, svc, call
}

func TestLiteConflictJourney(t *testing.T) {
	ctx := t.Context()
	db, svc, call := openLiteJourney(t, filepath.Join(t.TempDir(), "journey.db"))
	defer db.Close(ctx)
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

// Each trace runs in a separate Lite session. The prose contains neither
// setting and the decision types differ, so only the persisted bindings can
// connect the decisions when the second agent traces its choice.
func TestLiteBindingJourney(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "bindings.db")
	trace := func(agent, kind, outcome, bindings string) uuid.UUID {
		t.Helper()
		db, svc, call := openLiteJourney(t, path)
		defer db.Close(ctx)
		require.NoError(t, db.EnsureDefaultOrg(ctx))
		raw := call(ctx, "akashi_trace", map[string]any{
			"agent_id": agent, "decision_type": kind, "outcome": outcome,
			"repo_url": "https://example.com/team/gallery.git", "confidence": 0.95,
			"bindings": bindings,
		})
		require.NoError(t, svc.DrainAsync(ctx))
		var receipt struct {
			ID uuid.UUID `json:"decision_id"`
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &receipt))
		require.NotEqual(t, uuid.Nil, receipt.ID)
		return receipt.ID
	}
	first := trace("design", "architecture", "Reuse the existing cluster for image previews.",
		`[{"parameter":"thumbnailCache.backend","value":"redis"}]`)
	second := trace("ops", "deployment", "Point the media workers at the managed endpoint.",
		`[{"parameter":"thumbnail_cache_backend","value":"memcached"}]`)
	require.NotEqual(t, first, second)

	// Reopen again for review. All checks use the public MCP responses.
	db, _, call := openLiteJourney(t, path)
	defer db.Close(ctx)
	list := func(status, kind string) []model.ConflictGroup {
		t.Helper()
		raw := call(ctx, "akashi_conflicts", map[string]any{
			"project": "gallery", "status": status, "format": "full", "decision_type": kind,
		})
		var result struct {
			Groups []model.ConflictGroup `json:"conflicts"`
			Total  int                   `json:"total"`
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &result))
		require.Len(t, result.Groups, result.Total)
		return result.Groups
	}
	open := list("open", "")
	require.Len(t, open, 1, "two declarations of the same cache setting disagree across Lite restarts")
	require.Equal(t, 1, open[0].OpenCount)
	require.Equal(t, 1, open[0].ConflictCount)
	pair := open[0].Representative
	require.NotNil(t, pair)
	require.Equal(t, "binding_v1", pair.ScoringMethod)
	for _, kind := range []string{"architecture", "deployment"} {
		filtered := list("open", kind)
		require.Len(t, filtered, 1, kind)
		require.Equal(t, pair.ID, filtered[0].Representative.ID)
	}
	require.Empty(t, list("open", "unrelated"))
	require.ElementsMatch(t, []uuid.UUID{first, second}, []uuid.UUID{pair.DecisionAID, pair.DecisionBID})
	require.NotNil(t, pair.Explanation)
	require.Contains(t, *pair.Explanation, "redis")
	require.Contains(t, *pair.Explanation, "memcached")

	// The default response flattens group and pair fields. A consumer
	// must be able to pick the intended ID by agent without format=full.
	brief := call(ctx, "akashi_conflicts", map[string]any{"project": "gallery"})
	var page struct {
		Conflicts []model.DecisionConflict `json:"conflicts"`
	}
	require.NoError(t, json.Unmarshal([]byte(brief), &page))
	require.Len(t, page.Conflicts, 1)
	chosen := page.Conflicts[0]
	byAgent := map[string]uuid.UUID{chosen.AgentA: chosen.DecisionAID, chosen.AgentB: chosen.DecisionBID}
	require.Equal(t, first, byAgent["design"])
	require.Equal(t, second, byAgent["ops"])

	note := "Keep Redis for previews to avoid a second cluster."
	call(ctx, "akashi_resolve", map[string]any{
		"conflict_id": pair.ID.String(), "winning_decision_id": byAgent["design"].String(),
		"status": "resolved", "resolution_note": note,
	})
	require.Empty(t, list("open", ""))
	history := list("resolved", "")
	require.Len(t, history, 1)
	resolved := history[0].Representative
	require.NotNil(t, resolved)
	require.Equal(t, pair.ID, resolved.ID)
	require.Equal(t, &first, resolved.WinningDecisionID)
	require.Equal(t, &note, resolved.ResolutionNote)
}

// A caller should be able to reuse the stored score from a trace receipt
// as an inclusive query threshold, even when the trace triggered a penalty.
func TestLiteMCPConfidenceRoundTrip(t *testing.T) {
	ctx := t.Context()
	db, svc, call := openLiteJourney(t, filepath.Join(t.TempDir(), "confidence.db"))
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	for _, tc := range []struct {
		input   float64
		outcome string
	}{
		{0.90, "Archive completed project notes."},
		{0.899, "Export completed review notes."},
		{0.12, "Retain drafts."},
		{0, "Skip attachments."},
		{1, "Preserve originals."},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			raw := call(ctx, "akashi_trace", map[string]any{
				"decision_type": "policy", "outcome": tc.outcome, "confidence": tc.input,
				"reasoning": "This keeps completed records available for independent review later.",
				"evidence":  `[{"source_type":"document","content":"Review policy"}]`,
				"repo_url":  "https://example.com/team/gallery.git",
			})
			require.NoError(t, svc.DrainAsync(ctx))
			var receipt struct {
				ID       uuid.UUID `json:"decision_id"`
				Adjusted bool      `json:"confidence_adjusted"`
			}
			require.NoError(t, json.Unmarshal([]byte(raw), &receipt))
			require.False(t, receipt.Adjusted)
			find := func(minimum float64) []model.Decision {
				t.Helper()
				raw := call(ctx, "akashi_query", map[string]any{"outcome": tc.outcome, "confidence_min": minimum, "format": "full", "project": "gallery"})
				var response struct {
					Decisions []model.Decision `json:"decisions"`
				}
				require.NoError(t, json.Unmarshal([]byte(raw), &response))
				return response.Decisions
			}
			got := find(tc.input)
			require.Len(t, got, 1)
			require.Equal(t, receipt.ID, got[0].ID)
			require.Equal(t, float32(tc.input), got[0].Confidence)
			if tc.input < 1 {
				require.Empty(t, find(tc.input+0.0001))
			}
		})
	}
}

func TestLiteReconciliationLink(t *testing.T) {
	ctx := t.Context()
	db, svc, call := openLiteJourney(t, filepath.Join(t.TempDir(), "reconcile.db"))
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	for _, value := range []string{"30", "60"} {
		call(ctx, "akashi_trace", map[string]any{
			"agent_id": "task-" + value, "decision_type": "policy", "outcome": "Use " + value + " minutes for the draft lock.",
			"repo_url": "https://example.com/books/press.git", "confidence": 0.9,
			"bindings": `[{"parameter":"draft_lock_minutes","value":"` + value + `"}]`,
		})
		require.NoError(t, svc.DrainAsync(ctx))
	}
	brief := func(status string) map[string]any {
		t.Helper()
		raw := call(ctx, "akashi_conflicts", map[string]any{"project": "press", "status": status})
		var page struct {
			Conflicts []map[string]any `json:"conflicts"`
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &page))
		require.Len(t, page.Conflicts, 1)
		return page.Conflicts[0]
	}
	pair := brief("open")
	require.NotContains(t, pair, "resolution_decision_id")
	raw := call(ctx, "akashi_reconcile", map[string]any{
		"conflict_id": pair["conflict_id"], "outcome": "Use a 45 minute draft lock.",
	})
	require.NoError(t, svc.DrainAsync(ctx))
	var receipt map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &receipt))
	require.NotEmpty(t, receipt["decision_id"])
	closed := brief("resolved")
	require.Equal(t, pair["conflict_id"], closed["conflict_id"])
	require.NotContains(t, closed, "winning_decision_id")
	require.Equal(t, receipt["decision_id"], closed["resolution_decision_id"])
}

// The next call in the same stdio session should not have to poll for
// a disagreement between declared settings. Storage errors must leave
// the trace intact and tell the caller that comparison was incomplete.
func TestLocalTraceReportsComparison(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail bool
	}{
		{"available", false}, {"insert failure", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, _, call := openLiteJourney(t, filepath.Join(t.TempDir(), "feedback.db"))
			defer db.Close(ctx)

			require.NoError(t, db.EnsureDefaultOrg(ctx))
			trace := func(kind, outcome, binding string) []string {
				t.Helper()
				raw := call(ctx, "akashi_trace", map[string]any{
					"decision_type": kind, "outcome": outcome, "confidence": .7,
					"repo_url": "https://example.com/team/catalog.git",
					"bindings": binding,
				})
				var receipt struct {
					ID       uuid.UUID `json:"decision_id"`
					Warnings []string  `json:"warnings"`
				}
				require.NoError(t, json.Unmarshal([]byte(raw), &receipt))
				require.NotEqual(t, uuid.Nil, receipt.ID)
				return receipt.Warnings
			}
			trace("policy", "Keep exports small.", `[{"parameter":"export.limit","value":"4"}]`)

			if tc.fail {
				_, err := db.RawDB().ExecContext(ctx, `
                    CREATE TRIGGER block BEFORE INSERT ON scored_conflicts
                    BEGIN SELECT RAISE(ABORT, 'private trigger text'); END`)
				require.NoError(t, err)
			}
			warnings := trace("design", "Expand worker capacity.", `[{"parameter":"export.limit","value":"12"}]`)
			var conflicts struct {
				Total int `json:"total"`
			}
			require.NoError(t, json.Unmarshal([]byte(call(ctx, "akashi_conflicts", map[string]any{
				"status": "open", "project": "catalog",
			})), &conflicts))
			if tc.fail {
				assert.Zero(t, conflicts.Total)
				assert.Contains(t, strings.Join(warnings, " "), "comparison was incomplete")
				assert.NotContains(t, strings.Join(warnings, " "), "private trigger text")
			} else {
				assert.Equal(t, 1, conflicts.Total)
				assert.NotContains(t, strings.Join(warnings, " "), "comparison was incomplete")
			}
			var n int
			require.NoError(t, db.RawDB().QueryRowContext(ctx, "SELECT count(*) FROM decisions WHERE org_id=? AND valid_to IS NULL", uuid.Nil.String()).Scan(&n))
			assert.Equal(t, 2, n)
		})
	}
}

// A group ID returned by the local review queue must not close an
// unrelated disagreement between the same agents in the same project.
func TestLiteIndependentReviews(t *testing.T) {
	ctx := t.Context()
	db, _, call := openLiteJourney(t, filepath.Join(t.TempDir(), "reviews.db"))
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	for _, subject := range []string{"TLS", "logging"} {
		for agent, verb := range map[string]string{"one": "Enable", "two": "Disable"} {
			call(ctx, "akashi_trace", map[string]any{
				"agent_id": agent, "decision_type": "policy", "confidence": .8,
				"outcome": verb + " " + subject + ".", "repo_url": "https://example.org/tools/queue.git",
			})
		}
	}
	open := func() []model.ConflictGroup {
		t.Helper()
		var result struct {
			Groups []model.ConflictGroup `json:"conflicts"`
		}
		raw := call(ctx, "akashi_conflicts", map[string]any{"project": "queue", "status": "open", "format": "full"})
		require.NoError(t, json.Unmarshal([]byte(raw), &result))
		return result.Groups
	}
	groups := open()
	require.NotEmpty(t, groups)
	call(ctx, "akashi_resolve", map[string]any{
		"conflict_id": groups[0].ID.String(), "status": "resolved",
		"resolution_note": "Reviewed this pair.",
	})
	remaining := open()
	require.Len(t, remaining, 1)
	require.Len(t, groups, 2)
	assert.Equal(t, groups[1].ID, remaining[0].ID)
	assert.Equal(t, 1, remaining[0].OpenCount)
}

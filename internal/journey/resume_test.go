package journey

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestResumeProject(t *testing.T) {
	ctx := t.Context()
	db, svc, call := openLiteJourney(t, filepath.Join(t.TempDir(), "resume.db"))
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	trace := func(project, kind, outcome string) {
		t.Helper()
		call(ctx, "akashi_trace", map[string]any{"repo_url": "https://example.invalid/team/" + project + ".git", "decision_type": kind, "outcome": outcome, "confidence": 0.9})
		require.NoError(t, svc.DrainAsync(ctx))
	}
	trace("library", "architecture", "Group shelves by author.")
	trace("library", "architecture", "Keep checkout receipts for a month.")
	trace("library", "architecture", "Archive invoices in cold storage.")
	trace("library", "planning", "Postpone the open day.")
	trace("museum", "architecture", "Rotate the exhibits.")
	for _, format := range []string{"concise", "full"} {
		t.Run(format, func(t *testing.T) {
			check := func(q string, n int, resume bool) map[string]any {
				t.Helper()
				raw := call(ctx, "akashi_check", map[string]any{"project": "library", "decision_type": "architecture", "query": q, "format": format, "limit": n, "resume": resume})
				var reply map[string]any
				require.NoError(t, json.Unmarshal([]byte(raw), &reply))
				return reply
			}
			base := check("invoices", 2, false)
			require.Len(t, base["decisions"], 1)
			assert.NotContains(t, base, "recent_activity")
			result := check("invoices", 2, true)
			require.Contains(t, result, "recent_activity")
			rows := result["recent_activity"].([]any)
			require.Len(t, rows, 1)
			assert.Equal(t, "Keep checkout receipts for a month.", rows[0].(map[string]any)["outcome"])
			delete(result, "recent_activity")
			assert.Equal(t, base, result, "resuming must preserve the complete search verdict")
			assert.NotContains(t, check("invoices", 1, true), "recent_activity")
			empty := check("lunar ephemeris", 2, true)
			assert.Empty(t, empty["decisions"])
			assert.Equal(t, false, empty["has_precedent"])
			assert.NotContains(t, empty, "precedent_ref_hint")
			require.Len(t, empty["recent_activity"], 2)
			if format == "concise" {
				assert.Equal(t, false, empty["action_needed"])
				assert.Equal(t, float64(0), empty["relevant_count"])
			}
		})
	}
}

func TestResumePrefersDecisionsToAutomaticCommits(t *testing.T) {
	ctx := t.Context()
	db, _, call := openLiteJourney(t, filepath.Join(t.TempDir(), "commits.db"))
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	project := "library"
	add := func(outcome string, meta map[string]any) {
		t.Helper()
		_, _, err := db.CreateTraceTx(ctx, storage.CreateTraceParams{
			OrgID: uuid.Nil, AgentID: "agent", AgentContext: meta,
			Decision: model.Decision{Project: &project, DecisionType: "implementation", Outcome: outcome, Confidence: .6},
		})
		require.NoError(t, err)
	}
	auto := map[string]any{"source": "auto-hook"}
	current := map[string]any{"client": auto}
	add("Older than two pages.", nil)
	add("Use an encrypted archive.", nil)
	add("Reformat the build file.", auto)
	const commit = "Fix index ordering.\n\nSigned-off-by: Kim <kim@example.org>"
	add(commit, current)
	add("Co-Authored-By: Sam <sam@example.org>", auto)
	check := func(format, query string, resume bool) map[string]any {
		t.Helper()
		raw := call(ctx, "akashi_check", map[string]any{"project": project, "query": query, "limit": 2, "resume": resume, "format": format})
		var r map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &r))
		return r
	}
	for _, format := range []string{"concise", "full"} {
		page := check(format, "quasar", true)
		require.Contains(t, page, "recent_activity")
		recent := page["recent_activity"].([]any)
		require.Len(t, recent, 2)
		assert.Equal(t, "Use an encrypted archive.", recent[0].(map[string]any)["outcome"])
		entry := recent[1].(map[string]any)
		if format == "concise" {
			assert.Equal(t, "Fix index ordering.", entry["outcome"])
			assert.Equal(t, true, entry["outcome_truncated"])
			assert.Equal(t, "auto-hook", entry["source"])
		} else {
			assert.Equal(t, commit, entry["outcome"])
		}
		delete(page, "recent_activity")
		assert.Equal(t, check(format, "quasar", false), page)
		search := check(format, "ordering", true)
		require.Len(t, search["decisions"], 1)
		assert.Equal(t, commit, search["decisions"].([]any)[0].(map[string]any)["outcome"])
		delete(search, "recent_activity")
		assert.Equal(t, check(format, "ordering", false), search)
	}
}

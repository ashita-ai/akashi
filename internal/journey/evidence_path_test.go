package journey

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
)

func TestLiteEvidencePath(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "evidence.db")
	db, svc, call := openLiteJourney(t, path)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	const file = "internal/desk/reserve.go"
	for _, item := range []struct{ project, kind, outcome string }{
		{"library", "policy", "Return missing books to the desk."},
		{"library", "design", "Use opaque catalog handles."},
		{"vendor", "policy", "Send notices to the supplier."},
	} {
		call(ctx, "akashi_trace", map[string]any{
			"repo_url":      "https://example.invalid/org/" + item.project + ".git",
			"decision_type": item.kind, "confidence": 0.75, "outcome": item.outcome,
			"evidence_files": file + ",README.md",
		})
	}
	require.NoError(t, svc.DrainAsync(ctx))
	db.Close(ctx)
	db, _, call = openLiteJourney(t, path)
	defer db.Close(ctx)
	for _, query := range []string{file, "./" + file, file + ":27", file + ":27:5", file + "#L27", file + "#L27-L29", "README.md", "./README.md:27",
		"What changed in " + file + "?", "Why edit `./" + file + ":27`?", "Review " + file + " before release."} {
		t.Run(query, func(t *testing.T) {
			raw := call(ctx, "akashi_check", map[string]any{"query": query, "project": "library", "decision_type": "policy", "limit": 1})
			var check struct {
				Decisions []struct {
					Outcome string `json:"outcome"`
				} `json:"decisions"`
				Summary string `json:"summary"`
				Partial bool   `json:"partial_match"`
			}
			require.NoError(t, json.Unmarshal([]byte(raw), &check))
			require.Len(t, check.Decisions, 1)
			assert.Equal(t, "Return missing books to the desk.", check.Decisions[0].Outcome)
			assert.True(t, check.Partial)
			assert.Contains(t, check.Summary, "file")
			assert.NotContains(t, string(raw), "precedent_ref_hint")
			assert.NotContains(t, string(raw), "supplier")
		})
	}

}

func TestLiteEvidencePathNearMiss(t *testing.T) {
	ctx := t.Context()
	db, svc, call := openLiteJourney(t, filepath.Join(t.TempDir(), "near.db"))
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	for _, outcome := range []string{"Keep src/open.go online.", "Keep src/open.go.bak offline.", "Keep src/read.go.bak offline."} {
		call(ctx, "akashi_trace", map[string]any{
			"repo_url":      "https://example.invalid/org/library.git",
			"decision_type": "design", "confidence": 0.85,
			"outcome": outcome,
		})
	}
	require.NoError(t, svc.DrainAsync(ctx))
	raw := call(ctx, "akashi_check", map[string]any{"query": "src/read.go", "project": "library"})
	var check model.CheckResponse
	require.NoError(t, json.Unmarshal([]byte(raw), &check))
	require.Empty(t, check.Decisions)
	assert.False(t, check.PartialMatch)
	assert.NotContains(t, string(raw), "precedent_ref_hint")
	assert.NotContains(t, string(raw), "reference this file")
	raw = call(ctx, "akashi_check", map[string]any{"query": "src/open.go", "project": "library", "limit": 1})
	require.NoError(t, json.Unmarshal([]byte(raw), &check))
	require.Len(t, check.Decisions, 1)
	assert.Equal(t, "Keep src/open.go online.", check.Decisions[0].Outcome)
	assert.True(t, check.PartialMatch)
	assert.NotContains(t, string(raw), "precedent_ref_hint")
}

func TestLiteTaskReference(t *testing.T) {
	ctx := t.Context()
	db, svc, call := openLiteJourney(t, filepath.Join(t.TempDir(), "task.db"))
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	for _, entry := range []struct{ outcome, task, branch string }{
		{"Use blue for accent colors.", "BOOK-42: update colors", ""},
		{"Keep the front cover plain.", "", "topic/book-42-styles"},
		{"BOOK-42 retains existing margins.", "", ""},
		{"Keep illustrations.", "BOOK-421 another job", "topic/oldBook-42"},
	} {
		call(ctx, "akashi_trace", map[string]any{
			"decision_type": "design", "repo_url": "https://example.invalid/library/publish.git",
			"outcome": entry.outcome, "task": entry.task, "git_branch": entry.branch, "confidence": 0.81,
		})
	}
	require.NoError(t, svc.DrainAsync(ctx))
	raw := call(ctx, "akashi_check", map[string]any{"project": "publish", "query": "BOOK-42"})
	var result model.CheckResponse
	require.NoError(t, json.Unmarshal([]byte(raw), &result))
	assert.Len(t, result.Decisions, 3)
	assert.True(t, result.PartialMatch)
	assert.NotContains(t, string(raw), "illustrations")
	assert.NotContains(t, string(raw), "precedent_ref_hint")
	assert.Contains(t, string(raw), "identifier")
	raw = call(ctx, "akashi_check", map[string]any{"project": "publish", "query": "BOOK-4"})
	var miss model.CheckResponse
	require.NoError(t, json.Unmarshal([]byte(raw), &miss))
	assert.Empty(t, miss.Decisions)
	assert.False(t, miss.PartialMatch)
	assert.NotContains(t, string(raw), "precedent_ref_hint")
}

func TestEmbeddedTaskReference(t *testing.T) {
	ctx := t.Context()
	db, svc, call := openLiteJourney(t, filepath.Join(t.TempDir(), "embedded.db"))
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	for _, r := range []struct{ project, task, outcome string }{
		{"library", "BOOK-42: layout", "Keep the original artwork."},
		{"library", "BOOK-421: layout", "Replace the artwork."},
		{"supplier", "BOOK-42: layouts", "Remove the artwork."},
		{"library", "Follow up BOOK-42", "Review the print proof."},
	} {
		call(ctx, "akashi_trace", map[string]any{"repo_url": "https://example.invalid/team/" + r.project + ".git", "task": r.task, "outcome": r.outcome, "decision_type": "design", "confidence": .8})
	}
	require.NoError(t, svc.DrainAsync(ctx))
	for _, q := range []string{"Why did BOOK-42 change?", "BOOK-42: revisit margins", "Revisit (BOOK-42)."} {
		raw := call(ctx, "akashi_check", map[string]any{"project": "library", "query": q})
		var page model.CheckResponse
		require.NoError(t, json.Unmarshal([]byte(raw), &page))
		require.Len(t, page.Decisions, 2, q)
		assert.True(t, page.PartialMatch)
		assert.NotContains(t, raw, "precedent_ref_hint")
		// Other issues can appear as the opposing side of a conflict.
		assert.ElementsMatch(t, []string{"Keep the original artwork.", "Review the print proof."},
			[]string{page.Decisions[0].Outcome, page.Decisions[1].Outcome})
	}
	// A full task match stays narrower than a ticket lookup.
	var page model.CheckResponse
	raw := call(ctx, "akashi_check", map[string]any{"project": "library", "query": "Follow up BOOK-42"})
	require.NoError(t, json.Unmarshal([]byte(raw), &page))
	require.Len(t, page.Decisions, 1)
	assert.Equal(t, "Review the print proof.", page.Decisions[0].Outcome)
}

func TestLiteRepeatedTask(t *testing.T) {
	ctx := t.Context()
	db, svc, call := openLiteJourney(t, filepath.Join(t.TempDir(), "tasks.db"))
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	const title = "Review catalog migration #127"
	for _, tc := range []struct{ project, title, outcome string }{
		{"library", title, "Keep the old index."},
		{"library", title + "0", "Use a temporary table."},
		{"supplier", title, "Allow duplicates."},
	} {
		call(ctx, "akashi_trace", map[string]any{"repo_url": "https://example.invalid/org/" + tc.project + ".git", "decision_type": "design", "task": tc.title, "outcome": tc.outcome, "confidence": .9})
	}
	require.NoError(t, svc.DrainAsync(ctx))
	raw := call(ctx, "akashi_check", map[string]any{"project": "library", "query": title, "limit": 1})
	var result model.CheckResponse
	require.NoError(t, json.Unmarshal([]byte(raw), &result))
	require.Len(t, result.Decisions, 1)
	assert.Equal(t, "Keep the old index.", result.Decisions[0].Outcome)
	assert.True(t, result.PartialMatch)
	assert.NotContains(t, string(raw), "precedent_ref_hint")
}

func TestLiteIssueReference(t *testing.T) {
	ctx := t.Context()
	db, svc, call := openLiteJourney(t, filepath.Join(t.TempDir(), "issues.db"))
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	for _, entry := range []struct{ project, task, outcome string }{
		{"library", "PR #42: revise catalog", "Keep the original index."},
		{"library", "PR #420: revise catalog", "Build a new index."},
		{"library", "archive/repo#42", "Track author names."},
		{"library", "retention", "Expire books in 42 days."},
		{"library", "review issue-52", "Use a separate lookup."},
		{"supplier", "PR #42: revise catalog", "Allow duplicates."},
	} {
		call(ctx, "akashi_trace", map[string]any{"repo_url": "https://example.invalid/org/" + entry.project + ".git", "decision_type": "design", "task": entry.task, "outcome": entry.outcome, "confidence": .9})
	}
	require.NoError(t, svc.DrainAsync(ctx))
	for q, want := range map[string]string{"#42": "Keep the original index.", "PR #42 review": "Keep the original index.", "fix issue-52 queue": "Use a separate lookup.", "#4": "", "issue-5": ""} {
		t.Run(q, func(t *testing.T) {
			raw := call(ctx, "akashi_check", map[string]any{"query": q, "project": "library"})
			var result model.CheckResponse
			require.NoError(t, json.Unmarshal([]byte(raw), &result))
			assert.NotContains(t, string(raw), "precedent_ref_hint")
			if want == "" {
				assert.Empty(t, result.Decisions)
				assert.False(t, result.PartialMatch)
				return
			}
			require.Len(t, result.Decisions, 1)
			assert.Equal(t, want, result.Decisions[0].Outcome)
			assert.True(t, result.PartialMatch)
		})
	}
}

// A pasted citation should locate its decision, not another entry that
// happens to quote the UUID. Check both directions of the handoff.
func TestCheckDecisionID(t *testing.T) {
	ctx := t.Context()
	db, svc, call := openLiteJourney(t, filepath.Join(t.TempDir(), "ids.db"))
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	trace := func(outcome string) string {
		raw := call(ctx, "akashi_trace", map[string]any{
			"repo_url": "https://example.invalid/org/catalog.git", "agent_id": "writer",
			"outcome": outcome, "decision_type": "design", "confidence": .8,
		})
		var r struct {
			ID string `json:"decision_id"`
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &r))
		require.NotEmpty(t, r.ID)
		return r.ID
	}
	id := trace("Keep the paper receipts.")
	other := trace("References " + id)
	require.NoError(t, svc.DrainAsync(ctx))
	for _, format := range []string{"full", "concise"} {
		raw := call(ctx, "akashi_check", map[string]any{"project": "catalog", "query": strings.ToUpper(id), "format": format, "resume": true})
		var got model.CheckResponse
		require.NoError(t, json.Unmarshal([]byte(raw), &got))
		require.Len(t, got.Decisions, 1)
		assert.Equal(t, id, got.Decisions[0].ID.String())
		assert.False(t, got.PartialMatch)
		assert.True(t, got.HasPrecedent)
		require.Len(t, got.RecentActivity, 1)
		assert.Equal(t, other, got.RecentActivity[0].ID.String())
		assert.NotContains(t, raw, "precedent_ref_hint")
	}
	call(ctx, "akashi_assess", map[string]any{"decision_id": id, "outcome": "incorrect"})
	raw := call(ctx, "akashi_check", map[string]any{"project": "catalog", "query": id})
	// A citation can cross projects. A wildcard still identifies just
	// one record, even when another decision quotes its ID.
	cross := call(ctx, "akashi_check", map[string]any{"project": "*", "query": id})
	var found model.CheckResponse
	require.NoError(t, json.Unmarshal([]byte(cross), &found))
	require.Len(t, found.Decisions, 1)
	assert.Equal(t, id, found.Decisions[0].ID.String())
	assert.NotContains(t, cross, "precedent_ref_hint")
	assert.Contains(t, raw, "assessed incorrect")
	assert.NotContains(t, raw, "precedent_ref_hint")
	for _, args := range []map[string]any{
		{"project": "supplier", "query": id},
		{"project": "catalog", "query": id, "decision_type": "policy"},
		{"project": "catalog", "query": id, "agent_id": "other"},
		{"project": "catalog", "query": uuid.NewString()},
	} {
		raw := call(ctx, "akashi_check", args)
		var got model.CheckResponse
		require.NoError(t, json.Unmarshal([]byte(raw), &got))
		assert.Empty(t, got.Decisions)
		assert.False(t, got.HasPrecedent)
		assert.NotContains(t, raw, "Try fewer terms")
	}
}

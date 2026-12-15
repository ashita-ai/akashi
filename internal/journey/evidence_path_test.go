package journey

import (
	"encoding/json"
	"path/filepath"
	"testing"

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
			"evidence_files": file,
		})
	}
	require.NoError(t, svc.DrainAsync(ctx))
	db.Close(ctx)
	db, _, call = openLiteJourney(t, path)
	defer db.Close(ctx)
	raw := call(ctx, "akashi_check", map[string]any{"query": file, "project": "library", "decision_type": "policy", "limit": 1})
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

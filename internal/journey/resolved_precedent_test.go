package journey

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/storage"
)

// Resolution leaves both decisions searchable. An agent should be able to
// identify the winning rule even when its search only finds the losing one.
func TestLiteResolvedPrecedent(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "precedent.db")
	db, svc, call := openLiteJourney(t, path)
	defer func() { db.Close(ctx) }()
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	trace := func(ttl string, confidence float64) uuid.UUID {
		t.Helper()
		raw := call(ctx, "akashi_trace", map[string]any{
			"repo_url":      "https://example.invalid/org/inventory.git",
			"decision_type": "architecture", "confidence": confidence,
			"outcome":  "Keep inventory lookups for " + ttl + ".",
			"bindings": `[{"parameter":"cache.ttl","value":"` + ttl + `"},{"parameter":"other.key","value":"private-detail"}]`,
		})
		require.NoError(t, svc.DrainAsync(ctx))
		var result struct {
			ID uuid.UUID `json:"decision_id"`
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &result))
		require.NotEqual(t, uuid.Nil, result.ID)
		return result.ID
	}
	winner := trace("15m", 0.55)
	loser := trace("60m", 0.75)
	require.NotEqual(t, winner, loser)

	type pair struct {
		ID     uuid.UUID `json:"conflict_id"`
		Winner uuid.UUID `json:"winning_decision_id"`
		Note   string    `json:"resolution_note"`
	}
	list := func(status string) pair {
		t.Helper()
		raw := call(ctx, "akashi_conflicts", map[string]any{"project": "inventory", "status": status})
		var page struct {
			Conflicts []pair `json:"conflicts"`
			Project   string `json:"project_scope"`
			Open      int    `json:"open_pairs_in_groups"`
			Status    string `json:"status_filter"`
			More      *bool  `json:"has_more"`
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &page))
		require.Len(t, page.Conflicts, 1)
		assert.Equal(t, "explicit", page.Project)
		assert.Equal(t, status, page.Status)
		require.NotNil(t, page.More)
		assert.False(t, *page.More)
		if status == "open" {
			assert.Equal(t, 1, page.Open)
		} else {
			assert.Zero(t, page.Open)
		}
		return page.Conflicts[0]
	}

	type checkResult struct {
		Decisions    []model.Decision `json:"decisions"`
		Hint         *uuid.UUID       `json:"precedent_ref_hint"`
		Summary      string           `json:"summary"`
		ActionNeeded bool             `json:"action_needed"`
	}
	check := func(query string, limit int) checkResult {
		t.Helper()
		raw := call(ctx, "akashi_check", map[string]any{"project": "inventory", "query": query, "limit": limit})
		var result checkResult
		require.NoError(t, json.Unmarshal([]byte(raw), &result))
		return result
	}
	// The setting occurs only in the structured declaration. A prose
	// mention in a later trace should not displace either declaration.
	call(ctx, "akashi_trace", map[string]any{
		"repo_url":      "https://example.invalid/org/inventory.git",
		"decision_type": "testing", "outcome": "Test cache.ttl parsing.", "confidence": 0.7,
	})
	require.NoError(t, svc.DrainAsync(ctx))
	pending := check("CacheTTL", 2)
	require.Len(t, pending.Decisions, 2)
	for _, d := range pending.Decisions {
		require.Len(t, d.Bindings, 1)
		assert.Equal(t, "cache.ttl", d.Bindings[0].Parameter)
		assert.Equal(t, model.BindingProvenanceDeclared, d.Bindings[0].Provenance)
		assert.Contains(t, d.Outcome, d.Bindings[0].Value)
		assert.NotEmpty(t, d.Bindings[0].Value)
		assert.Empty(t, d.Bindings[0].ParameterKey)
	}
	assert.True(t, pending.ActionNeeded)
	assert.Nil(t, pending.Hint, "a reviewer has yet to choose between these rules")

	detected := call(ctx, "akashi_conflicts", map[string]any{"repo_url": "https://example.invalid/org/inventory.git"})
	var inferred struct {
		Scope string `json:"project_scope"`
		Open  int    `json:"open_pairs_in_groups"`
	}
	require.NoError(t, json.Unmarshal([]byte(detected), &inferred))
	assert.Equal(t, "inferred", inferred.Scope)
	assert.Equal(t, 1, inferred.Open)
	assert.NotContains(t, detected, "example.invalid")
	open := list("open")
	const note = "Refresh inventory every quarter hour."
	call(ctx, "akashi_resolve", map[string]any{
		"conflict_id": open.ID.String(), "winning_decision_id": winner.String(),
		"status": "resolved", "resolution_note": note,
	})
	// A different agent resumes after the original session has ended.
	db.Close(ctx)
	db, svc, call = openLiteJourney(t, path)
	closed := list("resolved")
	assert.Equal(t, open.ID, closed.ID)
	assert.Equal(t, winner, closed.Winner)
	assert.Equal(t, note, closed.Note)

	both := check("cache.ttl", 2)
	require.Len(t, both.Decisions, 2)
	assert.ElementsMatch(t, []uuid.UUID{winner, loser}, []uuid.UUID{both.Decisions[0].ID, both.Decisions[1].ID})
	assert.Equal(t, &winner, both.Hint)
	assert.False(t, both.ActionNeeded)

	truncated := check("cache_ttl", 1)
	assert.Nil(t, truncated.Hint)
	assert.True(t, truncated.ActionNeeded)
	assert.Contains(t, truncated.Summary, "Increase the limit")
	only := check("60m", 1)
	require.Len(t, only.Decisions, 1)
	assert.Equal(t, loser, only.Decisions[0].ID)
	assert.Nil(t, only.Hint, "the only search result lost the review")
	assert.True(t, only.ActionNeeded)
	assert.Contains(t, strings.ToLower(only.Summary), "overridden")
	assert.Contains(t, only.Summary, "Do not apply or cite it")

	// Citations record downstream use. They do not undo a resolution.
	for i := range 5 {
		call(ctx, "akashi_trace", map[string]any{
			"repo_url":      "https://example.invalid/org/inventory.git",
			"decision_type": "testing", "confidence": 0.9,
			"outcome":       fmt.Sprintf("Test the inventory refresh for region %d.", i),
			"precedent_ref": winner.String(),
		})
	}
	require.NoError(t, svc.DrainAsync(ctx))
	popular := check("cache.ttl", 2)
	assert.False(t, popular.ActionNeeded)
	assert.Equal(t, &winner, popular.Hint)
	assert.NotContains(t, popular.Summary, "Declared values differ")

	// Direct negative feedback still takes priority over popularity.
	call(ctx, "akashi_assess", map[string]any{"decision_id": winner.String(), "outcome": "incorrect"})
	require.NoError(t, svc.DrainAsync(ctx))
	blocked := check("cache.ttl", 2)
	assert.True(t, blocked.ActionNeeded)
	assert.Nil(t, blocked.Hint)

	// A typed search can return only the loser while the history names
	// the winner. Keep the original ruling and flag its current feedback.
	history := func(format, warning string) {
		t.Helper()
		raw := call(ctx, "akashi_check", map[string]any{
			"project": "inventory", "query": "60m", "decision_type": "architecture", "limit": 1, "format": format,
		})
		var page struct {
			checkResult
			History []struct {
				pair
				Warning string `json:"winner_warning"`
			} `json:"prior_resolutions"`
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &page))
		require.Len(t, page.Decisions, 1)
		assert.Equal(t, loser, page.Decisions[0].ID)
		assert.Nil(t, page.Hint)
		require.Len(t, page.History, 1)
		assert.Equal(t, winner, page.History[0].Winner)
		assert.Equal(t, note, page.History[0].Note)
		if warning != "" {
			assert.Contains(t, page.History[0].Warning, warning)
			if format == "concise" {
				assert.Contains(t, page.Summary, "winner_warning")
			}
		} else {
			assert.Empty(t, page.History[0].Warning)
		}
	}
	history("concise", "incorrect")
	history("full", "incorrect")
	call(ctx, "akashi_assess", map[string]any{"decision_id": winner.String(), "outcome": "correct"})
	history("concise", "")

	// Keep the ruling in history when the selected decision loses a
	// different review. The new winner is outside this search.
	replacement := trace("30m", 0.9)
	pairs, err := db.ListConflicts(ctx, uuid.Nil, storage.ConflictFilters{
		DecisionIDs: []uuid.UUID{winner}, StatusIn: []string{"open"},
	}, 2, 0)
	require.NoError(t, err)
	require.Len(t, pairs, 1)
	history("concise", "open conflict")
	history("full", "open conflict")
	// A one-row page lists one pair, but the new decision conflicts with
	// both earlier settings. The aggregate still needs to show both.
	latest := check("30m", 1)
	require.Len(t, latest.Decisions, 1)
	assert.Equal(t, replacement, latest.Decisions[0].ID)
	assert.Equal(t, 2, latest.Decisions[0].ConflictCount)
	assert.Nil(t, latest.Hint)
	call(ctx, "akashi_resolve", map[string]any{
		"conflict_id": pairs[0].ID.String(), "status": "resolved", "winning_decision_id": replacement.String(),
	})
	history("concise", "overridden")
	history("full", "overridden")
}

func TestLiteResolutionWithoutWinner(t *testing.T) {
	ctx := t.Context()
	db, svc, call := openLiteJourney(t, filepath.Join(t.TempDir(), "no-winner.db"))
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	for _, ttl := range []string{"15m", "60m"} {
		call(ctx, "akashi_trace", map[string]any{
			"repo_url":      "https://example.invalid/org/inventory.git",
			"decision_type": "architecture", "confidence": 0.9,
			"outcome":  "Keep inventory lookups for " + ttl + ".",
			"bindings": `[{"parameter":"cache.ttl","value":"` + ttl + `"}]`,
		})
		require.NoError(t, svc.DrainAsync(ctx))
	}
	var page struct {
		Conflicts []struct {
			ID uuid.UUID `json:"conflict_id"`
		} `json:"conflicts"`
	}
	raw := call(ctx, "akashi_conflicts", map[string]any{"project": "inventory", "status": "open"})
	require.NoError(t, json.Unmarshal([]byte(raw), &page))
	require.Len(t, page.Conflicts, 1)
	call(ctx, "akashi_resolve", map[string]any{
		"conflict_id": page.Conflicts[0].ID.String(), "status": "resolved",
		"resolution_note": "Neither interval applies. Ask the catalog owner.",
	})
	for _, ttl := range []string{"15m", "60m"} {
		var check struct {
			Action  bool       `json:"action_needed"`
			Hint    *uuid.UUID `json:"precedent_ref_hint"`
			Summary string     `json:"summary"`
		}
		raw = call(ctx, "akashi_check", map[string]any{"query": ttl, "project": "inventory", "limit": 1})
		require.NoError(t, json.Unmarshal([]byte(raw), &check))
		assert.True(t, check.Action)
		assert.Nil(t, check.Hint)
		assert.Contains(t, check.Summary, "without a winner")
		raw = call(ctx, "akashi_query", map[string]any{"query": ttl, "project": "inventory"})
		assert.Contains(t, raw, "without a winner")
	}
}

func TestLiteScopedSetting(t *testing.T) {
	ctx := t.Context()
	db, svc, call := openLiteJourney(t, filepath.Join(t.TempDir(), "scope.db"))
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	const bindings = `[{"parameter":"shard.7.ttl[zone.2]","value":"15m"},{"parameter":"shard.7.ttl[zone.3]","value":"60m"},{"parameter":"shard.<n>.ttl","value":"5m"}]`
	call(ctx, "akashi_trace", map[string]any{
		"repo_url":      "https://example.invalid/org/inventory.git",
		"decision_type": "architecture", "confidence": 0.72,
		"outcome": "Use independent inventory refresh schedules.", "bindings": bindings,
	})
	require.NoError(t, svc.DrainAsync(ctx))
	for key, value := range map[string]string{"shard.7.ttl[zone.2]": "15m", "shard.7.ttl[zone.3]": "60m", "shard.<n>.ttl": "5m", "shard.7.ttl[zone.4]": "", "shard.8.ttl": ""} {
		raw := call(ctx, "akashi_check", map[string]any{"query": key, "project": "inventory"})
		var result model.CheckResponse
		require.NoError(t, json.Unmarshal([]byte(raw), &result))
		if value == "" {
			assert.Empty(t, result.Decisions, key)
			continue
		}
		require.Len(t, result.Decisions, 1, key)
		b := result.Decisions[0].Bindings
		require.Len(t, b, 1)
		assert.Equal(t, key, b[0].Parameter)
		assert.Equal(t, value, b[0].Value)
	}
}

func TestLiteLiteralSettingNames(t *testing.T) {
	ctx := t.Context()
	db, svc, call := openLiteJourney(t, filepath.Join(t.TempDir(), "literal.db"))
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	trace := func(outcome, bindings string) {
		t.Helper()
		call(ctx, "akashi_trace", map[string]any{
			"repo_url": "https://example.invalid/org/inventory.git", "decision_type": "architecture",
			"confidence": .8, "outcome": outcome, "bindings": bindings,
		})
	}
	trace("Use independent inventory refresh schedules.", `[{"parameter":"Cache lifetime","value":"5m"},{"parameter":"pool._retry_delay","value":"30s"}]`)
	trace("Increase the cache lifetime for the API.", `[{"parameter":"cache.lifetime","value":"60m"}]`)
	require.NoError(t, svc.DrainAsync(ctx))
	for name, value := range map[string]string{"Cache lifetime": "5m", "pool._retry_delay": "30s"} {
		raw := call(ctx, "akashi_check", map[string]any{"project": "inventory", "query": name, "limit": 1})
		var result model.CheckResponse
		require.NoError(t, json.Unmarshal([]byte(raw), &result))
		require.Len(t, result.Decisions, 1)
		require.Len(t, result.Decisions[0].Bindings, 1, name)
		assert.Equal(t, name, result.Decisions[0].Bindings[0].Parameter)
		assert.Equal(t, value, result.Decisions[0].Bindings[0].Value)
		assert.True(t, result.PartialMatch)
		assert.NotContains(t, string(raw), "precedent_ref_hint")
	}
	raw := call(ctx, "akashi_check", map[string]any{"project": "inventory", "query": "cache.lifetime"})
	assert.Contains(t, string(raw), "Declared values differ")
	assert.NotContains(t, string(raw), "precedent_ref_hint")
}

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

// Resolution leaves both decisions searchable. An agent should be able to
// identify the winning rule even when its search only finds the losing one.
func TestLiteResolvedPrecedent(t *testing.T) {
	ctx := t.Context()
	db, svc, call := openLiteJourney(t, filepath.Join(t.TempDir(), "precedent.db"))
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	trace := func(ttl string, confidence float64) uuid.UUID {
		t.Helper()
		raw := call(ctx, "akashi_trace", map[string]any{
			"repo_url":      "https://example.invalid/org/inventory.git",
			"decision_type": "architecture", "confidence": confidence,
			"outcome":  "Set cache.ttl to " + ttl + " for inventory lookups.",
			"bindings": `[{"parameter":"cache.ttl","value":"` + ttl + `"}]`,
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
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &page))
		require.Len(t, page.Conflicts, 1)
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
	pending := check("cache.ttl", 2)
	require.Len(t, pending.Decisions, 2)
	assert.Nil(t, pending.Hint, "a reviewer has yet to choose between these rules")

	open := list("open")
	const note = "Refresh inventory every quarter hour."
	call(ctx, "akashi_resolve", map[string]any{
		"conflict_id": open.ID.String(), "winning_decision_id": winner.String(),
		"status": "resolved", "resolution_note": note,
	})
	closed := list("resolved")
	assert.Equal(t, open.ID, closed.ID)
	assert.Equal(t, winner, closed.Winner)
	assert.Equal(t, note, closed.Note)

	both := check("cache.ttl", 2)
	require.Len(t, both.Decisions, 2)
	assert.ElementsMatch(t, []uuid.UUID{winner, loser}, []uuid.UUID{both.Decisions[0].ID, both.Decisions[1].ID})
	assert.Equal(t, &winner, both.Hint)
	assert.False(t, both.ActionNeeded)

	only := check("60m", 1)
	require.Len(t, only.Decisions, 1)
	assert.Equal(t, loser, only.Decisions[0].ID)
	assert.Nil(t, only.Hint, "the only search result lost the review")
	assert.True(t, only.ActionNeeded)
	assert.Contains(t, strings.ToLower(only.Summary), "overridden")
	assert.Contains(t, only.Summary, "Do not apply or cite it")
}

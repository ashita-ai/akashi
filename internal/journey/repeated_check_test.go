package journey

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRepeatedCheckHistory(t *testing.T) {
	ctx := t.Context()
	db, svc, call := openLiteJourney(t, filepath.Join(t.TempDir(), "repeat.db"))
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	ids := make(map[uuid.UUID]bool)
	for range 5 {
		raw := call(ctx, "akashi_trace", map[string]any{
			"repo_url": "https://example.invalid/org/library.git", "decision_type": "architecture", "outcome": "Keep the bookshelf in cold storage.", "confidence": 0.8,
		})
		var trace struct {
			ID uuid.UUID `json:"decision_id"`
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &trace))
		ids[trace.ID] = true
		require.NoError(t, svc.DrainAsync(ctx))
	}
	require.Len(t, ids, 5)
	type entry struct {
		ID    uuid.UUID `json:"id"`
		Count int       `json:"occurrences"`
	}
	check := func(format string) []entry {
		raw := call(ctx, "akashi_check", map[string]any{"query": "bookshelf", "project": "library", "format": format})
		var reply struct {
			Decisions []entry `json:"decisions"`
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &reply))
		return reply.Decisions
	}
	compact := check("concise")
	full := check("full")
	require.Len(t, compact, 1)
	require.Len(t, full, 5)
	assert.Equal(t, 5, compact[0].Count)
	assert.Equal(t, full[0].ID, compact[0].ID)
	for _, e := range full {
		delete(ids, e.ID)
	}
	assert.Empty(t, ids)
}

package compact_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/compact"
	"github.com/ashita-ai/akashi/internal/model"
)

func TestRepeatedCheckStatements(t *testing.T) {
	d := model.Decision{ID: uuid.New(), AgentID: "a", DecisionType: "architecture", Outcome: "Retain the current export format.", CreatedAt: time.Now()}
	resp := model.CheckResponse{HasPrecedent: true}
	for i := 0; i < 5; i++ {
		row := d
		if i > 0 {
			row.ID = uuid.New()
		}
		row.CreatedAt = d.CreatedAt.Add(-time.Duration(i) * time.Hour)
		row.RunID = uuid.New()
		row.ContentHash = row.ID.String()
		resp.Decisions = append(resp.Decisions, row)
	}
	got := compact.CheckResult(resp, true)
	rows := got["decisions"].([]map[string]any)
	require.Len(t, rows, 1)
	assert.Equal(t, 1, got["relevant_count"])
	assert.Equal(t, 5, rows[0]["occurrences"])
	assert.Equal(t, d.ID.String(), got["precedent_ref_hint"])
	assert.Contains(t, got["summary"], "4 repeats")
	assert.Equal(t, false, got["action_needed"])
	require.Len(t, resp.Decisions, 5)
	assert.NotEqual(t, d.ID, resp.Decisions[1].ID)
	compactJSON, err := json.Marshal(got)
	require.NoError(t, err)
	resp.BrowseOnly = true
	original := compact.CheckResult(resp, true)
	require.Len(t, original["decisions"], 5)
	browseJSON, err := json.Marshal(original)
	require.NoError(t, err)
	t.Logf("concise check %d bytes, ungrouped browse %d bytes", len(compactJSON), len(browseJSON))
	assert.Less(t, len(compactJSON), len(browseJSON))
	resp.BrowseOnly = false
	resp.Decisions[1].Outcome = "Keep another format."
	resp.Decisions[3].AgentID = "b"
	resp.Decisions[4].ConflictCount = 1
	got = compact.CheckResult(resp, false)
	assert.NotContains(t, got, "precedent_ref_hint")
	rows = got["decisions"].([]map[string]any)
	require.Len(t, rows, 4)
	assert.Equal(t, 2, rows[0]["occurrences"])
	for i, j := range []int{0, 1, 3, 4} {
		assert.Equal(t, resp.Decisions[j].ID, rows[i]["id"])
	}
	assert.NotContains(t, rows[3], "occurrences")
}

func TestKeepDistinctStatements(t *testing.T) {
	prefix := strings.Repeat("x", 300)
	a, b := prefix+"first", prefix+"second"
	base := model.Decision{ID: uuid.New(), AgentID: "a", Outcome: "Same text.", Reasoning: &a}
	for name, edit := range map[string]func(*model.CheckResponse){
		"different reason beyond truncation": func(r *model.CheckResponse) { r.Decisions[1].Reasoning = &b },
		"hidden conflict":                    func(r *model.CheckResponse) { r.Decisions[1].ConflictCitationBlocked = true },
		"resolution":                         func(r *model.CheckResponse) { r.Decisions[1].ConflictFate.Lost = 1 },
		"negative verdict": func(r *model.CheckResponse) {
			r.Decisions[1].AssessmentSummary = &model.AssessmentSummary{Total: 1, Incorrect: 1}
		},
		"project":    func(r *model.CheckResponse) { r.Decisions[1].Project = &a },
		"metadata":   func(r *model.CheckResponse) { r.Decisions[1].Metadata = map[string]any{"env": "test"} },
		"confidence": func(r *model.CheckResponse) { r.Decisions[1].Confidence = 0.8 },
		"binding":    func(r *model.CheckResponse) { r.DeclaredBindingKey = "key" },
		"partial":    func(r *model.CheckResponse) { r.PartialMatch = true },
		"degraded":   func(r *model.CheckResponse) { r.ScoringWarning = "checks incomplete" },
		"dispute": func(r *model.CheckResponse) {
			r.Conflicts = []model.DecisionConflict{{Status: "open", DecisionBID: r.Decisions[1].ID}}
		},
		"pending": func(r *model.CheckResponse) { r.Decisions[1].PendingReplacement = true },
	} {
		t.Run(name, func(t *testing.T) {
			resp := model.CheckResponse{HasPrecedent: true, Decisions: []model.Decision{base, base}}
			resp.Decisions[1].ID = uuid.New()
			edit(&resp)
			got := compact.CheckResult(resp, true)
			assert.Len(t, got["decisions"], 2)
			assert.NotContains(t, got["summary"], "repeats")
		})
	}
}

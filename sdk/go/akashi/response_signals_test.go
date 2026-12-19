package akashi

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Decode literal HTTP payloads so a missing SDK field cannot silently
// disappear from both the test fixture and the result.
func decodeSignalResponse(t *testing.T, status int, data string, dest any) {
	t.Helper()
	resp := &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(strings.NewReader(`{"data":` + data + `}`)),
	}
	defer func() { _ = resp.Body.Close() }()
	require.NoError(t, handleResponse(resp, dest))
}

func TestCheckResponseSignals(t *testing.T) {
	var result CheckResponse
	decodeSignalResponse(t, http.StatusOK, `{
		"has_precedent":true,
		"scoring_warning":"Some comparisons are incomplete.",
		"decisions":[{"assessment_unavailable":true}, {"assessment_summary":{"total":1,"correct":1}}],
		"prior_resolutions":[{"winner_warning":"Verify the recorded winner."}, {}]
	}`, &result)

	require.Len(t, result.Decisions, 2)
	require.Len(t, result.PriorResolutions, 2)
	assert.Equal(t, "Some comparisons are incomplete.", result.ScoringWarning)
	assert.True(t, result.Decisions[0].AssessmentUnavailable)
	assert.Nil(t, result.Decisions[0].AssessmentSummary)
	assert.False(t, result.Decisions[1].AssessmentUnavailable)
	assert.Equal(t, &AssessmentSummary{Total: 1, Correct: 1}, result.Decisions[1].AssessmentSummary)
	assert.Equal(t, "Verify the recorded winner.", result.PriorResolutions[0].WinnerWarning)
	assert.Empty(t, result.PriorResolutions[1].WinnerWarning)
}

func TestCheckResponseBindingsAndReplacement(t *testing.T) {
	var result CheckResponse
	decodeSignalResponse(t, http.StatusOK, `{
		"has_precedent":true,
		"decisions":[{"bindings":[{
			"id":"11111111-2222-4333-8444-555555555555",
			"decision_id":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
			"org_id":"12345678-abcd-4123-8901-234567890abc",
			"parameter":"Cache TTL","value":"5 minutes",
			"parameter_key":"cache.ttl","value_key":"5.minutes","provenance":"declared"
		}]}],
		"supersedes_suggestions":[{"superseding_outcome":"Cache for five minutes.","superseded_outcome":"Disable caching."}]
	}`, &result)
	require.Len(t, result.Decisions, 1)
	assert.Equal(t, []Binding{{
		ID:         uuid.MustParse("11111111-2222-4333-8444-555555555555"),
		DecisionID: uuid.MustParse("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"),
		OrgID:      uuid.MustParse("12345678-abcd-4123-8901-234567890abc"),
		Parameter:  "Cache TTL", Value: "5 minutes",
		ParameterKey: "cache.ttl", ValueKey: "5.minutes", Provenance: "declared",
	}}, result.Decisions[0].Bindings)
	require.Len(t, result.SupersedesSuggestions, 1)
	assert.Equal(t, "Cache for five minutes.", result.SupersedesSuggestions[0].SupersedingOutcome)
	assert.Equal(t, "Disable caching.", result.SupersedesSuggestions[0].SupersededOutcome)
}

func TestTraceResponseSignals(t *testing.T) {
	const data = `{
		"run_id":"11111111-2222-4333-8444-555555555555",
		"decision_id":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		"event_count":3,
		"embedding_skipped":true,
		"warnings":["Evidence missing.", "Precedent unavailable."],
		"confidence_adjusted":true,
		"original_confidence":0.9734,
		"stored_confidence":0.8217,
		"confidence_reasons":["No evidence", "No reasoning"]
	}`
	var result TraceResponse
	decodeSignalResponse(t, http.StatusCreated, data, &result)
	assert.Equal(t, float32(0.9734), result.OriginalConfidence)
	assert.Equal(t, float32(0.8217), result.StoredConfidence)
	raw, err := json.Marshal(result)
	require.NoError(t, err)
	assert.JSONEq(t, data, string(raw))
}

func TestResponseSignalsOmitted(t *testing.T) {
	var check CheckResponse
	decodeSignalResponse(t, http.StatusOK, `{
		"has_precedent":true,"decisions":[{}],"prior_resolutions":[{}],"supersedes_suggestions":[{}]
	}`, &check)
	assert.Equal(t, CheckResponse{
		HasPrecedent: true, Decisions: []Decision{{}},
		PriorResolutions: []ConflictResolution{{}}, SupersedesSuggestions: []SupersedesSuggestion{{}},
	}, check)

	var trace TraceResponse
	decodeSignalResponse(t, http.StatusCreated, `{"event_count":1}`, &trace)
	assert.Equal(t, TraceResponse{EventCount: 1}, trace)
}

// Exercise the same handoffs in every SDK, including false and missing
// fields that a full-format struct can silently conflate.
func TestConciseHandoffs(t *testing.T) {
	data, err := os.ReadFile("../../../examples/python/handoff/cases.jsonl")
	require.NoError(t, err)
	rows := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	require.Len(t, rows, 96)
	for _, raw := range rows {
		var row struct {
			ID      uuid.UUID       `json:"id"`
			State   string          `json:"state"`
			Setting string          `json:"setting"`
			Check   json.RawMessage `json:"check"`
		}
		require.NoError(t, json.Unmarshal(raw, &row))
		var result CheckResponse
		decodeSignalResponse(t, http.StatusOK, string(row.Check), &result)
		require.NotNil(t, result.ActionNeeded)
		require.NotNil(t, result.RelevantCount)
		assert.NotEmpty(t, result.Summary)
		assert.Equal(t, len(result.Decisions), *result.RelevantCount)
		blocked := row.State == "open" || row.State == "incorrect"
		assert.Equal(t, blocked, *result.ActionNeeded)
		if blocked {
			assert.Nil(t, result.PrecedentRefHint)
		} else {
			assert.Equal(t, &row.ID, result.PrecedentRefHint)
		}
		for _, d := range result.Decisions {
			require.Len(t, d.Bindings, 1)
			assert.Equal(t, row.Setting, d.Bindings[0].Parameter)
		}
	}
}

func TestConciseCheckWarnings(t *testing.T) {
	var result CheckResponse
	decodeSignalResponse(t, http.StatusOK, `{
        "has_precedent":true,"partial_match":true,"action_needed":false,
        "decisions":[{"outcome_truncated":true,"task":"Archive limits","occurrences":2,"context_note":"Verify."}],
        "conflicts":[{"consensus_note":"Check both rules."}],
        "prior_resolutions":[{"conflict_id":"11111111-2222-4333-8444-555555555555","winner_warning":"Verify."}]
    }`, &result)
	require.Len(t, result.Decisions, 1)
	assert.True(t, result.Decisions[0].OutcomeTruncated)
	assert.Equal(t, "Archive limits", result.Decisions[0].Task)
	assert.Equal(t, 2, result.Decisions[0].Occurrences)
	assert.Equal(t, "Verify.", result.Decisions[0].ContextNote)
	require.Len(t, result.Conflicts, 1)
	assert.Equal(t, "Check both rules.", result.Conflicts[0].ConsensusNote)
	require.Len(t, result.PriorResolutions, 1)
	require.NotNil(t, result.PriorResolutions[0].ConflictID)
	assert.Equal(t, "11111111-2222-4333-8444-555555555555", result.PriorResolutions[0].ConflictID.String())
}

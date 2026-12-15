package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/conflicts"
)

type localJudge func(context.Context, conflicts.ValidateInput) (conflicts.ValidationResult, error)

func (v localJudge) Validate(ctx context.Context, i conflicts.ValidateInput) (conflicts.ValidationResult, error) {
	return v(ctx, i)
}

func TestEvaluateJudgeOrder(t *testing.T) {
	pairs := []conflicts.EvalPair{
		{Input: conflicts.ValidateInput{OutcomeA: "left", OutcomeB: "right", ProjectA: "billing", ProjectB: "accounts", CreatedA: time.Unix(1, 0), TicketRefsB: []string{"issue-2"}, TopicSimilarity: .75}, ExpectedRelationship: "contradiction"},
		{Input: conflicts.ValidateInput{OutcomeA: "retired", OutcomeB: "new"}, ExpectedRelationship: "supersession"},
		{Input: conflicts.ValidateInput{OutcomeA: "timeout", OutcomeB: "partial"}, ExpectedRelationship: "contradiction"},
	}
	judge := localJudge(func(_ context.Context, i conflicts.ValidateInput) (conflicts.ValidationResult, error) {
		switch i.OutcomeA {
		case "left", "partial":
			return conflicts.ValidationResult{Relationship: "contradiction"}, nil
		case "right":
			assert.Equal(t, "billing", i.ProjectB)
			assert.Equal(t, time.Unix(1, 0), i.CreatedB)
			assert.Equal(t, []string{"issue-2"}, i.TicketRefsA)
			assert.Equal(t, .75, i.TopicSimilarity)
			return conflicts.ValidationResult{Relationship: "complementary"}, nil
		case "timeout":
			return conflicts.ValidationResult{}, context.DeadlineExceeded
		default:
			return conflicts.ValidationResult{Relationship: "supersession"}, nil
		}
	})
	first := evaluateJudge(t.Context(), judge, pairs, false)
	second := evaluateJudge(t.Context(), judge, pairs, true)
	require.Equal(t, 1, first.Metrics.Errors)
	assert.Equal(t, "timeout", first.Results[2].Error)
	assert.Equal(t, 1, first.Metrics.TruePositives)
	assert.Equal(t, 1, first.Metrics.TrueNegatives)
	assert.Equal(t, 1, second.Metrics.FalseNegatives)
	assert.Len(t, first.ElapsedMS, 3)
	r := judgeReport{Runs: []judgeRun{first, second}}
	r.compare()
	assert.Equal(t, 2, r.Comparable)
	assert.Equal(t, 1, r.ChangedAlerts)
	assert.Equal(t, 1, r.ChangedClass)
	assert.Equal(t, pairs[0].Input, reverseInput(reverseInput(pairs[0].Input)))
}

func TestOllamaCancelAndRedaction(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	judge := localJudge(func(_ context.Context, _ conflicts.ValidateInput) (conflicts.ValidationResult, error) {
		cancel()
		return conflicts.ValidationResult{}, errors.New("private diagnostic")
	})
	r := evaluateJudge(ctx, judge, conflicts.DefaultEvalDataset(), false)
	require.Len(t, r.Results, 1)
	assert.Equal(t, "validation failed", r.Results[0].Error)
}

func TestOllamaDirect(t *testing.T) {
	t.Chdir(t.TempDir())
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, "/api/chat", r.URL.Path)
		var req map[string]any
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, false, req["think"])
		assert.Equal(t, "test-model", req["model"])
		assert.NotNil(t, req["format"])
		// Always selecting A is a direction change on every reversed pair.
		content := `{"relationship":"supersession","question":"","replaces":"A: replaces the previous rule","category":"factual","severity":"low","explanation":"The first replaces the second."}`
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"message": map[string]string{"content": content}}))
	}))
	defer srv.Close()
	t.Setenv("OLLAMA_URL", srv.URL)
	t.Setenv("AKASHI_CONFLICT_OLLAMA_NO_THINK", "true")
	t.Setenv("AKASHI_CONFLICT_OLLAMA_STRUCTURED", "true")
	t.Setenv("AKASHI_CONFLICT_LLM_MODEL", "")
	require.Equal(t, 1, runOllama(t.Context(), false, false, 0, 0))
	t.Setenv("AKASHI_CONFLICT_LLM_MODEL", "test-model")
	require.Equal(t, 0, runOllama(t.Context(), true, true, 0, 0))
	require.Equal(t, 2*len(conflicts.DefaultEvalDataset()), int(calls.Load()))
	files, err := filepath.Glob("eval-results/ollama_*.json")
	require.NoError(t, err)
	require.Len(t, files, 1)
	info, err := os.Stat(files[0])
	require.NoError(t, err)
	assert.Zero(t, info.Mode().Perm()&0077)
	body, err := os.ReadFile(filepath.Clean(files[0]))
	require.NoError(t, err)
	assert.NotContains(t, string(body), srv.URL)
	var report judgeReport
	require.NoError(t, json.Unmarshal(body, &report))
	require.Len(t, report.Runs, 2)
	assert.Equal(t, len(conflicts.DefaultEvalDataset()), report.Comparable)
	assert.Equal(t, report.Comparable, report.ComparableSupersessions)
	assert.Equal(t, report.Comparable, report.ChangedDirections)
	assert.Zero(t, report.ChangedClass)
	require.NotEmpty(t, report.Runs[0].Results)
	assert.Equal(t, "A", report.Runs[0].Results[0].SupersedingSide)
	assert.True(t, report.NoThink)
	assert.True(t, report.Structured)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	require.Equal(t, 1, runOllama(canceled, false, false, 0, 0))
}

func TestSaveResultsDoesNotClobber(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, marker := range []string{"first", "second"} {
		require.NoError(t, saveResults("lite", marker))
	}
	files, err := filepath.Glob("eval-results/lite_*.json")
	require.NoError(t, err)
	require.Len(t, files, 2)
	var values []string
	for _, path := range files {
		b, err := os.ReadFile(filepath.Clean(path))
		require.NoError(t, err)
		values = append(values, string(b))
	}
	assert.ElementsMatch(t, []string{`"first"`, `"second"`}, values)
}

func TestEvaluateJudgeSupersessionOrder(t *testing.T) {
	for _, tc := range []struct {
		name, forward, reverse string
		comparable, changed    int
	}{
		{"original A supersedes B", "A", "B", 1, 0},
		{"original B supersedes A", "B", "A", 1, 0},
		{"always first", "A", "A", 1, 1},
		{"always second", "B", "B", 1, 1},
		{"missing side", "", "B", 0, 0},
		{"invalid side", "A", "both", 0, 0},
		{"timeout", "A", "timeout", 0, 0},
		{"changed class", "A", "unrelated", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pairs := []conflicts.EvalPair{{Input: conflicts.ValidateInput{OutcomeA: "left", OutcomeB: "right"}, ExpectedRelationship: "supersession"}}
			judge := localJudge(func(_ context.Context, i conflicts.ValidateInput) (conflicts.ValidationResult, error) {
				side := tc.forward
				if i.OutcomeA == "right" {
					side = tc.reverse
				}
				switch side {
				case "timeout":
					return conflicts.ValidationResult{}, context.DeadlineExceeded
				case "unrelated":
					return conflicts.ValidationResult{Relationship: "unrelated"}, nil
				default:
					return conflicts.ValidationResult{Relationship: "supersession", SupersedingSide: side}, nil
				}
			})
			r := judgeReport{Runs: []judgeRun{
				evaluateJudge(t.Context(), judge, pairs, false), evaluateJudge(t.Context(), judge, pairs, true),
			}}
			r.compare()
			assert.Equal(t, tc.comparable, r.ComparableSupersessions)
			assert.Equal(t, tc.changed, r.ChangedDirections)
			assert.Zero(t, r.ChangedAlerts)
			if tc.comparable == 1 {
				assert.Zero(t, r.ChangedClass)
				assert.Equal(t, tc.forward, r.Runs[0].Results[0].SupersedingSide)
				assert.Equal(t, tc.reverse, r.Runs[1].Results[0].SupersedingSide)
			}
		})
	}
}

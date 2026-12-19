package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/conflicts"
)

// akashiCorpus is the labelled gold corpus as it stands: 93 contradictions in
// 2772 pairs, an observed base rate of 3.355%. The label-noise correction is
// inadmissible against it for any labeller whose false-flag rate exceeds that.
func akashiCorpus() map[string]int {
	return map[string]int{
		conflicts.GoldRelated:       2017,
		"supersession":              627,
		conflicts.GoldContradiction: 93,
		"unrelated":                 35,
	}
}

// goldResults includes at least one row per class for a complete projection.
func goldResults() []conflicts.EvalResult {
	return []conflicts.EvalResult{
		{ExpectedRelationship: conflicts.GoldContradiction, ActualRelationship: conflicts.GoldContradiction},
		{ExpectedRelationship: conflicts.GoldContradiction, ActualRelationship: "complementary"},
		{ExpectedRelationship: conflicts.GoldRelated, ActualRelationship: "complementary"},
		{ExpectedRelationship: conflicts.GoldRelated, ActualRelationship: conflicts.GoldContradiction},
		{ExpectedRelationship: "unrelated", ActualRelationship: "unrelated"},
		{ExpectedRelationship: "supersession", ActualRelationship: "supersession"},
	}
}

// captureStdout runs fn with os.Stdout redirected and returns what it printed.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	orig := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = orig }()

	done := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()

	fn()
	require.NoError(t, w.Close())
	return <-done
}

// The behaviour docs/conflict-detection.md promises operators: an inadmissible
// correction fails the run. Before this, reportGold printed a WARNING and
// returned nothing, so a CI job checking $? saw a green run on a base rate the
// tool had just declared unestablished.
func TestReportGold_InadmissibleCorrectionReturnsError(t *testing.T) {
	// Akashi's own 200-pair re-rate: false-flag rate 5.7% against a 3.355%
	// observed base rate, so the positivity condition fails.
	cal := &conflicts.LabelCalibration{Sensitivity: 0.817, Specificity: 0.943, N: 200}

	var err error
	out := captureStdout(t, func() {
		err = reportGold(goldResults(), "gpt-5", akashiCorpus(), cal)
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "not established")
	assert.NotZero(t, exitBaseRateUnestablished, "the error must map to a non-zero exit code")

	// The message names the positivity condition in the operator's terms.
	assert.Contains(t, out, "Positivity condition")
	assert.Contains(t, out, "false-flag rate")

	// The operator paid for the run: the full report prints anyway, and the
	// confusion matrix comes after the warning rather than being suppressed
	// by it.
	warn := strings.Index(out, "WARNING")
	matrix := strings.Index(out, "gold (row)")
	require.NotEqual(t, -1, warn)
	require.NotEqual(t, -1, matrix)
	assert.Less(t, warn, matrix, "exit code signals distrust; it must not truncate the report")
}

// The queue line is the one that gets screenshotted, grepped and pasted into a
// dashboard. A caveat printed below it does not travel with it, so the
// disqualification has to be on the same line as the number it disqualifies —
// which means the correction must be resolved before that line is printed.
func TestReportGold_InadmissibleCorrectionMarksTheQueueLineItself(t *testing.T) {
	cal := &conflicts.LabelCalibration{Sensitivity: 0.817, Specificity: 0.943, N: 200}

	out := captureStdout(t, func() {
		_ = reportGold(goldResults(), "gpt-5", akashiCorpus(), cal)
	})

	var queueLine string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "corpus-projected queue") {
			queueLine = line
			break
		}
	}
	require.Contains(t, queueLine, "pairs, precision", "the projection headline must still print")
	assert.Contains(t, queueLine, "BASE RATE UNESTABLISHED",
		"the headline carries the precision figure, so it must carry the disqualification too")

	// And the marker must appear before the correction block, not only inside
	// it — otherwise it has not travelled with the number.
	assert.Less(t, strings.Index(out, "BASE RATE UNESTABLISHED"), strings.Index(out, "label-noise correction"))
}

// The converse: an admissible correction must leave the headline clean, or the
// marker becomes noise operators learn to ignore.
func TestReportGold_AdmissibleCorrectionLeavesTheQueueLineUnmarked(t *testing.T) {
	cal := &conflicts.LabelCalibration{Sensitivity: 0.90, Specificity: 0.995, N: 200}

	out := captureStdout(t, func() {
		_ = reportGold(goldResults(), "gpt-5", akashiCorpus(), cal)
	})

	assert.NotContains(t, out, "BASE RATE UNESTABLISHED")
}

func TestReportGold_AdmissibleCorrectionReturnsNil(t *testing.T) {
	// A labeller whose false-flag rate (0.5%) sits below the 3.355% base rate.
	cal := &conflicts.LabelCalibration{Sensitivity: 0.90, Specificity: 0.995, N: 200}

	var err error
	out := captureStdout(t, func() {
		err = reportGold(goldResults(), "gpt-5", akashiCorpus(), cal)
	})

	require.NoError(t, err)
	assert.Contains(t, out, "corrected")
	assert.NotContains(t, out, "WARNING")
}

func TestReportGold_NoCalibrationReturnsNil(t *testing.T) {
	var err error
	out := captureStdout(t, func() {
		err = reportGold(goldResults(), "gpt-5", akashiCorpus(), nil)
	})

	require.NoError(t, err)
	assert.NotContains(t, out, "label-noise correction")
}

// A corpus with no contradiction-labelled rows has no observed base rate to
// correct. That is not a failure, but silence would let an operator who passed
// the flags believe the figures were corrected.
func TestReportGold_ZeroBaseRateExplainsTheSkip(t *testing.T) {
	corpus := map[string]int{conflicts.GoldRelated: 400, "supersession": 100}
	cal := &conflicts.LabelCalibration{Sensitivity: 0.817, Specificity: 0.943, N: 200}

	var err error
	out := captureStdout(t, func() {
		err = reportGold(goldResults(), "gpt-5", corpus, cal)
	})

	require.NoError(t, err, "an absent base rate is not an inadmissible one")
	assert.Contains(t, out, "label-noise correction: SKIPPED")
	assert.Contains(t, out, "none are labelled")
	assert.Contains(t, out, "500 pairs")
}

func TestRunGoldMode_RejectsNonPositiveConcurrency(t *testing.T) {
	ctx := context.Background()
	assert.Equal(t, 1, runGoldMode(ctx, 10, 0, "gpt-4o-mini", time.Second, "", conflicts.SplitAll, false, false, nil))
	assert.Equal(t, 1, runGoldMode(ctx, 10, -2, "gpt-4o-mini", time.Second, "", conflicts.SplitAll, false, false, nil))
	assert.Equal(t, 1, runGoldMode(ctx, 10, 2, "gpt-4o-mini", time.Second, "", conflicts.SplitLockedBlind, false, false, nil))
}

func TestReportGold_SeparatesBindingAndBindingExtractedChannels(t *testing.T) {
	results := []conflicts.EvalResult{
		{
			Label:                "gold/contradiction/b1",
			ScoringMethod:        "binding_v1",
			ExpectedRelationship: conflicts.GoldContradiction,
			ActualRelationship:   conflicts.GoldContradiction,
			Correct:              true,
			ConflictExpected:     true,
			ConflictActual:       true,
		},
		{
			Label:                "gold/contradiction/be1",
			ScoringMethod:        "binding_extracted_v1",
			ExpectedRelationship: conflicts.GoldContradiction,
			ActualRelationship:   conflicts.GoldContradiction,
			Correct:              true,
			ConflictExpected:     true,
			ConflictActual:       true,
		},
		{
			Label:                "gold/related/be2",
			ScoringMethod:        "binding_extracted_v1",
			ExpectedRelationship: conflicts.GoldRelated,
			ActualRelationship:   conflicts.GoldContradiction,
			Correct:              false,
			ConflictExpected:     false,
			ConflictActual:       true,
		},
		{
			Label:                "gold/related/llm1",
			ScoringMethod:        "llm_v2",
			ExpectedRelationship: conflicts.GoldRelated,
			ActualRelationship:   "complementary",
			Correct:              true,
			ConflictExpected:     false,
			ConflictActual:       false,
		},
	}

	var err error
	out := captureStdout(t, func() {
		err = reportGold(results, "gpt-5", akashiCorpus(), nil)
	})
	require.NoError(t, err)

	assert.Contains(t, out, "by scoring_method (channels reported separately):")

	var bindingLine, extractedLine, llmLine string
	for _, line := range strings.Split(out, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "binding_v1 "):
			bindingLine = trimmed
		case strings.HasPrefix(trimmed, "binding_extracted_v1 "):
			extractedLine = trimmed
		case strings.HasPrefix(trimmed, "llm_v2 "):
			llmLine = trimmed
		}
	}

	require.NotEmpty(t, bindingLine, "binding_v1 must have its own row")
	require.NotEmpty(t, extractedLine, "binding_extracted_v1 must have its own row")
	require.NotEmpty(t, llmLine, "llm_v2 must have its own row")

	// binding_v1: 1 TP, 0 FP -> 100.0% precision; must never be pooled with
	// binding_extracted_v1 (1 TP, 1 FP -> 50.0% precision).
	assert.Contains(t, bindingLine, "n=1")
	assert.Contains(t, bindingLine, "precision=100.0%")
	assert.Contains(t, extractedLine, "n=2")
	assert.Contains(t, extractedLine, "precision= 50.0%")
	assert.Contains(t, llmLine, "n=1")
}

func TestPrintScorerEvalResult_SeparatesBindingChannels(t *testing.T) {
	out := captureStdout(t, func() {
		printScorerEvalResult(scorerEvalResult{
			Precision:      0.75,
			TruePositives:  3,
			FalsePositives: 1,
			TotalLabeled:   4,
			ByScoringMethod: map[string]scorerMethodResult{
				"binding_v1": {
					Precision:      1.0,
					TruePositives:  2,
					FalsePositives: 0,
					TotalLabeled:   2,
				},
				"binding_extracted_v1": {
					Precision:      0.5,
					TruePositives:  1,
					FalsePositives: 1,
					TotalLabeled:   2,
				},
			},
		})
	})

	assert.Contains(t, out, "by scoring_method (channels reported separately):")
	assert.Contains(t, out, "binding_v1")
	assert.Contains(t, out, "100.0% (2 TP, 0 FP, 2 labeled)")
	assert.Contains(t, out, "binding_extracted_v1")
	assert.Contains(t, out, "50.0% (1 TP, 1 FP, 2 labeled)")
}

func TestStratifyGold_RespectsBudgetAndCoversClasses(t *testing.T) {
	var corpus []conflicts.EvalPair
	for _, rel := range []string{"contradiction", "supersession", "complementary", "unrelated"} {
		for i := range 100 {
			corpus = append(corpus, conflicts.EvalPair{ExpectedRelationship: rel, Label: fmt.Sprintf("%s-%d", rel, i)})
		}
	}
	for _, limit := range []int{0, 1, 2, 3, 4, 10, 100, 200, 399, 400, 500} {
		t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
			sample := stratifyGold(corpus, limit)
			want := len(corpus)
			if limit > 0 {
				want = min(want, limit)
			}
			require.Len(t, sample, want)
			counts := make(map[string]int)
			seen := make(map[string]bool)
			for _, pair := range sample {
				require.False(t, seen[pair.Label], "duplicate pair %s", pair.Label)
				seen[pair.Label] = true
				counts[pair.ExpectedRelationship]++
			}
			assert.Len(t, counts, min(want, 4))
			assert.Positive(t, counts["contradiction"])
			if limit == 200 {
				assert.Equal(t, map[string]int{
					"contradiction": 100, "complementary": 40, "supersession": 50, "unrelated": 10,
				}, counts)
			}
		})
	}
	// A single available stratum can fill the entire requested sample.
	assert.Len(t, stratifyGold(corpus[100:200], 75), 75)
}

func TestSpread_CoversWholeTimeRange(t *testing.T) {
	pairs := make([]conflicts.EvalPair, 9)
	for i := range pairs {
		pairs[i].Label = fmt.Sprint(i)
	}
	sample := spread(pairs, 5)
	require.Len(t, sample, 5)
	for i, p := range sample {
		assert.Equal(t, fmt.Sprint(2*i), p.Label)
	}
	assert.Equal(t, "4", spread(pairs, 1)[0].Label)
}

func TestReportGold_IncompleteRun(t *testing.T) {
	results := append(goldResults(), conflicts.EvalResult{ExpectedRelationship: "unrelated", Error: "timeout"})
	for _, sample := range [][]conflicts.EvalResult{results, results[len(results)-1:]} {
		var err error
		out := captureStdout(t, func() {
			err = reportGold(sample, "judge", akashiCorpus(), nil)
		})
		require.ErrorIs(t, err, errIncompleteEval)
		assert.Contains(t, out, "errors=1")
		assert.NotContains(t, out, "pairs, precision")
	}
}

func TestReportGold_MissingStrataAndZeroFalseFlags(t *testing.T) {
	var err error
	out := captureStdout(t, func() {
		err = reportGold(goldResults()[:1], "judge", akashiCorpus(), nil)
	})
	require.NoError(t, err)
	assert.Contains(t, out, "missing classes")
	assert.NotContains(t, out, "pairs, precision")

	out = captureStdout(t, func() {
		err = reportGold(goldResults()[2:3], "judge", akashiCorpus(), nil)
	})
	require.NoError(t, err)
	assert.Contains(t, out, "false-positive rate: 0.00% (0 of 1)")
	assert.NotContains(t, out, "contradiction precision:")
}

func TestRunValidatorEval_RejectsIncompleteMetrics(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"data": validatorEvalResponse{Metrics: conflicts.EvalMetrics{
				TotalPairs: 4, Errors: 3, ConflictPrec: 1, ConflictRecall: 1,
			}},
		}))
	}))
	defer srv.Close()
	assert.Equal(t, 1, runValidatorEval(t.Context(), srv.URL, "test", false, 0, 0))
}

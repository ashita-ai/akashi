package main

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/conflicts"
	"github.com/ashita-ai/akashi/internal/model"
)

func runPairCLI(t *testing.T, args ...string) (int, string) {
	t.Helper()
	oldFlags, oldArgs, stderr := flag.CommandLine, os.Args, os.Stderr
	defer func() { flag.CommandLine, os.Args, os.Stderr = oldFlags, oldArgs, stderr }()
	var code int
	output := captureStdout(t, func() {
		os.Stderr = os.Stdout
		flag.CommandLine = flag.NewFlagSet("eval-conflicts", flag.ContinueOnError)
		os.Args = append([]string{"eval-conflicts"}, args...)
		code = run()
	})
	return code, output
}

func TestLitePairsOffline(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("AKASHI_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	// Deliberately mix correct and incorrect labels to cover all four cells.
	data := `{"a":"Enable TLS.","b":"Disable TLS.","conflict":true,"family":"private category"}
{"a":"Enable retries.","b":"Disable retries.","conflict":false}
{"a":"Keep private draft notes.","b":"Keep private draft notes.","conflict":false,"why":"private explanation"}
{"a":"Keep unit tests fast.","b":"Schedule the launch party.","conflict":true}`
	require.NoError(t, os.WriteFile("pairs.jsonl", []byte(data), 0o600))
	code, out := runPairCLI(t, "--mode=lite", "--pairs", "pairs.jsonl", "--check-order", "--save")
	require.Equal(t, 0, code, out)
	require.Contains(t, out, "4 labeled pairs")
	require.Equal(t, 2, strings.Count(out, "TP 1   FP 1   TN 1   FN 1"), out)
	require.Equal(t, 2, strings.Count(out, "Precision 50.0%   Recall 50.0%   F1 50.0%"))
	require.Contains(t, out, "0 changed alerts")
	require.Equal(t, 2, strings.Count(out, "pattern alerts   TP 1   FP 1"))
	require.Equal(t, 2, strings.Count(out, "word_overlap alerts   TP 0   FP 0"))
	require.NotContains(t, out, "private")

	files, err := filepath.Glob("eval-results/lite_*.json")
	require.NoError(t, err)
	require.Len(t, files, 1)
	b, err := os.ReadFile(filepath.Clean(files[0]))
	require.NoError(t, err)
	require.NotContains(t, string(b), "private")
	var saved struct {
		Forward []conflicts.EvalResult
		Reverse []conflicts.EvalResult
	}
	require.NoError(t, json.Unmarshal(b, &saved))
	require.Len(t, saved.Forward, 4)
	require.Equal(t, saved.Forward, saved.Reverse)
	require.Equal(t, "line 3", saved.Forward[2].Label)
	require.Empty(t, saved.Forward[2].Explanation)
	require.Equal(t, conflicts.LitePattern, saved.Forward[0].AlertBasis)
	require.Empty(t, saved.Forward[2].AlertBasis)
}

func TestLitePairsSaveFailure(t *testing.T) {
	t.Chdir(t.TempDir())
	pair := `{"a":"Keep private notes.","b":"Delete private notes.","conflict":true}`
	require.NoError(t, os.WriteFile("pairs.jsonl", []byte(pair), 0o600))
	// The output path already belongs to a file. Even a successful
	// evaluation must fail the command if its report cannot be saved.
	require.NoError(t, os.WriteFile("eval-results", []byte("existing data"), 0o600))
	code, out := runPairCLI(t, "--mode=lite", "--pairs=pairs.jsonl", "--save")
	require.Equal(t, 1, code, out)
	require.Contains(t, out, "failed to save evaluation results")
	require.NotContains(t, out, "private notes")
	data, err := os.ReadFile("eval-results")
	require.NoError(t, err)
	require.Equal(t, "existing data", string(data))
}

func TestLitePairsRejectInvalidInput(t *testing.T) {
	valid := `{"a":"A","b":"B","conflict":false}`
	for _, bad := range []string{
		"", "  ", "null", "[]", "{}", valid + valid, valid + " private",
		`{"a":"private","b":"b"}`,
		`{"a":"private","b":"b","conflict":null}`,
		`{"a":"private","b":"b","conflict":"false"}`,
		`{"a":"private","b":"b","conflict":false,"conflict":true}`,
		`{"a":"private","b":"b","conflict":true,"private":true}`,
		`{"a":"private","b":"b","conflict":true,"why":[]}`,
		`{"a":"private","b":"b","conflict":true,"family":42}`,
		`{"a":"private","b":" ","conflict":false}`,
		`{"a":12,"b":"private","conflict":false}`,
		`{"b":"private","conflict":false}`,
		`{"a":"private","b":"` + "\xff" + `","conflict":false}`,
		`{"a":"private","b":"` + strings.Repeat("x", model.MaxOutcomeLen+1) + `","conflict":false}`,
		strings.Repeat("x", 1<<20),
	} {
		pairs, err := readLitePairs(t.Context(), strings.NewReader(valid+"\n"+bad+"\n"))
		require.ErrorContains(t, err, "line 2")
		require.NotContains(t, err.Error(), "private")
		require.Empty(t, pairs)
	}
	_, err := readLitePairs(t.Context(), strings.NewReader(""))
	require.ErrorContains(t, err, "empty")
}

func TestLitePairsFailClosed(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, mode := range []string{"validator", "ollama", "gold", "benchmark", "scorer"} {
		code, out := runPairCLI(t, "--mode="+mode, "--pairs=missing.jsonl")
		require.Equal(t, 1, code)
		require.Contains(t, out, "--pairs requires --mode=lite")
	}
	code, out := runPairCLI(t, "--mode=lite", "--pairs=missing.jsonl")
	require.Equal(t, 1, code)
	require.Contains(t, out, "cannot open")
	require.NoError(t, os.WriteFile("bad.jsonl", []byte("{\"a\":\"private\"}\n"), 0o600))
	code, out = runPairCLI(t, "--mode=lite", "--pairs=bad.jsonl", "--save")
	require.Equal(t, 1, code)
	require.Contains(t, out, "line 1")
	require.NotContains(t, out, "private")
	require.NotContains(t, out, "Precision")
	require.NoDirExists(t, "eval-results")
}

// Guard each corpus separately. Better recall on repeated short examples
// must not hide lost detections on independently worded policies.
func TestLiteRegressionCorpora(t *testing.T) {
	readCorpus := func(name string, size int) []conflicts.EvalPair {
		t.Helper()
		data, err := os.OpenInRoot("testdata", name+"-pairs.jsonl")
		require.NoError(t, err)
		defer func() { _ = data.Close() }()
		pairs, err := readLitePairs(t.Context(), data)
		require.NoError(t, err)
		require.Len(t, pairs, size)
		return pairs
	}
	for _, tc := range []struct {
		name                    string
		pairs                   []conflicts.EvalPair
		minHits, maxFalseAlerts int
	}{
		{"built-in", conflicts.DefaultEvalDataset(), 22, 1},
		{"architecture", readCorpus("adr-prose", 38), 1, 0},
		{"policies", readCorpus("policy", 120), 13, 6},
		{"switches", readCorpus("switch", 100), 38, 25},
		{"controls", readCorpus("control", 100), 24, 24},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forward := conflicts.EvaluateLite(tc.pairs)
			withAuthors := append([]conflicts.EvalPair(nil), tc.pairs...)
			for i := range withAuthors {
				withAuthors[i].Input.OutcomeA += "\n\nCo-authored-by: Sam <sam@example.org>"
				withAuthors[i].Input.OutcomeB += "\r\nSigned-off-by: Lee <lee@example.org>\r\nCo-authored-by: Sam <sam@example.org>\r\n"
			}
			require.Equal(t, forward, conflicts.EvaluateLite(withAuthors))
			m := conflicts.ComputeMetrics(forward)
			require.GreaterOrEqual(t, m.TruePositives, tc.minHits)
			require.LessOrEqual(t, m.FalsePositives, tc.maxFalseAlerts)
			for i := range tc.pairs {
				tc.pairs[i].Input = reverseInput(tc.pairs[i].Input)
			}
			for i, r := range conflicts.EvaluateLite(tc.pairs) {
				require.Equal(t, forward[i].ConflictActual, r.ConflictActual, "order changed alert for %s", r.Label)
				require.Equal(t, forward[i].AlertBasis, r.AlertBasis, "order changed evidence for %s", r.Label)
				if r.ConflictActual {
					require.Contains(t, []string{conflicts.LitePattern, conflicts.LiteWordOverlap}, r.AlertBasis)
				} else {
					require.Empty(t, r.AlertBasis)
				}
			}
		})
	}
}

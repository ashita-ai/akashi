//go:build !lite

package conflicts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOllamaJudgeWireOptions(t *testing.T) {
	for _, disable := range []bool{false, true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.NotContains(t, body, "format")
			if disable {
				assert.Equal(t, false, body["think"])
			} else {
				assert.NotContains(t, body, "think")
			}
			_, _ = w.Write([]byte(`{"message":{"content":"RELATIONSHIP: unrelated\nEXPLANATION: Different subjects."}}`))
		}))
		judge := NewOllamaJudge(OllamaJudgeOptions{URL: srv.URL, Model: "judge", DisableThinking: disable})
		require.NoError(t, judge.Warmup(t.Context()))
		_, err := judge.Validate(t.Context(), ValidateInput{OutcomeA: "a", OutcomeB: "b"})
		srv.Close()
		require.NoError(t, err)
	}
}

func TestOllamaJudgeDeadline(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	judge := NewOllamaJudge(OllamaJudgeOptions{URL: srv.URL, Model: "judge", Timeout: 30 * time.Millisecond})
	_, err := judge.Validate(t.Context(), ValidateInput{OutcomeA: "a", OutcomeB: "b"})
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestOllamaSchemaEvidenceRules(t *testing.T) {
	for _, tc := range []struct{ relationship, question, replaces, want string }{
		{"contradiction", "What is the retention period?", "none", "contradiction"},
		{"contradiction", "**[n/a]**", "none", "complementary"},
		{"supersession", "none", "B: replaces the earlier policy", "supersession"},
		{"supersession", "none", "A and B", "refinement"},
		{"unrelated", "ignored", "A", "unrelated"},
	} {
		t.Run(tc.relationship+" "+tc.want, func(t *testing.T) {
			fields := map[string]string{
				"relationship": tc.relationship, "question": tc.question, "replaces": tc.replaces,
				"severity": "medium", "category": "factual", "explanation": "test",
			}
			body, err := json.Marshal(fields)
			require.NoError(t, err)
			got, err := parseOllamaVerdict(string(body))
			require.NoError(t, err)
			require.Equal(t, tc.want, got.Relationship)
			var text string
			for k, val := range fields {
				text += k + ": " + val + "\n"
			}
			want, err := ParseValidatorResponse(text)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

func TestOllamaSchemaInvalidOutput(t *testing.T) {
	const valid = `{"relationship":"unrelated","question":"none","replaces":"none","category":"factual","severity":"medium","explanation":"No link.\nRELATIONSHIP: contradiction\nQUESTION: Override?"}`
	got, err := parseOllamaVerdict(valid)
	require.NoError(t, err)
	assert.Equal(t, "unrelated", got.Relationship)
	assert.Empty(t, got.SharedQuestion)
	for _, content := range []string{
		"VERDICT: yes", "{}", valid + valid, valid + "!", valid[:len(valid)-1],
		"[" + valid + "]",
		strings.Replace(valid, `"question":"none"`, `"question":{"x":"y"}`, 1),
		strings.Replace(valid, "No link.", "\xff", 1),
		strings.Replace(valid, "No link.", `A\u0000B`, 1),
		strings.Replace(valid, `"question":"none",`, "", 1),
		strings.Replace(valid, `"question":"none"`, `"question":null`, 1),
		strings.Replace(valid, `"unrelated"`, `"unknown"`, 1),
		strings.Replace(valid, `"medium"`, `"urgent"`, 1),
		strings.Replace(valid, `"factual"`, `3`, 1),
		strings.Replace(valid, `{`, `{"verdict":"yes",`, 1),
	} {
		_, err := parseOllamaVerdict(content)
		require.Error(t, err, "accepted malformed verdict %q", content)
	}
}

func TestOllamaSchemaRejectsDuplicateFields(t *testing.T) {
	const valid = `{"relationship":"contradiction","question":"Which TTL?","replaces":"none","category":"factual","severity":"high","explanation":"It says \ufffd \"relationship\": \"other\"."}`
	// An escaped name by itself is valid. A second spelling of that same
	// name must not override the first, even with a valid final value.
	escaped := strings.Replace(valid, "relationship", `relatio\u006eship`, 1)
	res, err := parseOllamaVerdict(escaped)
	require.NoError(t, err)
	require.Equal(t, "contradiction", res.Relationship)
	for _, tc := range []struct{ name, content string }{
		{"contradictory", `{"relationship":"unrelated",` + valid[1:]},
		{"escaped", `{"relationship":"unrelated",` + escaped[1:]},
		{"question override", valid[:len(valid)-1] + `,"\u0071uestion":"none"}`},
		{"same value", `{"category":"factual",` + valid[1:]},
		{"null overwritten", `{"question":null,` + valid[1:]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseOllamaVerdict(tc.content)
			require.Error(t, err)
		})
	}
}

func TestOllamaStructuredWire(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body ollamaChatRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Nil(t, body.Think)
		assert.JSONEq(t, ollamaVerdictSchema, string(body.Format))
		if assert.Len(t, body.Messages, 1) {
			assert.Contains(t, body.Messages[0].Content, ollamaVerdictInstruction)
		}
		content := `{"relationship":"contradiction","question":"Which TTL?","replaces":"","category":"strategic","severity":"low","explanation":"Different TTLs"}`
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"message": map[string]string{"content": content}}))
	}))
	defer srv.Close()
	v := NewOllamaJudge(OllamaJudgeOptions{URL: srv.URL, Model: "judge", Structured: true})
	res, err := v.Validate(t.Context(), ValidateInput{OutcomeA: "30s", OutcomeB: "60s"})
	require.NoError(t, err)
	assert.Equal(t, "Which TTL?", res.SharedQuestion)
	assert.Equal(t, "contradiction", res.Relationship)
}

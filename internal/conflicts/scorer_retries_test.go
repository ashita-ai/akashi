//go:build !lite

package conflicts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestScoringVersion(t *testing.T) {
	t.Parallel()
	version := func(v Validator) string {
		return NewScorer(nil, slog.Default(), 0.1, v, 1, 0).ScoringVersion()
	}
	base := version(NewOpenAIValidator("one", "model-a"))
	assert.Equal(t, base, version(NewOpenAIValidator("two", "model-a")), "credential rotation should not invalidate successes")
	assert.NotEqual(t, base, version(NewOpenAIValidator("one", "model-b")))
	assert.NotEqual(t, base, version(NewOllamaValidator("", "model-a", 1)))
	assert.NotEqual(t, base, NewScorer(nil, slog.Default(), 0.2, NewOpenAIValidator("one", "model-a"), 1, 0).ScoringVersion())
	screen := NewOpenAIValidator("one", "cheap")
	assert.NotEqual(t, version(NewCascadingValidator(screen, NewOpenAIValidator("one", "model-a"))),
		version(NewCascadingValidator(screen, NewOpenAIValidator("one", "model-b"))))
}

func TestScoringLeaseAccommodatesConfiguredCascade(t *testing.T) {
	t.Parallel()
	stage := NewOpenAIValidator("test", "reasoner", WithRequestTimeout(4*time.Minute))
	scorer := NewScorer(nil, slog.Default(), 0.1, NewCascadingValidator(stage, stage), 1, 0)
	assert.Equal(t, 8*time.Minute, scorer.validationBudget())
}

func TestOllamaJudgeSettingsVersionAndBudget(t *testing.T) {
	t.Parallel()
	baseline := NewOllamaValidator("", "judge", 0)
	assert.Equal(t, 90*time.Second, validatorBudget(baseline))
	assert.Nil(t, baseline.think)
	opts := OllamaJudgeOptions{Model: "judge", Timeout: 7 * time.Minute}
	long := NewOllamaJudge(opts)
	assert.Equal(t, 7*time.Minute, validatorBudget(long))
	assert.Greater(t, long.httpClient.Timeout, validatorBudget(long))
	assert.Equal(t, providerVersion(baseline), providerVersion(long), "a longer deadline cannot invalidate completed calls")
	opts.DisableThinking = true
	fast := NewOllamaJudge(opts)
	assert.NotEqual(t, providerVersion(long), providerVersion(fast))
	opts.Structured = true
	directJSON := NewOllamaJudge(opts)
	opts.DisableThinking = false
	normalJSON := NewOllamaJudge(opts)
	assert.NotEqual(t, providerVersion(fast), providerVersion(directJSON))
	assert.NotEqual(t, providerVersion(long), providerVersion(normalJSON))
	assert.NotEqual(t, providerVersion(directJSON), providerVersion(normalJSON))
	assert.Equal(t, "ollama:judge", providerVersion(baseline))
	assert.Equal(t, "ollama(think=false):judge", providerVersion(fast))
	assert.Contains(t, providerVersion(normalJSON), "parser=2")
	assert.Contains(t, providerVersion(directJSON), "parser=2")
}

func TestValidationFailure(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "timeout", validationFailure(context.DeadlineExceeded))
	assert.Equal(t, "cancelled", validationFailure(context.Canceled))
	assert.Equal(t, "validation", validationFailure(errors.New("model_not_found")))

	for _, tc := range []struct {
		body string
		want string
	}{
		{`{"error":{"code":"model_not_found","message":"private prompt"}}`, "model_unavailable"},
		{`{"error":{"code":"other","message":"private prompt"}}`, "validation"},
		{"private prompt", "validation"},
	} {
		resp := &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(tc.body))}
		err := openAIStatusError("validator", "screen-model", resp)
		assert.Equal(t, tc.want, validationFailure(fmt.Errorf("screen failed: %w", err)))
		assert.ErrorContains(t, err, "status 404")
		assert.ErrorContains(t, err, "screen-model")
		assert.NotContains(t, err.Error(), "private prompt")
	}
}

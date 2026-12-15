//go:build !lite

package conflicts

import (
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestScoringVersion(t *testing.T) {
	t.Parallel()
	version := func(v Validator) string {
		return NewScorer(nil, slog.Default(), 0.1, v, 1, 0).scoringVersion()
	}
	base := version(NewOpenAIValidator("one", "model-a"))
	assert.Equal(t, base, version(NewOpenAIValidator("two", "model-a")), "credential rotation should not invalidate successes")
	assert.NotEqual(t, base, version(NewOpenAIValidator("one", "model-b")))
	assert.NotEqual(t, base, version(NewOllamaValidator("", "model-a", 1)))
	assert.NotEqual(t, base, NewScorer(nil, slog.Default(), 0.2, NewOpenAIValidator("one", "model-a"), 1, 0).scoringVersion())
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

package akashi

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/authz"
	"github.com/ashita-ai/akashi/internal/config"
	"github.com/ashita-ai/akashi/internal/conflicts"
	"github.com/ashita-ai/akashi/internal/ratelimit"
	"github.com/ashita-ai/akashi/internal/service/embedding"
)

func TestDerefOr(t *testing.T) {
	t.Run("returns value when pointer is non-nil", func(t *testing.T) {
		s := "hello"
		assert.Equal(t, "hello", derefOr(&s, "fallback"))
	})

	t.Run("returns fallback when pointer is nil", func(t *testing.T) {
		var s *string
		assert.Equal(t, "fallback", derefOr(s, "fallback"))
	})

	t.Run("works with float64", func(t *testing.T) {
		f := 0.95
		assert.Equal(t, 0.95, derefOr(&f, 0.0))
	})

	t.Run("returns fallback for nil float64", func(t *testing.T) {
		var f *float64
		assert.Equal(t, 0.0, derefOr(f, 0.0))
	})

	t.Run("returns zero-value pointer content", func(t *testing.T) {
		s := ""
		assert.Equal(t, "", derefOr(&s, "fallback"))
	})
}

func TestResolveEmbeddingModelProfile(t *testing.T) {
	t.Run("OpenAI fallback selects text-embedding-3-small and updates thresholds", func(t *testing.T) {
		t.Setenv("AKASHI_EMBEDDING_PROVIDER", "auto")
		t.Setenv("AKASHI_EMBEDDING_MODEL_PROFILE", "")
		t.Setenv("AKASHI_CONFLICT_CLAIM_TOPIC_SIM_FLOOR", "")
		t.Setenv("AKASHI_CONFLICT_CLAIM_DIV_FLOOR", "")
		t.Setenv("AKASHI_CONFLICT_DECISION_TOPIC_SIM_FLOOR", "")

		cfg, err := config.Load()
		require.NoError(t, err)
		assert.Equal(t, "mxbai-embed-large", cfg.EmbeddingModelProfile)

		openaiProv, err := embedding.NewOpenAIProvider("sk-test", "text-embedding-3-small", 1024)
		require.NoError(t, err)

		resolved := resolveEmbeddingModelProfile(cfg, openaiProv)
		assert.Equal(t, "text-embedding-3-small", resolved)

		cfg.ApplyEmbeddingModelProfile(resolved)
		assert.Equal(t, "text-embedding-3-small", cfg.EmbeddingModelProfile)
		assert.InDelta(t, 0.52, cfg.ConflictClaimTopicSimFloor, 1e-9)
		assert.InDelta(t, 0.12, cfg.ConflictClaimDivFloor, 1e-9)
		assert.InDelta(t, 0.62, cfg.ConflictDecisionTopicSimFloor, 1e-9)
	})

	t.Run("OpenAI fallback preserves explicit floor overrides", func(t *testing.T) {
		t.Setenv("AKASHI_EMBEDDING_PROVIDER", "auto")
		t.Setenv("AKASHI_EMBEDDING_MODEL_PROFILE", "")
		t.Setenv("AKASHI_CONFLICT_CLAIM_TOPIC_SIM_FLOOR", "0.47")

		cfg, err := config.Load()
		require.NoError(t, err)

		openaiProv, err := embedding.NewOpenAIProvider("sk-test", "text-embedding-3-small", 1024)
		require.NoError(t, err)

		resolved := resolveEmbeddingModelProfile(cfg, openaiProv)
		assert.Equal(t, "text-embedding-3-small", resolved)

		cfg.ApplyEmbeddingModelProfile(resolved)
		assert.InDelta(t, 0.47, cfg.ConflictClaimTopicSimFloor, 1e-9, "explicit floor env var must be preserved")
		assert.InDelta(t, 0.12, cfg.ConflictClaimDivFloor, 1e-9)
		assert.InDelta(t, 0.62, cfg.ConflictDecisionTopicSimFloor, 1e-9)
	})

	t.Run("Ollama selects mxbai-embed-large", func(t *testing.T) {
		cfg := config.Config{EmbeddingModelProfile: "mxbai-embed-large"}
		ollamaProv := embedding.NewOllamaProvider("http://localhost:11434", "mxbai-embed-large", 1024)

		assert.Equal(t, "mxbai-embed-large", resolveEmbeddingModelProfile(cfg, ollamaProv))
	})

	t.Run("explicit AKASHI_EMBEDDING_MODEL_PROFILE override wins over provider", func(t *testing.T) {
		t.Setenv("AKASHI_EMBEDDING_MODEL_PROFILE", "nomic-embed-text")
		cfg, err := config.Load()
		require.NoError(t, err)

		openaiProv, err := embedding.NewOpenAIProvider("sk-test", "text-embedding-3-small", 1024)
		require.NoError(t, err)

		assert.Equal(t, "nomic-embed-text", resolveEmbeddingModelProfile(cfg, openaiProv))
	})

	t.Run("noop provider falls back to configured profile", func(t *testing.T) {
		cfg := config.Config{EmbeddingModelProfile: "mxbai-embed-large"}
		noopProv := embedding.NewNoopProvider(1024)

		assert.Equal(t, "mxbai-embed-large", resolveEmbeddingModelProfile(cfg, noopProv))
	})
}

func TestNewConflictValidator(t *testing.T) {
	logger := discardLogger()

	t.Run("builds CascadingValidator when ConflictScreenModel is set", func(t *testing.T) {
		cfg := config.Config{
			OpenAIAPIKey:        config.Secret("sk-test"),
			ConflictScreenModel: "gpt-5-mini",
			ConflictOpenAIModel: "gpt-5",
			ConflictLLMTimeout:  60 * time.Second,
		}
		v := newConflictValidator(cfg, logger)
		_, ok := v.(*conflicts.CascadingValidator)
		assert.True(t, ok, "expected *conflicts.CascadingValidator, got %T", v)
	})

	t.Run("builds OpenAIValidator when ConflictScreenModel is empty", func(t *testing.T) {
		cfg := config.Config{
			OpenAIAPIKey:        config.Secret("sk-test"),
			ConflictOpenAIModel: "gpt-5",
			ConflictLLMTimeout:  60 * time.Second,
		}
		v := newConflictValidator(cfg, logger)
		_, ok := v.(*conflicts.OpenAIValidator)
		assert.True(t, ok, "expected *conflicts.OpenAIValidator, got %T", v)
	})

	t.Run("builds OllamaValidator when ConflictLLMModel is set", func(t *testing.T) {
		cfg := config.Config{
			ConflictLLMModel:   "qwen3.5:9b",
			OllamaURL:          "http://localhost:11434",
			ConflictLLMThreads: 2,
		}
		v := newConflictValidator(cfg, logger)
		_, ok := v.(*conflicts.OllamaValidator)
		assert.True(t, ok, "expected *conflicts.OllamaValidator, got %T", v)
	})

	t.Run("builds NoopValidator when no LLM is configured", func(t *testing.T) {
		v := newConflictValidator(config.Config{}, logger)
		_, ok := v.(conflicts.NoopValidator)
		assert.True(t, ok, "expected conflicts.NoopValidator, got %T", v)
	})
}

func TestNew_ValidatesOptionOverrides(t *testing.T) {
	// New loads .env into the process. Never pick up the developer's
	// credentials or leak local settings into subsequent profile tests.
	t.Chdir(t.TempDir())
	_, err := New(WithPort(-1), WithLogger(discardLogger()))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "AKASHI_PORT")
}

type failingEventBuffer struct {
	drainErr error
	lenVal   int
}

func (f *failingEventBuffer) Start(context.Context) {}
func (f *failingEventBuffer) Drain(context.Context) error {
	return f.drainErr
}
func (f *failingEventBuffer) Len() int { return f.lenVal }

type recordingOutbox struct {
	drained atomic.Bool
}

func (r *recordingOutbox) Start(context.Context) {}
func (r *recordingOutbox) Drain(context.Context) {
	r.drained.Store(true)
}

type recordingLimiter struct {
	closed atomic.Bool
}

func (r *recordingLimiter) Allow(context.Context, string) (ratelimit.Result, error) {
	return ratelimit.Result{Allowed: true}, nil
}
func (r *recordingLimiter) Close() error {
	r.closed.Store(true)
	return nil
}

func TestAppShutdown_ContinuesPhase3WhenBufferDrainFails(t *testing.T) {
	bufErr := errors.New("flush deadline exceeded")
	outbox := &recordingOutbox{}
	limiter := &recordingLimiter{}
	var otelClosed atomic.Bool
	var bgDone atomic.Bool

	app := &App{
		cfg: config.Config{
			ShutdownBufferDrainTimeout: time.Second,
			ShutdownOutboxDrainTimeout: time.Second,
			ShutdownLoopDrainTimeout:   time.Second,
		},
		buf:        &failingEventBuffer{drainErr: bufErr, lenVal: 3},
		outbox:     outbox,
		grantCache: authz.NewGrantCache(time.Minute),
		limiter:    limiter,
		otelShutdown: func(context.Context) error {
			otelClosed.Store(true)
			return nil
		},
		logger: discardLogger(),
	}

	app.bgLoops.Add(1)
	go func() {
		defer app.bgLoops.Done()
		time.Sleep(10 * time.Millisecond)
		bgDone.Store(true)
	}()

	err := app.Shutdown(context.Background())
	require.Error(t, err)
	assert.ErrorIs(t, err, bufErr)
	assert.True(t, outbox.drained.Load(), "Phase 3 outbox.Drain must still run after buffer drain error")
	assert.True(t, bgDone.Load(), "bgLoops.Wait must still run after buffer drain error")
	assert.True(t, limiter.closed.Load(), "limiter.Close must still run after buffer drain error")
	assert.True(t, otelClosed.Load(), "otelShutdown must still run after buffer drain error")
}

func TestNewBindingExtractor(t *testing.T) {
	logger := discardLogger()

	t.Run("disabled returns nil", func(t *testing.T) {
		be := newBindingExtractor(config.Config{
			ConflictBindingExtraction: false,
			OpenAIAPIKey:              "sk-test",
		}, logger)
		assert.Nil(t, be)
	})

	t.Run("enabled without api key returns nil", func(t *testing.T) {
		be := newBindingExtractor(config.Config{
			ConflictBindingExtraction: true,
		}, logger)
		assert.Nil(t, be)
	})

	t.Run("enabled with api key returns OpenAI extractor", func(t *testing.T) {
		be := newBindingExtractor(config.Config{
			ConflictBindingExtraction: true,
			ConflictBindingModel:      "gpt-5-mini",
			ConflictLLMTimeout:        30 * time.Second,
			OpenAIAPIKey:              "sk-test",
		}, logger)
		require.NotNil(t, be)
		_, ok := be.(*conflicts.OpenAIBindingExtractor)
		assert.True(t, ok)
	})
}

func TestResumeConflictHooks(t *testing.T) {
	a, b, c, d := uuid.Nil, uuid.UUID{1}, uuid.UUID{2}, uuid.UUID{3}
	ids := []uuid.UUID{a, b, d}
	assert.Equal(t, ids, resumeConflictHooks(ids, nil))
	assert.Empty(t, resumeConflictHooks(nil, &c))
	assert.Equal(t, []uuid.UUID{b, d, a}, resumeConflictHooks(ids, &a))
	assert.Equal(t, []uuid.UUID{d, a, b}, resumeConflictHooks(ids, &b))
	assert.Equal(t, []uuid.UUID{d, a, b}, resumeConflictHooks(ids, &c), "previous organization removed")
	assert.Equal(t, ids, resumeConflictHooks(ids, &d), "wrap to include the default organization")
}

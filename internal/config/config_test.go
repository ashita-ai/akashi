package config

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEnvIntValid(t *testing.T) {
	t.Setenv("TEST_INT", "42")
	v, err := envInt("TEST_INT", 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if v != 42 {
		t.Fatalf("expected 42, got %d", v)
	}
}

func TestEnvIntFallback(t *testing.T) {
	// TEST_INT_MISSING is not set.
	v, err := envInt("TEST_INT_MISSING", 99)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if v != 99 {
		t.Fatalf("expected fallback 99, got %d", v)
	}
}

func TestEnvIntInvalid(t *testing.T) {
	t.Setenv("TEST_INT_BAD", "abc")
	_, err := envInt("TEST_INT_BAD", 0)
	if err == nil {
		t.Fatal("expected error for non-integer value, got nil")
	}
	if got := err.Error(); got != `TEST_INT_BAD="abc" is not a valid integer` {
		t.Fatalf("unexpected error message: %s", got)
	}
}

func TestEnvBoolValid(t *testing.T) {
	t.Setenv("TEST_BOOL", "true")
	v, err := envBool("TEST_BOOL", false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !v {
		t.Fatal("expected true")
	}
}

func TestEnvBoolInvalid(t *testing.T) {
	t.Setenv("TEST_BOOL_BAD", "maybe")
	_, err := envBool("TEST_BOOL_BAD", false)
	if err == nil {
		t.Fatal("expected error for non-boolean value, got nil")
	}
	if got := err.Error(); got != `TEST_BOOL_BAD="maybe" is not a valid boolean` {
		t.Fatalf("unexpected error message: %s", got)
	}
}

func TestEnvDurationValid(t *testing.T) {
	t.Setenv("TEST_DUR", "5s")
	v, err := envDuration("TEST_DUR", 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if v.Seconds() != 5 {
		t.Fatalf("expected 5s, got %s", v)
	}
}

func TestEnvDurationInvalid(t *testing.T) {
	t.Setenv("TEST_DUR_BAD", "five-seconds")
	_, err := envDuration("TEST_DUR_BAD", 0)
	if err == nil {
		t.Fatal("expected error for invalid duration, got nil")
	}
	if got := err.Error(); got != `TEST_DUR_BAD="five-seconds" is not a valid duration` {
		t.Fatalf("unexpected error message: %s", got)
	}
}

func TestLoadFailsOnInvalidPort(t *testing.T) {
	t.Setenv("AKASHI_PORT", "abc")
	_, err := Load()
	if err == nil {
		t.Fatal("expected Load() to fail with invalid AKASHI_PORT")
	}
	// Error should mention the variable name and value.
	if got := err.Error(); !contains(got, "AKASHI_PORT") || !contains(got, "abc") {
		t.Fatalf("error should mention AKASHI_PORT and value 'abc', got: %s", got)
	}
}

func TestLoadFailsOnMultipleInvalid(t *testing.T) {
	t.Setenv("AKASHI_PORT", "abc")
	t.Setenv("AKASHI_EMBEDDING_DIMENSIONS", "xyz")
	_, err := Load()
	if err == nil {
		t.Fatal("expected Load() to fail with multiple invalid vars")
	}
	got := err.Error()
	if !contains(got, "AKASHI_PORT") {
		t.Fatalf("error should mention AKASHI_PORT, got: %s", got)
	}
	if !contains(got, "AKASHI_EMBEDDING_DIMENSIONS") {
		t.Fatalf("error should mention AKASHI_EMBEDDING_DIMENSIONS, got: %s", got)
	}
}

func TestLoadSucceedsWithDefaults(t *testing.T) {
	// With no env vars set, Load should succeed using all defaults.
	cfg, err := Load()
	if err != nil {
		t.Fatalf("expected Load() to succeed with defaults, got: %v", err)
	}
	if cfg.Port != 8080 {
		t.Fatalf("expected default port 8080, got %d", cfg.Port)
	}
	if cfg.EnableDestructiveDelete {
		t.Fatal("expected destructive delete to be disabled by default")
	}
	// WAL should be enabled by default.
	if cfg.WALDir != "./data/wal" {
		t.Fatalf("expected default WALDir %q, got %q", "./data/wal", cfg.WALDir)
	}
	if cfg.WALDisable {
		t.Fatal("expected WALDisable to be false by default")
	}
}

func TestLoad_WALDisableOverridesDir(t *testing.T) {
	t.Setenv("AKASHI_WAL_DISABLE", "true")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("expected Load() to succeed, got: %v", err)
	}
	if cfg.WALDir != "" {
		t.Fatalf("expected WALDir to be empty when AKASHI_WAL_DISABLE=true, got %q", cfg.WALDir)
	}
	if !cfg.WALDisable {
		t.Fatal("expected WALDisable to be true")
	}
}

func TestLoad_ExplicitWALDir(t *testing.T) {
	t.Setenv("AKASHI_WAL_DIR", "/custom/wal/path")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("expected Load() to succeed, got: %v", err)
	}
	if cfg.WALDir != "/custom/wal/path" {
		t.Fatalf("expected WALDir %q, got %q", "/custom/wal/path", cfg.WALDir)
	}
}

func TestLoad_WALDisableOverridesExplicitDir(t *testing.T) {
	// AKASHI_WAL_DISABLE=true should override even an explicit AKASHI_WAL_DIR.
	t.Setenv("AKASHI_WAL_DIR", "/custom/wal/path")
	t.Setenv("AKASHI_WAL_DISABLE", "true")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("expected Load() to succeed, got: %v", err)
	}
	if cfg.WALDir != "" {
		t.Fatalf("expected WALDir to be empty when AKASHI_WAL_DISABLE=true, got %q", cfg.WALDir)
	}
}

func TestValidate_EmptyWALDirWithoutDisable(t *testing.T) {
	// A Config with WALDir="" and WALDisable=false should fail validation.
	// Through Load(), envStr prevents this — this tests the belt-and-suspenders
	// guard in Validate that catches programmatic Config construction.
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() for baseline config failed: %v", err)
	}

	// Simulate the unsafe state: WAL dir cleared without the disable flag.
	cfg.WALDir = ""
	cfg.WALDisable = false

	err = cfg.Validate()
	if err == nil {
		t.Fatal("expected Validate() to fail when WALDir is empty and WALDisable is false")
	}
	if !contains(err.Error(), "WAL is required") {
		t.Fatalf("error should mention WAL requirement, got: %s", err.Error())
	}
}

func TestValidate_EmptyWALDirWithDisable(t *testing.T) {
	// WALDir="" + WALDisable=true is the legitimate opt-out path.
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() for baseline config failed: %v", err)
	}

	cfg.WALDir = ""
	cfg.WALDisable = true

	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected Validate() to succeed when WAL is explicitly disabled, got: %v", err)
	}
}

func floatClose(a, b, eps float64) bool {
	return math.Abs(a-b) < eps
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && searchSubstring(s, substr)
}

func searchSubstring(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func TestLoad_JWTKeyPathValidation(t *testing.T) {
	bogusPath := "/tmp/akashi-test-nonexistent-key-file.pem"
	t.Setenv("AKASHI_JWT_PRIVATE_KEY", bogusPath)
	t.Setenv("AKASHI_JWT_PUBLIC_KEY", bogusPath)

	_, err := Load()
	if err == nil {
		t.Fatal("expected Load() to fail when AKASHI_JWT_PRIVATE_KEY points to a nonexistent file")
	}
	got := err.Error()
	if !contains(got, bogusPath) {
		t.Fatalf("error should mention the path %q, got: %s", bogusPath, got)
	}
	if !contains(got, "AKASHI_JWT_PRIVATE_KEY") {
		t.Fatalf("error should mention AKASHI_JWT_PRIVATE_KEY, got: %s", got)
	}
}

func TestLoad_JWTKeyBothOrNeither(t *testing.T) {
	t.Run("private only fails", func(t *testing.T) {
		t.Setenv("AKASHI_JWT_PRIVATE_KEY", "/some/path")
		t.Setenv("AKASHI_JWT_PUBLIC_KEY", "")

		_, err := Load()
		if err == nil {
			t.Fatal("expected Load() to fail when only private key is set")
		}
		if !contains(err.Error(), "both be set or both be empty") {
			t.Fatalf("error should mention both-or-neither, got: %s", err.Error())
		}
	})

	t.Run("public only fails", func(t *testing.T) {
		t.Setenv("AKASHI_JWT_PRIVATE_KEY", "")
		t.Setenv("AKASHI_JWT_PUBLIC_KEY", "/some/path")

		_, err := Load()
		if err == nil {
			t.Fatal("expected Load() to fail when only public key is set")
		}
		if !contains(err.Error(), "both be set or both be empty") {
			t.Fatalf("error should mention both-or-neither, got: %s", err.Error())
		}
	})

	t.Run("both empty succeeds (ephemeral)", func(t *testing.T) {
		t.Setenv("AKASHI_JWT_PRIVATE_KEY", "")
		t.Setenv("AKASHI_JWT_PUBLIC_KEY", "")

		_, err := Load()
		if err != nil {
			t.Fatalf("expected Load() to succeed with both keys empty (ephemeral mode), got: %v", err)
		}
	})
}

func TestLoad_OTELEndpointParsing(t *testing.T) {
	endpoint := "https://otel.example.com:4317"
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", endpoint)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("expected Load() to succeed, got: %v", err)
	}
	if cfg.OTELEndpoint != endpoint {
		t.Fatalf("expected OTELEndpoint %q, got %q", endpoint, cfg.OTELEndpoint)
	}
}

func TestLoad_EmbeddingProviderSelection(t *testing.T) {
	t.Setenv("AKASHI_EMBEDDING_PROVIDER", "ollama")
	t.Setenv("OLLAMA_URL", "http://localhost:11434")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("expected Load() to succeed, got: %v", err)
	}
	if cfg.EmbeddingProvider != "ollama" {
		t.Fatalf("expected EmbeddingProvider %q, got %q", "ollama", cfg.EmbeddingProvider)
	}
	if cfg.OllamaURL != "http://localhost:11434" {
		t.Fatalf("expected OllamaURL %q, got %q", "http://localhost:11434", cfg.OllamaURL)
	}
}

func TestLoad_QdrantURLValidation(t *testing.T) {
	t.Run("explicit URL", func(t *testing.T) {
		qdrantURL := "https://qdrant.example.com:6334"
		t.Setenv("QDRANT_URL", qdrantURL)

		cfg, err := Load()
		if err != nil {
			t.Fatalf("expected Load() to succeed, got: %v", err)
		}
		if cfg.QdrantURL != qdrantURL {
			t.Fatalf("expected QdrantURL %q, got %q", qdrantURL, cfg.QdrantURL)
		}
	})

	t.Run("empty default", func(t *testing.T) {
		// QDRANT_URL is not set; default should be empty.
		cfg, err := Load()
		if err != nil {
			t.Fatalf("expected Load() to succeed, got: %v", err)
		}
		if cfg.QdrantURL != "" {
			t.Fatalf("expected empty QdrantURL by default, got %q", cfg.QdrantURL)
		}
	})
}

func TestLoad_ConflictScoringThresholdDefaults(t *testing.T) {
	cfg, err := Load()
	if err != nil {
		t.Fatalf("expected Load() to succeed, got: %v", err)
	}
	if cfg.ConflictClaimTopicSimFloor != 0.60 {
		t.Fatalf("expected ConflictClaimTopicSimFloor 0.60, got %f", cfg.ConflictClaimTopicSimFloor)
	}
	if cfg.ConflictClaimDivFloor != 0.15 {
		t.Fatalf("expected ConflictClaimDivFloor 0.15, got %f", cfg.ConflictClaimDivFloor)
	}
	if cfg.ConflictDecisionTopicSimFloor != 0.70 {
		t.Fatalf("expected ConflictDecisionTopicSimFloor 0.70, got %f", cfg.ConflictDecisionTopicSimFloor)
	}
}

func TestLoad_ConflictScoringThresholdOverrides(t *testing.T) {
	t.Setenv("AKASHI_CONFLICT_CLAIM_TOPIC_SIM_FLOOR", "0.55")
	t.Setenv("AKASHI_CONFLICT_CLAIM_DIV_FLOOR", "0.20")
	t.Setenv("AKASHI_CONFLICT_DECISION_TOPIC_SIM_FLOOR", "0.65")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("expected Load() to succeed, got: %v", err)
	}
	if cfg.ConflictClaimTopicSimFloor != 0.55 {
		t.Fatalf("expected ConflictClaimTopicSimFloor 0.55, got %f", cfg.ConflictClaimTopicSimFloor)
	}
	if cfg.ConflictClaimDivFloor != 0.20 {
		t.Fatalf("expected ConflictClaimDivFloor 0.20, got %f", cfg.ConflictClaimDivFloor)
	}
	if cfg.ConflictDecisionTopicSimFloor != 0.65 {
		t.Fatalf("expected ConflictDecisionTopicSimFloor 0.65, got %f", cfg.ConflictDecisionTopicSimFloor)
	}
}

func TestEnvFloat64Valid(t *testing.T) {
	t.Setenv("TEST_FLOAT", "3.14")
	v, err := envFloat64("TEST_FLOAT", 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if v != 3.14 {
		t.Fatalf("expected 3.14, got %f", v)
	}
}

func TestEnvFloat64Fallback(t *testing.T) {
	v, err := envFloat64("TEST_FLOAT_MISSING", 2.71)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if v != 2.71 {
		t.Fatalf("expected fallback 2.71, got %f", v)
	}
}

func TestEnvFloat64Invalid(t *testing.T) {
	t.Setenv("TEST_FLOAT_BAD", "notanumber")
	_, err := envFloat64("TEST_FLOAT_BAD", 0)
	if err == nil {
		t.Fatal("expected error for non-float value, got nil")
	}
	if !contains(err.Error(), "TEST_FLOAT_BAD") {
		t.Fatalf("error should mention the key, got: %s", err.Error())
	}
}

func TestEnvBoolFallback(t *testing.T) {
	v, err := envBool("TEST_BOOL_MISSING", true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !v {
		t.Fatal("expected fallback true")
	}
}

func TestEnvDurationFallback(t *testing.T) {
	v, err := envDuration("TEST_DUR_MISSING", 10*time.Second)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if v != 10*time.Second {
		t.Fatalf("expected fallback 10s, got %s", v)
	}
}

func TestEnvStr(t *testing.T) {
	t.Run("with value", func(t *testing.T) {
		t.Setenv("TEST_STR", "hello")
		v := envStr("TEST_STR", "default")
		if v != "hello" {
			t.Fatalf("expected 'hello', got %q", v)
		}
	})

	t.Run("fallback", func(t *testing.T) {
		v := envStr("TEST_STR_MISSING", "default")
		if v != "default" {
			t.Fatalf("expected 'default', got %q", v)
		}
	})
}

func TestEnvStrSlice(t *testing.T) {
	t.Run("with values", func(t *testing.T) {
		t.Setenv("TEST_SLICE", "a, b, c")
		v := envStrSlice("TEST_SLICE", nil)
		if len(v) != 3 {
			t.Fatalf("expected 3 items, got %d", len(v))
		}
		if v[0] != "a" || v[1] != "b" || v[2] != "c" {
			t.Fatalf("unexpected values: %v", v)
		}
	})

	t.Run("fallback on empty", func(t *testing.T) {
		fallback := []string{"x"}
		v := envStrSlice("TEST_SLICE_MISSING", fallback)
		if len(v) != 1 || v[0] != "x" {
			t.Fatalf("expected fallback, got %v", v)
		}
	})

	t.Run("whitespace-only entries filtered", func(t *testing.T) {
		t.Setenv("TEST_SLICE_EMPTY", "  , , ")
		v := envStrSlice("TEST_SLICE_EMPTY", []string{"fallback"})
		if len(v) != 1 || v[0] != "fallback" {
			t.Fatalf("expected fallback for whitespace-only entries, got %v", v)
		}
	})

	t.Run("single value", func(t *testing.T) {
		t.Setenv("TEST_SLICE_SINGLE", "only-one")
		v := envStrSlice("TEST_SLICE_SINGLE", nil)
		if len(v) != 1 || v[0] != "only-one" {
			t.Fatalf("expected single value, got %v", v)
		}
	})
}

func TestValidate_NegativeEmbeddingDimensions(t *testing.T) {
	cfg := validBaseConfig()
	cfg.EmbeddingDimensions = -1

	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected validation error for negative embedding dimensions")
	}
	if !contains(err.Error(), "AKASHI_EMBEDDING_DIMENSIONS") {
		t.Fatalf("error should mention AKASHI_EMBEDDING_DIMENSIONS, got: %s", err.Error())
	}
}

func TestValidate_ZeroMaxRequestBodyBytes(t *testing.T) {
	cfg := validBaseConfig()
	cfg.MaxRequestBodyBytes = 0

	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected validation error for zero MaxRequestBodyBytes")
	}
	if !contains(err.Error(), "AKASHI_MAX_REQUEST_BODY_BYTES") {
		t.Fatalf("error should mention AKASHI_MAX_REQUEST_BODY_BYTES, got: %s", err.Error())
	}
}

func TestValidate_InvalidPort(t *testing.T) {
	tests := []struct {
		name string
		port int
	}{
		{"zero", 0},
		{"negative", -1},
		{"too large", 70000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validBaseConfig()
			cfg.Port = tt.port
			err := cfg.Validate()
			if err == nil {
				t.Fatal("expected validation error for invalid port")
			}
			if !contains(err.Error(), "AKASHI_PORT") {
				t.Fatalf("error should mention AKASHI_PORT, got: %s", err.Error())
			}
		})
	}
}

func TestValidate_NegativeTimeouts(t *testing.T) {
	tests := []struct {
		name   string
		setter func(*Config)
		errStr string
	}{
		{
			name:   "negative read timeout",
			setter: func(c *Config) { c.ReadTimeout = -1 * time.Second },
			errStr: "AKASHI_READ_TIMEOUT",
		},
		{
			name:   "negative write timeout",
			setter: func(c *Config) { c.WriteTimeout = -1 * time.Second },
			errStr: "AKASHI_WRITE_TIMEOUT",
		},
		{
			name:   "negative event flush timeout",
			setter: func(c *Config) { c.EventFlushTimeout = -1 * time.Millisecond },
			errStr: "AKASHI_EVENT_FLUSH_TIMEOUT",
		},
		{
			name:   "negative shutdown HTTP timeout",
			setter: func(c *Config) { c.ShutdownHTTPTimeout = -1 * time.Second },
			errStr: "AKASHI_SHUTDOWN_HTTP_TIMEOUT",
		},
		{
			name:   "negative shutdown async drain timeout",
			setter: func(c *Config) { c.ShutdownAsyncDrainTimeout = -1 * time.Second },
			errStr: "AKASHI_SHUTDOWN_ASYNC_DRAIN_TIMEOUT",
		},
		{
			name:   "negative shutdown buffer drain timeout",
			setter: func(c *Config) { c.ShutdownBufferDrainTimeout = -1 * time.Second },
			errStr: "AKASHI_SHUTDOWN_BUFFER_DRAIN_TIMEOUT",
		},
		{
			name:   "negative shutdown outbox drain timeout",
			setter: func(c *Config) { c.ShutdownOutboxDrainTimeout = -1 * time.Second },
			errStr: "AKASHI_SHUTDOWN_OUTBOX_DRAIN_TIMEOUT",
		},
		{
			name:   "negative shutdown loop drain timeout",
			setter: func(c *Config) { c.ShutdownLoopDrainTimeout = -1 * time.Second },
			errStr: "AKASHI_SHUTDOWN_LOOP_DRAIN_TIMEOUT",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validBaseConfig()
			tt.setter(&cfg)
			err := cfg.Validate()
			if err == nil {
				t.Fatal("expected validation error")
			}
			if !contains(err.Error(), tt.errStr) {
				t.Fatalf("error should mention %s, got: %s", tt.errStr, err.Error())
			}
		})
	}
}

func TestValidate_ZeroEventBufferSize(t *testing.T) {
	cfg := validBaseConfig()
	cfg.EventBufferSize = 0

	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected validation error for zero EventBufferSize")
	}
	if !contains(err.Error(), "AKASHI_EVENT_BUFFER_SIZE") {
		t.Fatalf("error should mention AKASHI_EVENT_BUFFER_SIZE, got: %s", err.Error())
	}
}

func TestValidate_EmptyDatabaseURL(t *testing.T) {
	cfg := validBaseConfig()
	cfg.DatabaseURL = ""

	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected validation error for empty DatabaseURL")
	}
	if !contains(err.Error(), "DATABASE_URL") {
		t.Fatalf("error should mention DATABASE_URL, got: %s", err.Error())
	}
}

func TestValidate_RateLimitEnabledRequiresPositiveValues(t *testing.T) {
	t.Run("zero RPS", func(t *testing.T) {
		cfg := validBaseConfig()
		cfg.RateLimitEnabled = true
		cfg.RateLimitRPS = 0

		err := cfg.Validate()
		if err == nil {
			t.Fatal("expected validation error for zero RateLimitRPS")
		}
		if !contains(err.Error(), "AKASHI_RATE_LIMIT_RPS") {
			t.Fatalf("error should mention AKASHI_RATE_LIMIT_RPS, got: %s", err.Error())
		}
	})

	t.Run("zero burst", func(t *testing.T) {
		cfg := validBaseConfig()
		cfg.RateLimitEnabled = true
		cfg.RateLimitBurst = 0

		err := cfg.Validate()
		if err == nil {
			t.Fatal("expected validation error for zero RateLimitBurst")
		}
		if !contains(err.Error(), "AKASHI_RATE_LIMIT_BURST") {
			t.Fatalf("error should mention AKASHI_RATE_LIMIT_BURST, got: %s", err.Error())
		}
	})

	t.Run("disabled rate limit does not validate RPS/burst", func(t *testing.T) {
		cfg := validBaseConfig()
		cfg.RateLimitEnabled = false
		cfg.RateLimitRPS = 0
		cfg.RateLimitBurst = 0

		err := cfg.Validate()
		if err != nil {
			t.Fatalf("expected no validation error when rate limiting is disabled, got: %v", err)
		}
	})
}

func TestValidate_KeyFileValidation(t *testing.T) {
	t.Run("directory instead of file", func(t *testing.T) {
		dir := t.TempDir()
		err := validateKeyFile(dir, "TEST_KEY")
		if err == nil {
			t.Fatal("expected error for directory")
		}
		if !contains(err.Error(), "is a directory") {
			t.Fatalf("error should mention 'is a directory', got: %s", err.Error())
		}
	})
}

func TestValidate_ZeroIdempotencyIntervals(t *testing.T) {
	tests := []struct {
		name   string
		setter func(*Config)
		errStr string
	}{
		{
			name:   "zero cleanup interval",
			setter: func(c *Config) { c.IdempotencyCleanupInterval = 0 },
			errStr: "AKASHI_IDEMPOTENCY_CLEANUP_INTERVAL",
		},
		{
			name:   "zero completed TTL",
			setter: func(c *Config) { c.IdempotencyCompletedTTL = 0 },
			errStr: "AKASHI_IDEMPOTENCY_COMPLETED_TTL",
		},
		{
			name:   "zero abandoned TTL",
			setter: func(c *Config) { c.IdempotencyAbandonedTTL = 0 },
			errStr: "AKASHI_IDEMPOTENCY_ABANDONED_TTL",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validBaseConfig()
			tt.setter(&cfg)
			err := cfg.Validate()
			if err == nil {
				t.Fatal("expected validation error")
			}
			if !contains(err.Error(), tt.errStr) {
				t.Fatalf("error should mention %s, got: %s", tt.errStr, err.Error())
			}
		})
	}
}

func TestValidate_ZeroIntervals(t *testing.T) {
	tests := []struct {
		name   string
		setter func(*Config)
		errStr string
	}{
		{
			name:   "zero outbox poll interval",
			setter: func(c *Config) { c.OutboxPollInterval = 0 },
			errStr: "AKASHI_OUTBOX_POLL_INTERVAL",
		},
		{
			name:   "zero conflict refresh interval",
			setter: func(c *Config) { c.ConflictRefreshInterval = 0 },
			errStr: "AKASHI_CONFLICT_REFRESH_INTERVAL",
		},
		{
			name:   "zero conflict backfill interval",
			setter: func(c *Config) { c.ConflictBackfillInterval = 0 },
			errStr: "AKASHI_CONFLICT_BACKFILL_INTERVAL",
		},
		{
			name:   "zero conflict backfill batch size",
			setter: func(c *Config) { c.ConflictBackfillBatchSize = 0 },
			errStr: "AKASHI_CONFLICT_BACKFILL_BATCH_SIZE",
		},
		{
			// Zero is legal here (unbounded); only a negative window is rejected,
			// since it would invert into a future cutoff matching nothing.
			name:   "negative conflict backfill window",
			setter: func(c *Config) { c.ConflictBackfillWindow = -time.Hour },
			errStr: "AKASHI_CONFLICT_BACKFILL_WINDOW",
		},
		{
			name:   "zero integrity proof interval",
			setter: func(c *Config) { c.IntegrityProofInterval = 0 },
			errStr: "AKASHI_INTEGRITY_PROOF_INTERVAL",
		},
		{
			name:   "zero integrity audit interval",
			setter: func(c *Config) { c.IntegrityAuditInterval = 0 },
			errStr: "AKASHI_INTEGRITY_AUDIT_INTERVAL",
		},
		{
			name:   "zero integrity audit timeout",
			setter: func(c *Config) { c.IntegrityAuditTimeout = 0 },
			errStr: "AKASHI_INTEGRITY_AUDIT_TIMEOUT",
		},
		{
			name:   "negative integrity full audit interval",
			setter: func(c *Config) { c.IntegrityFullAuditInterval = -1 * time.Second },
			errStr: "AKASHI_INTEGRITY_FULL_AUDIT_INTERVAL",
		},
		{
			name:   "zero integrity full audit proofs",
			setter: func(c *Config) { c.IntegrityFullAuditProofs = 0 },
			errStr: "AKASHI_INTEGRITY_FULL_AUDIT_PROOFS",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validBaseConfig()
			tt.setter(&cfg)
			err := cfg.Validate()
			if err == nil {
				t.Fatal("expected validation error")
			}
			if !contains(err.Error(), tt.errStr) {
				t.Fatalf("error should mention %s, got: %s", tt.errStr, err.Error())
			}
		})
	}
}

func TestLoad_InvalidBooleanEnvVar(t *testing.T) {
	t.Setenv("AKASHI_RATE_LIMIT_ENABLED", "notabool")
	_, err := Load()
	if err == nil {
		t.Fatal("expected Load() to fail with invalid boolean")
	}
	if !contains(err.Error(), "AKASHI_RATE_LIMIT_ENABLED") {
		t.Fatalf("error should mention the variable, got: %s", err.Error())
	}
}

func TestLoad_InvalidDurationEnvVar(t *testing.T) {
	t.Setenv("AKASHI_READ_TIMEOUT", "notaduration")
	_, err := Load()
	if err == nil {
		t.Fatal("expected Load() to fail with invalid duration")
	}
	if !contains(err.Error(), "AKASHI_READ_TIMEOUT") {
		t.Fatalf("error should mention the variable, got: %s", err.Error())
	}
}

func TestLoadUnvalidated_RejectsNonFiniteConflictThreshold(t *testing.T) {
	const key = "AKASHI_CONFLICT_SUPPRESSION_SAMPLE_RATE"
	for _, value := range []string{"NaN", "+Inf", "-Inf"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv(key, value)
			_, err := LoadUnvalidated()
			require.ErrorContains(t, err, key)
		})
	}
}

func TestLoad_InvalidFloatEnvVar(t *testing.T) {
	t.Setenv("AKASHI_RATE_LIMIT_RPS", "notafloat")
	_, err := Load()
	if err == nil {
		t.Fatal("expected Load() to fail with invalid float")
	}
	if !contains(err.Error(), "AKASHI_RATE_LIMIT_RPS") {
		t.Fatalf("error should mention the variable, got: %s", err.Error())
	}
}

// validBaseConfig returns a Config with all required fields set to valid values.
// Use this as a starting point for Validate() tests that want to test one field at a time.
func validBaseConfig() Config {
	return Config{
		Port:                       8080,
		ReadTimeout:                30 * time.Second,
		WriteTimeout:               30 * time.Second,
		DatabaseURL:                "postgres://localhost/test",
		EmbeddingDimensions:        1024,
		MaxRequestBodyBytes:        1024 * 1024,
		EventBufferSize:            1000,
		EventFlushTimeout:          100 * time.Millisecond,
		ShutdownHTTPTimeout:        10 * time.Second,
		ShutdownAsyncDrainTimeout:  30 * time.Second,
		ShutdownBufferDrainTimeout: 30 * time.Second,
		ShutdownOutboxDrainTimeout: 0,
		ShutdownLoopDrainTimeout:   10 * time.Second,
		OutboxPollInterval:         1 * time.Second,
		ConflictRefreshInterval:    30 * time.Second,
		ConflictBackfillInterval:   5 * time.Minute,
		ConflictBackfillBatchSize:  500,
		ConflictBackfillWindow:     0,
		IntegrityProofInterval:     5 * time.Minute,
		IntegrityAuditInterval:     15 * time.Minute,
		IntegrityAuditTimeout:      5 * time.Minute,
		IntegrityFullAuditInterval: 24 * time.Hour,
		IntegrityFullAuditProofs:   50,
		IdempotencyCleanupInterval: 1 * time.Hour,
		IdempotencyCompletedTTL:    7 * 24 * time.Hour,
		IdempotencyAbandonedTTL:    24 * time.Hour,
		RateLimitEnabled:           true,
		RateLimitRPS:               100,
		RateLimitBurst:             200,
		WALDir:                     "./data/wal",
		ExportPageSize:             100,
		AssessmentPromptLimit:      10,
	}
}

func TestConflictProfileDefaults_Balanced(t *testing.T) {
	p := conflictProfileDefaults("balanced", "mxbai-embed-large")
	if p.significanceThreshold != 0.30 {
		t.Fatalf("expected significanceThreshold 0.30, got %f", p.significanceThreshold)
	}
	if p.earlyExitFloor != 0.25 {
		t.Fatalf("expected earlyExitFloor 0.25, got %f", p.earlyExitFloor)
	}
	if p.crossEncoderThreshold != 0.50 {
		t.Fatalf("expected crossEncoderThreshold 0.50, got %f", p.crossEncoderThreshold)
	}
	if p.claimTopicSimFloor != 0.60 {
		t.Fatalf("expected claimTopicSimFloor 0.60, got %f", p.claimTopicSimFloor)
	}
	if p.claimDivFloor != 0.15 {
		t.Fatalf("expected claimDivFloor 0.15, got %f", p.claimDivFloor)
	}
	if p.decisionTopicSimFloor != 0.70 {
		t.Fatalf("expected decisionTopicSimFloor 0.70, got %f", p.decisionTopicSimFloor)
	}
	if p.decayLambda != 0.01 {
		t.Fatalf("expected decayLambda 0.01, got %f", p.decayLambda)
	}
	if p.outcomeSimFloor != 0.85 {
		t.Fatalf("expected outcomeSimFloor 0.85, got %f", p.outcomeSimFloor)
	}
}

func TestConflictProfileDefaults_HighPrecision(t *testing.T) {
	p := conflictProfileDefaults("high_precision", "mxbai-embed-large")
	if p.significanceThreshold != 0.40 {
		t.Fatalf("expected significanceThreshold 0.40, got %f", p.significanceThreshold)
	}
	if p.earlyExitFloor != 0.35 {
		t.Fatalf("expected earlyExitFloor 0.35, got %f", p.earlyExitFloor)
	}
	if p.crossEncoderThreshold != 0.60 {
		t.Fatalf("expected crossEncoderThreshold 0.60, got %f", p.crossEncoderThreshold)
	}
	if p.claimTopicSimFloor != 0.65 {
		t.Fatalf("expected claimTopicSimFloor 0.65, got %f", p.claimTopicSimFloor)
	}
	if p.claimDivFloor != 0.20 {
		t.Fatalf("expected claimDivFloor 0.20, got %f", p.claimDivFloor)
	}
	if p.decisionTopicSimFloor != 0.75 {
		t.Fatalf("expected decisionTopicSimFloor 0.75, got %f", p.decisionTopicSimFloor)
	}
	if p.outcomeSimFloor != 0.80 {
		t.Fatalf("expected outcomeSimFloor 0.80, got %f", p.outcomeSimFloor)
	}
}

func TestConflictProfileDefaults_HighRecall(t *testing.T) {
	p := conflictProfileDefaults("high_recall", "mxbai-embed-large")
	if p.significanceThreshold != 0.20 {
		t.Fatalf("expected significanceThreshold 0.20, got %f", p.significanceThreshold)
	}
	if p.earlyExitFloor != 0.15 {
		t.Fatalf("expected earlyExitFloor 0.15, got %f", p.earlyExitFloor)
	}
	if p.crossEncoderThreshold != 0.35 {
		t.Fatalf("expected crossEncoderThreshold 0.35, got %f", p.crossEncoderThreshold)
	}
	// Similarity thresholds are model base - 0.05; use tolerance for float arithmetic.
	if !floatClose(p.claimTopicSimFloor, 0.55, 1e-9) {
		t.Fatalf("expected claimTopicSimFloor ~0.55, got %f", p.claimTopicSimFloor)
	}
	if !floatClose(p.claimDivFloor, 0.10, 1e-9) {
		t.Fatalf("expected claimDivFloor ~0.10, got %f", p.claimDivFloor)
	}
	if !floatClose(p.decisionTopicSimFloor, 0.65, 1e-9) {
		t.Fatalf("expected decisionTopicSimFloor ~0.65, got %f", p.decisionTopicSimFloor)
	}
	if p.decayLambda != 0.005 {
		t.Fatalf("expected decayLambda 0.005, got %f", p.decayLambda)
	}
	if p.outcomeSimFloor != 0.90 {
		t.Fatalf("expected outcomeSimFloor 0.90, got %f", p.outcomeSimFloor)
	}
}

func TestConflictProfileDefaults_UnknownFallsBackToBalanced(t *testing.T) {
	unknown := conflictProfileDefaults("nonexistent_profile", "mxbai-embed-large")
	balanced := conflictProfileDefaults("balanced", "mxbai-embed-large")

	if unknown != balanced {
		t.Fatalf("expected unknown profile to match balanced defaults\nunknown:  %+v\nbalanced: %+v", unknown, balanced)
	}
}

func TestConflictProfileDefaults_CaseInsensitive(t *testing.T) {
	upper := conflictProfileDefaults("HIGH_PRECISION", "mxbai-embed-large")
	lower := conflictProfileDefaults("high_precision", "mxbai-embed-large")

	if upper != lower {
		t.Fatalf("expected case-insensitive matching\nupper: %+v\nlower: %+v", upper, lower)
	}
}

func TestLoad_ConflictProfileHighPrecision(t *testing.T) {
	t.Setenv("AKASHI_CONFLICT_PROFILE", "high_precision")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("expected Load() to succeed, got: %v", err)
	}
	if cfg.ConflictProfile != "high_precision" {
		t.Fatalf("expected ConflictProfile %q, got %q", "high_precision", cfg.ConflictProfile)
	}
	if cfg.ConflictSignificanceThreshold != 0.40 {
		t.Fatalf("expected significance threshold 0.40, got %f", cfg.ConflictSignificanceThreshold)
	}
	if cfg.ConflictEarlyExitFloor != 0.35 {
		t.Fatalf("expected early exit floor 0.35, got %f", cfg.ConflictEarlyExitFloor)
	}
	if cfg.CrossEncoderThreshold != 0.60 {
		t.Fatalf("expected cross encoder threshold 0.60, got %f", cfg.CrossEncoderThreshold)
	}
	if cfg.ConflictClaimTopicSimFloor != 0.65 {
		t.Fatalf("expected claim topic sim floor 0.65, got %f", cfg.ConflictClaimTopicSimFloor)
	}
	if cfg.ConflictDecisionTopicSimFloor != 0.75 {
		t.Fatalf("expected decision topic sim floor 0.75, got %f", cfg.ConflictDecisionTopicSimFloor)
	}
}

func TestLoad_ConflictProfileHighRecall(t *testing.T) {
	t.Setenv("AKASHI_CONFLICT_PROFILE", "high_recall")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("expected Load() to succeed, got: %v", err)
	}
	if cfg.ConflictSignificanceThreshold != 0.20 {
		t.Fatalf("expected significance threshold 0.20, got %f", cfg.ConflictSignificanceThreshold)
	}
	if cfg.ConflictEarlyExitFloor != 0.15 {
		t.Fatalf("expected early exit floor 0.15, got %f", cfg.ConflictEarlyExitFloor)
	}
	if cfg.CrossEncoderThreshold != 0.35 {
		t.Fatalf("expected cross encoder threshold 0.35, got %f", cfg.CrossEncoderThreshold)
	}
	// Similarity thresholds are model base - 0.05; use tolerance for float arithmetic.
	if !floatClose(cfg.ConflictClaimTopicSimFloor, 0.55, 1e-9) {
		t.Fatalf("expected claim topic sim floor ~0.55, got %f", cfg.ConflictClaimTopicSimFloor)
	}
	if !floatClose(cfg.ConflictDecisionTopicSimFloor, 0.65, 1e-9) {
		t.Fatalf("expected decision topic sim floor ~0.65, got %f", cfg.ConflictDecisionTopicSimFloor)
	}
}

func TestLoad_ConflictProfileEnvVarOverridesProfile(t *testing.T) {
	// Set high_precision profile but override one threshold via env var.
	t.Setenv("AKASHI_CONFLICT_PROFILE", "high_precision")
	t.Setenv("AKASHI_CONFLICT_SIGNIFICANCE_THRESHOLD", "0.50")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("expected Load() to succeed, got: %v", err)
	}
	// The overridden value should win.
	if cfg.ConflictSignificanceThreshold != 0.50 {
		t.Fatalf("expected env var override 0.50, got %f", cfg.ConflictSignificanceThreshold)
	}
	// Non-overridden values should still come from the profile.
	if cfg.ConflictEarlyExitFloor != 0.35 {
		t.Fatalf("expected profile default 0.35 for early exit floor, got %f", cfg.ConflictEarlyExitFloor)
	}
	if cfg.CrossEncoderThreshold != 0.60 {
		t.Fatalf("expected profile default 0.60 for cross encoder threshold, got %f", cfg.CrossEncoderThreshold)
	}
}

func TestLoad_ConflictProfileDefaultIsBalanced(t *testing.T) {
	// No AKASHI_CONFLICT_PROFILE set — should use balanced defaults.
	cfg, err := Load()
	if err != nil {
		t.Fatalf("expected Load() to succeed, got: %v", err)
	}
	if cfg.ConflictProfile != "balanced" {
		t.Fatalf("expected default profile %q, got %q", "balanced", cfg.ConflictProfile)
	}
	if cfg.ConflictSignificanceThreshold != 0.30 {
		t.Fatalf("expected balanced significance threshold 0.30, got %f", cfg.ConflictSignificanceThreshold)
	}
}

func TestLoad_ConflictScoringThresholdInvalid(t *testing.T) {
	t.Setenv("AKASHI_CONFLICT_CLAIM_TOPIC_SIM_FLOOR", "not-a-number")

	_, err := Load()
	if err == nil {
		t.Fatal("expected Load() to fail with invalid float")
	}
	if !contains(err.Error(), "AKASHI_CONFLICT_CLAIM_TOPIC_SIM_FLOOR") {
		t.Fatalf("error should mention the variable, got: %s", err.Error())
	}
}

func TestLoad_EarlyExitFloorExceedsThreshold(t *testing.T) {
	t.Setenv("AKASHI_CONFLICT_EARLY_EXIT_FLOOR", "0.50")
	t.Setenv("AKASHI_CONFLICT_SIGNIFICANCE_THRESHOLD", "0.30")

	_, err := Load()
	if err == nil {
		t.Fatal("expected Load() to fail when early exit floor exceeds significance threshold")
	}
	got := err.Error()
	if !contains(got, "AKASHI_CONFLICT_EARLY_EXIT_FLOOR") {
		t.Fatalf("error should mention AKASHI_CONFLICT_EARLY_EXIT_FLOOR, got: %s", got)
	}
	if !contains(got, "AKASHI_CONFLICT_SIGNIFICANCE_THRESHOLD") {
		t.Fatalf("error should mention AKASHI_CONFLICT_SIGNIFICANCE_THRESHOLD, got: %s", got)
	}
}

func TestLoad_EarlyExitFloorEqualsThreshold(t *testing.T) {
	t.Setenv("AKASHI_CONFLICT_EARLY_EXIT_FLOOR", "0.30")
	t.Setenv("AKASHI_CONFLICT_SIGNIFICANCE_THRESHOLD", "0.30")

	_, err := Load()
	if err != nil {
		t.Fatalf("expected Load() to succeed when floor equals threshold, got: %v", err)
	}
}

func TestLoad_AllEnvVarsHonored(t *testing.T) {
	t.Setenv("AKASHI_PORT", "9090")
	t.Setenv("DATABASE_URL", "postgres://test:test@db:5432/testdb")
	t.Setenv("NOTIFY_URL", "postgres://test:test@db:5432/testdb_notify")
	t.Setenv("AKASHI_JWT_EXPIRATION", "12h")
	t.Setenv("AKASHI_EMBEDDING_DIMENSIONS", "768")
	t.Setenv("OTEL_SERVICE_NAME", "akashi-test")
	t.Setenv("AKASHI_LOG_LEVEL", "debug")
	t.Setenv("AKASHI_RATE_LIMIT_RPS", "50.5")
	t.Setenv("AKASHI_RATE_LIMIT_BURST", "100")
	t.Setenv("AKASHI_CORS_ALLOWED_ORIGINS", "https://a.example.com, https://b.example.com")
	t.Setenv("AKASHI_SKIP_EMBEDDED_MIGRATIONS", "true")
	t.Setenv("AKASHI_ENABLE_DESTRUCTIVE_DELETE", "true")
	t.Setenv("AKASHI_SHUTDOWN_HTTP_TIMEOUT", "15s")
	t.Setenv("AKASHI_SHUTDOWN_BUFFER_DRAIN_TIMEOUT", "0")
	t.Setenv("AKASHI_SHUTDOWN_OUTBOX_DRAIN_TIMEOUT", "20s")
	t.Setenv("AKASHI_IDEMPOTENCY_CLEANUP_INTERVAL", "2h")
	t.Setenv("AKASHI_IDEMPOTENCY_COMPLETED_TTL", "72h")
	t.Setenv("AKASHI_IDEMPOTENCY_ABANDONED_TTL", "36h")
	t.Setenv("AKASHI_DB_MAX_CONNS", "25")
	t.Setenv("AKASHI_DB_MIN_CONNS", "5")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("expected Load() to succeed, got: %v", err)
	}

	if cfg.Port != 9090 {
		t.Fatalf("expected Port 9090, got %d", cfg.Port)
	}
	if cfg.DatabaseURL != "postgres://test:test@db:5432/testdb" {
		t.Fatalf("expected DatabaseURL %q, got %q", "postgres://test:test@db:5432/testdb", cfg.DatabaseURL)
	}
	if cfg.NotifyURL != "postgres://test:test@db:5432/testdb_notify" {
		t.Fatalf("expected NotifyURL %q, got %q", "postgres://test:test@db:5432/testdb_notify", cfg.NotifyURL)
	}
	if cfg.JWTExpiration != 12*time.Hour {
		t.Fatalf("expected JWTExpiration 12h, got %s", cfg.JWTExpiration)
	}
	if cfg.EmbeddingDimensions != 768 {
		t.Fatalf("expected EmbeddingDimensions 768, got %d", cfg.EmbeddingDimensions)
	}
	if cfg.ServiceName != "akashi-test" {
		t.Fatalf("expected ServiceName %q, got %q", "akashi-test", cfg.ServiceName)
	}
	if cfg.LogLevel != "debug" {
		t.Fatalf("expected LogLevel %q, got %q", "debug", cfg.LogLevel)
	}
	if cfg.RateLimitRPS != 50.5 {
		t.Fatalf("expected RateLimitRPS 50.5, got %f", cfg.RateLimitRPS)
	}
	if cfg.RateLimitBurst != 100 {
		t.Fatalf("expected RateLimitBurst 100, got %d", cfg.RateLimitBurst)
	}
	if len(cfg.CORSAllowedOrigins) != 2 {
		t.Fatalf("expected 2 CORS origins, got %d", len(cfg.CORSAllowedOrigins))
	}
	if cfg.CORSAllowedOrigins[0] != "https://a.example.com" {
		t.Fatalf("expected first CORS origin %q, got %q", "https://a.example.com", cfg.CORSAllowedOrigins[0])
	}
	if cfg.CORSAllowedOrigins[1] != "https://b.example.com" {
		t.Fatalf("expected second CORS origin %q, got %q", "https://b.example.com", cfg.CORSAllowedOrigins[1])
	}
	if !cfg.SkipEmbeddedMigrations {
		t.Fatal("expected SkipEmbeddedMigrations true")
	}
	if !cfg.EnableDestructiveDelete {
		t.Fatal("expected EnableDestructiveDelete true")
	}
	if cfg.ShutdownHTTPTimeout != 15*time.Second {
		t.Fatalf("expected ShutdownHTTPTimeout 15s, got %s", cfg.ShutdownHTTPTimeout)
	}
	if cfg.ShutdownBufferDrainTimeout != 0 {
		t.Fatalf("expected ShutdownBufferDrainTimeout 0, got %s", cfg.ShutdownBufferDrainTimeout)
	}
	if cfg.ShutdownOutboxDrainTimeout != 20*time.Second {
		t.Fatalf("expected ShutdownOutboxDrainTimeout 20s, got %s", cfg.ShutdownOutboxDrainTimeout)
	}
	if cfg.IdempotencyCleanupInterval != 2*time.Hour {
		t.Fatalf("expected IdempotencyCleanupInterval 2h, got %s", cfg.IdempotencyCleanupInterval)
	}
	if cfg.IdempotencyCompletedTTL != 72*time.Hour {
		t.Fatalf("expected IdempotencyCompletedTTL 72h, got %s", cfg.IdempotencyCompletedTTL)
	}
	if cfg.IdempotencyAbandonedTTL != 36*time.Hour {
		t.Fatalf("expected IdempotencyAbandonedTTL 36h, got %s", cfg.IdempotencyAbandonedTTL)
	}
	if cfg.DBMaxConns != 25 {
		t.Fatalf("expected DBMaxConns 25, got %d", cfg.DBMaxConns)
	}
	if cfg.DBMinConns != 5 {
		t.Fatalf("expected DBMinConns 5, got %d", cfg.DBMinConns)
	}
}

func TestValidate_DBPoolMinExceedsMax(t *testing.T) {
	cfg := validBaseConfig()
	cfg.DBMaxConns = 5
	cfg.DBMinConns = 10
	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected validation error when DBMinConns > DBMaxConns")
	}
	if !contains(err.Error(), "AKASHI_DB_MIN_CONNS must not exceed AKASHI_DB_MAX_CONNS") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidate_DBPoolMinWithoutMax(t *testing.T) {
	cfg := validBaseConfig()
	cfg.DBMaxConns = 0
	cfg.DBMinConns = 10
	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected validation error when DBMinConns is set without DBMaxConns")
	}
	if !contains(err.Error(), "AKASHI_DB_MAX_CONNS must be set explicitly when AKASHI_DB_MIN_CONNS is set") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidate_DBPoolZeroDefaults(t *testing.T) {
	cfg := validBaseConfig()
	cfg.DBMaxConns = 0
	cfg.DBMinConns = 0
	err := cfg.Validate()
	if err != nil {
		t.Fatalf("expected no error with zero pool config, got: %v", err)
	}
}

func TestLoad_EmbeddingModelProfile_AutoDetect(t *testing.T) {
	// Default provider is auto/ollama with OLLAMA_MODEL defaulting to mxbai-embed-large.
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.EmbeddingModelProfile != "mxbai-embed-large" {
		t.Fatalf("expected EmbeddingModelProfile 'mxbai-embed-large', got %q", cfg.EmbeddingModelProfile)
	}
	// With default model, thresholds should match original hardcoded values.
	if cfg.ConflictClaimTopicSimFloor != 0.60 {
		t.Fatalf("expected 0.60, got %f", cfg.ConflictClaimTopicSimFloor)
	}
}

func TestLoad_EmbeddingModelProfile_ExplicitOverride(t *testing.T) {
	t.Setenv("AKASHI_EMBEDDING_MODEL_PROFILE", "nomic-embed-text")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.EmbeddingModelProfile != "nomic-embed-text" {
		t.Fatalf("expected 'nomic-embed-text', got %q", cfg.EmbeddingModelProfile)
	}
	// nomic-embed-text has lower claim topic sim floor than mxbai-embed-large.
	if cfg.ConflictClaimTopicSimFloor != 0.55 {
		t.Fatalf("expected 0.55 for nomic-embed-text, got %f", cfg.ConflictClaimTopicSimFloor)
	}
}

func TestLoad_EmbeddingModelProfile_WithDetectionProfile(t *testing.T) {
	t.Setenv("AKASHI_EMBEDDING_MODEL_PROFILE", "nomic-embed-text")
	t.Setenv("AKASHI_CONFLICT_PROFILE", "high_precision")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	// nomic-embed-text base (0.55) + high_precision delta (+0.05) = 0.60
	diff := cfg.ConflictClaimTopicSimFloor - 0.60
	if diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("expected ~0.60 (nomic 0.55 + high_precision +0.05), got %f", cfg.ConflictClaimTopicSimFloor)
	}
}

func TestLoad_EmbeddingModelProfile_EnvVarOverridesProfile(t *testing.T) {
	t.Setenv("AKASHI_EMBEDDING_MODEL_PROFILE", "nomic-embed-text")
	t.Setenv("AKASHI_CONFLICT_CLAIM_TOPIC_SIM_FLOOR", "0.42")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	// Explicit env var should override the model+detection profile.
	if cfg.ConflictClaimTopicSimFloor != 0.42 {
		t.Fatalf("expected 0.42 (explicit override), got %f", cfg.ConflictClaimTopicSimFloor)
	}
}

func TestEmbeddingModelThresholds_Known(t *testing.T) {
	claimSim, claimDiv, decSim, known := EmbeddingModelThresholds("mxbai-embed-large")
	if !known {
		t.Fatal("expected mxbai-embed-large to be a known model")
	}
	if claimSim != 0.60 || claimDiv != 0.15 || decSim != 0.70 {
		t.Fatalf("unexpected thresholds: %f, %f, %f", claimSim, claimDiv, decSim)
	}
}

func TestEmbeddingModelThresholds_Unknown(t *testing.T) {
	claimSim, claimDiv, decSim, known := EmbeddingModelThresholds("some-unknown-model")
	if known {
		t.Fatal("expected unknown model to return known=false")
	}
	// Should fall back to mxbai-embed-large defaults.
	if claimSim != 0.60 || claimDiv != 0.15 || decSim != 0.70 {
		t.Fatalf("expected mxbai-embed-large defaults, got: %f, %f, %f", claimSim, claimDiv, decSim)
	}
}

func TestLoad_ExportPageSizeDefault(t *testing.T) {
	cfg, err := Load()
	if err != nil {
		t.Fatalf("expected Load() to succeed with defaults, got: %v", err)
	}
	if cfg.ExportPageSize != 100 {
		t.Fatalf("expected default ExportPageSize 100, got %d", cfg.ExportPageSize)
	}
}

func TestLoad_ExportPageSizeOverride(t *testing.T) {
	t.Setenv("AKASHI_EXPORT_PAGE_SIZE", "500")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("expected Load() to succeed, got: %v", err)
	}
	if cfg.ExportPageSize != 500 {
		t.Fatalf("expected ExportPageSize 500, got %d", cfg.ExportPageSize)
	}
}

func TestLoad_ExportPageSizeInvalid(t *testing.T) {
	t.Setenv("AKASHI_EXPORT_PAGE_SIZE", "not-a-number")

	_, err := Load()
	if err == nil {
		t.Fatal("expected Load() to fail for non-integer AKASHI_EXPORT_PAGE_SIZE")
	}
	if !contains(err.Error(), "AKASHI_EXPORT_PAGE_SIZE") {
		t.Fatalf("error should mention AKASHI_EXPORT_PAGE_SIZE, got: %s", err.Error())
	}
}

func TestLoad_ExportPageSizeBounds(t *testing.T) {
	cases := []struct {
		name  string
		value string
	}{
		{"zero rejected", "0"},
		{"negative rejected", "-1"},
		{"above max rejected", "10001"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AKASHI_EXPORT_PAGE_SIZE", tc.value)

			_, err := Load()
			if err == nil {
				t.Fatalf("expected Load() to fail for AKASHI_EXPORT_PAGE_SIZE=%s", tc.value)
			}
			if !contains(err.Error(), "AKASHI_EXPORT_PAGE_SIZE") {
				t.Fatalf("error should mention AKASHI_EXPORT_PAGE_SIZE, got: %s", err.Error())
			}
			if !contains(err.Error(), "between 1 and 10000") {
				t.Fatalf("error should mention bounds, got: %s", err.Error())
			}
		})
	}
}

func TestLoad_ExportPageSizeBoundaries(t *testing.T) {
	t.Run("minimum accepted", func(t *testing.T) {
		t.Setenv("AKASHI_EXPORT_PAGE_SIZE", "1")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("expected Load() to accept 1, got: %v", err)
		}
		if cfg.ExportPageSize != 1 {
			t.Fatalf("expected ExportPageSize 1, got %d", cfg.ExportPageSize)
		}
	})
	t.Run("maximum accepted", func(t *testing.T) {
		t.Setenv("AKASHI_EXPORT_PAGE_SIZE", "10000")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("expected Load() to accept 10000, got: %v", err)
		}
		if cfg.ExportPageSize != 10000 {
			t.Fatalf("expected ExportPageSize 10000, got %d", cfg.ExportPageSize)
		}
	})
}

func TestLoad_AssessmentWindowsDefaults(t *testing.T) {
	// With no env overrides, defaults from defaultAssessmentWindows() apply.
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, want := cfg.AssessmentWindows["architecture"], 7*24*time.Hour; got != want {
		t.Fatalf("architecture: got %v, want %v", got, want)
	}
	if got, want := cfg.AssessmentWindows["security"], 7*24*time.Hour; got != want {
		t.Fatalf("security: got %v, want %v", got, want)
	}
	if got, want := cfg.AssessmentWindows["planning"], 30*24*time.Hour; got != want {
		t.Fatalf("planning: got %v, want %v", got, want)
	}
	// Types not listed in defaults must be absent (i.e. opt-out by default).
	if _, ok := cfg.AssessmentWindows["code_review"]; ok {
		t.Fatalf("code_review must not appear in default windows; got entry")
	}
	if cfg.AssessmentPromptLimit != 10 {
		t.Fatalf("AssessmentPromptLimit: got %d, want 10", cfg.AssessmentPromptLimit)
	}
}

func TestLoad_AssessmentWindowsEnvOverride(t *testing.T) {
	// Override a default, opt out a default, and opt in a new type.
	t.Setenv("AKASHI_ASSESSMENT_WINDOW_ARCHITECTURE", "72h")
	t.Setenv("AKASHI_ASSESSMENT_WINDOW_SECURITY", "0")
	t.Setenv("AKASHI_ASSESSMENT_WINDOW_CODE_REVIEW", "48h")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, want := cfg.AssessmentWindows["architecture"], 72*time.Hour; got != want {
		t.Fatalf("architecture override: got %v, want %v", got, want)
	}
	if cfg.AssessmentWindows["security"] != 0 {
		t.Fatalf("security 0-override: got %v, want 0 (disabled)", cfg.AssessmentWindows["security"])
	}
	if got, want := cfg.AssessmentWindows["code_review"], 48*time.Hour; got != want {
		t.Fatalf("code_review opt-in: got %v, want %v", got, want)
	}
}

func TestLoad_AssessmentWindowInvalidDuration(t *testing.T) {
	t.Setenv("AKASHI_ASSESSMENT_WINDOW_ARCHITECTURE", "not-a-duration")
	_, err := Load()
	if err == nil {
		t.Fatal("expected Load to fail on unparseable duration override")
	}
}

func TestLoad_AssessmentPromptLimitOverride(t *testing.T) {
	t.Setenv("AKASHI_ASSESSMENT_PROMPT_LIMIT", "25")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.AssessmentPromptLimit != 25 {
		t.Fatalf("got %d, want 25", cfg.AssessmentPromptLimit)
	}
}

func TestLoad_AssessmentPromptLimitRejectsZero(t *testing.T) {
	t.Setenv("AKASHI_ASSESSMENT_PROMPT_LIMIT", "0")
	_, err := Load()
	if err == nil {
		t.Fatal("expected Load to fail when prompt limit is zero")
	}
	if !contains(err.Error(), "AKASHI_ASSESSMENT_PROMPT_LIMIT") {
		t.Fatalf("error should mention AKASHI_ASSESSMENT_PROMPT_LIMIT, got: %s", err.Error())
	}
}

// Zero window means unbounded and is the default, so it must not be rejected
// alongside the genuinely invalid negative case.
func TestValidate_ZeroConflictBackfillWindowIsAllowed(t *testing.T) {
	cfg := validBaseConfig()
	cfg.ConflictBackfillWindow = 0
	if err := cfg.Validate(); err != nil {
		t.Fatalf("zero window is unbounded, not invalid: %v", err)
	}
}

func TestLoad_CompletenessProfiles_ValidAndNormalized(t *testing.T) {
	t.Setenv("AKASHI_COMPLETENESS_PROFILES", `{"Security":{"min_evidence":3,"alternatives_expected":true,"max_confidence_no_evidence":0.70},"custom":{"min_evidence":2}}`)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("expected Load() to succeed with valid completeness profiles, got: %v", err)
	}
	if len(cfg.CompletenessProfiles) != 2 {
		t.Fatalf("expected 2 parsed completeness profiles, got %d", len(cfg.CompletenessProfiles))
	}
	sec, ok := cfg.CompletenessProfiles["security"]
	if !ok {
		t.Fatal("expected normalized 'security' profile")
	}
	if sec.MinEvidence != 3 || !sec.AlternativesExpected || !floatClose(float64(sec.MaxConfidenceNoEvidence), 0.70, 1e-6) {
		t.Fatalf("unexpected security profile: %+v", sec)
	}
	custom, ok := cfg.CompletenessProfiles["custom"]
	if !ok {
		t.Fatal("expected 'custom' profile")
	}
	if custom.MinEvidence != 2 || !custom.AlternativesExpected || !floatClose(float64(custom.MaxConfidenceNoEvidence), 1.0, 1e-6) {
		t.Fatalf("unexpected custom profile (omitted fields should inherit defaults): %+v", custom)
	}
}

func TestLoad_CompletenessProfiles_RejectsInvalid(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"invalid json", `{not json}`},
		{"negative min_evidence", `{"security":{"min_evidence":-1}}`},
		{"max_confidence_no_evidence > 1", `{"security":{"max_confidence_no_evidence":1.5}}`},
		{"empty key", `{"":{"min_evidence":1}}`},
		{"unknown field", `{"security":{"bogus":true}}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AKASHI_COMPLETENESS_PROFILES", tc.raw)
			_, err := Load()
			if err == nil {
				t.Fatalf("expected Load() to reject AKASHI_COMPLETENESS_PROFILES=%s", tc.raw)
			}
			if !contains(err.Error(), "AKASHI_COMPLETENESS_PROFILES") {
				t.Fatalf("error should mention AKASHI_COMPLETENESS_PROFILES, got: %s", err.Error())
			}
		})
	}
}

func TestValidate_CompletenessProfilesJSON_Programmatic(t *testing.T) {
	cfg := validBaseConfig()
	cfg.CompletenessProfilesJSON = `{"security":{"min_evidence":-2}}`

	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected Validate() to reject invalid CompletenessProfilesJSON")
	}
	if !contains(err.Error(), "AKASHI_COMPLETENESS_PROFILES") {
		t.Fatalf("error should mention AKASHI_COMPLETENESS_PROFILES, got: %s", err.Error())
	}
}

func TestLoad_ConflictScreenModelAndMaxGap_Defaults(t *testing.T) {
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.ConflictScreenModel != "" {
		t.Fatalf("expected default ConflictScreenModel to be empty, got %q", cfg.ConflictScreenModel)
	}
	if cfg.ConflictMaxGap != 0 {
		t.Fatalf("expected default ConflictMaxGap to be 0, got %v", cfg.ConflictMaxGap)
	}
}

func TestLoad_ConflictScreenModelAndMaxGap_Overrides(t *testing.T) {
	t.Setenv("AKASHI_CONFLICT_SCREEN_MODEL", "gpt-5-mini")
	t.Setenv("AKASHI_CONFLICT_MAX_GAP", "72h")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.ConflictScreenModel != "gpt-5-mini" {
		t.Fatalf("expected ConflictScreenModel %q, got %q", "gpt-5-mini", cfg.ConflictScreenModel)
	}
	if cfg.ConflictMaxGap != 72*time.Hour {
		t.Fatalf("expected ConflictMaxGap 72h, got %v", cfg.ConflictMaxGap)
	}
}

func TestLoad_ConflictMaxGap_RejectsInvalidAndNegative(t *testing.T) {
	t.Run("invalid duration", func(t *testing.T) {
		t.Setenv("AKASHI_CONFLICT_MAX_GAP", "three-days")
		_, err := Load()
		if err == nil {
			t.Fatal("expected Load() to fail on invalid AKASHI_CONFLICT_MAX_GAP")
		}
		if !contains(err.Error(), "AKASHI_CONFLICT_MAX_GAP") {
			t.Fatalf("error should mention AKASHI_CONFLICT_MAX_GAP, got: %s", err.Error())
		}
	})

	t.Run("negative duration", func(t *testing.T) {
		t.Setenv("AKASHI_CONFLICT_MAX_GAP", "-1h")
		_, err := Load()
		if err == nil {
			t.Fatal("expected Load() to fail on negative AKASHI_CONFLICT_MAX_GAP")
		}
		if !contains(err.Error(), "AKASHI_CONFLICT_MAX_GAP") {
			t.Fatalf("error should mention AKASHI_CONFLICT_MAX_GAP, got: %s", err.Error())
		}
	})
}

func TestLoad_ConflictBindingExtraction_Defaults(t *testing.T) {
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.ConflictBindingExtraction {
		t.Fatal("expected default ConflictBindingExtraction to be false")
	}
	if cfg.ConflictBindingModel != "" {
		t.Fatalf("expected default ConflictBindingModel to be empty, got %q", cfg.ConflictBindingModel)
	}
}

func TestLoad_ConflictBindingExtraction_Overrides(t *testing.T) {
	t.Setenv("AKASHI_CONFLICT_BINDING_EXTRACTION", "true")
	t.Setenv("AKASHI_CONFLICT_BINDING_MODEL", "gpt-4.1-mini")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if !cfg.ConflictBindingExtraction {
		t.Fatal("expected ConflictBindingExtraction to be true")
	}
	if cfg.ConflictBindingModel != "gpt-4.1-mini" {
		t.Fatalf("expected ConflictBindingModel %q, got %q", "gpt-4.1-mini", cfg.ConflictBindingModel)
	}
}

func TestLoad_ConflictBindingExtraction_InvalidBool(t *testing.T) {
	t.Setenv("AKASHI_CONFLICT_BINDING_EXTRACTION", "not-a-bool")
	_, err := Load()
	if err == nil {
		t.Fatal("expected Load() to fail on invalid AKASHI_CONFLICT_BINDING_EXTRACTION")
	}
	if !contains(err.Error(), "AKASHI_CONFLICT_BINDING_EXTRACTION") {
		t.Fatalf("error should mention AKASHI_CONFLICT_BINDING_EXTRACTION, got: %s", err.Error())
	}
}

func TestOllamaJudgeSettings(t *testing.T) {
	t.Setenv("AKASHI_CONFLICT_OLLAMA_TIMEOUT", "")
	t.Setenv("AKASHI_CONFLICT_OLLAMA_NO_THINK", "")
	t.Setenv("AKASHI_CONFLICT_OLLAMA_STRUCTURED", "")
	cfg, err := LoadUnvalidated()
	require.NoError(t, err)
	require.Equal(t, 90*time.Second, cfg.ConflictOllamaTimeout)
	require.False(t, cfg.ConflictOllamaNoThink)
	require.False(t, cfg.ConflictOllamaStructured)
	t.Setenv("AKASHI_CONFLICT_OLLAMA_TIMEOUT", "120s")
	t.Setenv("AKASHI_CONFLICT_OLLAMA_NO_THINK", "true")
	t.Setenv("AKASHI_CONFLICT_OLLAMA_STRUCTURED", "true")
	cfg, err = LoadUnvalidated()
	require.NoError(t, err)
	require.Equal(t, 2*time.Minute, cfg.ConflictOllamaTimeout)
	require.True(t, cfg.ConflictOllamaNoThink)
	require.True(t, cfg.ConflictOllamaStructured)
	for _, bad := range []string{"-1s", "0", "invalid"} {
		t.Setenv("AKASHI_CONFLICT_OLLAMA_TIMEOUT", bad)
		_, err = LoadUnvalidated()
		require.ErrorContains(t, err, "AKASHI_CONFLICT_OLLAMA_TIMEOUT")
	}
}

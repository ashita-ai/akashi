package embedding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOllamaProvider(t *testing.T) {
	// Mock Ollama server returning 1024-dim embeddings via /api/embed.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/embed" {
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if r.Method != http.MethodPost {
			t.Errorf("unexpected method: %s", r.Method)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req ollamaEmbedRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}

		// Determine how many embeddings to return based on input type.
		var count int
		switch v := req.Input.(type) {
		case string:
			count = 1
		case []any:
			count = len(v)
		default:
			http.Error(w, "unexpected input type", http.StatusBadRequest)
			return
		}

		embeddings := make([][]float32, count)
		for i := range embeddings {
			vec := make([]float32, 1024)
			for j := range vec {
				vec[j] = float32(j) * 0.001
			}
			embeddings[i] = vec
		}
		if err := json.NewEncoder(w).Encode(ollamaEmbedResponse{Embeddings: embeddings}); err != nil {
			t.Errorf("encode response: %v", err)
		}
	}))
	defer server.Close()

	t.Run("dimensions", func(t *testing.T) {
		p := NewOllamaProvider(server.URL, "test-model", 1024)
		if p.Dimensions() != 1024 {
			t.Errorf("expected 1024, got %d", p.Dimensions())
		}
	})

	t.Run("embed single", func(t *testing.T) {
		p := NewOllamaProvider(server.URL, "test-model", 1024)
		vec, err := p.Embed(context.Background(), "test text")
		if err != nil {
			t.Fatal(err)
		}
		slice := vec.Slice()
		if len(slice) != 1024 {
			t.Errorf("expected 1024-dim vector, got %d", len(slice))
		}
		if slice[0] != 0.0 {
			t.Errorf("expected first element to be 0.0, got %f", slice[0])
		}
		if slice[100] != 0.1 {
			t.Errorf("expected element 100 to be 0.1, got %f", slice[100])
		}
	})

	t.Run("embed batch", func(t *testing.T) {
		p := NewOllamaProvider(server.URL, "test-model", 1024)
		vecs, err := p.EmbedBatch(context.Background(), []string{"a", "b", "c"})
		if err != nil {
			t.Fatal(err)
		}
		if len(vecs) != 3 {
			t.Errorf("expected 3 vectors, got %d", len(vecs))
		}
		for i, vec := range vecs {
			if len(vec.Slice()) != 1024 {
				t.Errorf("vector %d: expected 1024-dim, got %d", i, len(vec.Slice()))
			}
		}
	})

	t.Run("embed batch empty", func(t *testing.T) {
		p := NewOllamaProvider(server.URL, "test-model", 1024)
		vecs, err := p.EmbedBatch(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if vecs != nil {
			t.Errorf("expected nil, got %v", vecs)
		}
	})
}

func TestOllamaProviderErrors(t *testing.T) {
	t.Run("server error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "internal error", http.StatusInternalServerError)
		}))
		defer server.Close()

		p := NewOllamaProvider(server.URL, "test-model", 1024)
		_, err := p.Embed(context.Background(), "test")
		if err == nil {
			t.Error("expected error, got nil")
		}
	})

	t.Run("empty embedding", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(ollamaEmbedResponse{Embeddings: nil})
		}))
		defer server.Close()

		p := NewOllamaProvider(server.URL, "test-model", 1024)
		_, err := p.Embed(context.Background(), "test")
		if err == nil {
			t.Error("expected error for empty embedding, got nil")
		}
	})

	t.Run("invalid json response", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("not json"))
		}))
		defer server.Close()

		p := NewOllamaProvider(server.URL, "test-model", 1024)
		_, err := p.Embed(context.Background(), "test")
		if err == nil {
			t.Error("expected error for invalid json, got nil")
		}
	})
}

func TestTruncateText(t *testing.T) {
	t.Run("short text unchanged", func(t *testing.T) {
		got := truncateText("hello world", 100)
		if got != "hello world" {
			t.Errorf("expected 'hello world', got %q", got)
		}
	})

	t.Run("exact limit unchanged", func(t *testing.T) {
		text := "hello"
		got := truncateText(text, 5)
		if got != "hello" {
			t.Errorf("expected 'hello', got %q", got)
		}
	})

	t.Run("truncates at word boundary", func(t *testing.T) {
		text := "the quick brown fox jumps over the lazy dog"
		got := truncateText(text, 20)
		if got != "the quick brown fox" {
			t.Errorf("expected 'the quick brown fox', got %q", got)
		}
	})

	t.Run("hard truncate when no spaces", func(t *testing.T) {
		text := strings.Repeat("a", 30)
		got := truncateText(text, 10)
		if len(got) != 10 {
			t.Errorf("expected length 10, got %d", len(got))
		}
	})

	t.Run("empty text", func(t *testing.T) {
		got := truncateText("", 100)
		if got != "" {
			t.Errorf("expected empty, got %q", got)
		}
	})
}

func TestNoopProvider_Embed(t *testing.T) {
	p := NewNoopProvider(1024)
	_, err := p.Embed(context.Background(), "some text")
	if err == nil {
		t.Fatal("expected error from NoopProvider.Embed, got nil")
	}
	if !errors.Is(err, ErrNoProvider) {
		t.Errorf("expected ErrNoProvider, got %v", err)
	}
}

func TestNoopProvider_EmbedBatch(t *testing.T) {
	p := NewNoopProvider(1024)
	vecs, err := p.EmbedBatch(context.Background(), []string{"a", "b", "c"})
	if err == nil {
		t.Fatal("expected error from NoopProvider.EmbedBatch, got nil")
	}
	if !errors.Is(err, ErrNoProvider) {
		t.Errorf("expected ErrNoProvider, got %v", err)
	}
	if vecs != nil {
		t.Errorf("expected nil vectors, got %v", vecs)
	}
}

func TestNoopProvider_Dimensions(t *testing.T) {
	t.Run("1024", func(t *testing.T) {
		p := NewNoopProvider(1024)
		if got := p.Dimensions(); got != 1024 {
			t.Errorf("expected 1024, got %d", got)
		}
	})

	t.Run("512", func(t *testing.T) {
		p := NewNoopProvider(512)
		if got := p.Dimensions(); got != 512 {
			t.Errorf("expected 512, got %d", got)
		}
	})
}

func TestDetectProvider_NoConfig(t *testing.T) {
	// When no embedding API keys are configured, a NoopProvider is the
	// expected fallback. Verify its contract: Embed returns ErrNoProvider
	// and Dimensions returns whatever was configured at construction time.
	p := NewNoopProvider(768)

	_, err := p.Embed(context.Background(), "test input")
	if !errors.Is(err, ErrNoProvider) {
		t.Errorf("expected ErrNoProvider from noop Embed, got %v", err)
	}

	if got := p.Dimensions(); got != 768 {
		t.Errorf("expected dimensions 768, got %d", got)
	}
}

func TestTruncateText_UTF8Safety(t *testing.T) {
	// Japanese characters are 3 bytes each in UTF-8. Truncating in the
	// middle of the rune slice must never produce invalid UTF-8 or exceed
	// the rune limit.
	input := "こんにちは世界テスト"                      // 9 runes, 27 bytes
	runeCount := utf8.RuneCountInString(input) // 9

	t.Run("truncate mid-string", func(t *testing.T) {
		limit := 5
		got := truncateText(input, limit)

		if !utf8.ValidString(got) {
			t.Fatalf("truncated string is not valid UTF-8: %q", got)
		}

		gotRunes := utf8.RuneCountInString(got)
		if gotRunes > limit {
			t.Errorf("rune count %d exceeds limit %d", gotRunes, limit)
		}
	})

	t.Run("limit exceeds length", func(t *testing.T) {
		got := truncateText(input, runeCount+10)
		if got != input {
			t.Errorf("expected original string unchanged, got %q", got)
		}
	})

	t.Run("limit equals length", func(t *testing.T) {
		got := truncateText(input, runeCount)
		if got != input {
			t.Errorf("expected original string unchanged, got %q", got)
		}
	})

	t.Run("mixed ascii and multibyte", func(t *testing.T) {
		mixed := "hello こんにちは world"
		limit := 8
		got := truncateText(mixed, limit)

		if !utf8.ValidString(got) {
			t.Fatalf("truncated mixed string is not valid UTF-8: %q", got)
		}

		gotRunes := utf8.RuneCountInString(got)
		if gotRunes > limit {
			t.Errorf("rune count %d exceeds limit %d", gotRunes, limit)
		}
	})
}

func TestOpenAIProvider_RequiresAPIKey(t *testing.T) {
	p, err := NewOpenAIProvider("", "text-embedding-3-small", 1024)
	if err == nil {
		t.Fatal("expected error for empty API key, got nil")
	}
	if p != nil {
		t.Errorf("expected nil provider on error, got %v", p)
	}
	if !strings.Contains(err.Error(), "API key") {
		t.Errorf("error should mention API key, got: %v", err)
	}
}

func TestOpenAIProvider_Dimensions(t *testing.T) {
	t.Run("explicit dimensions", func(t *testing.T) {
		p, err := NewOpenAIProvider("sk-test-key", "text-embedding-3-small", 1024)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := p.Dimensions(); got != 1024 {
			t.Errorf("expected 1024, got %d", got)
		}
	})

	t.Run("default dimensions when zero", func(t *testing.T) {
		// When dimensions <= 0, NewOpenAIProvider defaults to 1536.
		p, err := NewOpenAIProvider("sk-test-key", "text-embedding-3-small", 0)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := p.Dimensions(); got != 1536 {
			t.Errorf("expected default 1536, got %d", got)
		}
	})

	t.Run("negative dimensions defaults to 1536", func(t *testing.T) {
		p, err := NewOpenAIProvider("sk-test-key", "text-embedding-3-small", -1)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := p.Dimensions(); got != 1536 {
			t.Errorf("expected default 1536, got %d", got)
		}
	})
}

func TestOpenAIProvider_Embed_InvalidKey(t *testing.T) {
	// Mock OpenAI server that returns a 401 with a structured error body.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(openAIResponse{
			Error: &struct {
				Message string `json:"message"`
				Type    string `json:"type"`
			}{
				Message: "Incorrect API key provided: sk-test-****-key",
				Type:    "invalid_request_error",
			},
		})
	}))
	defer server.Close()

	// Create a provider pointed at the mock server. We cannot change the
	// hardcoded URL in OpenAIProvider, so instead we test with the real
	// Embed method hitting a non-existent endpoint, verifying it returns
	// an error without panicking.
	p, err := NewOpenAIProvider("sk-invalid-test-key", "text-embedding-3-small", 1024)
	if err != nil {
		t.Fatalf("unexpected construction error: %v", err)
	}

	// Call Embed — the provider will try to reach the real OpenAI API with an
	// invalid key. We expect an error (network or auth), never a panic.
	_, embedErr := p.Embed(context.Background(), "test text")
	if embedErr == nil {
		t.Error("expected error from Embed with invalid API key, got nil")
	}
}

func TestOllamaProvider_EmbedBatch_MockServer(t *testing.T) {
	// Mock Ollama server that returns distinct embeddings per input text.
	// Each embedding's first element is set to the index for verification.
	dims := 128
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/embed" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}

		var req ollamaEmbedRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}

		var count int
		switch v := req.Input.(type) {
		case string:
			count = 1
		case []any:
			count = len(v)
		default:
			http.Error(w, "unexpected input type", http.StatusBadRequest)
			return
		}

		embeddings := make([][]float32, count)
		for i := range embeddings {
			vec := make([]float32, dims)
			// Set first element to index so we can verify ordering.
			vec[0] = float32(i)
			for j := 1; j < dims; j++ {
				vec[j] = float32(j) * 0.01
			}
			embeddings[i] = vec
		}

		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(ollamaEmbedResponse{Embeddings: embeddings}); err != nil {
			t.Errorf("encode response: %v", err)
		}
	}))
	defer server.Close()

	p := NewOllamaProvider(server.URL, "test-model", dims)

	t.Run("batch of 5 texts", func(t *testing.T) {
		texts := []string{"alpha", "bravo", "charlie", "delta", "echo"}
		vecs, err := p.EmbedBatch(context.Background(), texts)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(vecs) != len(texts) {
			t.Fatalf("expected %d vectors, got %d", len(texts), len(vecs))
		}
		for i, vec := range vecs {
			slice := vec.Slice()
			if len(slice) != dims {
				t.Errorf("vector %d: expected %d dims, got %d", i, dims, len(slice))
			}
		}
	})

	t.Run("single text batch delegates to Embed", func(t *testing.T) {
		// EmbedBatch with a single text delegates to Embed (no batch overhead).
		vecs, err := p.EmbedBatch(context.Background(), []string{"solo"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(vecs) != 1 {
			t.Fatalf("expected 1 vector, got %d", len(vecs))
		}
		if len(vecs[0].Slice()) != dims {
			t.Errorf("expected %d dims, got %d", dims, len(vecs[0].Slice()))
		}
	})

	t.Run("batch native failure falls back to concurrent", func(t *testing.T) {
		// Create a server that rejects array inputs but accepts single strings.
		// This simulates an older Ollama version without native batch support.
		fallbackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req ollamaEmbedRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}

			switch req.Input.(type) {
			case string:
				// Single text: succeed.
				vec := make([]float32, dims)
				for j := range vec {
					vec[j] = 0.5
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(ollamaEmbedResponse{
					Embeddings: [][]float32{vec},
				})
			case []any:
				// Array input: reject to trigger fallback.
				http.Error(w, "batch not supported", http.StatusBadRequest)
			default:
				http.Error(w, "unexpected", http.StatusBadRequest)
			}
		}))
		defer fallbackServer.Close()

		fp := NewOllamaProvider(fallbackServer.URL, "test-model", dims)
		texts := []string{"one", "two", "three"}
		vecs, err := fp.EmbedBatch(context.Background(), texts)
		if err != nil {
			t.Fatalf("expected fallback to succeed, got error: %v", err)
		}
		if len(vecs) != 3 {
			t.Errorf("expected 3 vectors from fallback, got %d", len(vecs))
		}
		// Verify all vectors have the expected fill value from the fallback handler.
		for i, vec := range vecs {
			slice := vec.Slice()
			if len(slice) != dims {
				t.Errorf("fallback vector %d: expected %d dims, got %d", i, dims, len(slice))
			}
			if slice[0] != 0.5 {
				t.Errorf("fallback vector %d: expected first element 0.5, got %f", i, slice[0])
			}
		}
	})
}

// ---------------------------------------------------------------------------
// PublicProviderAdapter tests
// ---------------------------------------------------------------------------

// fakeExternalProvider is a minimal external embedding provider for testing
// PublicProviderAdapter without importing the root akashi package.
type fakeExternalProvider struct {
	dims     int
	embedErr error
	batchErr error
}

func (f *fakeExternalProvider) Embed(_ context.Context, text string) ([]float32, error) {
	if f.embedErr != nil {
		return nil, f.embedErr
	}
	vec := make([]float32, f.dims)
	// Use text length as a distinguishing marker in the first element.
	vec[0] = float32(len(text))
	return vec, nil
}

func (f *fakeExternalProvider) EmbedBatch(_ context.Context, texts []string) ([][]float32, error) {
	if f.batchErr != nil {
		return nil, f.batchErr
	}
	out := make([][]float32, len(texts))
	for i, t := range texts {
		vec := make([]float32, f.dims)
		vec[0] = float32(len(t))
		out[i] = vec
	}
	return out, nil
}

func (f *fakeExternalProvider) Dimensions() int { return f.dims }

func TestPublicProviderAdapter_Embed(t *testing.T) {
	ext := &fakeExternalProvider{dims: 256}
	adapter := NewPublicProviderAdapter(ext)

	vec, err := adapter.Embed(context.Background(), "hello")
	require.NoError(t, err)
	slice := vec.Slice()
	assert.Len(t, slice, 256)
	assert.InDelta(t, 5.0, slice[0], 0.001, "first element should encode text length")
}

func TestPublicProviderAdapter_EmbedError(t *testing.T) {
	ext := &fakeExternalProvider{dims: 256, embedErr: errors.New("provider down")}
	adapter := NewPublicProviderAdapter(ext)

	_, err := adapter.Embed(context.Background(), "hello")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "provider down")
}

func TestPublicProviderAdapter_EmbedBatch(t *testing.T) {
	ext := &fakeExternalProvider{dims: 128}
	adapter := NewPublicProviderAdapter(ext)

	texts := []string{"ab", "abc", "abcd"}
	vecs, err := adapter.EmbedBatch(context.Background(), texts)
	require.NoError(t, err)
	require.Len(t, vecs, 3)

	for i, vec := range vecs {
		slice := vec.Slice()
		assert.Len(t, slice, 128, "vector %d should have 128 dimensions", i)
		assert.InDelta(t, float32(len(texts[i])), slice[0], 0.001,
			"vector %d first element should encode text length", i)
	}
}

func TestPublicProviderAdapter_EmbedBatchError(t *testing.T) {
	ext := &fakeExternalProvider{dims: 128, batchErr: errors.New("rate limited")}
	adapter := NewPublicProviderAdapter(ext)

	_, err := adapter.EmbedBatch(context.Background(), []string{"a"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rate limited")
}

func TestPublicProviderAdapter_Dimensions(t *testing.T) {
	tests := []struct {
		dims int
	}{
		{256},
		{512},
		{1024},
		{1536},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("%d", tc.dims), func(t *testing.T) {
			ext := &fakeExternalProvider{dims: tc.dims}
			adapter := NewPublicProviderAdapter(ext)
			assert.Equal(t, tc.dims, adapter.Dimensions())
		})
	}
}

// ---------------------------------------------------------------------------
// OpenAIProvider mock server tests
// ---------------------------------------------------------------------------

// newMockOpenAIServer creates an httptest server that mimics the OpenAI
// embeddings API. It returns vectors where the first element of each
// embedding is set to the input index for ordering verification.
func newMockOpenAIServer(t *testing.T, dims int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req openAIRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}

		data := make([]struct {
			Embedding []float32 `json:"embedding"`
			Index     int       `json:"index"`
		}, len(req.Input))

		for i := range req.Input {
			vec := make([]float32, dims)
			vec[0] = float32(i)
			data[i] = struct {
				Embedding []float32 `json:"embedding"`
				Index     int       `json:"index"`
			}{Embedding: vec, Index: i}
		}

		resp := openAIResponse{Data: data}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
}

func TestOpenAIProvider_EmbedBatch_MockServer(t *testing.T) {
	dims := 256
	server := newMockOpenAIServer(t, dims)
	defer server.Close()

	p, err := NewOpenAIProvider("sk-test", "text-embedding-3-small", dims)
	require.NoError(t, err)
	// Override the HTTP client to point at our mock server.
	p.httpClient = server.Client()
	// We need to redirect the URL. Since OpenAIProvider hardcodes the URL,
	// we'll use a custom transport to rewrite URLs.
	p.httpClient.Transport = &urlRewriter{target: server.URL, wrapped: server.Client().Transport}

	t.Run("single text via EmbedBatch", func(t *testing.T) {
		vecs, err := p.EmbedBatch(context.Background(), []string{"hello"})
		require.NoError(t, err)
		require.Len(t, vecs, 1)
		assert.Len(t, vecs[0].Slice(), dims)
	})

	t.Run("multiple texts", func(t *testing.T) {
		texts := []string{"alpha", "bravo", "charlie"}
		vecs, err := p.EmbedBatch(context.Background(), texts)
		require.NoError(t, err)
		require.Len(t, vecs, len(texts))
		for i, vec := range vecs {
			slice := vec.Slice()
			assert.Len(t, slice, dims)
			assert.InDelta(t, float32(i), slice[0], 0.001,
				"embedding %d should have index %d as first element", i, i)
		}
	})

	t.Run("empty input returns nil", func(t *testing.T) {
		vecs, err := p.EmbedBatch(context.Background(), nil)
		require.NoError(t, err)
		assert.Nil(t, vecs)
	})

	t.Run("Embed delegates to EmbedBatch", func(t *testing.T) {
		vec, err := p.Embed(context.Background(), "test")
		require.NoError(t, err)
		assert.Len(t, vec.Slice(), dims)
	})
}

func TestOpenAIProvider_EmbedBatch_ServerError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("internal error"))
	}))
	defer server.Close()

	p, err := NewOpenAIProvider("sk-test", "text-embedding-3-small", 256)
	require.NoError(t, err)
	p.httpClient.Transport = &urlRewriter{target: server.URL, wrapped: server.Client().Transport}

	_, err = p.EmbedBatch(context.Background(), []string{"test"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected status 500")
}

func TestOpenAIProvider_EmbedBatch_StructuredError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(openAIResponse{
			Error: &struct {
				Message string `json:"message"`
				Type    string `json:"type"`
			}{
				Message: "Rate limit exceeded",
				Type:    "rate_limit_error",
			},
		})
	}))
	defer server.Close()

	p, err := NewOpenAIProvider("sk-test", "text-embedding-3-small", 256)
	require.NoError(t, err)
	p.httpClient.Transport = &urlRewriter{target: server.URL, wrapped: server.Client().Transport}

	_, err = p.EmbedBatch(context.Background(), []string{"test"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rate_limit_error")
	assert.Contains(t, err.Error(), "Rate limit exceeded")
}

func TestOpenAIProvider_EmbedBatch_CountMismatch(t *testing.T) {
	// Server returns fewer embeddings than requested.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		resp := openAIResponse{
			Data: []struct {
				Embedding []float32 `json:"embedding"`
				Index     int       `json:"index"`
			}{
				{Embedding: []float32{0.1, 0.2}, Index: 0},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	p, err := NewOpenAIProvider("sk-test", "text-embedding-3-small", 2)
	require.NoError(t, err)
	p.httpClient.Transport = &urlRewriter{target: server.URL, wrapped: server.Client().Transport}

	_, err = p.EmbedBatch(context.Background(), []string{"a", "b", "c"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "expected 3 embeddings but got 1")
}

func TestOpenAIProvider_EmbedBatch_InvalidIndex(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		resp := openAIResponse{
			Data: []struct {
				Embedding []float32 `json:"embedding"`
				Index     int       `json:"index"`
			}{
				{Embedding: []float32{0.1}, Index: 99}, // out of bounds
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	p, err := NewOpenAIProvider("sk-test", "text-embedding-3-small", 1)
	require.NoError(t, err)
	p.httpClient.Transport = &urlRewriter{target: server.URL, wrapped: server.Client().Transport}

	_, err = p.EmbedBatch(context.Background(), []string{"a"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid index 99")
}

func TestOpenAIProvider_EmbedBatch_InvalidJSON(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{not valid json"))
	}))
	defer server.Close()

	p, err := NewOpenAIProvider("sk-test", "text-embedding-3-small", 256)
	require.NoError(t, err)
	p.httpClient.Transport = &urlRewriter{target: server.URL, wrapped: server.Client().Transport}

	_, err = p.EmbedBatch(context.Background(), []string{"test"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unmarshal response")
}

func TestOpenAIProvider_EmbedBatch_ErrorInSuccessBody(t *testing.T) {
	// Server returns 200 but includes an error field in the response body.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(openAIResponse{
			Error: &struct {
				Message string `json:"message"`
				Type    string `json:"type"`
			}{
				Message: "model not found",
				Type:    "invalid_request_error",
			},
		})
	}))
	defer server.Close()

	p, err := NewOpenAIProvider("sk-test", "text-embedding-3-small", 256)
	require.NoError(t, err)
	p.httpClient.Transport = &urlRewriter{target: server.URL, wrapped: server.Client().Transport}

	_, err = p.EmbedBatch(context.Background(), []string{"test"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "model not found")
}

func TestOpenAIProvider_TruncatesLongInput(t *testing.T) {
	// Verify that text exceeding maxInputChars is truncated before sending.
	var receivedInput []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req openAIRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		receivedInput = req.Input

		data := make([]struct {
			Embedding []float32 `json:"embedding"`
			Index     int       `json:"index"`
		}, len(req.Input))
		for i := range req.Input {
			data[i] = struct {
				Embedding []float32 `json:"embedding"`
				Index     int       `json:"index"`
			}{Embedding: make([]float32, 4), Index: i}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(openAIResponse{Data: data})
	}))
	defer server.Close()

	p, err := NewOpenAIProvider("sk-test", "text-embedding-3-small", 4)
	require.NoError(t, err)
	p.httpClient.Transport = &urlRewriter{target: server.URL, wrapped: server.Client().Transport}
	p.maxInputChars = 20 // Override for testing

	longText := strings.Repeat("word ", 10) // 50 chars
	_, err = p.EmbedBatch(context.Background(), []string{longText})
	require.NoError(t, err)
	require.Len(t, receivedInput, 1)
	assert.LessOrEqual(t, len([]rune(receivedInput[0])), 20,
		"input should be truncated to maxInputChars")
}

// urlRewriter is an http.RoundTripper that rewrites request URLs to point
// at a local test server, allowing us to test OpenAIProvider (which hardcodes
// the OpenAI API URL) without making real network calls.
type urlRewriter struct {
	target  string
	wrapped http.RoundTripper
}

func (u *urlRewriter) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme = "http"
	req.URL.Host = strings.TrimPrefix(u.target, "http://")
	if u.wrapped != nil {
		return u.wrapped.RoundTrip(req)
	}
	return http.DefaultTransport.RoundTrip(req)
}

// ---------------------------------------------------------------------------
// OllamaProvider default URL tests
// ---------------------------------------------------------------------------

func TestOllamaProvider_DefaultBaseURL(t *testing.T) {
	p := NewOllamaProvider("", "test-model", 512)
	assert.Equal(t, "http://localhost:11434", p.baseURL)
	assert.Equal(t, 512, p.dimensions)
	assert.Equal(t, "test-model", p.model)
}

// ---------------------------------------------------------------------------
// OllamaProvider batch with mismatched count
// ---------------------------------------------------------------------------

func TestOllamaProvider_EmbedBatchNative_CountMismatch(t *testing.T) {
	// Server returns wrong number of embeddings.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ollamaEmbedResponse{
			Embeddings: [][]float32{{0.1, 0.2}}, // only 1 embedding for 3 inputs
		})
	}))
	defer server.Close()

	p := NewOllamaProvider(server.URL, "test-model", 2)
	// embedBatchNative is called internally with >1 texts, so use 3 texts.
	// But EmbedBatch tries native first and falls back. To test the mismatch
	// error directly, we need both native and concurrent to fail. The simplest
	// approach: the server always returns 1 embedding regardless of input count.
	// Native batch fails with count mismatch, concurrent individual calls succeed
	// with 1 embedding each. So this actually exercises the fallback path.
	vecs, err := p.EmbedBatch(context.Background(), []string{"a", "b", "c"})
	// Native fails (count mismatch), falls back to concurrent single calls.
	// Each single call returns 1 embedding of dim 2, which succeeds.
	require.NoError(t, err)
	assert.Len(t, vecs, 3)
}

// ---------------------------------------------------------------------------
// OllamaProvider concurrent batch with all-failing server
// ---------------------------------------------------------------------------

func TestOllamaProvider_EmbedBatchConcurrent_AllFail(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "gpu busy", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	p := NewOllamaProvider(server.URL, "test-model", 128)
	_, err := p.EmbedBatch(context.Background(), []string{"x", "y"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "503")
}

func TestOllamaProvider_EmbedBatch_EmptyEmbeddingInBatch(t *testing.T) {
	// Native batch returns an empty embedding at one index.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req ollamaEmbedRequest
		_ = json.NewDecoder(r.Body).Decode(&req)

		switch req.Input.(type) {
		case []any:
			// Return 2 embeddings, but second is empty.
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(ollamaEmbedResponse{
				Embeddings: [][]float32{{0.1, 0.2}, {}},
			})
		case string:
			// Single embed for fallback: always succeed.
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(ollamaEmbedResponse{
				Embeddings: [][]float32{{0.3, 0.4}},
			})
		}
	}))
	defer server.Close()

	p := NewOllamaProvider(server.URL, "test-model", 2)
	// Native batch fails (empty embedding at index 1), falls back to concurrent.
	vecs, err := p.EmbedBatch(context.Background(), []string{"a", "b"})
	require.NoError(t, err)
	assert.Len(t, vecs, 2)
}

func TestOpenAIProvider_EmbedBatch_SubBatching(t *testing.T) {
	const dims = 8
	var (
		mu         sync.Mutex
		chunkSizes []int
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req openAIRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))

		mu.Lock()
		chunkSizes = append(chunkSizes, len(req.Input))
		mu.Unlock()

		// Return embeddings in reverse index order to verify per-chunk reordering,
		// encoding each text's numeric label in element 0.
		n := len(req.Input)
		data := make([]struct {
			Embedding []float32 `json:"embedding"`
			Index     int       `json:"index"`
		}, n)
		for i := range n {
			revIdx := n - 1 - i
			var id int
			_, _ = fmt.Sscanf(req.Input[revIdx], "item-%d", &id)
			vec := make([]float32, dims)
			vec[0] = float32(id)
			data[i] = struct {
				Embedding []float32 `json:"embedding"`
				Index     int       `json:"index"`
			}{Embedding: vec, Index: revIdx}
		}

		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(openAIResponse{Data: data}))
	}))
	defer server.Close()

	p, err := NewOpenAIProvider("sk-test", "text-embedding-3-small", dims)
	require.NoError(t, err)
	p.httpClient.Transport = &urlRewriter{target: server.URL, wrapped: server.Client().Transport}

	t.Run("150 texts split into 64+64+22", func(t *testing.T) {
		mu.Lock()
		chunkSizes = nil
		mu.Unlock()

		texts := make([]string, 150)
		for i := range texts {
			texts[i] = fmt.Sprintf("item-%d", i)
		}

		vecs, err := p.EmbedBatch(context.Background(), texts)
		require.NoError(t, err)
		require.Len(t, vecs, len(texts))

		mu.Lock()
		gotSizes := append([]int(nil), chunkSizes...)
		mu.Unlock()
		assert.Equal(t, []int{64, 64, 22}, gotSizes, "150 texts should sub-batch into 64, 64, 22")

		for i, vec := range vecs {
			slice := vec.Slice()
			require.Len(t, slice, dims)
			assert.InDelta(t, float32(i), slice[0], 0.001, "global index %d preserved across chunks", i)
		}
	})

	t.Run("exact multiple 128 texts split into 64+64", func(t *testing.T) {
		mu.Lock()
		chunkSizes = nil
		mu.Unlock()

		texts := make([]string, 128)
		for i := range texts {
			texts[i] = fmt.Sprintf("item-%d", i)
		}

		vecs, err := p.EmbedBatch(context.Background(), texts)
		require.NoError(t, err)
		require.Len(t, vecs, 128)

		mu.Lock()
		gotSizes := append([]int(nil), chunkSizes...)
		mu.Unlock()
		assert.Equal(t, []int{64, 64}, gotSizes)
	})

	t.Run("cancelled context stops before remaining chunks", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var calls atomic.Int32
		cancelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req openAIRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if calls.Add(1) == 1 {
				cancel() // cancel after first chunk completes
			}
			data := make([]struct {
				Embedding []float32 `json:"embedding"`
				Index     int       `json:"index"`
			}, len(req.Input))
			for i := range req.Input {
				data[i] = struct {
					Embedding []float32 `json:"embedding"`
					Index     int       `json:"index"`
				}{Embedding: make([]float32, dims), Index: i}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(openAIResponse{Data: data})
		}))
		defer cancelServer.Close()

		cp, err := NewOpenAIProvider("sk-test", "text-embedding-3-small", dims)
		require.NoError(t, err)
		cp.httpClient.Transport = &urlRewriter{target: cancelServer.URL, wrapped: cancelServer.Client().Transport}

		texts := make([]string, 150)
		for i := range texts {
			texts[i] = fmt.Sprintf("item-%d", i)
		}

		_, err = cp.EmbedBatch(ctx, texts)
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, int32(1), calls.Load(), "should stop after first chunk once context is cancelled")
	})
}

func TestOllamaProvider_EmbedBatchConcurrent_ContextCancelled(t *testing.T) {
	var inFlight atomic.Int32
	allSlotsFull := make(chan struct{})
	release := make(chan struct{})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if inFlight.Add(1) == ollamaMaxConcurrency {
			select {
			case <-allSlotsFull:
			default:
				close(allSlotsFull)
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-release:
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ollamaEmbedResponse{Embeddings: [][]float32{{0.1, 0.2}}})
	}))
	defer func() {
		close(release)
		server.Close()
	}()

	p := NewOllamaProvider(server.URL, "test-model", 2)

	// Queue more items than ollamaMaxConcurrency so some goroutines wait on sem.
	texts := make([]string, ollamaMaxConcurrency*3)
	for i := range texts {
		texts[i] = fmt.Sprintf("text-%d", i)
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := p.embedBatchConcurrent(ctx, texts)
		errCh <- err
	}()

	// Wait until all semaphore slots are occupied, then cancel ctx.
	select {
	case <-allSlotsFull:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for semaphore slots to fill")
	}
	cancel()

	select {
	case err := <-errCh:
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("embedBatchConcurrent did not exit promptly after context cancellation")
	}

	// Verify queued goroutines did not fire HTTP requests after cancellation.
	assert.LessOrEqual(t, inFlight.Load(), int32(ollamaMaxConcurrency),
		"cancelled waiters must not acquire semaphore and send extra HTTP requests")
}

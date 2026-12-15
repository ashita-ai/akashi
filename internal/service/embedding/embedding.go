// Package embedding provides vector embedding generation for semantic search.
//
// Defines an EmbeddingProvider interface and an OpenAI implementation.
// The interface allows swapping embedding providers without changing consumers.
package embedding

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/pgvector/pgvector-go"
)

// ErrNoProvider is returned by NoopProvider to signal that no real embedding
// provider is configured. Callers should treat this as "no embedding available"
// rather than a transient failure.
var ErrNoProvider = errors.New("embedding: no provider configured (noop)")

// maxResponseBody is the maximum size of an OpenAI embedding response we'll read (10 MB).
const maxResponseBody = 10 * 1024 * 1024

// Provider generates vector embeddings from text.
type Provider interface {
	// Embed generates a single embedding vector from text.
	Embed(ctx context.Context, text string) (pgvector.Vector, error)

	// EmbedBatch generates embeddings for multiple texts.
	EmbedBatch(ctx context.Context, texts []string) ([]pgvector.Vector, error)

	// Dimensions returns the embedding vector dimensionality.
	Dimensions() int
}

// PublicProviderAdapter wraps an external embedding provider (defined in the root
// akashi package) to satisfy the internal embedding.Provider interface.
//
// It accepts the external provider as an anonymous interface with []float32 return
// types, avoiding a direct import of the root akashi package from internal/
// (which would create a circular import: akashi → internal/embedding → akashi).
// The root akashi package constructs this adapter with a concrete akashi.EmbeddingProvider
// value; since akashi.EmbeddingProvider satisfies the anonymous interface, no
// import of the root package is needed here.
type PublicProviderAdapter struct {
	external interface {
		Embed(context.Context, string) ([]float32, error)
		EmbedBatch(context.Context, []string) ([][]float32, error)
		Dimensions() int
	}
}

// NewPublicProviderAdapter wraps an external embedding provider.
func NewPublicProviderAdapter(ext interface {
	Embed(context.Context, string) ([]float32, error)
	EmbedBatch(context.Context, []string) ([][]float32, error)
	Dimensions() int
}) *PublicProviderAdapter {
	return &PublicProviderAdapter{external: ext}
}

// Embed implements embedding.Provider.
func (a *PublicProviderAdapter) Embed(ctx context.Context, text string) (pgvector.Vector, error) {
	v, err := a.external.Embed(ctx, text)
	if err != nil {
		return pgvector.Vector{}, err
	}
	return pgvector.NewVector(v), nil
}

// EmbedBatch implements embedding.Provider.
func (a *PublicProviderAdapter) EmbedBatch(ctx context.Context, texts []string) ([]pgvector.Vector, error) {
	vecs, err := a.external.EmbedBatch(ctx, texts)
	if err != nil {
		return nil, err
	}
	out := make([]pgvector.Vector, len(vecs))
	for i, v := range vecs {
		out[i] = pgvector.NewVector(v)
	}
	return out, nil
}

// Dimensions implements embedding.Provider.
func (a *PublicProviderAdapter) Dimensions() int { return a.external.Dimensions() }

// ModelName returns the external provider's model name if it implements ModelNamer,
// otherwise "unknown".
func (a *PublicProviderAdapter) ModelName() string {
	type namer interface{ ModelName() string }
	if mn, ok := a.external.(namer); ok {
		return mn.ModelName()
	}
	return "unknown"
}

// openAIMaxInputChars is a safe default for text-embedding-3-small (8191 tokens).
// At ~4 chars/token for English prose, 30000 chars ≈ 7500 tokens — well within the
// 8191-token limit. Code-heavy content tokenizes at ~2-3 chars/token, but even at
// 3 chars/token this yields ~10000 tokens, which exceeds the limit; the API returns
// a clear error in that case. This is a first-pass safety net, not an exact guarantee.
const openAIMaxInputChars = 30000

// openAIMaxBatchSize caps the number of texts sent in a single OpenAI
// /v1/embeddings HTTP request. At 64 items × 1536 floats (~15 bytes/float in
// JSON), each response is ~1.5 MB — safely below the 10 MB maxResponseBody
// cap and OpenAI's per-request token limit (300K tokens).
const openAIMaxBatchSize = 64

// OpenAIProvider generates embeddings using the OpenAI API.
type OpenAIProvider struct {
	apiKey        string
	model         string
	httpClient    *http.Client
	dimensions    int
	maxInputChars int
	maxBatchSize  int
}

// NewOpenAIProvider creates a new OpenAI embedding provider.
// Dimensions should match the model's output size (e.g., 1536 for text-embedding-3-small,
// or a smaller value if using the dimensions parameter in the API request).
// Returns an error if apiKey is empty.
func NewOpenAIProvider(apiKey, model string, dimensions int) (*OpenAIProvider, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("embedding: OpenAI API key is required")
	}
	if dimensions <= 0 {
		dimensions = 1536 // Default for text-embedding-3-small
	}
	return &OpenAIProvider{
		apiKey: apiKey,
		model:  model,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
		dimensions:    dimensions,
		maxInputChars: openAIMaxInputChars,
		maxBatchSize:  openAIMaxBatchSize,
	}, nil
}

// Dimensions returns the embedding vector size.
func (p *OpenAIProvider) Dimensions() int {
	return p.dimensions
}

// ModelName returns the OpenAI model name (e.g. "text-embedding-3-small").
func (p *OpenAIProvider) ModelName() string { return p.model }

type openAIRequest struct {
	Input      []string `json:"input"`
	Model      string   `json:"model"`
	Dimensions int      `json:"dimensions,omitempty"`
}

type openAIResponse struct {
	Data []struct {
		Embedding []float32 `json:"embedding"`
		Index     int       `json:"index"`
	} `json:"data"`
	Usage struct {
		PromptTokens int `json:"prompt_tokens"`
		TotalTokens  int `json:"total_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

// Embed generates a single embedding.
func (p *OpenAIProvider) Embed(ctx context.Context, text string) (pgvector.Vector, error) {
	vecs, err := p.EmbedBatch(ctx, []string{text})
	if err != nil {
		return pgvector.Vector{}, err
	}
	return vecs[0], nil
}

// EmbedBatch generates embeddings for multiple texts, automatically sub-batching
// large inputs into chunks of at most maxBatchSize texts per HTTP call so large
// backfills never exceed maxResponseBody or OpenAI's per-request token limit.
// Texts exceeding maxInputChars are truncated at a word boundary before sending.
func (p *OpenAIProvider) EmbedBatch(ctx context.Context, texts []string) ([]pgvector.Vector, error) {
	if len(texts) == 0 {
		return nil, nil
	}

	chunkSize := p.maxBatchSize
	if chunkSize <= 0 {
		chunkSize = openAIMaxBatchSize
	}
	if len(texts) <= chunkSize {
		return p.embedBatchChunk(ctx, texts)
	}

	out := make([]pgvector.Vector, 0, len(texts))
	for start := 0; start < len(texts); start += chunkSize {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("embedding: batch cancelled: %w", err)
		}
		end := min(start+chunkSize, len(texts))
		chunkVecs, err := p.embedBatchChunk(ctx, texts[start:end])
		if err != nil {
			return nil, err
		}
		out = append(out, chunkVecs...)
	}
	return out, nil
}

// embedBatchChunk sends a single bounded batch to OpenAI's embeddings API.
func (p *OpenAIProvider) embedBatchChunk(ctx context.Context, texts []string) ([]pgvector.Vector, error) {
	truncated := make([]string, len(texts))
	for i, t := range texts {
		truncated[i] = truncateText(t, p.maxInputChars)
	}

	reqBody, err := json.Marshal(openAIRequest{Input: truncated, Model: p.model, Dimensions: p.dimensions})
	if err != nil {
		return nil, fmt.Errorf("embedding: marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.openai.com/v1/embeddings", bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("embedding: create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.apiKey)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embedding: send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
	if err != nil {
		return nil, fmt.Errorf("embedding: read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		// Try to parse a structured error from the body; fall back to raw body.
		var errResp openAIResponse
		if json.Unmarshal(body, &errResp) == nil && errResp.Error != nil {
			return nil, fmt.Errorf("embedding: openai error (HTTP %d): %s: %s", resp.StatusCode, errResp.Error.Type, errResp.Error.Message)
		}
		return nil, fmt.Errorf("embedding: unexpected status %d: %s", resp.StatusCode, string(body))
	}

	var result openAIResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("embedding: unmarshal response: %w", err)
	}

	if result.Error != nil {
		return nil, fmt.Errorf("embedding: openai error: %s: %s", result.Error.Type, result.Error.Message)
	}

	if len(result.Data) != len(texts) {
		return nil, fmt.Errorf("embedding: expected %d embeddings but got %d", len(texts), len(result.Data))
	}

	// Ensure results are in input order.
	vecs := make([]pgvector.Vector, len(texts))
	for _, d := range result.Data {
		if d.Index < 0 || d.Index >= len(texts) {
			return nil, fmt.Errorf("embedding: invalid index %d in response", d.Index)
		}
		if len(d.Embedding) == 0 {
			return nil, fmt.Errorf("embedding: empty embedding at index %d", d.Index)
		}
		if len(vecs[d.Index].Slice()) != 0 {
			return nil, fmt.Errorf("embedding: duplicate index %d in response", d.Index)
		}
		vecs[d.Index] = pgvector.NewVector(d.Embedding)
	}

	return vecs, nil
}

// ModelNamer is an optional interface that embedding providers can implement
// to report their model name. Used for automatic threshold profile selection.
type ModelNamer interface {
	ModelName() string
}

// ProviderModelName returns the model name for an embedding provider.
// If the provider implements ModelNamer, its ModelName() is returned.
// Otherwise, returns "unknown".
func ProviderModelName(p Provider) string {
	if mn, ok := p.(ModelNamer); ok {
		return mn.ModelName()
	}
	return "unknown"
}

// NoopProvider returns zero vectors. Used when no API key is configured.
type NoopProvider struct {
	dims int
}

// NewNoopProvider creates a provider that returns zero vectors.
func NewNoopProvider(dims int) *NoopProvider {
	return &NoopProvider{dims: dims}
}

// Dimensions returns the embedding vector size.
func (p *NoopProvider) Dimensions() int {
	return p.dims
}

// ModelName returns "noop".
func (p *NoopProvider) ModelName() string { return "noop" }

// Embed returns ErrNoProvider. Callers skip embedding storage on error,
// avoiding ~4KB of zero-vector bloat per decision in Postgres.
func (p *NoopProvider) Embed(_ context.Context, _ string) (pgvector.Vector, error) {
	return pgvector.Vector{}, ErrNoProvider
}

// EmbedBatch returns ErrNoProvider.
func (p *NoopProvider) EmbedBatch(_ context.Context, _ []string) ([]pgvector.Vector, error) {
	return nil, ErrNoProvider
}

// truncateText limits text to maxChars (measured in runes, not bytes), breaking
// at the last space boundary to avoid splitting words or multi-byte UTF-8 sequences.
// Returns the original text if it's within the limit.
func truncateText(text string, maxChars int) string {
	runes := []rune(text)
	if len(runes) <= maxChars {
		return text
	}

	// Find the last space before the limit to break at a word boundary.
	cut := maxChars
	for cut > 0 && runes[cut] != ' ' {
		cut--
	}
	if cut == 0 {
		// No space found — hard truncate at the limit.
		cut = maxChars
	}

	return string(runes[:cut])
}

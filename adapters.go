package akashi

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/ashita-ai/akashi/internal/config"
	"github.com/ashita-ai/akashi/internal/conflicts"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/search"
	"github.com/ashita-ai/akashi/internal/server"
	"github.com/ashita-ai/akashi/internal/service/embedding"
)

// decisionHookAdapter wraps an akashi.EventHook to satisfy server.DecisionHook.
// It converts internal model types to public akashi types at the boundary.
type decisionHookAdapter struct {
	hook EventHook
}

func (a *decisionHookAdapter) OnDecisionTraced(ctx context.Context, d model.Decision) error {
	return a.hook.OnDecisionTraced(ctx, toPublicDecision(d))
}

func (a *decisionHookAdapter) OnConflictDetected(ctx context.Context, c model.DecisionConflict) error {
	return a.hook.OnConflictDetected(ctx, toPublicConflict(c))
}

// externalScorerAdapter wraps an akashi.ConflictScorer to satisfy conflicts.PairwiseScorer.
type externalScorerAdapter struct {
	scorer ConflictScorer
}

// ScorerVersion allows external scorers to invalidate previous validations
// when changing the model or prompt without changing their Go type.
func (a *externalScorerAdapter) ScorerVersion() string {
	version := ""
	if v, ok := a.scorer.(interface{ ScorerVersion() string }); ok {
		version = v.ScorerVersion()
	}
	return fmt.Sprintf("%T:%s", a.scorer, version)
}

func (a *externalScorerAdapter) ScorePair(ctx context.Context, da, db model.Decision) (float32, string, error) {
	result, err := a.scorer.Score(ctx, toPublicDecision(da), toPublicDecision(db))
	if err != nil {
		return 0, "", err
	}
	return result.Score, result.Explanation, nil
}

// searcherAdapter wraps an akashi.Searcher to satisfy search.Searcher.
// Converts between public SearchFilters/SearchResult and internal model types.
type searcherAdapter struct {
	s Searcher
}

func (a *searcherAdapter) Search(ctx context.Context, orgID uuid.UUID, emb []float32, filters model.QueryFilters, limit int) ([]search.Result, error) {
	pubFilters := SearchFilters{
		AgentIDs:      filters.AgentIDs,
		DecisionType:  filters.DecisionType,
		ConfidenceMin: filters.ConfidenceMin,
		SessionID:     filters.SessionID,
		Tool:          filters.Tool,
		Model:         filters.Model,
		Project:       filters.Project,
	}
	results, err := a.s.Search(ctx, orgID, emb, pubFilters, limit)
	if err != nil {
		return nil, err
	}
	out := make([]search.Result, len(results))
	for i, r := range results {
		out[i] = search.Result{DecisionID: r.DecisionID, Score: r.Score}
	}
	return out, nil
}

func (a *searcherAdapter) Healthy(ctx context.Context) error {
	return a.s.Healthy(ctx)
}

// authHelperImpl implements akashi.AuthHelper using an internal server.RoleMiddlewareFn.
// Constructed in the route registrar adapter closure; bridges the public interface
// to the internal RBAC middleware without importing server from enterprise code.
type authHelperImpl struct {
	roleFn server.RoleMiddlewareFn
}

func (a *authHelperImpl) RequireRole(role Role) func(http.Handler) http.Handler {
	return a.roleFn(model.AgentRole(role))
}

func newEmbeddingProvider(cfg config.Config, logger *slog.Logger) embedding.Provider {
	dims := cfg.EmbeddingDimensions

	switch cfg.EmbeddingProvider {
	case "openai":
		if cfg.OpenAIAPIKey == "" {
			logger.Error("OPENAI_API_KEY required when AKASHI_EMBEDDING_PROVIDER=openai")
			return embedding.NewNoopProvider(dims)
		}
		logger.Info("embedding provider: openai", "model", cfg.EmbeddingModel, "dimensions", dims)
		p, err := embedding.NewOpenAIProvider(cfg.OpenAIAPIKey.Value(), cfg.EmbeddingModel, dims)
		if err != nil {
			logger.Error("openai provider init failed", "error", err)
			return embedding.NewNoopProvider(dims)
		}
		return p
	case "ollama":
		logger.Info("embedding provider: ollama", "url", cfg.OllamaURL, "model", cfg.OllamaModel, "dimensions", dims)
		return embedding.NewOllamaProvider(cfg.OllamaURL, cfg.OllamaModel, dims)
	case "noop":
		logger.Info("embedding provider: noop (semantic search disabled)")
		return embedding.NewNoopProvider(dims)
	case "auto":
		fallthrough
	default:
		if ollamaReachable(cfg.OllamaURL) {
			logger.Info("embedding provider: ollama (auto-detected)", "url", cfg.OllamaURL, "model", cfg.OllamaModel, "dimensions", dims)
			return embedding.NewOllamaProvider(cfg.OllamaURL, cfg.OllamaModel, dims)
		}
		if cfg.OpenAIAPIKey != "" {
			logger.Info("embedding provider: openai (auto-detected)", "model", cfg.EmbeddingModel, "dimensions", dims)
			p, err := embedding.NewOpenAIProvider(cfg.OpenAIAPIKey.Value(), cfg.EmbeddingModel, dims)
			if err != nil {
				logger.Error("openai provider init failed", "error", err)
				return embedding.NewNoopProvider(dims)
			}
			return p
		}
		logger.Warn("no embedding provider available, using noop (semantic search disabled)")
		return embedding.NewNoopProvider(dims)
	}
}

// resolveEmbeddingModelProfile returns the embedding model profile name for
// conflict threshold calibration. An explicit AKASHI_EMBEDDING_MODEL_PROFILE
// override always wins; otherwise the model reported by the selected embedding
// provider is used (e.g. text-embedding-3-small when AKASHI_EMBEDDING_PROVIDER=auto
// falls back to OpenAI instead of Ollama's mxbai-embed-large).
func resolveEmbeddingModelProfile(cfg config.Config, embedder embedding.Provider) string {
	if cfg.EmbeddingModelProfileExplicit() {
		return cfg.EmbeddingModelProfile
	}
	if embedder != nil {
		if modelName := embedding.ProviderModelName(embedder); modelName != "" && modelName != "noop" && modelName != "unknown" {
			return modelName
		}
	}
	return cfg.EmbeddingModelProfile
}

func newConflictValidator(cfg config.Config, logger *slog.Logger) conflicts.Validator {
	if cfg.ConflictLLMModel != "" {
		logger.Info("conflict validator: ollama", "model", cfg.ConflictLLMModel, "num_threads", cfg.ConflictLLMThreads, "timeout", cfg.ConflictOllamaTimeout, "no_think", cfg.ConflictOllamaNoThink, "structured", cfg.ConflictOllamaStructured)
		return conflicts.NewOllamaJudge(conflicts.OllamaJudgeOptions{
			URL: cfg.OllamaURL, Model: cfg.ConflictLLMModel, NumThreads: cfg.ConflictLLMThreads,
			Timeout: cfg.ConflictOllamaTimeout, DisableThinking: cfg.ConflictOllamaNoThink, Structured: cfg.ConflictOllamaStructured,
		})
	}
	if cfg.OpenAIAPIKey != "" {
		confirm := conflicts.NewOpenAIValidator(cfg.OpenAIAPIKey.Value(), cfg.ConflictOpenAIModel,
			conflicts.WithRequestTimeout(cfg.ConflictLLMTimeout))
		if cfg.ConflictScreenModel != "" {
			screen := conflicts.NewOpenAIValidator(cfg.OpenAIAPIKey.Value(), cfg.ConflictScreenModel,
				conflicts.WithRequestTimeout(cfg.ConflictLLMTimeout))
			logger.Info("conflict validator: openai two-stage cascade",
				"screen_model", cfg.ConflictScreenModel,
				"confirm_model", cfg.ConflictOpenAIModel,
				"timeout", cfg.ConflictLLMTimeout)
			return conflicts.NewCascadingValidator(screen, confirm)
		}
		logger.Info("conflict validator: openai", "model", cfg.ConflictOpenAIModel, "timeout", cfg.ConflictLLMTimeout)
		return confirm
	}
	logger.Info("conflict validator: noop (no LLM configured, embedding-only conflicts)")
	return conflicts.NoopValidator{}
}

// newClaimExtractor creates an LLM-backed claim extractor when configured.
// Returns nil when LLM claim extraction is disabled or no LLM is available.
func newClaimExtractor(cfg config.Config, logger *slog.Logger) conflicts.ClaimExtractor {
	if !cfg.ClaimExtractionLLM {
		return nil
	}
	if cfg.ConflictLLMModel != "" {
		logger.Info("claim extractor: ollama", "model", cfg.ConflictLLMModel, "url", cfg.OllamaURL)
		return conflicts.NewOllamaExtractor(cfg.OllamaURL, cfg.ConflictLLMModel, cfg.ConflictLLMThreads)
	}
	if cfg.OpenAIAPIKey != "" {
		logger.Info("claim extractor: openai (gpt-4o-mini)", "timeout", cfg.ConflictLLMTimeout)
		return conflicts.NewOpenAIExtractor(cfg.OpenAIAPIKey.Value(), "gpt-4o-mini",
			conflicts.WithExtractorTimeout(cfg.ConflictLLMTimeout))
	}
	logger.Warn("claim extraction LLM requested but no LLM configured, using regex fallback")
	return nil
}

// newBindingExtractor creates a Claimify-style abstaining parameter binding
// extractor when AKASHI_CONFLICT_BINDING_EXTRACTION=true and OpenAI is configured.
// Returns nil when disabled or no API key is available.
func newBindingExtractor(cfg config.Config, logger *slog.Logger) conflicts.BindingExtractor {
	if !cfg.ConflictBindingExtraction {
		return nil
	}
	if cfg.OpenAIAPIKey == "" {
		logger.Warn("binding extraction requested (AKASHI_CONFLICT_BINDING_EXTRACTION=true) but OPENAI_API_KEY is not set; disabling")
		return nil
	}
	modelName := cfg.ConflictBindingModel
	if modelName == "" {
		modelName = cfg.ConflictScreenModel
	}
	if modelName == "" {
		modelName = "gpt-4o-mini"
	}
	logger.Info("binding extractor: openai", "model", modelName, "timeout", cfg.ConflictLLMTimeout)
	return conflicts.NewOpenAIBindingExtractor(cfg.OpenAIAPIKey.Value(), modelName,
		conflicts.WithBindingExtractorTimeout(cfg.ConflictLLMTimeout))
}

func ollamaReachable(baseURL string) bool {
	c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(c, http.MethodGet, baseURL+"/api/tags", nil)
	if err != nil {
		return false
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

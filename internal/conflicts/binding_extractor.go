package conflicts

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ashita-ai/akashi/internal/model"
)

const defaultOpenAIBindingBaseURL = "https://api.openai.com"

// BindingExtractor extracts explicit, concrete parameter-to-value bindings from
// decision prose (issue #772). Implementations must be conservative: when text
// is speculative, qualitative, comparative, or ambiguous, they abstain by
// returning an empty slice rather than guessing.
type BindingExtractor interface {
	ExtractBindings(ctx context.Context, outcome, reasoning string) ([]model.Binding, error)
}

// bindingExtractorPrompt is grounded in Claimify (Metropolitansky & Larson,
// arXiv:2502.10855): selection and disambiguation precede extraction, and any
// tentative, comparative, qualitative, or ambiguous prose must abstain rather
// than synthesize an uncertain binding.
const bindingExtractorPrompt = `You are a conservative parameter-binding extractor for an AI decision audit system, following Claimify abstention principles (arXiv:2502.10855).

Your task is to extract ONLY explicit, concrete, decided parameter-to-value assignments from a decision's outcome and reasoning.

MANDATORY ABSTENTION RULE:
When in doubt, ABSTAIN and return {"bindings":[]}.
You MUST abstain (return {"bindings":[]}) for:
- Tentative, speculative, hedging, or undecided statements (e.g., "we should probably increase the timeout", "might switch to Redis later", "considering raising pool size").
- Comparative or relative statements without an explicit concrete target value (e.g., "make pool larger", "increase timeout", "lower concurrency", "use a faster cache").
- Qualitative, architectural, or general prose that does not assign a concrete value to a specific parameter (e.g., "improve error handling", "refactor auth middleware for clarity").
- Rejected alternatives, prior baseline values, or ambiguous mentions where it is unclear which value was actually decided.

EXTRACTION RULES:
- Extract ONLY explicit, concrete, decided parameter-to-value assignments:
  * "set LLM timeout to 120s" -> {"parameter":"llm_timeout","value":"120s"}
  * "use port 5433" -> {"parameter":"port","value":"5433"}
  * "max_conns = 20" -> {"parameter":"max_conns","value":"20"}
  * "set qdrant.create_field_index_on_startup to true" -> {"parameter":"qdrant.create_field_index_on_startup","value":"true"}
- Preserve exact identifier names when stated in the text; otherwise use a concise snake_case parameter name.
- Preserve exact concrete values as written (do not convert units, round, or paraphrase).
- Never invent parameters or values not explicitly committed to in the text.
- Emit at most one entry per parameter. If a parameter's decided value is ambiguous or contradictory within the text, abstain on that parameter.

Respond with strict JSON only in the form {"bindings":[{"parameter":"...","value":"..."}]} (or {"bindings":[]} when abstaining). No markdown, no explanation.`

// OpenAIBindingExtractor extracts parameter bindings using the OpenAI chat
// completions API.
type OpenAIBindingExtractor struct {
	apiKey     string
	model      string
	baseURL    string
	timeout    time.Duration
	httpClient *http.Client
}

var _ BindingExtractor = (*OpenAIBindingExtractor)(nil)

// BindingExtractorOption customizes an OpenAIBindingExtractor.
type BindingExtractorOption func(*OpenAIBindingExtractor)

// WithBindingExtractorTimeout overrides the per-call deadline for binding
// extraction. Non-positive durations are ignored and the default perCallTimeout
// is preserved.
func WithBindingExtractorTimeout(d time.Duration) BindingExtractorOption {
	return func(e *OpenAIBindingExtractor) {
		if d > 0 {
			e.timeout = d
			e.httpClient.Timeout = d + 5*time.Second
		}
	}
}

// WithBindingExtractorBaseURL overrides the OpenAI API base URL (or full
// chat/completions endpoint URL). Empty strings are ignored and the default
// https://api.openai.com base URL is preserved.
func WithBindingExtractorBaseURL(url string) BindingExtractorOption {
	return func(e *OpenAIBindingExtractor) {
		trimmed := strings.TrimSpace(url)
		if trimmed != "" {
			e.baseURL = trimmed
		}
	}
}

// NewOpenAIBindingExtractor creates a Claimify-style parameter binding
// extractor backed by the OpenAI chat completions API.
func NewOpenAIBindingExtractor(apiKey, modelName string, opts ...BindingExtractorOption) *OpenAIBindingExtractor {
	if modelName == "" {
		modelName = "gpt-4o-mini"
	}
	e := &OpenAIBindingExtractor{
		apiKey:  apiKey,
		model:   modelName,
		baseURL: defaultOpenAIBindingBaseURL,
		timeout: perCallTimeout,
		httpClient: &http.Client{
			Timeout: perCallTimeout + 5*time.Second,
		},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	return e
}

func (e *OpenAIBindingExtractor) endpointURL() string {
	base := strings.TrimRight(e.baseURL, "/")
	if base == "" {
		base = defaultOpenAIBindingBaseURL
	}
	if strings.HasSuffix(base, "/chat/completions") {
		return base
	}
	return base + "/v1/chat/completions"
}

// ExtractBindings inspects a decision's outcome and reasoning and returns any
// explicit, concrete parameter bindings stamped with Provenance =
// model.BindingProvenanceExtracted. Returns an empty slice on abstention.
func (e *OpenAIBindingExtractor) ExtractBindings(ctx context.Context, outcome, reasoning string) ([]model.Binding, error) {
	userContent := formatBindingExtractionInput(outcome, reasoning)
	if userContent == "" {
		return nil, nil
	}

	timeout := e.timeout
	if timeout <= 0 {
		timeout = perCallTimeout
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	body, err := json.Marshal(openAIChatRequest{
		Model: e.model,
		Messages: []openAIChatMessage{
			{Role: "system", Content: bindingExtractorPrompt},
			{Role: "user", Content: userContent},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("openai binding extractor: marshal: %w", err)
	}

	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, e.endpointURL(), bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("openai binding extractor: create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.apiKey)

	resp, err := e.httpClient.Do(req) //nolint:gosec // endpoint URL is either default OpenAI API or operator/test-configured baseURL
	if err != nil {
		return nil, fmt.Errorf("openai binding extractor: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("openai binding extractor: status %d: %s", resp.StatusCode, string(respBody))
	}

	var result openAIChatResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("openai binding extractor: decode response: %w", err)
	}

	if len(result.Choices) == 0 {
		return nil, fmt.Errorf("openai binding extractor: no choices in response")
	}

	return parseExtractedBindings(result.Choices[0].Message.Content)
}

func formatBindingExtractionInput(outcome, reasoning string) string {
	outcome = strings.TrimSpace(outcome)
	reasoning = strings.TrimSpace(reasoning)
	switch {
	case outcome == "" && reasoning == "":
		return ""
	case reasoning == "":
		return "Decision outcome:\n" + outcome
	case outcome == "":
		return "Reasoning:\n" + reasoning
	default:
		return "Decision outcome:\n" + outcome + "\n\nReasoning:\n" + reasoning
	}
}

type rawExtractedBinding struct {
	Parameter string `json:"parameter"`
	Value     string `json:"value"`
}

// parseExtractedBindings parses strict LLM JSON output (either
// {"bindings":[...]} or a raw [...] array), drops malformed/empty entries and
// self-contradicting duplicate keys, stamps Provenance =
// model.BindingProvenanceExtracted, and caps results at
// model.MaxBindingsPerDecision.
func parseExtractedBindings(raw string) ([]model.Binding, error) {
	cleaned := strings.TrimSpace(raw)
	if strings.HasPrefix(cleaned, "```") {
		lines := strings.Split(cleaned, "\n")
		if len(lines) >= 3 {
			cleaned = strings.Join(lines[1:len(lines)-1], "\n")
		}
		cleaned = strings.TrimSpace(cleaned)
	}
	if cleaned == "" {
		return nil, fmt.Errorf("binding extractor: empty JSON response")
	}

	var items []rawExtractedBinding
	switch cleaned[0] {
	case '[':
		if err := json.Unmarshal([]byte(cleaned), &items); err != nil {
			return nil, fmt.Errorf("binding extractor: parse JSON array: %w (raw: %.200s)", err, cleaned)
		}
	case '{':
		var envelope struct {
			Bindings *[]rawExtractedBinding `json:"bindings"`
		}
		if err := json.Unmarshal([]byte(cleaned), &envelope); err != nil {
			return nil, fmt.Errorf("binding extractor: parse JSON object: %w (raw: %.200s)", err, cleaned)
		}
		if envelope.Bindings == nil {
			return nil, fmt.Errorf("binding extractor: JSON object missing \"bindings\" field (raw: %.200s)", cleaned)
		}
		items = *envelope.Bindings
	default:
		return nil, fmt.Errorf("binding extractor: expected JSON object or array (raw: %.200s)", cleaned)
	}

	if len(items) == 0 {
		return nil, nil
	}

	// Canonicalize each entry, drop malformed/empty rows, collapse identical
	// duplicates, and drop any parameter key the extractor bound to conflicting
	// values within the same decision.
	type keyState struct {
		valueKey    string
		conflicting bool
	}
	states := make(map[string]keyState, len(items))
	candidates := make([]model.Binding, 0, len(items))

	for _, item := range items {
		b := model.Binding{
			Parameter:  item.Parameter,
			Value:      item.Value,
			Provenance: model.BindingProvenanceExtracted,
		}
		if err := b.Canonicalize(); err != nil {
			continue
		}
		b.Provenance = model.BindingProvenanceExtracted

		valueKey := b.ComparisonValueKey()
		st, seen := states[b.ParameterKey]
		if !seen {
			states[b.ParameterKey] = keyState{valueKey: valueKey}
			candidates = append(candidates, b)
			continue
		}
		if st.valueKey != valueKey {
			st.conflicting = true
			states[b.ParameterKey] = st
		}
	}

	out := make([]model.Binding, 0, min(len(candidates), model.MaxBindingsPerDecision))
	for _, b := range candidates {
		if states[b.ParameterKey].conflicting {
			continue
		}
		out = append(out, b)
		if len(out) >= model.MaxBindingsPerDecision {
			break
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

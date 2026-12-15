package conflicts

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
)

func openAIChatJSONResponse(t *testing.T, content string) string {
	t.Helper()
	resp := map[string]any{
		"choices": []map[string]any{
			{
				"message": map[string]string{
					"content": content,
				},
			},
		},
	}
	b, err := json.Marshal(resp)
	require.NoError(t, err)
	return string(b)
}

func TestOpenAIBindingExtractor_ConcreteExtraction(t *testing.T) {
	var capturedReq openAIChatRequest
	var capturedAuth string
	var capturedPath string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedAuth = r.Header.Get("Authorization")
		capturedPath = r.URL.Path
		require.NoError(t, json.NewDecoder(r.Body).Decode(&capturedReq))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(openAIChatJSONResponse(t, `{"bindings":[{"parameter":"llm_timeout","value":"120s"},{"parameter":"port","value":"5433"},{"parameter":"max_conns","value":"20"}]}`)))
	}))
	defer srv.Close()

	ext := NewOpenAIBindingExtractor("test-api-key", "gpt-5-mini", WithBindingExtractorBaseURL(srv.URL))
	got, err := ext.ExtractBindings(
		context.Background(),
		"Set LLM timeout to 120s and use port 5433",
		"Also configured max_conns = 20 for the primary pool.",
	)
	require.NoError(t, err)

	assert.Equal(t, "Bearer test-api-key", capturedAuth)
	assert.Equal(t, "/v1/chat/completions", capturedPath)
	assert.Equal(t, "gpt-5-mini", capturedReq.Model)
	require.Len(t, capturedReq.Messages, 2)
	assert.Equal(t, "system", capturedReq.Messages[0].Role)
	assert.Contains(t, capturedReq.Messages[0].Content, "ABSTAIN")
	assert.Contains(t, capturedReq.Messages[0].Content, "arXiv:2502.10855")
	assert.Equal(t, "user", capturedReq.Messages[1].Role)
	assert.Contains(t, capturedReq.Messages[1].Content, "Set LLM timeout to 120s")
	assert.Contains(t, capturedReq.Messages[1].Content, "max_conns = 20")

	require.Len(t, got, 3)
	for _, b := range got {
		assert.Equal(t, model.BindingProvenanceExtracted, b.Provenance, "every extracted binding must carry extracted provenance")
		assert.NotEmpty(t, b.ParameterKey)
		assert.NotEmpty(t, b.ValueKey)
	}
	assert.Equal(t, "llm_timeout", got[0].Parameter)
	assert.Equal(t, "120s", got[0].Value)
	assert.Equal(t, "llm.timeout", got[0].ParameterKey)
	assert.Equal(t, "port", got[1].Parameter)
	assert.Equal(t, "5433", got[1].Value)
	assert.Equal(t, "max_conns", got[2].Parameter)
	assert.Equal(t, "20", got[2].Value)
}

func TestOpenAIBindingExtractor_Abstention(t *testing.T) {
	tests := []struct {
		name     string
		response string
		outcome  string
	}{
		{
			name:     "empty JSON array on tentative prose",
			response: `[]`,
			outcome:  "We should probably increase the timeout later if needed.",
		},
		{
			name:     "empty bindings object on comparative prose",
			response: `{"bindings":[]}`,
			outcome:  "Make the database pool larger to improve throughput.",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(openAIChatJSONResponse(t, tc.response)))
			}))
			defer srv.Close()

			ext := NewOpenAIBindingExtractor("key", "gpt-4o-mini", WithBindingExtractorBaseURL(srv.URL))
			got, err := ext.ExtractBindings(context.Background(), tc.outcome, "")
			require.NoError(t, err)
			assert.Empty(t, got)
		})
	}
}

func TestOpenAIBindingExtractor_EmptyInputSkipsHTTP(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	ext := NewOpenAIBindingExtractor("key", "gpt-4o-mini", WithBindingExtractorBaseURL(srv.URL))
	got, err := ext.ExtractBindings(context.Background(), "   ", "\t\n")
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.False(t, called, "empty outcome and reasoning must abstain without calling OpenAI")
}

func TestOpenAIBindingExtractor_RawArrayAndMalformedEntriesDropped(t *testing.T) {
	rawContent := "```json\n" +
		`[
			{"parameter": "llm_timeout", "value": "120s"},
			{"parameter": "", "value": "42"},
			{"parameter": "empty_val", "value": "   "},
			{"parameter": "   ", "value": ""},
			{"parameter": "---", "value": "ok"},
			{"parameter": "max_conns", "value": "20"}
		]` +
		"\n```"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(openAIChatJSONResponse(t, rawContent)))
	}))
	defer srv.Close()

	ext := NewOpenAIBindingExtractor("key", "gpt-4o-mini", WithBindingExtractorBaseURL(srv.URL+"/v1/chat/completions"))
	got, err := ext.ExtractBindings(context.Background(), "Set llm_timeout=120s and max_conns=20", "")
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "llm_timeout", got[0].Parameter)
	assert.Equal(t, model.BindingProvenanceExtracted, got[0].Provenance)
	assert.Equal(t, "max_conns", got[1].Parameter)
	assert.Equal(t, model.BindingProvenanceExtracted, got[1].Provenance)
}

func TestOpenAIBindingExtractor_MalformedJSONAndHTTPErrors(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		wantErr    string
	}{
		{
			name:       "non-JSON content",
			statusCode: http.StatusOK,
			body:       openAIChatJSONResponse(t, "Sure! Here are the bindings: timeout=120s"),
			wantErr:    "expected JSON object or array",
		},
		{
			name:       "truncated JSON array",
			statusCode: http.StatusOK,
			body:       openAIChatJSONResponse(t, `[{"parameter":"port"`),
			wantErr:    "parse JSON array",
		},
		{
			name:       "JSON object missing bindings key",
			statusCode: http.StatusOK,
			body:       openAIChatJSONResponse(t, `{"parameters":[{"parameter":"port","value":"5433"}]}`),
			wantErr:    `missing "bindings" field`,
		},
		{
			name:       "empty choices array",
			statusCode: http.StatusOK,
			body:       `{"choices":[]}`,
			wantErr:    "no choices",
		},
		{
			name:       "non-200 status",
			statusCode: http.StatusTooManyRequests,
			body:       `{"error":"rate limited"}`,
			wantErr:    "status 429",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			ext := NewOpenAIBindingExtractor("key", "gpt-4o-mini", WithBindingExtractorBaseURL(srv.URL))
			got, err := ext.ExtractBindings(context.Background(), "Use port 5433", "")
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Nil(t, got)
		})
	}
}

func TestOpenAIBindingExtractor_Timeout(t *testing.T) {
	unblock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-unblock:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer func() {
		close(unblock)
		srv.Close()
	}()

	ext := NewOpenAIBindingExtractor(
		"key",
		"gpt-4o-mini",
		WithBindingExtractorBaseURL(srv.URL),
		WithBindingExtractorTimeout(50*time.Millisecond),
	)
	got, err := ext.ExtractBindings(context.Background(), "Set llm_timeout to 120s", "")
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Nil(t, got)
}

func TestOpenAIBindingExtractor_CapsAtMaxBindingsPerDecision(t *testing.T) {
	items := make([]rawExtractedBinding, 0, model.MaxBindingsPerDecision+6)
	for i := range model.MaxBindingsPerDecision + 6 {
		items = append(items, rawExtractedBinding{
			Parameter: fmt.Sprintf("param_%02d", i),
			Value:     fmt.Sprintf("val_%02d", i),
		})
	}
	payload, err := json.Marshal(map[string]any{"bindings": items})
	require.NoError(t, err)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(openAIChatJSONResponse(t, string(payload))))
	}))
	defer srv.Close()

	ext := NewOpenAIBindingExtractor("key", "gpt-4o-mini", WithBindingExtractorBaseURL(srv.URL))
	got, err := ext.ExtractBindings(context.Background(), "Configure 22 parameters", "")
	require.NoError(t, err)
	require.Len(t, got, model.MaxBindingsPerDecision)
	for i, b := range got {
		assert.Equal(t, fmt.Sprintf("param_%02d", i), b.Parameter)
		assert.Equal(t, model.BindingProvenanceExtracted, b.Provenance)
	}
}

func TestParseExtractedBindings_DuplicateAndConflictingKeys(t *testing.T) {
	// Identical canonical duplicate is deduplicated once; conflicting values for
	// the same canonical parameter are both dropped.
	raw := `{"bindings":[
		{"parameter":"llm_timeout","value":"120s"},
		{"parameter":"LLM-Timeout","value":"120s"},
		{"parameter":"port","value":"5432"},
		{"parameter":"PORT","value":"5433"},
		{"parameter":"offset","value":"-1"},
		{"parameter":"offset","value":"1"},
		{"parameter":"scale","value":".5"},
		{"parameter":"scale","value":"5"},
		{"parameter":"max_conns","value":"20"},
		{"parameter":"min","value":"-.5"},
		{"parameter":"MIN","value":"-.5"}
	]}`
	got, err := parseExtractedBindings(raw)
	require.NoError(t, err)
	require.Len(t, got, 3)
	assert.Equal(t, "llm.timeout", got[0].ParameterKey)
	assert.Equal(t, "max.conns", got[1].ParameterKey)
	assert.Equal(t, "min", got[2].ParameterKey)
	assert.Equal(t, "-.5", got[2].Value)
	for _, b := range got {
		assert.Equal(t, model.BindingProvenanceExtracted, b.Provenance)
	}
}

func TestNewOpenAIBindingExtractor_Options(t *testing.T) {
	def := NewOpenAIBindingExtractor("key", "")
	assert.Equal(t, "gpt-4o-mini", def.model)
	assert.Equal(t, perCallTimeout, def.timeout)
	assert.Equal(t, perCallTimeout+5*time.Second, def.httpClient.Timeout)
	assert.Equal(t, "https://api.openai.com/v1/chat/completions", def.endpointURL())

	custom := NewOpenAIBindingExtractor(
		"key",
		"gpt-5-mini",
		WithBindingExtractorTimeout(45*time.Second),
		WithBindingExtractorBaseURL("http://localhost:8080/"),
	)
	assert.Equal(t, "gpt-5-mini", custom.model)
	assert.Equal(t, 45*time.Second, custom.timeout)
	assert.Equal(t, 50*time.Second, custom.httpClient.Timeout)
	assert.Equal(t, "http://localhost:8080/v1/chat/completions", custom.endpointURL())

	ignored := NewOpenAIBindingExtractor(
		"key",
		"gpt-5-mini",
		WithBindingExtractorTimeout(0),
		WithBindingExtractorTimeout(-5*time.Second),
		WithBindingExtractorBaseURL("   "),
		nil,
	)
	assert.Equal(t, perCallTimeout, ignored.timeout)
	assert.True(t, strings.HasPrefix(ignored.endpointURL(), "https://api.openai.com"))
}

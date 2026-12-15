package embedding

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenAIProvider_RejectsMalformedBatch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"duplicate index", `{"data":[{"embedding":[1],"index":0},{"embedding":[2],"index":0}]}`, "duplicate index 0"},
		{"empty vector", `{"data":[{"embedding":[1],"index":0},{"embedding":[],"index":1}]}`, "empty embedding at index 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			p, err := NewOpenAIProvider("sk-test", "text-embedding-3-small", 1)
			require.NoError(t, err)
			p.httpClient.Transport = &urlRewriter{target: server.URL, wrapped: server.Client().Transport}

			vecs, err := p.EmbedBatch(context.Background(), []string{"first", "second"})
			require.ErrorContains(t, err, tc.want)
			require.Nil(t, vecs)
		})
	}
}

func TestOllamaProvider_RejectsSurplusEmbeddings(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"embeddings":[[1],[2]]}`)
	}))
	defer server.Close()
	p := NewOllamaProvider(server.URL, "test", 1)
	_, err := p.Embed(context.Background(), "one input")
	require.ErrorContains(t, err, "expected 1 embedding, got 2")
}

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/ctxutil"
	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/search"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/service/embedding"
	"github.com/ashita-ai/akashi/internal/storage"
)

type searchHandlerStore struct {
	storage.Store
	text []model.SearchResult
}

func (s searchHandlerStore) SearchDecisionsByText(context.Context, uuid.UUID, string, model.QueryFilters, int) ([]model.SearchResult, error) {
	return s.text, nil
}

func (searchHandlerStore) GetDecisionsByIDs(_ context.Context, orgID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]model.Decision, error) {
	return map[uuid.UUID]model.Decision{ids[0]: {ID: ids[0], OrgID: orgID, ValidFrom: time.Now()}}, nil
}

func (searchHandlerStore) GetDecisionOutcomeSignalsBatch(context.Context, []uuid.UUID, uuid.UUID, map[string]bool) (map[uuid.UUID]model.OutcomeSignals, error) {
	return nil, nil
}

func (searchHandlerStore) GetManualAssessmentSummaryBatch(context.Context, uuid.UUID, []uuid.UUID) (map[uuid.UUID]model.AssessmentSummary, error) {
	return nil, nil
}

type searchHandlerEmbedder struct{ embedding.Provider }

func (searchHandlerEmbedder) Embed(context.Context, string) (pgvector.Vector, error) {
	return pgvector.NewVector([]float32{1}), nil
}

type searchHandlerIndex struct {
	results     []search.Result
	err         error
	healthCalls int
}

func (i *searchHandlerIndex) Healthy(context.Context) error {
	i.healthCalls++
	return nil
}

func (i *searchHandlerIndex) Search(context.Context, uuid.UUID, []float32, model.QueryFilters, int) ([]search.Result, error) {
	return i.results, i.err
}

func TestHandleSearch_Backend(t *testing.T) {
	hits := []search.Result{{DecisionID: uuid.New(), Score: 0.9}}
	text := []model.SearchResult{{Decision: model.Decision{ID: uuid.New()}}}
	for _, tc := range []struct {
		name            string
		semantic        bool
		index           searchHandlerIndex
		text            []model.SearchResult
		wantBackend     string
		wantHealthCalls int
	}{
		{"explicit text", false, searchHandlerIndex{results: hits}, text, "text", 0},
		{"semantic hit", true, searchHandlerIndex{results: hits}, text, "qdrant", 1},
		{"query failed after health check", true, searchHandlerIndex{err: errors.New("query failed")}, text, "text", 1},
		{"no matches in either backend", true, searchHandlerIndex{}, []model.SearchResult{}, "text", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &Handlers{
				maxRequestBodyBytes: 1024,
				searcher:            &tc.index,
				decisionSvc:         decisions.New(searchHandlerStore{text: tc.text}, searchHandlerEmbedder{}, &tc.index, slog.Default(), nil),
			}
			ctx := ctxutil.WithClaims(t.Context(), &auth.Claims{OrgID: uuid.New(), Role: model.RoleAdmin})
			body, err := json.Marshal(model.SearchRequest{Query: "cache", Semantic: tc.semantic})
			require.NoError(t, err)
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/search", bytes.NewReader(body))
			rec := httptest.NewRecorder()
			h.HandleSearch(rec, req)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, tc.wantBackend, rec.Header().Get("X-Search-Backend"))
			assert.Equal(t, tc.wantHealthCalls, tc.index.healthCalls)
			var resp struct {
				Data []model.SearchResult `json:"data"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			if tc.wantBackend == "qdrant" {
				require.Len(t, resp.Data, 1)
				assert.Equal(t, hits[0].DecisionID, resp.Data[0].Decision.ID)
				assert.Equal(t, 1, resp.Data[0].QdrantRank)
			} else {
				assert.Equal(t, tc.text, resp.Data)
			}
		})
	}
}

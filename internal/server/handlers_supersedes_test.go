package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/auth"
	"github.com/ashita-ai/akashi/internal/ctxutil"
	"github.com/ashita-ai/akashi/internal/model"
)

func TestSupersedesSuggestionsLimit(t *testing.T) {
	tests := []struct {
		name  string
		query string
		want  int
	}{
		{name: "default when omitted", query: "", want: 50},
		{name: "valid custom limit", query: "?limit=25", want: 25},
		{name: "max boundary", query: "?limit=200", want: 200},
		{name: "clamped above max", query: "?limit=500", want: 200},
		{name: "clamped below min", query: "?limit=0", want: 1},
		{name: "negative clamped to min", query: "?limit=-10", want: 1},
		{name: "non-numeric falls back to default", query: "?limit=abc", want: 50},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v1/supersedes-suggestions"+tt.query, nil)
			assert.Equal(t, tt.want, supersedesSuggestionsLimit(req))
		})
	}
}

func TestFilterSupersedesSuggestionsByGrants(t *testing.T) {
	s1 := model.SupersedesSuggestion{
		SupersedingID:      uuid.New(),
		SupersededID:       uuid.New(),
		SupersedingAgentID: "alice",
		SupersededAgentID:  "alice",
	}
	s2 := model.SupersedesSuggestion{
		SupersedingID:      uuid.New(),
		SupersededID:       uuid.New(),
		SupersedingAgentID: "alice",
		SupersededAgentID:  "bob",
	}
	s3 := model.SupersedesSuggestion{
		SupersedingID:      uuid.New(),
		SupersededID:       uuid.New(),
		SupersedingAgentID: "alice",
		SupersededAgentID:  "carol",
	}
	s4 := model.SupersedesSuggestion{
		SupersedingID:      uuid.New(),
		SupersededID:       uuid.New(),
		SupersedingAgentID: "",
		SupersededAgentID:  "alice",
	}
	all := []model.SupersedesSuggestion{s1, s2, s3, s4}

	t.Run("nil granted set returns all suggestions (admin)", func(t *testing.T) {
		got := filterSupersedesSuggestionsByGrants(all, nil)
		assert.Equal(t, all, got)
	})

	t.Run("nil granted set with nil slice returns non-nil empty slice", func(t *testing.T) {
		got := filterSupersedesSuggestionsByGrants(nil, nil)
		require.NotNil(t, got)
		assert.Empty(t, got)
		raw, err := json.Marshal(got)
		require.NoError(t, err)
		assert.Equal(t, "[]", string(raw))
	})

	t.Run("non-admin sees only suggestions where both agents are granted", func(t *testing.T) {
		granted := map[string]bool{"alice": true, "bob": true}
		got := filterSupersedesSuggestionsByGrants(all, granted)
		require.Len(t, got, 2)
		assert.Equal(t, s1.SupersedingID, got[0].SupersedingID)
		assert.Equal(t, s2.SupersedingID, got[1].SupersedingID)
	})

	t.Run("ungranted reader gets non-nil empty slice", func(t *testing.T) {
		got := filterSupersedesSuggestionsByGrants(all, map[string]bool{"reader-1": true})
		require.NotNil(t, got)
		assert.Empty(t, got)
		raw, err := json.Marshal(got)
		require.NoError(t, err)
		assert.Equal(t, "[]", string(raw))
	})
}

func TestHandleSupersedesSuggestion_PathUUIDValidationAndNilClaims(t *testing.T) {
	h := NewHandlers(HandlersDeps{Logger: quietLogger()})
	validID := uuid.NewString()
	adminCtx := ctxutil.WithClaims(context.Background(), &auth.Claims{
		AgentID: "admin",
		Role:    model.RoleAdmin,
		OrgID:   uuid.New(),
	})

	endpoints := []struct {
		name    string
		handler http.HandlerFunc
		suffix  string
	}{
		{name: "confirm", handler: h.HandleConfirmSupersedesSuggestion, suffix: "confirm"},
		{name: "dismiss", handler: h.HandleDismissSupersedesSuggestion, suffix: "dismiss"},
	}

	for _, ep := range endpoints {
		t.Run(ep.name+"_invalid_decision_id_returns_400", func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/supersedes-suggestions/not-a-uuid/"+validID+"/"+ep.suffix, nil).WithContext(adminCtx)
			req.SetPathValue("decision_id", "not-a-uuid")
			req.SetPathValue("superseded_id", validID)
			rec := httptest.NewRecorder()
			ep.handler(rec, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, rec.Body.String(), "invalid decision_id")
		})

		t.Run(ep.name+"_invalid_superseded_id_returns_400", func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/supersedes-suggestions/"+validID+"/not-a-uuid/"+ep.suffix, nil).WithContext(adminCtx)
			req.SetPathValue("decision_id", validID)
			req.SetPathValue("superseded_id", "not-a-uuid")
			rec := httptest.NewRecorder()
			ep.handler(rec, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, rec.Body.String(), "invalid superseded_id")
		})

		t.Run(ep.name+"_nil_claims_returns_404", func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/supersedes-suggestions/"+validID+"/"+uuid.NewString()+"/"+ep.suffix, nil)
			req.SetPathValue("decision_id", validID)
			req.SetPathValue("superseded_id", uuid.NewString())
			rec := httptest.NewRecorder()
			ep.handler(rec, req)
			assert.Equal(t, http.StatusNotFound, rec.Code)
		})
	}
}

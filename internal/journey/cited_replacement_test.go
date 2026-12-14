package journey

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ashita-ai/akashi/internal/model"
	"github.com/ashita-ai/akashi/internal/service/decisions"
	"github.com/ashita-ai/akashi/internal/storage"
)

func TestLiteCitedReplacement(t *testing.T) {
	ctx := t.Context()
	db, svc, call := openLiteJourney(t, filepath.Join(t.TempDir(), "cited.db"))
	defer db.Close(ctx)
	require.NoError(t, db.EnsureDefaultOrg(ctx))
	exerciseCitedReplacement(t, db, svc)

	raw := call(ctx, "akashi_check", map[string]any{"project": "billing", "decision_type": "policy", "limit": 10})
	var result struct {
		Suggestions []struct {
			Before   string `json:"superseded_outcome"`
			Proposed string `json:"superseding_outcome"`
		} `json:"supersedes_suggestions"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &result))
	require.Len(t, result.Suggestions, 1, raw)
	require.Equal(t, "Export hourly.", result.Suggestions[0].Before)
	require.Equal(t, "Export on demand.", result.Suggestions[0].Proposed)
}

func exerciseCitedReplacement(t *testing.T, db storage.Store, svc *decisions.Service) {
	t.Helper()
	ctx := t.Context()
	for _, agent := range []string{"author", "other-author"} {
		_, err := db.CreateAgent(ctx, model.Agent{AgentID: agent, OrgID: org, Name: agent, Role: model.RoleAgent, Tags: []string{}, Metadata: map[string]any{}})
		require.NoError(t, err)
	}
	trace := func(actor, project, kind, outcome string, prior *uuid.UUID, reason *string) uuid.UUID {
		t.Helper()
		result, err := svc.Trace(ctx, org, decisions.TraceInput{AgentID: actor, AgentContext: map[string]any{"project": project},
			Decision: model.TraceDecision{DecisionType: kind, Outcome: outcome, Confidence: .8}, PrecedentRef: prior, PrecedentReason: reason})
		require.NoError(t, err)
		require.NoError(t, svc.DrainAsync(ctx))
		return result.DecisionID
	}
	old := trace("author", "billing", "policy", "Export hourly.", nil, nil)
	reason := "This replaces the cited decision."
	next := trace("author", "billing", "policy", "Export on demand.", &old, &reason)
	ids := []uuid.UUID{
		next,
		trace("other-author", "billing", "policy", "Export at night.", &old, &reason),
		trace("author", "other", "policy", "Export on Mondays.", &old, &reason),
		trace("author", "billing", "architecture", "Export on weekends.", &old, &reason),
		trace("author", "billing", "policy", "Keep the earlier schedule.", &old, nil),
	}
	got, err := db.ListSupersedesSuggestionsForDecisions(ctx, org, ids)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "detector:cited_replacement", got[0].SuggestedBy)
	require.Equal(t, next, got[0].SupersedingID)
	require.Equal(t, old, got[0].SupersededID)
	require.Nil(t, got[0].Confidence)
	current, err := db.GetDecisionsByIDs(ctx, org, []uuid.UUID{old, next})
	require.NoError(t, err)
	require.Len(t, current, 2, "a suggestion must leave both sources active")
}
